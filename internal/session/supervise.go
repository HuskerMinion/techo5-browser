package session

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/HuskerMinion/techo5-browser/internal/cdp"
)

// Supervisor runs a Plan.
type Supervisor struct {
	Grace       time.Duration // SIGTERM to SIGKILL; 5 seconds if zero
	MaxRestarts int           // of Main; 3 if zero
	ReadyWait   time.Duration // for a Ready path; 20 seconds if zero
	RestartWait time.Duration // between restarts; 2 seconds if zero
	Log         *slog.Logger
	// OnControl is given the control connection of each Main started with Control (again after a
	// restart); it is closed when that Main exits.
	OnControl func(*cdp.Conn)
}

func (s *Supervisor) defaults() {
	if s.Grace == 0 {
		s.Grace = 5 * time.Second
	}
	if s.MaxRestarts == 0 {
		s.MaxRestarts = 3
	}
	if s.ReadyWait == 0 {
		s.ReadyWait = 20 * time.Second
	}
	if s.RestartWait == 0 {
		s.RestartWait = 2 * time.Second
	}
	if s.Log == nil {
		s.Log = slog.Default()
	}
}

// WritePlan creates the plan's directories and files.
func WritePlan(p Plan) error {
	for _, d := range p.Dirs {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	for path, body := range p.Files {
		// The same files come out of each start: one already there as it should be is not written
		// again, so a start writes almost nothing to flash.
		if old, err := os.ReadFile(path); err == nil && string(old) == body {
			continue
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			return err
		}
	}
	for _, d := range p.Remove {
		if err := os.RemoveAll(d); err != nil {
			return err
		}
	}
	for _, d := range p.Block {
		if err := os.Mkdir(d, 0o500); err != nil {
			return err
		}
	}
	for _, d := range p.Fresh {
		// What a crashed session left behind takes tmpfs space; each folder starts empty.
		if err := os.RemoveAll(d); err != nil {
			return err
		}
		if err := os.Mkdir(d, 0o700); err != nil {
			return err
		}
	}
	return nil
}

// Run writes the plan, starts the background processes, then Main, restarting Main when it exits
// until ctx is canceled or it has crashed more than MaxRestarts times. A background process that exits
// ends the session. On return everything has been stopped and the Fresh folders removed.
func (s *Supervisor) Run(ctx context.Context, p Plan) error {
	s.defaults()
	if err := WritePlan(p); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var started []*proc
	defer func() {
		stopAll(started, s.Grace)
		// The tmpfs folders are given back once nothing uses them: /tmp is small and shared.
		for _, d := range p.Fresh {
			os.RemoveAll(d)
		}
	}()
	bgDied := make(chan string, len(p.Background))
	for _, b := range p.Background {
		pr, err := s.start(b)
		if err != nil {
			return err
		}
		started = append(started, pr)
		go func(name string) {
			<-pr.done
			bgDied <- name
		}(b.Name)
		if err := s.waitReady(ctx, b, pr); err != nil {
			return err
		}
	}
	crashes := 0
	for {
		pr, err := s.start(p.Main)
		if err != nil {
			return err
		}
		if err := s.waitReady(ctx, p.Main, pr); err == nil {
			s.runAfter(ctx, p.After)
		}
		select {
		case <-ctx.Done():
			stopAll(append([]*proc{pr}, started...), s.Grace)
			return nil
		case name := <-bgDied:
			stopAll(append([]*proc{pr}, started...), s.Grace)
			return fmt.Errorf("session: %s exited", name)
		case <-pr.done:
		}
		if ctx.Err() != nil {
			return nil
		}
		crashes++
		s.Log.Error("browser: exited", "proc", p.Main.Name, "err", pr.err, "crashes", crashes)
		if crashes > s.MaxRestarts {
			return fmt.Errorf("session: %s crashed %d times, giving up", p.Main.Name, crashes)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(s.RestartWait):
		}
	}
}

// runAfter runs the After steps. The display's socket is there before its outputs are: a step that
// talks to them (wlr-randr) is tried again for a few seconds.
func (s *Supervisor) runAfter(ctx context.Context, after []Proc) {
	for _, a := range after {
		var err error
		for try := 0; try < 10 && ctx.Err() == nil; try++ {
			if err = runOnce(ctx, a); err == nil {
				break
			}
			select {
			case <-ctx.Done():
			case <-time.After(500 * time.Millisecond):
			}
		}
		if err != nil {
			s.Log.Error("browser: a setup step failed", "step", a.Name, "err", err)
		}
	}
}

type proc struct {
	cmd  *exec.Cmd
	done chan struct{}
	err  error
	once sync.Once
}

func (s *Supervisor) start(p Proc) (*proc, error) {
	if len(p.Argv) == 0 {
		return nil, errors.New("session: empty command")
	}
	if p.Ready != "" {
		// A socket left by a session that did not end cleanly (a crash, a power cut) would pass
		// for this one's before it is listening.
		os.Remove(p.Ready)
	}
	cmd := exec.Command(p.Argv[0], p.Argv[1:]...)
	cmd.Env = p.Env
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var mine, theirs []*os.File // ends kept here; ends given to the process (fd 3 reads, fd 4 writes)
	if p.Control {
		cr, cw, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		rr, rw, err := os.Pipe()
		if err != nil {
			cr.Close()
			cw.Close()
			return nil, err
		}
		mine, theirs = []*os.File{rr, cw}, []*os.File{cr, rw}
		cmd.ExtraFiles = theirs
	}
	closeAll := func(fs []*os.File) {
		for _, f := range fs {
			f.Close()
		}
	}
	if err := cmd.Start(); err != nil {
		closeAll(mine)
		closeAll(theirs)
		return nil, fmt.Errorf("session: starting %s: %w", p.Name, err)
	}
	closeAll(theirs)
	if p.Control {
		conn := cdp.New(mine[0], mine[1])
		if s.OnControl != nil {
			s.OnControl(conn)
		}
	}
	pr := &proc{cmd: cmd, done: make(chan struct{})}
	go func() { pr.err = cmd.Wait(); close(pr.done) }()
	return pr, nil
}

// stop sends SIGTERM to the process group, then SIGKILL after grace.
func (p *proc) stop(grace time.Duration) { stopAll([]*proc{p}, grace) }

// stopAll stops processes together: SIGTERM to every group at once, then SIGKILL to those left when
// grace is up, so the whole session is gone within grace (TECHO5 waits 500 ms for the screen).
func stopAll(ps []*proc, grace time.Duration) {
	var live []*proc
	for _, p := range ps {
		first := false
		p.once.Do(func() { first = true })
		if !first {
			continue // stopped already
		}
		select {
		case <-p.done:
			continue
		default:
		}
		syscall.Kill(-p.cmd.Process.Pid, syscall.SIGTERM)
		live = append(live, p)
	}
	t := time.NewTimer(grace)
	defer t.Stop()
	for i, p := range live {
		select {
		case <-p.done:
		case <-t.C:
			for _, q := range live[i:] {
				select {
				case <-q.done: // gone already: its pid may be someone else's now
				default:
					syscall.Kill(-q.cmd.Process.Pid, syscall.SIGKILL)
				}
			}
			for _, q := range live[i:] {
				<-q.done
			}
			return
		}
	}
}

func (s *Supervisor) waitReady(ctx context.Context, p Proc, pr *proc) error {
	if p.Ready == "" {
		return nil
	}
	deadline := time.After(s.ReadyWait)
	for {
		if _, err := os.Stat(p.Ready); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-pr.done:
			return fmt.Errorf("session: %s exited before it was ready", p.Name)
		case <-deadline:
			return fmt.Errorf("session: %s not ready after %s", p.Name, s.ReadyWait)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func runOnce(ctx context.Context, p Proc) error {
	cmd := exec.CommandContext(ctx, p.Argv[0], p.Argv[1:]...)
	cmd.Env = p.Env
	return cmd.Run()
}

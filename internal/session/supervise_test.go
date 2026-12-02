package session

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5-browser/internal/cdp"
)

// These run /bin/sh and /bin/true only: short, no loops.
func TestSuperviseGivesUpAfterCrashes(t *testing.T) {
	d := t.TempDir()
	p := Plan{Dirs: []string{filepath.Join(d, "run")}, Main: Proc{Name: "m", Argv: []string{"/bin/sh", "-c", "exit 1"}}}
	s := &Supervisor{MaxRestarts: 2, RestartWait: time.Millisecond, Grace: time.Second}
	if err := s.Run(context.Background(), p); err == nil {
		t.Fatal("want give-up error")
	}
}

func TestSuperviseStopsOnCancel(t *testing.T) {
	d := t.TempDir()
	marker := filepath.Join(d, "up")
	p := Plan{Main: Proc{Name: "m", Argv: []string{"/bin/sh", "-c", "trap 'exit 0' TERM; touch " + marker + "; sleep 30 & wait"}}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- (&Supervisor{Grace: 2 * time.Second}).Run(ctx, p) }()
	for i := 0; i < 100; i++ {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("did not stop")
	}
}

// A Main with Control gets the command pipe as fd 3 and the reply pipe as fd 4: here a shell copies
// one to the other, so every command comes back as its own answer, and the connection ends with it.
func TestSuperviseControlPipe(t *testing.T) {
	p := Plan{Main: Proc{Name: "m", Argv: []string{"/bin/sh", "-c", "cat <&3 >&4"}, Control: true}}
	conns := make(chan *cdp.Conn, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &Supervisor{Grace: 2 * time.Second, OnControl: func(c *cdp.Conn) { conns <- c }}
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, p) }()
	var c *cdp.Conn
	select {
	case c = <-conns:
	case <-time.After(5 * time.Second):
		t.Fatal("no control connection")
	}
	cctx, ccancel := context.WithTimeout(ctx, 5*time.Second)
	defer ccancel()
	if err := c.Call(cctx, "", "Browser.getVersion", nil, nil); err != nil {
		t.Fatalf("echoed call: %v", err)
	}
	cancel()
	select {
	case <-c.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the connection outlived the process")
	}
	<-done
}

// Remove goes before the start; a Fresh folder starts empty and is gone once the session ends.
func TestSuperviseFreshAndRemove(t *testing.T) {
	d := t.TempDir()
	stale, fresh, block := filepath.Join(d, "stale"), filepath.Join(d, "fresh"), filepath.Join(d, "block")
	for _, f := range []string{filepath.Join(stale, "x"), filepath.Join(fresh, "left")} {
		if err := os.MkdirAll(filepath.Dir(f), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	seen := filepath.Join(d, "seen")
	p := Plan{
		Remove: []string{stale, block},
		Block:  []string{block},
		Fresh:  []string{fresh},
		Main:   Proc{Name: "m", Argv: []string{"/bin/sh", "-c", "ls -A " + fresh + " > " + seen + "; test ! -e " + stale + " || echo stale >> " + seen + "; exit 1"}},
	}
	s := &Supervisor{MaxRestarts: 0, RestartWait: time.Millisecond, Grace: time.Second}
	s.Run(context.Background(), p)
	if b, err := os.ReadFile(seen); err != nil || len(b) != 0 {
		t.Fatalf("at start: %q %v (want an empty fresh folder and no stale one)", b, err)
	}
	if st, err := os.Stat(block); err != nil || !st.IsDir() || st.Mode().Perm() != 0o500 {
		t.Fatalf("block: %v %v", st, err)
	}
	if _, err := os.Stat(fresh); !os.IsNotExist(err) {
		t.Fatalf("fresh folder after the session: %v", err)
	}
}

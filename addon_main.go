package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/HuskerMinion/techo5-browser/internal/addon"
	"github.com/HuskerMinion/techo5-browser/internal/cdp"
	"github.com/HuskerMinion/techo5-browser/internal/display"
	"github.com/HuskerMinion/techo5-browser/internal/session"
	"github.com/HuskerMinion/techo5/echod/pkg/addonapi"
)

// stopGrace is how long Chromium gets to close before it is killed, when TECHO5 takes the screen
// back: TECHO5 waits 500 ms for the add-on to let go of it.
const stopGrace = 400 * time.Millisecond

// sessionConfig builds the session.Config for one lease. SeatSocket is passed to cage only when
// the video tap is active so -video-tap=false falls back to LIBSEAT_BACKEND=noop.
func sessionConfig(base session.Config, lease addon.Lease, u string, rotate, maxHeight int, tapURL func() string) session.Config {
	c := base
	c.URL = u
	c.AudioSocket = lease.AudioSocket
	c.Display = leaseDisplay(lease, base.Display, rotate)
	c.MaxVideoHeight = videoCap(maxHeight, c.Display, boardCores())
	c.VideoTapURL = ""
	if c.Display.Kind == display.DRM && tapURL != nil {
		c.VideoTapURL = tapURL()
	}
	if c.VideoTapURL != "" {
		c.SeatSocket = lease.SeatSocket
	} else {
		c.SeatSocket = ""
	}
	return c
}

// runner runs the browser session for a lease, on the display the lease names. rotate is the -rotate
// flag: display.Auto takes the lease's rotation, anything else overrides it. maxHeight is the
// -max-video-height flag, worked out again for the lease's display (videoCap). tapURL returns the
// active loopback WebSocket URL for the current DRM run (nil or "" when tap is off).
func runner(base session.Config, restarts, rotate, maxHeight int, tapURL func() string) addon.Runner {
	return func(ctx context.Context, lease addon.Lease, u string, onControl func(*cdp.Conn)) error {
		c := sessionConfig(base, lease, u, rotate, maxHeight, tapURL)
		plan, err := session.Build(c)
		if err != nil {
			return err
		}
		sup := &session.Supervisor{MaxRestarts: restarts, Grace: stopGrace, OnControl: onControl}
		return sup.Run(ctx, plan)
	}
}

// runAddon serves TECHO5's add-on API until ctx ends, reconnecting when the connection drops.
func runAddon(ctx context.Context, base session.Config, restarts, rotate, maxHeight int, videoTap bool) {
	// A session killed with the add-on leaves its tmpfs folders behind, taking /tmp space (shared,
	// 32 MB) until the next session: give them back now.
	os.RemoveAll(base.CacheDir())
	os.RemoveAll(base.ShmDir())
	svc := &addon.Service{}
	tapEnabled := videoTap && base.Display.Kind == display.DRM
	slog.Info("browser: video tap", "enabled", tapEnabled, "display", base.Display.Kind)
	var app *addon.App
	app = &addon.App{
		Panel:       svc.Panel(),
		VideoStream: svc.VideoStream(),
		VideoTap:    tapEnabled,
		Run:         runner(base, restarts, rotate, maxHeight, func() string { return app.TapURL() }),
		OnChange:    func(showing bool, title string) { svc.Publish(showing, title) },
		Inputs:      func(paths []string) (io.WriteCloser, error) { return startInputs(base, paths) },
	}
	svc.App = app
	for ctx.Err() == nil {
		c, err := addonapi.Dial(ctx, "")
		if err != nil {
			slog.Warn("browser: TECHO5's add-on API is not answering", "err", err)
		} else {
			slog.Info("browser: connected to TECHO5")
			svc.Serve(ctx, c)
			if ctx.Err() == nil {
				slog.Info("browser: TECHO5's add-on API went away", "err", c.Err())
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(3 * time.Second):
		}
	}
	app.Close()
}

// benchPanel stands in for TECHO5's screen on the bench (TECHO5 paused by hand): it lends the sound
// socket given with -audio-socket, if any.
type benchPanel struct{ audioSocket string }

func (p benchPanel) Take(context.Context) (addon.Lease, error) {
	return addon.Lease{AudioSocket: p.audioSocket}, nil
}
func (benchPanel) Release(context.Context) error { return nil }

// benchCommands runs the add-on's commands from lines of r, as Home Assistant would send them, and
// logs each answer. Bench testing only.
func benchCommands(ctx context.Context, base session.Config, restarts, maxHeight int, r io.Reader) {
	app := &addon.App{
		Panel: benchPanel{audioSocket: base.AudioSocket},
		Run:   runner(base, restarts, display.Auto, maxHeight, nil),
		OnChange: func(showing bool, title string) {
			slog.Info("browser: bench state", "showing", showing, "title", title)
		},
	}
	defer app.Close()
	svc := &addon.Service{App: app}
	lines := make(chan string)
	go func() {
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case line, ok := <-lines:
			if !ok {
				<-ctx.Done() // stdin closed: keep showing until stopped
				return
			}
			name, rest, _ := strings.Cut(strings.TrimSpace(line), " ")
			rest = strings.TrimSpace(rest)
			args := map[string]any{}
			switch {
			case name == addon.CmdYouTube && rest != "":
				args["search"] = rest
			case name == addon.CmdOpen && addon.WebAddress(rest):
				args["url"] = rest
			case name == addon.CmdOpen:
				args["page"] = rest
			case name == "":
				continue
			}
			cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			ok, say := svc.Command(cctx, name, args)
			cancel()
			slog.Info("browser: bench command", "command", name, "ok", ok, "answer", say)
		}
	}
}

// What a lease's device and connector may be: they go into xorg.conf and wlr-randr's command line.
var (
	leaseDevice    = regexp.MustCompile(`^/dev/(fb[0-9]{1,2}|dri/card[0-9]{1,2})$`)
	leaseConnector = regexp.MustCompile(`^[A-Za-z0-9-]{1,32}$`)
)

// leaseDisplay is the display TECHO5 lent: the lease's kind, device, connector, size and rotation
// (rotate, the -rotate flag, overrides the rotation unless it is display.Auto). The add-on's own
// detection, detected, is used instead when the lease leaves the display out or names one of a
// different kind: the session's other settings were chosen for that kind at start.
func leaseDisplay(l addon.Lease, detected display.Info, rotate int) display.Info {
	kind := display.Kind(l.Kind)
	ok := (kind == display.DRM || kind == display.FBDev) && leaseDevice.MatchString(l.Device) &&
		l.Width > 0 && l.Width <= 8192 && l.Height > 0 && l.Height <= 8192 &&
		display.ValidRotation(l.Rotation) && l.Rotation != display.Auto &&
		(kind == display.FBDev || leaseConnector.MatchString(l.Connector))
	if !ok || kind != detected.Kind {
		if l.Kind != "" {
			slog.Warn("browser: the lease's display is not usable; using the one found at start",
				"kind", l.Kind, "device", l.Device, "width", l.Width, "height", l.Height, "rotation", l.Rotation)
		}
		return detected
	}
	info := display.Info{Kind: kind, Device: l.Device, Width: l.Width, Height: l.Height, Rotation: l.Rotation}
	if kind == display.DRM {
		info.Connector = l.Connector
		info.Driver = detected.Driver // the lease does not say; it is the same board
	}
	if rotate != display.Auto {
		info.Rotation = rotate
	}
	if info != detected {
		slog.Info("browser: display from the lease", "kind", info.Kind, "device", info.Device,
			"width", info.Width, "height", info.Height, "rotation", info.Rotation)
	}
	return info
}

// startInputs starts vinput on the lent devices in the running session; it ends when its input is
// closed or the display goes.
func startInputs(c session.Config, paths []string) (io.WriteCloser, error) {
	argv, env, ok := c.InputsCommand(paths)
	if !ok {
		return nil, errors.New("this display takes no keyboards")
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	w, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go cmd.Wait()
	return w, nil
}

// techo5-browser runs a real browser (Chromium) full screen on a TECHO5 device: YouTube's TV app first,
// then any web app. It installs its own aarch64 runtime into its data folder on first start (see
// internal/runtime), picks the display path (internal/display) and runs the session (internal/session).
//
// It is an add-on, run by the TECHO5 daemon as its own unprivileged user (internal/addon): it opens
// on a command from Home Assistant or a tap on its tile page, on the screen TECHO5 lends it. Run by
// hand, without TECHO5's API, it shows -url at once, with TECHO5 paused by hand (for testing).
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"syscall"

	"github.com/HuskerMinion/techo5-browser/internal/display"
	"github.com/HuskerMinion/techo5-browser/internal/runtime"
	"github.com/HuskerMinion/techo5-browser/internal/session"
	"github.com/HuskerMinion/techo5/echod/pkg/addonapi"
)

// version is stamped by build.sh.
var version = "0.1.0-dev"

func main() {
	var (
		dataDir     = flag.String("data", "/data/techo5-linux/browser", "where the runtime and the browser profile are kept")
		startURL    = flag.String("url", session.DefaultURL, "the page to open")
		userAgent   = flag.String("user-agent", "", "the user agent (default: a TV one for youtube.com/tv, else Chromium's own)")
		rotate      = flag.Int("rotate", display.Auto, "rotation in degrees: 0, 90, 180, 270 (default: a Show's portrait panel turns to landscape, 270 on DRM and 90 on a framebuffer; else 0)")
		installOnly = flag.Bool("install-only", false, "install or update the runtime, then exit (needs the display, which picks what the board installs)")
		reinstall   = flag.Bool("reinstall", false, "wipe and install the runtime again")
		restarts    = flag.Int("max-restarts", 3, "how often the browser is restarted after a crash")
		preferH264  = flag.Bool("prefer-h264", true, "make pages send H.264 video rather than VP9 or AV1, which cost more CPU to decode")
		maxHeight   = flag.Int("max-video-height", -1, "the tallest video offered, in lines, and no more than 30 frames a second; 0 is no cap (default: 720 on a screen 1280 or more wide, else 480; none on DRM with more than four cores)")
		alsaDev     = flag.String("alsa-device", "hw:0,0", "the playback device for the browser's sound (hw:0,23 on an Echo Spot)")
		shmShim     = flag.String("shm-shim", "auto", "System V shared memory for Chromium and Xorg from a preloaded shim: on, off, or auto (on a framebuffer when the kernel has none)")
		gainIn      = flag.String("gain-in", "auto", "where the sound level is applied: alsa, page, or auto (page on a framebuffer, whose vendor audio drivers run ALSA plugins at no real pace; alsa on DRM)")
		audioSock   = flag.String("audio-socket", "", "TECHO5's sound socket for the add-on: the browser's sound goes there at unity and TECHO5 sets the level (-volume-db, -gain-in and -alsa-device are then unused)")
		volumeDB    = flag.Float64("volume-db", session.DefaultVolumeDB, "the browser's sound level in dB, below 0 (default: TECHO5's lowest step)")
		stdinCmds   = flag.Bool("stdin-commands", false, "bench testing without TECHO5's API: take the add-on's commands as lines on stdin (youtube [search], open <saved name or address>, back, close), with TECHO5 paused by hand")
		videoTap    = flag.Bool("video-tap", true, "offload YouTube H.264 MSE video to TECHO5's hardware decoder on DRM displays (never used on framebuffers)")
		debug       = flag.Bool("debug", false, "log at debug level")
		rotateCheck = flag.Bool("rotate-check", false, "compare the first rotated frames with Xorg's own rotation and log the result in Xorg.log (debugging)")
		showVer     = flag.Bool("version", false, "print the version and exit")
		chromeFlags []string
	)
	flag.Func("chromium-flag", "an extra Chromium flag, for debugging (repeatable)", func(v string) error {
		chromeFlags = append(chromeFlags, v)
		return nil
	})
	flag.Parse()
	if *showVer {
		fmt.Println(version)
		return
	}
	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	// The log is on flash: Info is start, stop and errors only.
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})))

	if !display.ValidRotation(*rotate) {
		slog.Error("browser: -rotate is 0, 90, 180 or 270", "got", *rotate)
		os.Exit(2)
	}
	u, err := url.Parse(*startURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		slog.Error("browser: -url must be an http or https address")
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	slog.Info("browser: starting", "version", version, "host", u.Host)
	defer slog.Info("browser: stopped")

	// The display is found once, before anything is installed: each board installs only what its
	// display path needs (Mesa and cage on DRM, Xorg's fbdev driver on a framebuffer), and the session
	// runs the very path the runtime was installed for. No display: nothing is installed or wiped.
	info, err := display.Detect("/sys", "/dev", *rotate)
	if err != nil {
		slog.Error("browser: no display", "err", err)
		os.Exit(1)
	}
	board := runtime.BoardFull
	switch info.Kind {
	case display.DRM:
		board = runtime.BoardDRM
	case display.FBDev:
		board = runtime.BoardFBDev
	}
	rt := &runtime.Manager{Data: *dataDir, Source: runtime.HTTPSource{}, Board: board}
	var ierr error
	if *reinstall {
		ierr = rt.Install(ctx)
	} else {
		ierr = rt.Ensure(ctx)
	}
	if ierr != nil {
		slog.Error("browser: the runtime could not be installed", "err", ierr)
		os.Exit(1)
	}
	if *installOnly {
		return
	}

	slog.Info("browser: display", "kind", info.Kind, "width", info.Width, "height", info.Height, "rotation", info.Rotation)

	base := session.Config{
		Root: rt.Root(), Data: *dataDir, URL: *startURL, UserAgent: *userAgent,
		Display: info, UID: os.Getuid(), GID: os.Getgid(), VolumeDB: *volumeDB, ALSADevice: *alsaDev, PreferH264: *preferH264,
		MaxVideoHeight: videoCap(*maxHeight, info, boardCores()), ExtraArgs: chromeFlags, GainInPage: gainInPage(*gainIn, info.Kind), PinVideo: true,
		ShmShim: useShmShim(*shmShim, info.Kind), RotateCheck: *rotateCheck, AudioSocket: *audioSock,
	}
	if *stdinCmds {
		benchCommands(ctx, base, *restarts, *maxHeight, os.Stdin)
		return
	}
	if os.Getenv(addonapi.EnvSocket) != "" {
		// Started by TECHO5 as an add-on: the browser opens on a command or a tap, on the screen
		// TECHO5 lends it.
		runAddon(ctx, base, *restarts, *rotate, *maxHeight, *videoTap)
		return
	}

	plan, err := session.Build(base)
	if err != nil {
		slog.Error("browser: session", "err", err)
		os.Exit(1)
	}

	// Bench testing: TECHO5 is paused by hand, so the screen is free.
	sup := &session.Supervisor{MaxRestarts: *restarts}
	if err := sup.Run(ctx, plan); err != nil {
		slog.Error("browser: session ended", "err", err)
		os.Exit(1)
	}
}

// videoCap is the -max-video-height to use: as given, or by default the stream whose width matches
// the screen (720p, 1280 wide, on a 1280-wide screen; else 480p), so it can be drawn 1:1. On DRM too
// where there are no more than four cores: Chromium decodes every frame in software, GPU or not, and on
// a Show 5 2nd gen (DRM, 960x480, four A53s) an uncapped YouTube took every core (2026-12-14). A DRM
// board with more cores (the Show 8 2nd gen's eight) keeps full-rate video, 60 frames a second included.
func videoCap(flagValue int, info display.Info, cores int) int {
	if flagValue >= 0 {
		return flagValue
	}
	if info.Kind == display.DRM && cores > 4 {
		return 0
	}
	if w, _ := info.Visible(); w >= 1280 {
		return 720
	}
	return 480
}

// gainInPage says whether the sound level is applied in the page rather than in ALSA.
func gainInPage(where string, kind display.Kind) bool {
	switch where {
	case "page":
		return true
	case "alsa":
		return false
	}
	return kind == display.FBDev
}

// useShmShim says whether to preload the shared memory shim: as asked, or on a framebuffer when the
// kernel was built without System V IPC (no /proc/sysvipc).
func useShmShim(mode string, kind display.Kind) bool {
	switch mode {
	case "on":
		return kind == display.FBDev
	case "off":
		return false
	}
	_, err := os.Stat("/proc/sysvipc")
	return kind == display.FBDev && os.IsNotExist(err)
}

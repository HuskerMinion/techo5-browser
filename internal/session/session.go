// Package session builds the environment and command lines of a browser session (seatd + cage +
// Chromium on DRM/KMS, or Xorg + Chromium on the framebuffer) and supervises the processes.
package session

import (
	"fmt"
	"github.com/HuskerMinion/techo5-browser/internal/xkbshim"
	"math"
	"net/url"
	"os/user"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/HuskerMinion/techo5-browser/internal/display"
	"github.com/HuskerMinion/techo5-browser/internal/runtime"
)

// DefaultURL is YouTube's TV app.
const DefaultURL = "https://www.youtube.com/tv"

// TVUserAgent is what youtube.com/tv wants to see: a 2023 Samsung TV (Tizen 7.0). With the 2020 one
// (Tizen 5.5) YouTube showed "This device no longer fully supports YouTube".
const TVUserAgent = "Mozilla/5.0 (SMART-TV; LINUX; Tizen 7.0) AppleWebKit/537.36 (KHTML, like Gecko) 94.0.4606.31/7.0 TV Safari/537.36"

// DiskCacheBytes is Chromium's disk cache limit (on DRM; FBDevDiskCacheBytes on a framebuffer). The
// cache is in CacheDir, on tmpfs, never the add-on's flash; /tmp is 32 MB on a Show, and on a
// framebuffer the shm shim's frame segments live there too.
const (
	DiskCacheBytes      = 8 << 20
	FBDevDiskCacheBytes = 4 << 20
)

func (c Config) diskCacheBytes() int {
	if c.Display.Kind == display.FBDev {
		return FBDevDiskCacheBytes
	}
	return DiskCacheBytes
}

// Config is what a session is built from.
type Config struct {
	Root      string // the runtime root
	Data      string // the add-on's data dir
	URL       string // DefaultURL if empty
	UserAgent string // TVUserAgent for youtube.com/tv, else Chromium's own
	Display   display.Info
	UID, GID  int    // the add-on user, for seatd's group
	Group     string // the group's name for seatd; looked up from GID when empty
	// VolumeDB is the browser's sound in dB, applied in software before the device, until TECHO5
	// mixes add-on sound itself. TECHO5 keeps the hardware level fixed and turns its own volume down
	// in software, so anything played around it is as loud as the hardware allows: -45 dB is
	// TECHO5's lowest step (3%) on a Show.
	VolumeDB float64
	// PreferH264 makes pages see VP8, VP9 and AV1 as unsupported, so YouTube sends H.264: none of
	// these devices decodes video in hardware for Chromium, and H.264 costs far less CPU in software.
	PreferH264 bool
	// MaxVideoHeight caps the video pages are offered, in lines (480 for 480p), and above 30 frames a
	// second: taller or faster streams are reported unsupported, as with VP9 under PreferH264. 0 is no
	// cap.
	MaxVideoHeight int
	// GainInPage applies VolumeDB in the page (media elements' volume and Web Audio's output, by the
	// built-in extension) instead of in ALSA, which then gets the plain device. ALSA's plugins reach
	// the device by mmap, and the vendor kernels' audio drivers (Spot, Show 5, Show 8 1st gen) run
	// an mmap stream at no real pace: 10 seconds go in 0, so the browser's audio never keeps time.
	GainInPage bool
	// PinVideo draws a video that is within 2 pixels of its own size at exactly its size (see
	// PageScript); for software compositing, where scaling costs every frame. It is on for every
	// display: 6.18's DRM Show 5 composites in software too, and a 1-pixel change is invisible where
	// the GPU composites.
	PinVideo bool
	// ShmShim gives Chromium and Xorg System V shared memory from a preloaded shim, on a kernel
	// built without it (no /proc/sysvipc): X's MIT-SHM then carries frames instead of the socket.
	ShmShim bool
	// RotateCheck makes the rotation shim compare five frames, about 20 seconds in, with Xorg's own
	// rotation and log the result in Xorg.log, for debugging.
	RotateCheck bool
	// ExtraArgs are added to Chromium's flags, for debugging.
	ExtraArgs []string
	// ALSADevice is the playback device the sound goes to (hw:0,0 on a Show, hw:0,23 on a Spot).
	ALSADevice string
	// AudioSocket is TECHO5's sound socket for the add-on (PanelLease.AudioSocket). When set, the
	// browser's sound goes there at unity through the techo5 ALSA plugin (shim/alsa_techo5.c), and
	// TECHO5 sets the level: VolumeDB, GainInPage and ALSADevice are not used.
	AudioSocket string
	// SeatSocket is TECHO5's seatd-protocol socket for a DRM panel lease (PanelLease.SeatSocket).
	// When set on DRM, cage runs with LIBSEAT_BACKEND=seatd and SEATD_SOCK=<SeatSocket> so echod
	// hands over DRM master and can suspend/resume cage for hardware video offload; otherwise cage
	// keeps LIBSEAT_BACKEND=noop.
	SeatSocket string
	// VideoTapURL is the add-on's loopback WebSocket endpoint (ws://127.0.0.1:<port>/tap?token=<hex>)
	// that receives framed H.264 fMP4 segments tapped from YouTube MSE SourceBuffers. Used on DRM
	// displays only; framebuffer boards always ignore it.
	VideoTapURL string
}

// Proc is one process to run.
type Proc struct {
	Name  string
	Argv  []string
	Env   []string // sorted KEY=value
	Ready string   // a path that appears when the process is ready; empty for none
	// Control gives the process Chromium's --remote-debugging-pipe: the read end of a command pipe
	// as fd 3 and the write end of a reply pipe as fd 4 (cage passes both on to Chromium).
	Control bool
}

// Plan is a session: Background processes run once for the whole session (seatd, Xorg), Main is
// restarted when it crashes, and After run to completion once Main is ready (wlr-randr).
type Plan struct {
	Background []Proc
	Main       Proc
	After      []Proc
	Files      map[string]string // path -> contents to write before starting
	Dirs       []string          // created 0700 before starting
	Fresh      []string          // tmpfs folders emptied (or created 0700) before starting
	Remove     []string          // removed before starting, if there
	Block      []string          // after Remove: empty folders no one may write in, so a file of that name can't be made
}

// staleProfile lists what 0.1.1 and earlier kept in the profile on flash: caches now in CacheDir or
// not kept, and downloaded components. Removed at each start (nothing, once gone).
var staleProfile = []string{
	"Default/Cache", "Default/Code Cache", "Default/GPUCache", "Default/DawnWebGPUCache", "Default/DawnGraphiteCache",
	"GPUPersistentCache", "GrShaderCache", "GraphiteDawnCache", "ShaderCache",
	"component_crx_cache", "extensions_crx_cache", "CertificateRevocation", "OnDeviceHeadSuggestModel",
	"ActorSafetyLists", "OptimizationHints", "hyphen-data", "ZxcvbnData",
	"BrowserMetrics", "BrowserMetrics-spare.pma", "optimization_guide_model_store",
}

// metricsSpare is the 4 MB file Chromium writes on its way out for the next start's metrics, even
// with persistent histograms off: a read-only folder in its place makes that write fail, harmlessly.
const metricsSpare = "BrowserMetrics-spare.pma"

func (c Config) url() string {
	if c.URL == "" {
		return DefaultURL
	}
	return c.URL
}

func (c Config) userAgent() string {
	if c.UserAgent != "" {
		return c.UserAgent
	}
	if u, err := url.Parse(c.url()); err == nil && strings.HasSuffix(u.Hostname(), "youtube.com") && strings.HasPrefix(u.Path, "/tv") {
		return TVUserAgent
	}
	return ""
}

func (c Config) runDir() string      { return filepath.Join(c.Data, "run") }
func (c Config) fontsConf() string   { return filepath.Join(c.Data, "fonts.conf") }
func (c Config) xkbShim() string     { return filepath.Join(c.Data, "xkbdir.so") }
func (c Config) shmShim() string     { return filepath.Join(c.Data, "sysvshm.so") }
func (c Config) rotateShim() string  { return filepath.Join(c.Data, "rotate.so") }
func (c Config) alsaPlugin() string  { return filepath.Join(c.Data, "libasound_module_pcm_techo5.so") }
func (c Config) vinputX() string     { return filepath.Join(c.Data, "vinput-x") }
func (c Config) vinput() string      { return filepath.Join(c.Data, "vinput") }
func (c Config) cageRotShim() string { return filepath.Join(c.Data, "cagerot.so") }

// InputsCommand is the command line and environment that pass the lent devices to a running session:
// vinput into cage on DRM, vinput-x into Xorg on a framebuffer; ok is false for any other display.
func (c Config) InputsCommand(paths []string) (argv, env []string, ok bool) {
	loader := []string{runtime.Loader(c.Root), "--library-path", runtime.LibPath(c.Root)}
	switch c.Display.Kind {
	case display.DRM:
		return append(append(loader, c.vinput()), paths...), append(c.Env(), "WAYLAND_DISPLAY=wayland-0"), true
	case display.FBDev:
		return append(append(loader, c.vinputX()), paths...), c.Env(), true // Env has DISPLAY
	}
	return nil, nil, false
}

// pageGain says whether the page sets the level: GainInPage, unless TECHO5 takes the sound.
func (c Config) pageGain() bool { return c.GainInPage && c.AudioSocket == "" }

// ShmDir is where the shim keeps shared memory segments: tmpfs, never the add-on's flash, and the
// browser user's alone.
func (c Config) ShmDir() string { return fmt.Sprintf("/tmp/techo5-browser-shm-%d", c.UID) }

// CacheDir holds Chromium's disk caches (HTTP and code): tmpfs, so a session's caching never writes to
// flash. It starts empty each session.
func (c Config) CacheDir() string { return fmt.Sprintf("/tmp/techo5-browser-cache-%d", c.UID) }
func (c Config) pageExt() string  { return filepath.Join(c.Data, "extensions", "techo5") }

// tapURL returns VideoTapURL when valid and on a DRM display; framebuffer boards never tap.
func (c Config) tapURL() string {
	if c.Display.Kind != display.DRM || c.VideoTapURL == "" {
		return ""
	}
	if !videoTapURL.MatchString(c.VideoTapURL) {
		return ""
	}
	return c.VideoTapURL
}

// pageSettings says whether the built-in extension has anything to do.
func (c Config) pageSettings() bool {
	return c.PreferH264 || c.MaxVideoHeight > 0 || c.pageGain() || c.PinVideo || c.tapURL() != ""
}
func (c Config) xorgConf() string      { return filepath.Join(c.Data, "xorg.conf") }
func (c Config) rp(p ...string) string { return filepath.Join(append([]string{c.Root}, p...)...) }

// Env is the environment shared by every process, sorted.
func (c Config) Env() []string {
	env := map[string]string{
		"HOME":            filepath.Join(c.Data, "home"),
		"PATH":            strings.Join([]string{c.rp("usr/bin"), c.rp("bin"), c.rp("usr/sbin"), c.rp("sbin")}, ":"),
		"XDG_RUNTIME_DIR": c.runDir(),
		"XDG_CACHE_HOME":  filepath.Join(c.Data, "cache"),
		// Mesa's own shader cache would go to XDG_CACHE_HOME, on flash, at up to 1 GB.
		"MESA_SHADER_CACHE_DISABLE": "true",
		"LIBGL_DRIVERS_PATH":        c.rp("usr/lib/dri"),
		"GBM_BACKENDS_PATH":         c.rp("usr/lib/gbm"),
		"XKB_CONFIG_ROOT":           c.rp("usr/share/X11/xkb"),
		"FONTCONFIG_FILE":           c.fontsConf(),
		// A fallback for anything the relocation missed; usr/lib/pulseaudio is libpulse's absolute RUNPATH.
		"LD_LIBRARY_PATH": strings.Join([]string{c.rp("lib"), c.rp("usr/lib"), c.rp("usr/lib/pulseaudio")}, ":"),
	}
	if c.Display.Kind == display.DRM {
		// No WAYLAND_DISPLAY here: cage would take it as a display to run inside. cage gives it to
		// the browser itself.
		if c.SeatSocket != "" && audioSocket.MatchString(c.SeatSocket) {
			// TECHO5 serves the seatd wire protocol on SeatSocket so cage gets DRM master from
			// echod and pauses KMS commits when hardware video takes the screen.
			env["LIBSEAT_BACKEND"] = "seatd"
			env["SEATD_SOCK"] = c.SeatSocket
		} else {
			// Without a seat socket, cage opens the display itself: seatd's daemon only listens at
			// /run/seatd.sock, which this unprivileged user cannot create.
			env["LIBSEAT_BACKEND"] = "noop"
		}
		// No input devices until TECHO5 hands them over (libinput finds devices through udev, which
		// TECHO5 devices don't run): cage starts without them rather than stopping.
		env["WLR_LIBINPUT_NO_DEVICES"] = "1"
		env["MOZ_ENABLE_WAYLAND"] = "1"
	} else {
		env["DISPLAY"] = ":0"
	}
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

// ChromiumArgs are Chromium's flags, the page last. The page opens as an app window (--app): under
// cage, --kiosk alone leaves the tab strip and address bar showing, since cage does not take
// Chromium's full screen request; an app window has neither either way.
func (c Config) ChromiumArgs() []string {
	ozone := "x11"
	if c.Display.Kind == display.DRM {
		ozone = "wayland"
	}
	vw, vh := c.Display.Visible()
	args := []string{
		"--no-sandbox",
		"--kiosk",
		"--no-first-run",
		"--ozone-platform=" + ozone,
		"--user-data-dir=" + filepath.Join(c.Data, "chromium"),
		"--disk-cache-dir=" + c.CacheDir(),
		"--disk-cache-size=" + strconv.Itoa(c.diskCacheBytes()),
		// Kept off flash too: compiled GPU shaders, and the components Chromium would otherwise
		// download and keep in the profile at each start (certificate lists, models, ~40 MB).
		"--disable-gpu-shader-disk-cache",
		"--disable-component-update",
		// Histograms in memory, not a 4 MB file rewritten in the profile; no optimization-guide
		// downloads (hints and models).
		"--disable-features=PersistentHistograms,OptimizationHints,OptimizationGuideModelDownloading",
		"--autoplay-policy=no-user-gesture-required",
		"--password-store=basic",
		"--disable-dev-shm-usage",
		"--noerrdialogs",
		"--disable-infobars",
		// The launcher drives the page (commands from Home Assistant: open, back) over fds 3 and 4,
		// which nothing else on the device can reach, unlike a debugging port.
		"--remote-debugging-pipe",
	}
	if c.Display.Kind == display.FBDev {
		args = append(args, "--window-position=0,0", fmt.Sprintf("--window-size=%d,%d", vw, vh))
	}
	if c.Display.SoftwareOnly() {
		args = append(args, "--disable-gpu")
	}
	if ua := c.userAgent(); ua != "" {
		args = append(args, "--user-agent="+ua)
	}
	if c.pageSettings() {
		args = append(args, "--load-extension="+c.pageExt())
	}
	args = append(args, c.ExtraArgs...)
	return append(args, "--app="+c.url())
}

func (c Config) chromiumBin() string { return c.rp("usr/lib/chromium/chromium") }

// transform is wlr-randr's name for a rotation.
func transform(rot int) string {
	switch rot {
	case 90, 180, 270:
		return strconv.Itoa(rot)
	}
	return "normal"
}

// xorgRotate is the fbdev driver's Rotate option for a rotation, or "".
func xorgRotate(rot int) string {
	switch rot {
	case 90:
		return "CW"
	case 180:
		return "UD"
	case 270:
		return "CCW"
	}
	return ""
}

// Build makes the plan for the configured display.
func Build(c Config) (Plan, error) {
	if c.Root == "" || c.Data == "" {
		return Plan{}, fmt.Errorf("session: Root and Data are required")
	}
	if c.AudioSocket != "" && !audioSocket.MatchString(c.AudioSocket) {
		return Plan{}, fmt.Errorf("session: audio socket %q: want an absolute path of letters, digits and ._-/ under 108 bytes", c.AudioSocket)
	}
	if c.SeatSocket != "" && !audioSocket.MatchString(c.SeatSocket) {
		return Plan{}, fmt.Errorf("session: seat socket %q: want an absolute path of letters, digits and ._-/ under 108 bytes", c.SeatSocket)
	}
	if c.VideoTapURL != "" && !videoTapURL.MatchString(c.VideoTapURL) {
		return Plan{}, fmt.Errorf("session: video tap URL %q: want ws://127.0.0.1:<port>/tap?token=<32-hex>", c.VideoTapURL)
	}
	env := c.Env()
	p := Plan{
		Dirs:  []string{c.runDir(), filepath.Join(c.Data, "home"), filepath.Join(c.Data, "cache"), filepath.Join(c.Data, "chromium")},
		Files: map[string]string{c.fontsConf(): FontsConf(c), filepath.Join(c.Data, "home", ".asoundrc"): ASoundRC(c)},
		Fresh: []string{c.CacheDir()},
	}
	for _, s := range staleProfile {
		p.Remove = append(p.Remove, filepath.Join(c.Data, "chromium", s))
	}
	p.Block = []string{filepath.Join(c.Data, "chromium", metricsSpare)}
	if c.pageSettings() {
		p.Dirs = append(p.Dirs, c.pageExt())
		p.Files[filepath.Join(c.pageExt(), "manifest.json")] = pageManifest
		p.Files[filepath.Join(c.pageExt(), "page.js")] = PageScript(c)
	}
	if c.AudioSocket != "" {
		p.Files[c.alsaPlugin()] = xkbshim.ALSAPlugin
	}
	switch c.Display.Kind {
	case display.DRM:
		p.Files[c.vinput()] = xkbshim.VInput // run through the loader: no execute bit needed
		argv := append([]string{c.rp("usr/bin/cage"), "-d", "--", c.chromiumBin()}, c.ChromiumArgs()...)
		cageEnv := env
		if c.Display.Rotation != 0 && c.Display.Connector != "" {
			// Keeps the rotation through screen hand-backs (cagerot.c); it leaves LD_PRELOAD as it
			// loads, so Chromium does not inherit it.
			p.Files[c.cageRotShim()] = xkbshim.CageRot
			cageEnv = append(append([]string(nil), env...), "LD_PRELOAD="+c.cageRotShim(),
				"TECHO5_CAGE_TRANSFORM="+transform(c.Display.Rotation), "TECHO5_CAGE_OUTPUT="+c.Display.Connector)
		}
		p.Main = Proc{Name: "cage", Argv: argv, Env: cageEnv, Ready: filepath.Join(c.runDir(), "wayland-0"), Control: true}
		if c.Display.Rotation != 0 && c.Display.Connector != "" {
			p.After = []Proc{{
				Name: "wlr-randr",
				Argv: []string{c.rp("usr/bin/wlr-randr"), "--output", c.Display.Connector, "--transform", transform(c.Display.Rotation)},
				Env:  append(append([]string(nil), env...), "WAYLAND_DISPLAY=wayland-0"), // a client of cage's display
			}}
		}
	case display.FBDev:
		p.Files[c.vinputX()] = xkbshim.VInputX // run through the loader: no execute bit needed
		p.Files[c.xorgConf()] = XorgConf(c)
		p.Files[c.xkbShim()] = xkbshim.SO
		preload := c.xkbShim()
		if c.Display.Rotation != 0 {
			// Xorg turns each frame in software; this does it in tiles (rotate.c).
			p.Files[c.rotateShim()] = xkbshim.Rotate
			preload += ":" + c.rotateShim()
		}
		cenv := env
		if c.ShmShim {
			p.Files[c.shmShim()] = xkbshim.SysVShm
			p.Fresh = append(p.Fresh, c.ShmDir())
			preload += ":" + c.shmShim()
			cenv = append(append([]string(nil), env...), "LD_PRELOAD="+c.shmShim(), "TECHO5_SHM_DIR="+c.ShmDir())
			sort.Strings(cenv)
		}
		xenv := append(append([]string(nil), env...), "LD_PRELOAD="+preload, "TECHO5_XKB_BIN="+c.rp("usr/bin"))
		if c.ShmShim {
			xenv = append(xenv, "TECHO5_SHM_DIR="+c.ShmDir())
		}
		if c.RotateCheck {
			xenv = append(xenv, "TECHO5_ROTATE_CHECK=600") // about 20 seconds in: content on screen
		}
		sort.Strings(xenv)
		p.Background = []Proc{{
			Name: "Xorg",
			Argv: []string{
				c.rp("usr/libexec/Xorg"), ":0", "-config", c.xorgConf(), "-logfile", filepath.Join(c.CacheDir(), "Xorg.log"),
				"-nolisten", "tcp", "-noreset", "-novtswitch", "-sharevts", "-nocursor", "-xkbdir", c.rp("usr/share/X11/xkb"),
			},
			Env:   xenv, // the shim points Xorg's keymap compiler at the runtime's
			Ready: "/tmp/.X11-unix/X0",
		}}
		p.Main = Proc{Name: "chromium", Argv: append([]string{c.chromiumBin()}, c.ChromiumArgs()...), Env: cenv, Control: true}
	default:
		return Plan{}, fmt.Errorf("session: unknown display kind %q", c.Display.Kind)
	}
	return p, nil
}

// pageManifest and PageScript are the built-in extension. The script runs in the page's own world
// before any page code. With PreferH264 it answers "not supported" for VP8, VP9 and AV1 wherever a
// page asks (MediaSource.isTypeSupported, canPlayType, MediaCapabilities); with a height cap it also
// turns down streams taller than the cap or faster than 30 frames a second, which YouTube states in
// the type it asks about ("...; height=720; framerate=60") and in MediaCapabilities, and answers
// that a supported stream within the cap plays smoothly. With
// GainInPage every media element plays at the page's volume times the gain, and Web Audio's output
// goes through a gain node: what a page reads back is the volume it set. With PinVideo a video drawn
// within 2 pixels of its own size is drawn at exactly its size on a whole pixel: in software
// compositing, a scale of 0.998 (YouTube's 853 px for an 854 px stream) runs every pixel of every
// frame through bilinear filtering, a full core on a Show 5 and half the frames dropped; 1:1 is a
// copy (0.11 cores, none dropped).
const pageManifest = `{
  "manifest_version": 3,
  "name": "TECHO5 page settings",
  "version": "1.0",
  "content_scripts": [{
    "matches": ["<all_urls>"],
    "js": ["page.js"],
    "run_at": "document_start",
    "world": "MAIN",
    "all_frames": true
  }]
}
`

// PageScript is the extension's script for c.
func PageScript(c Config) string {
	maxHeight := c.MaxVideoHeight
	if maxHeight < 0 {
		maxHeight = 0
	}
	gain := 1.0
	if c.pageGain() {
		gain = math.Pow(10, c.volumeDB()/20)
	}
	return "(() => {\n" +
		"  const preferH264 = " + strconv.FormatBool(c.PreferH264) + ";\n" +
		"  const maxHeight = " + strconv.Itoa(maxHeight) + ";\n" +
		"  const gain = " + strconv.FormatFloat(gain, 'f', 6, 64) + ";\n" +
		"  const pinVideo = " + strconv.FormatBool(c.PinVideo) + ";\n" +
		"  const tapURL = " + strconv.Quote(c.tapURL()) + ";\n" + pageScriptBody + pageTapScript + "})();\n"
}

const pageScriptBody = `  const costly = preferH264 ? /vp0?8|vp0?9|av0?1/i : /(?!)/; // (?!) matches nothing, not even ""
  const param = (type, name) => {
    const m = new RegExp("(?:^|;)\\s*" + name + "\\s*=\\s*([0-9.]+)", "i").exec(type);
    return m ? parseFloat(m[1]) : 0;
  };
  const tooMuch = (type, height, framerate) =>
    costly.test(type) ||
    (maxHeight > 0 && ((height || param(type, "height")) > maxHeight || (framerate || param(type, "framerate")) > 30));
  const wrap = (obj, name, no) => {
    const orig = obj && obj[name];
    if (typeof orig !== "function") return;
    obj[name] = function (type) {
      return tooMuch(String(type)) ? no : orig.apply(this, arguments);
    };
  };
  if (window.MediaSource) wrap(MediaSource, "isTypeSupported", false);
  if (window.ManagedMediaSource) wrap(ManagedMediaSource, "isTypeSupported", false);
  if (window.HTMLMediaElement) wrap(HTMLMediaElement.prototype, "canPlayType", "");
  const mc = navigator.mediaCapabilities;
  if (mc && typeof mc.decodingInfo === "function") {
    const orig = mc.decodingInfo.bind(mc);
    mc.decodingInfo = (cfg) => {
      const v = (cfg && cfg.video) || {};
      if (tooMuch(String(v.contentType || ""), v.height, v.framerate))
        return Promise.resolve({ supported: false, smooth: false, powerEfficient: false });
      // Within the cap, a supported stream is smooth: Chromium's answer comes from this device's
      // history of dropped frames, which before 1:1 drawing said no to 720p for good, keeping
      // YouTube at 480p stretched to 1280 (the very scaling that dropped the frames).
      return maxHeight > 0 ? orig(cfg).then((r) => (r && r.supported ? Object.assign({}, r, { smooth: true }) : r)) : orig(cfg);
    };
  }

  if (gain < 1 && window.HTMLMediaElement) {
    const proto = HTMLMediaElement.prototype;
    const vol = Object.getOwnPropertyDescriptor(proto, "volume");
    const asked = new WeakMap();
    Object.defineProperty(proto, "volume", {
      configurable: true,
      enumerable: vol.enumerable,
      get() { return asked.has(this) ? asked.get(this) : 1; },
      set(v) {
        const n = Number(v);
        if (!(n >= 0 && n <= 1)) return vol.set.call(this, v); // throws as it would
        asked.set(this, n);
        vol.set.call(this, n * gain);
      },
    });
    const quiet = (el) => { if (!asked.has(el)) vol.set.call(el, gain); };
    const play = proto.play;
    proto.play = function () { quiet(this); return play.apply(this, arguments); };
    for (const ev of ["loadstart", "play"]) {
      document.addEventListener(ev, (e) => { if (e.target instanceof HTMLMediaElement) quiet(e.target); }, true);
    }
  }
  if (pinVideo && window.HTMLVideoElement) {
    // pinned: what a pinned video's inline style held before the pin, and what the pin wrote. The
    // pin comes off before every look, so a page that resizes the video another way (a class, its
    // stylesheet, full screen) gets its own size back; where the page wrote over a property since,
    // its value stays.
    const pinned = new WeakMap();
    const props = ["width", "height", "left", "top"];
    const unpin = (v) => {
      const was = pinned.get(v);
      if (!was) return;
      pinned.delete(v);
      const s = v.style;
      for (const p of props) {
        if (!(p in was.wrote) || s.getPropertyValue(p) !== was.wrote[p] || s.getPropertyPriority(p) !== "important") continue;
        if (was.old[p][0]) s.setProperty(p, was.old[p][0], was.old[p][1]); else s.removeProperty(p);
      }
    };
    const pin = (v) => {
      unpin(v);
      const w = v.videoWidth, h = v.videoHeight;
      if (!w || !h || !v.isConnected) return;
      const r = v.getBoundingClientRect();
      const exact = r.width === w && r.height === h && r.left === Math.round(r.left) && r.top === Math.round(r.top);
      if (exact || Math.abs(r.width - w) > 2 || Math.abs(r.height - h) > 2) return;
      const s = v.style;
      const old = {};
      for (const p of props) old[p] = [s.getPropertyValue(p), s.getPropertyPriority(p)];
      const wrote = {};
      const put = (p, val) => { s.setProperty(p, val, "important"); wrote[p] = s.getPropertyValue(p); };
      put("width", w + "px");
      put("height", h + "px");
      const left = parseFloat(old.left[0]), top = parseFloat(old.top[0]);
      if (!isNaN(left)) put("left", Math.round(left + (r.width - w) / 2) + "px");
      if (!isNaN(top)) put("top", Math.round(top + (r.height - h) / 2) + "px");
      pinned.set(v, { old, wrote, css: s.cssText });
    };
    const seen = new WeakSet();
    const watch = (v) => {
      if (seen.has(v)) { pin(v); return; }
      seen.add(v);
      for (const ev of ["loadedmetadata", "resize", "playing"]) v.addEventListener(ev, () => pin(v));
      new MutationObserver((recs) => {
        // A style change the pin made itself (unpinning or pinning again) is nothing new to look at.
        const was = pinned.get(v);
        if (was && v.style.cssText === was.css && !recs.some((m) => m.attributeName === "class")) return;
        pin(v);
      }).observe(v, { attributes: true, attributeFilter: ["style", "class"] });
      pin(v);
    };
    document.addEventListener("loadedmetadata", (e) => { if (e.target instanceof HTMLVideoElement) watch(e.target); }, true);
    document.addEventListener("playing", (e) => { if (e.target instanceof HTMLVideoElement) watch(e.target); }, true);
    const again = () => document.querySelectorAll("video").forEach(watch);
    window.addEventListener("resize", again);
    document.addEventListener("fullscreenchange", again, true);
  }
  if (gain < 1 && window.AudioContext) {
    const dest = Object.getOwnPropertyDescriptor(BaseAudioContext.prototype, "destination");
    const outs = new WeakMap();
    Object.defineProperty(AudioContext.prototype, "destination", {
      configurable: true,
      get() {
        let g = outs.get(this);
        if (!g) {
          g = this.createGain();
          g.gain.value = gain;
          g.connect(dest.get.call(this));
          outs.set(this, g);
        }
        return g;
      },
    });
  }
`

// alsaDevice is a device as ALSADevice may name it: hw:card,device, nothing that could add config.
var alsaDevice = regexp.MustCompile(`^hw:[0-9]{1,2},[0-9]{1,2}$`)

// audioSocket is a path AudioSocket or SeatSocket may be: nothing that could add config to .asoundrc
// or the environment, and short enough for a Unix socket address.
var audioSocket = regexp.MustCompile(`^/[A-Za-z0-9._/-]{1,106}$`)

// videoTapURL constrains VideoTapURL to the add-on's loopback WebSocket with a 128-bit hex token.
var videoTapURL = regexp.MustCompile(`^ws://127\.0\.0\.1:[0-9]{1,5}/tap\?token=[0-9a-f]{32}$`)

// DefaultVolumeDB is TECHO5's lowest volume step on a Show (paths_cronos.go: step 1 of 30 is -45 dB).
const DefaultVolumeDB = -45

// volumeDB is VolumeDB, or the default when it is 0 or above (never louder than unity).
func (c Config) volumeDB() float64 {
	if c.VolumeDB >= 0 {
		return DefaultVolumeDB
	}
	return c.VolumeDB
}

// ASoundRC makes ALSA's default device the playback device at the session's fixed level, in
// software (a route plugin's gain), and caps it at unity: the browser can only be as loud as
// VolumeDB. The device is reached through plughw, which converts to the rate and format it takes (a
// Spot's codec takes only its own).
// With AudioSocket, the sound goes to TECHO5 at unity instead (see Config.AudioSocket).
// With GainInPage, the level is set in the page and ALSA gets the plain device, by plughw (no route
// plugin, no mmap to the device).
func ASoundRC(c Config) string {
	if c.AudioSocket != "" && audioSocket.MatchString(c.AudioSocket) {
		return "# Written by techo5-browser: the browser's sound goes to TECHO5, which sets its level.\n" +
			"pcm_type.techo5 { lib \"" + c.alsaPlugin() + "\" }\n" +
			"pcm.!default {\n\ttype plug\n\tslave.pcm \"techo5\"\n}\n" +
			"pcm.techo5 {\n\ttype techo5\n\tsocket \"" + c.AudioSocket + "\"\n}\n"
	}
	db := c.volumeDB()
	g := strconv.FormatFloat(math.Pow(10, db/20), 'f', 6, 64)
	dev := c.ALSADevice
	if !alsaDevice.MatchString(dev) {
		dev = "hw:0,0"
	}
	if c.GainInPage {
		return "# Written by techo5-browser: the browser's sound at a fixed " + strconv.FormatFloat(db, 'f', 1, 64) +
			" dB, set in the page; ALSA writes to the device as it is.\n" +
			"pcm.!default {\n\ttype plug\n\tslave.pcm \"" + dev + "\"\n}\n" +
			"ctl.!default { type hw card 0 }\n"
	}
	return "# Written by techo5-browser: the browser's sound at a fixed " + strconv.FormatFloat(db, 'f', 1, 64) + " dB.\n" +
		"pcm.!default {\n\ttype plug\n\tslave.pcm \"techo5_quiet\"\n}\n" +
		"pcm.techo5_quiet {\n\ttype route\n\tslave { pcm \"plug" + dev + "\" channels 2 }\n" +
		"\tttable.0.0 " + g + "\n\tttable.1.1 " + g + "\n}\n" +
		"ctl.!default { type hw card 0 }\n"
}

// FontsConf points fontconfig at the runtime's fonts.
func FontsConf(c Config) string {
	return `<?xml version="1.0"?>
<!DOCTYPE fontconfig SYSTEM "fonts.dtd">
<fontconfig>
  <dir>` + c.rp("usr/share/fonts") + `</dir>
  <cachedir>` + filepath.Join(c.Data, "cache", "fontconfig") + `</cachedir>
</fontconfig>
`
}

// XorgConf is the generated xorg.conf for the fbdev driver.
func XorgConf(c Config) string {
	rot := ""
	if r := xorgRotate(c.Display.Rotation); r != "" {
		rot = "    Option \"Rotate\" \"" + r + "\"\n"
	}
	dev := c.Display.Device
	if dev == "" {
		dev = "/dev/fb0"
	}
	return `Section "Files"
    ModulePath "` + c.rp("usr/lib/xorg/modules") + `"
EndSection

Section "Module"
    Disable "glx"
EndSection

Section "ServerFlags"
    Option "DontVTSwitch" "true"
    Option "BlankTime" "0"
    Option "StandbyTime" "0"
    Option "SuspendTime" "0"
    Option "OffTime" "0"
EndSection

Section "Device"
    Identifier "fb"
    Driver "fbdev"
    Option "fbdev" "` + dev + `"
` + rot + `EndSection

Section "Monitor"
    Identifier "panel"
EndSection

Section "Screen"
    Identifier "screen"
    Device "fb"
    Monitor "panel"
EndSection

Section "ServerLayout"
    Identifier "layout"
    Screen "screen"
EndSection
`
}

// groupName is the session's group as seatd's -g wants it: its name, from the system's group file;
// the number only when it has no name there.
func (c Config) groupName() string {
	if c.Group != "" {
		return c.Group
	}
	if g, err := user.LookupGroupId(strconv.Itoa(c.GID)); err == nil {
		return g.Name
	}
	return strconv.Itoa(c.GID)
}

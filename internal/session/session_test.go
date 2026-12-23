package session

import (
	"slices"
	"strings"
	"testing"

	"github.com/HuskerMinion/techo5-browser/internal/display"
)

func drmCfg() Config {
	return Config{
		Root: "/d/runtime", Data: "/d", GID: 1234,
		Display: display.Info{Kind: display.DRM, Width: 800, Height: 1280, Rotation: 270, Connector: "DSI-1"},
	}
}

func TestEnvGolden(t *testing.T) {
	want := []string{
		"FONTCONFIG_FILE=/d/fonts.conf",
		"GBM_BACKENDS_PATH=/d/runtime/usr/lib/gbm",
		"HOME=/d/home",
		"LD_LIBRARY_PATH=/d/runtime/lib:/d/runtime/usr/lib:/d/runtime/usr/lib/pulseaudio",
		"LIBGL_DRIVERS_PATH=/d/runtime/usr/lib/dri",
		"LIBSEAT_BACKEND=noop",
		"MESA_SHADER_CACHE_DISABLE=true",
		"MOZ_ENABLE_WAYLAND=1",
		"PATH=/d/runtime/usr/bin:/d/runtime/bin:/d/runtime/usr/sbin:/d/runtime/sbin",
		"WLR_LIBINPUT_NO_DEVICES=1",
		"XDG_CACHE_HOME=/d/cache",
		"XDG_RUNTIME_DIR=/d/run",
		"XKB_CONFIG_ROOT=/d/runtime/usr/share/X11/xkb",
	}
	if got := drmCfg().Env(); !slices.Equal(got, want) {
		t.Fatalf("got\n%s", strings.Join(got, "\n"))
	}
}

// The ThinkSmart View's Chromium draws without the GPU (techo5-browser#2); no other display's does.
func TestNoGPUOnQualcomm(t *testing.T) {
	for driver, want := range map[string]bool{"msm_dpu": true, "mediatek-drm": false, "": false} {
		c := drmCfg()
		c.Display.Driver = driver
		if got := slices.Contains(c.ChromiumArgs(), "--disable-gpu"); got != want {
			t.Errorf("driver %q: --disable-gpu is %v, want %v", driver, got, want)
		}
	}
}

func TestDRMPlan(t *testing.T) {
	p, err := Build(drmCfg())
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Background) != 0 {
		t.Fatalf("no background process on DRM: %+v", p.Background)
	}
	want := []string{
		"/d/runtime/usr/bin/cage", "-d", "--", "/d/runtime/usr/lib/chromium/chromium",
		"--no-sandbox", "--kiosk", "--no-first-run", "--ozone-platform=wayland",
		"--user-data-dir=/d/chromium", "--disk-cache-dir=/tmp/techo5-browser-cache-0", "--disk-cache-size=8388608", "--disable-gpu-shader-disk-cache", "--disable-component-update", "--disable-features=PersistentHistograms,OptimizationHints,OptimizationGuideModelDownloading",
		"--autoplay-policy=no-user-gesture-required", "--password-store=basic", "--disable-dev-shm-usage",
		"--noerrdialogs", "--disable-infobars", "--remote-debugging-pipe",
		"--user-agent=" + TVUserAgent, "--app=https://www.youtube.com/tv",
	}
	if !slices.Equal(p.Main.Argv, want) {
		t.Fatalf("got\n%s", strings.Join(p.Main.Argv, "\n"))
	}
	if len(p.After) != 1 || strings.Join(p.After[0].Argv, " ") != "/d/runtime/usr/bin/wlr-randr --output DSI-1 --transform 270" {
		t.Fatalf("after: %+v", p.After)
	}
	if p.Main.Ready != "/d/run/wayland-0" {
		t.Fatal(p.Main.Ready)
	}
	// cage keeps its rotation through screen hand-backs: the shim is written and preloaded into
	// cage only, with the rotation and connector; wlr-randr does not get it.
	if _, ok := p.Files["/d/cagerot.so"]; !ok {
		t.Fatal("cagerot.so not written")
	}
	for _, kv := range []string{"LD_PRELOAD=/d/cagerot.so", "TECHO5_CAGE_TRANSFORM=270", "TECHO5_CAGE_OUTPUT=DSI-1"} {
		if !slices.Contains(p.Main.Env, kv) {
			t.Fatalf("cage env lacks %s", kv)
		}
	}
	for _, kv := range p.After[0].Env {
		if strings.HasPrefix(kv, "LD_PRELOAD=") {
			t.Fatalf("wlr-randr got %s", kv)
		}
	}
}

func TestNoRotationNoRandr(t *testing.T) {
	c := drmCfg()
	c.Display.Rotation = 0
	p, _ := Build(c)
	if len(p.After) != 0 {
		t.Fatal("wlr-randr without rotation")
	}
	if _, ok := p.Files["/d/cagerot.so"]; ok {
		t.Fatal("cagerot.so without rotation")
	}
	for _, kv := range p.Main.Env {
		if strings.HasPrefix(kv, "LD_PRELOAD=") {
			t.Fatalf("cage got %s without rotation", kv)
		}
	}
}

func TestFBPlan(t *testing.T) {
	c := Config{Root: "/d/runtime", Data: "/d", URL: "https://example.org/x",
		Display: display.Info{Kind: display.FBDev, Width: 1024, Height: 600, Rotation: 0, Device: "/dev/fb0"}}
	p, err := Build(c)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Background) != 1 || p.Background[0].Name != "Xorg" || !slices.Contains(p.Background[0].Argv, "-novtswitch") {
		t.Fatalf("%+v", p.Background)
	}
	want := []string{
		"/d/runtime/usr/lib/chromium/chromium",
		"--no-sandbox", "--kiosk", "--no-first-run", "--ozone-platform=x11",
		"--user-data-dir=/d/chromium", "--disk-cache-dir=/tmp/techo5-browser-cache-0", "--disk-cache-size=4194304", "--disable-gpu-shader-disk-cache", "--disable-component-update", "--disable-features=PersistentHistograms,OptimizationHints,OptimizationGuideModelDownloading",
		"--autoplay-policy=no-user-gesture-required", "--password-store=basic", "--disable-dev-shm-usage",
		"--noerrdialogs", "--disable-infobars", "--remote-debugging-pipe", "--window-position=0,0", "--window-size=1024,600",
		"--app=https://example.org/x",
	}
	if !slices.Equal(p.Main.Argv, want) {
		t.Fatalf("got\n%s", strings.Join(p.Main.Argv, "\n"))
	}
	if !slices.Contains(p.Main.Env, "DISPLAY=:0") {
		t.Fatal("no DISPLAY")
	}
}

func TestXorgConfGolden(t *testing.T) {
	c := Config{Root: "/d/runtime", Data: "/d", Display: display.Info{Kind: display.FBDev, Width: 800, Height: 1280, Rotation: 270, Device: "/dev/fb0"}}
	got := XorgConf(c)
	for _, w := range []string{
		`ModulePath "/d/runtime/usr/lib/xorg/modules"`, `Option "DontVTSwitch" "true"`, `Option "BlankTime" "0"`,
		`Driver "fbdev"`, `Option "fbdev" "/dev/fb0"`, `Option "Rotate" "CCW"`, `Disable "glx"`,
	} {
		if !strings.Contains(got, w) {
			t.Errorf("xorg.conf lacks %s", w)
		}
	}
	c.Display.Rotation = 0
	if strings.Contains(XorgConf(c), "Rotate") {
		t.Error("Rotate set for 0")
	}
}

func TestFontsConf(t *testing.T) {
	got := FontsConf(drmCfg())
	if !strings.Contains(got, "<dir>/d/runtime/usr/share/fonts</dir>") || !strings.Contains(got, "<cachedir>/d/cache/fontconfig</cachedir>") {
		t.Fatal(got)
	}
}

func TestUserAgent(t *testing.T) {
	c := drmCfg()
	if c.userAgent() != TVUserAgent {
		t.Error("youtube tv should get the TV agent")
	}
	c.URL = "https://example.org/"
	if c.userAgent() != "" {
		t.Error("other sites keep Chromium's own agent")
	}
	c.UserAgent = "X"
	if c.userAgent() != "X" {
		t.Error("override ignored")
	}
}

// The browser's sound is at a fixed, low level in software, never louder than asked; a level of 0 or
// above is taken as the default.
func TestTheSoundIsKeptLow(t *testing.T) {
	c := drmCfg()
	got := ASoundRC(c)
	for _, want := range []string{"pcm.!default", "type route", `pcm "plughw:0,0"`, "ttable.0.0 0.005623", "ttable.1.1 0.005623", "-45.0 dB"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in\n%s", want, got)
		}
	}
	c.VolumeDB = 6
	if !strings.Contains(ASoundRC(c), "0.005623") {
		t.Error("a level above 0 dB was taken")
	}
	c.VolumeDB = -30
	if !strings.Contains(ASoundRC(c), "0.031623") {
		t.Error("-30 dB")
	}
	if p, err := Build(drmCfg()); err != nil || p.Files["/d/home/.asoundrc"] == "" {
		t.Error("the session does not write it")
	}
}

// The sound goes to the device asked for, and only to one named plainly.
func TestTheSoundDevice(t *testing.T) {
	c := drmCfg()
	c.ALSADevice = "hw:0,23"
	if !strings.Contains(ASoundRC(c), `pcm "plughw:0,23"`) {
		t.Error("hw:0,23 not used")
	}
	c.ALSADevice = `hw:0,0" } pcm.evil { type file`
	if got := ASoundRC(c); strings.Contains(got, "evil") || !strings.Contains(got, `pcm "plughw:0,0"`) {
		t.Errorf("a device that adds config was taken:\n%s", got)
	}
}

// On a framebuffer, Xorg gets the keymap shim, and nothing else does.
func TestXorgGetsTheKeymapShim(t *testing.T) {
	c := drmCfg()
	c.Display = display.Info{Kind: display.FBDev, Width: 480, Height: 480, Device: "/dev/fb0"}
	p, err := Build(c)
	if err != nil {
		t.Fatal(err)
	}
	if p.Files["/d/xkbdir.so"] == "" {
		t.Fatal("the shim is not written")
	}
	x := strings.Join(p.Background[0].Env, " ")
	if !strings.Contains(x, "LD_PRELOAD=/d/xkbdir.so") || !strings.Contains(x, "TECHO5_XKB_BIN="+c.rp("usr/bin")) {
		t.Errorf("Xorg env: %s", x)
	}
	if !slices.Contains(p.Background[0].Argv, "-nocursor") {
		t.Error("Xorg shows a mouse pointer")
	}
	if strings.Contains(strings.Join(p.Main.Env, " "), "LD_PRELOAD") {
		t.Error("chromium gets the shim")
	}
}

// With PreferH264 the session writes the extension and loads it; without, neither.
func TestPreferH264(t *testing.T) {
	c := drmCfg()
	c.PreferH264 = true
	p, err := Build(c)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(p.Files["/d/extensions/techo5/manifest.json"], `"world": "MAIN"`) || !strings.Contains(p.Files["/d/extensions/techo5/page.js"], "isTypeSupported") {
		t.Error("the extension is not written")
	}
	if !slices.Contains(p.Main.Argv, "--load-extension=/d/extensions/techo5") {
		t.Error("the extension is not loaded")
	}
	if last := p.Main.Argv[len(p.Main.Argv)-1]; !strings.HasPrefix(last, "--app=") {
		t.Errorf("the page is not last: %q", last)
	}
	c.PreferH264 = false
	if p, _ := Build(c); slices.ContainsFunc(p.Main.Argv, func(a string) bool { return strings.HasPrefix(a, "--load-extension") }) {
		t.Error("loaded with PreferH264 off")
	}
}

// The height cap is written into the script; 0 (or less) is no cap.
func TestVideoCapInScript(t *testing.T) {
	c := drmCfg()
	c.PreferH264, c.MaxVideoHeight = true, 480
	p, _ := Build(c)
	if !strings.Contains(p.Files["/d/extensions/techo5/page.js"], "const maxHeight = 480;") {
		t.Error("cap 480 not in the script")
	}
	if !strings.Contains(PageScript(Config{MaxVideoHeight: -5}), "const maxHeight = 0;") {
		t.Error("a negative cap is not taken as none")
	}
}

// With the gain in the page: the script carries -45 dB (0.005623) and ALSA's file is the plain device,
// with no route plugin; without, the script's gain is 1 and ALSA does the level.
func TestGainInPage(t *testing.T) {
	c := drmCfg()
	c.GainInPage, c.ALSADevice = true, "hw:0,23"
	p, err := Build(c)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(p.Files["/d/extensions/techo5/page.js"], "const gain = 0.005623;") {
		t.Error("the page gain is not -45 dB")
	}
	a := p.Files["/d/home/.asoundrc"]
	if strings.Contains(a, "route") || strings.Contains(a, "ttable") || !strings.Contains(a, `slave.pcm "hw:0,23"`) {
		t.Errorf("ALSA file with the gain in the page:\n%s", a)
	}
	if !slices.Contains(p.Main.Argv, "--load-extension=/d/extensions/techo5") {
		t.Error("the extension is not loaded for the gain alone")
	}
	c.GainInPage = false
	if !strings.Contains(PageScript(c), "const gain = 1.000000;") || !strings.Contains(ASoundRC(c), "ttable.0.0 0.005623") {
		t.Error("with the gain in ALSA, the page must not lower it too")
	}
	c.VolumeDB = 3
	c.GainInPage = true
	if !strings.Contains(PageScript(c), "const gain = 0.005623;") {
		t.Error("a level above 0 dB was taken")
	}
}

// With the shm shim, Xorg preloads both shims and Chromium the shm one, both pointed at the same tmpfs
// folder, which the plan empties; without it, Chromium preloads nothing.
func TestShmShim(t *testing.T) {
	c := drmCfg()
	c.UID = 65534
	c.Display = display.Info{Kind: display.FBDev, Width: 480, Height: 960, Device: "/dev/fb0"}
	c.ShmShim = true
	p, err := Build(c)
	if err != nil {
		t.Fatal(err)
	}
	if p.Files["/d/sysvshm.so"] == "" || !slices.Equal(p.Fresh, []string{"/tmp/techo5-browser-cache-65534", "/tmp/techo5-browser-shm-65534"}) {
		t.Fatalf("shim %d bytes, fresh %q", len(p.Files["/d/sysvshm.so"]), p.Fresh)
	}
	x := strings.Join(p.Background[0].Env, " ")
	m := strings.Join(p.Main.Env, " ")
	for _, want := range []string{"LD_PRELOAD=/d/xkbdir.so:/d/sysvshm.so", "TECHO5_SHM_DIR=/tmp/techo5-browser-shm-65534"} {
		if !strings.Contains(x, want) {
			t.Errorf("Xorg env lacks %s", want)
		}
	}
	for _, want := range []string{"LD_PRELOAD=/d/sysvshm.so", "TECHO5_SHM_DIR=/tmp/techo5-browser-shm-65534"} {
		if !strings.Contains(m, want) {
			t.Errorf("Chromium env lacks %s", want)
		}
	}
	c.ShmShim = false
	p, _ = Build(c)
	if strings.Contains(strings.Join(p.Main.Env, " "), "LD_PRELOAD") || !slices.Equal(p.Fresh, []string{"/tmp/techo5-browser-cache-65534"}) {
		t.Error("shim used while off")
	}
}

// A rotated framebuffer session preloads the rotation shim into Xorg; an unrotated one does not.
func TestRotateShim(t *testing.T) {
	c := drmCfg()
	c.Display = display.Info{Kind: display.FBDev, Width: 800, Height: 1280, Device: "/dev/fb0", Rotation: 90}
	p, _ := Build(c)
	if p.Files["/d/rotate.so"] == "" || !strings.Contains(strings.Join(p.Background[0].Env, " "), "LD_PRELOAD=/d/xkbdir.so:/d/rotate.so") {
		t.Errorf("rotated: Xorg env %v", p.Background[0].Env)
	}
	c.Display.Rotation = 0
	p, _ = Build(c)
	if strings.Contains(strings.Join(p.Background[0].Env, " "), "rotate.so") {
		t.Error("unrotated session preloads the rotation shim")
	}
}

func TestAudioSocket(t *testing.T) {
	c := drmCfg()
	c.GainInPage, c.ALSADevice, c.AudioSocket = true, "hw:0,23", "/run/techo5-addons/techo5-browser/audio.sock"
	p, err := Build(c)
	if err != nil {
		t.Fatal(err)
	}
	rc := p.Files["/d/home/.asoundrc"]
	for _, want := range []string{
		`pcm_type.techo5 { lib "` + c.alsaPlugin() + `" }`,
		`slave.pcm "techo5"`,
		`socket "/run/techo5-addons/techo5-browser/audio.sock"`,
	} {
		if !strings.Contains(rc, want) {
			t.Errorf(".asoundrc lacks %q:\n%s", want, rc)
		}
	}
	if strings.Contains(rc, "hw:") || strings.Contains(rc, "ttable") {
		t.Errorf("TECHO5 sets the level, so no device or gain in .asoundrc:\n%s", rc)
	}
	if p.Files[c.alsaPlugin()] == "" {
		t.Error("the plugin is not written")
	}
	if !strings.Contains(PageScript(c), "const gain = 1.000000;") {
		t.Error("the page still turns the sound down: TECHO5 sets the level")
	}

	for _, bad := range []string{"run/x.sock", "/run/a\"\n pcm.evil {", "/run/" + strings.Repeat("a", 110)} {
		c.AudioSocket = bad
		if _, err := Build(c); err == nil {
			t.Errorf("audio socket %q accepted", bad)
		}
		if strings.Contains(ASoundRC(c), "evil") || strings.Contains(ASoundRC(c), "techo5 {") {
			t.Errorf("audio socket %q reached .asoundrc", bad)
		}
	}
}

// Build removes the caches and downloads 0.1.1 and earlier kept in the profile, never the sign-in.
func TestStaleProfileRemoved(t *testing.T) {
	p, err := Build(Config{Root: "/d/runtime", Data: "/d", Display: display.Info{Kind: display.DRM, Device: "/dev/dri/card0", Width: 800, Height: 1280}})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(p.Remove, "/d/chromium/Default/Cache") || !slices.Contains(p.Remove, "/d/chromium/BrowserMetrics-spare.pma") {
		t.Fatalf("remove %q", p.Remove)
	}
	if !slices.Equal(p.Block, []string{"/d/chromium/BrowserMetrics-spare.pma"}) {
		t.Fatalf("block %q", p.Block)
	}
	for _, r := range p.Remove {
		for _, keep := range []string{"Network", "Cookies", "Local Storage", "IndexedDB", "Preferences", "Local State", "Login Data"} {
			if strings.Contains(r, keep) {
				t.Fatalf("would remove %q", r)
			}
		}
	}
}

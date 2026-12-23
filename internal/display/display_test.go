package display

import (
	"os"
	"path/filepath"
	"testing"
)

func put(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDRM(t *testing.T) {
	sys, dev := t.TempDir(), t.TempDir()
	put(t, dev, "dri/card0", "")
	put(t, sys, "class/drm/card0-HDMI-A-1/status", "disconnected\n")
	put(t, sys, "class/drm/card0-DSI-1/status", "connected\n")
	put(t, sys, "class/drm/card0-DSI-1/modes", "800x1280\n640x480\n")
	i, err := Detect(sys, dev, Auto)
	if err != nil {
		t.Fatal(err)
	}
	if i.Kind != DRM || i.Width != 800 || i.Height != 1280 || i.Connector != "DSI-1" || i.Rotation != 270 {
		t.Fatalf("got %+v", i)
	}
	if w, h := i.Visible(); w != 1280 || h != 800 {
		t.Fatalf("visible %dx%d", w, h)
	}
}

// The driver is the connected card's own, and only Qualcomm's has Chromium draw without the GPU.
func TestDRMDriver(t *testing.T) {
	for _, c := range []struct {
		uevent   string
		driver   string
		software bool
	}{
		{"DRIVER=msm_dpu\nOF_NAME=display-controller\n", "msm_dpu", true}, // ThinkSmart View
		{"DRIVER=mediatek-drm\nMODALIAS=platform:mediatek-drm\n", "mediatek-drm", false},
		{"OF_NAME=display-controller\n", "", false},
		{"", "", false},
	} {
		sys, dev := t.TempDir(), t.TempDir()
		put(t, dev, "dri/card0", "")
		put(t, dev, "dri/card1", "")
		put(t, sys, "class/drm/card0/device/uevent", "DRIVER=panfrost\n") // the GPU's card, no connector
		put(t, sys, "class/drm/card1-DSI-1/status", "connected\n")
		put(t, sys, "class/drm/card1-DSI-1/modes", "800x1280\n")
		if c.uevent != "" {
			put(t, sys, "class/drm/card1/device/uevent", c.uevent)
		}
		i, err := Detect(sys, dev, Auto)
		if err != nil {
			t.Fatal(err)
		}
		if i.Driver != c.driver || i.SoftwareOnly() != c.software {
			t.Errorf("uevent %q: driver %q, software only %v", c.uevent, i.Driver, i.SoftwareOnly())
		}
	}
}

func TestDRMLandscapeDefaultsToZero(t *testing.T) {
	sys, dev := t.TempDir(), t.TempDir()
	put(t, dev, "dri/card1", "")
	put(t, sys, "class/drm/card1-HDMI-A-1/status", "connected\n")
	put(t, sys, "class/drm/card1-HDMI-A-1/modes", "1920x1080\n")
	i, err := Detect(sys, dev, Auto)
	if err != nil || i.Rotation != 0 || i.Connector != "HDMI-A-1" {
		t.Fatalf("got %+v, %v", i, err)
	}
}

func TestFBFallback(t *testing.T) {
	sys, dev := t.TempDir(), t.TempDir()
	put(t, dev, "dri/card0", "")
	put(t, sys, "class/drm/card0-DSI-1/status", "disconnected\n")
	put(t, sys, "class/graphics/fb0/virtual_size", "1024,600\n")
	put(t, sys, "class/graphics/fb0/bits_per_pixel", "32\n")
	i, err := Detect(sys, dev, 90)
	if err != nil {
		t.Fatal(err)
	}
	if i.Kind != FBDev || i.Width != 1024 || i.Height != 600 || i.Rotation != 90 || i.Device != filepath.Join(dev, "fb0") {
		t.Fatalf("got %+v", i)
	}
}

func TestNothing(t *testing.T) {
	if _, err := Detect(t.TempDir(), t.TempDir(), Auto); err == nil {
		t.Fatal("want an error")
	}
	if _, err := Detect(t.TempDir(), t.TempDir(), 45); err == nil {
		t.Fatal("want an error for rotation 45")
	}
}

func TestBadFB(t *testing.T) {
	sys := t.TempDir()
	put(t, sys, "class/graphics/fb0/virtual_size", "garbage")
	if _, err := Detect(sys, t.TempDir(), Auto); err == nil {
		t.Fatal("want an error")
	}
}

// A framebuffer with pages stacked (a Spot: virtual 480x1440) is its mode's size, 480x480.
func TestFBPagesAreNotTheScreen(t *testing.T) {
	sys, dev := t.TempDir(), t.TempDir()
	put(t, sys, "class/graphics/fb0/virtual_size", "480,1440\n")
	put(t, sys, "class/graphics/fb0/bits_per_pixel", "32\n")
	put(t, sys, "class/graphics/fb0/modes", "U:480x480p-0\n")
	info, err := Detect(sys, dev, Auto)
	if err != nil {
		t.Fatal(err)
	}
	if info.Kind != FBDev || info.Width != 480 || info.Height != 480 {
		t.Fatalf("got %+v", info)
	}
}

// An 800x1280 panel turns 270 on DRM (athena) and 90 on a framebuffer (crown); others stay at 0.
func TestDefaultRotation(t *testing.T) {
	for _, c := range []struct {
		kind Kind
		w, h int
		want int
	}{{DRM, 800, 1280, 270}, {FBDev, 800, 1280, 90}, {FBDev, 480, 480, 0}, {FBDev, 480, 960, 90}, {DRM, 1024, 600, 0}} {
		if got := DefaultRotation(c.kind, c.w, c.h); got != c.want {
			t.Errorf("%s %dx%d: got %d, want %d", c.kind, c.w, c.h, got, c.want)
		}
	}
}

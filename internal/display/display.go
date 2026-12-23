// Package display finds out how the device shows a picture: through DRM/KMS if a connector is
// connected, else through the framebuffer. Everything reads a sysfs root and a dev root passed in, so a
// fake tree tests it.
package display

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Kind is the display path.
type Kind string

const (
	DRM   Kind = "drm"
	FBDev Kind = "fbdev"
)

// Auto asks Detect to choose the rotation.
const Auto = -1

// Info is what was found.
type Info struct {
	Kind      Kind
	Width     int // the panel's native size, before rotation
	Height    int
	Rotation  int    // 0, 90, 180 or 270 degrees
	Connector string // DRM only, as wlr-randr names it: "DSI-1"
	Device    string // /dev/dri/cardN or /dev/fbN
	Driver    string // DRM only, the display's kernel driver: "msm_dpu", or "" if sysfs does not say
}

// Visible returns the size as the user sees it, after rotation.
func (i Info) Visible() (w, h int) {
	if i.Rotation == 90 || i.Rotation == 270 {
		return i.Height, i.Width
	}
	return i.Width, i.Height
}

// SoftwareOnly reports whether Chromium must draw without the GPU. On Qualcomm's display drivers (the
// ThinkSmart View, Adreno 506) Mesa 26.1.6's freedreno never comes back from laying out some pages'
// tiles in the GPU's own memory (calc_nbins, freedreno_gmem.c): the GPU process spins until Chromium
// kills it after 30 s, again and again, and the page stays white (techo5-browser#2, seen on a unit
// 2026-12-23). FD_MESA_DEBUG=sysmem avoids that, but leaves parts of the page out.
func (i Info) SoftwareOnly() bool { return i.Kind == DRM && strings.HasPrefix(i.Driver, "msm") }

// DefaultRotation turns a portrait panel in a landscape Show to landscape: an 800x1280 panel turns
// 270 on DRM (the Show 8 2nd gen, athena); on a framebuffer, the 800x1280 (Show 8 1st gen, crown)
// and 480x960 (Show 5) panels turn 90, mounted the other way round (both checked on units,
// 2026-12-01). Any other panel, the Spot's round 480x480 among them, is left at 0.
func DefaultRotation(kind Kind, w, h int) int {
	switch {
	case w == 800 && h == 1280 && kind == FBDev, w == 480 && h == 960 && kind == FBDev:
		return 90
	case w == 800 && h == 1280:
		return 270
	}
	return 0
}

// ValidRotation reports whether r is Auto, 0, 90, 180 or 270.
func ValidRotation(r int) bool { return r == Auto || r == 0 || r == 90 || r == 180 || r == 270 }

// Detect looks under sysRoot ("/sys") and devRoot ("/dev"). rotation is Auto or a fixed one.
func Detect(sysRoot, devRoot string, rotation int) (Info, error) {
	if !ValidRotation(rotation) {
		return Info{}, fmt.Errorf("display: rotation %d is not 0, 90, 180 or 270", rotation)
	}
	info, drmErr := detectDRM(sysRoot, devRoot)
	if drmErr != nil {
		var fbErr error
		info, fbErr = detectFB(sysRoot, devRoot)
		if fbErr != nil {
			return Info{}, fmt.Errorf("display: no DRM (%v) and no framebuffer (%v)", drmErr, fbErr)
		}
	}
	if rotation == Auto {
		info.Rotation = DefaultRotation(info.Kind, info.Width, info.Height)
	} else {
		info.Rotation = rotation
	}
	return info, nil
}

func detectDRM(sysRoot, devRoot string) (Info, error) {
	cards, _ := filepath.Glob(filepath.Join(devRoot, "dri", "card*"))
	if len(cards) == 0 {
		return Info{}, errors.New("no /dev/dri/card*")
	}
	sort.Strings(cards)
	conns, _ := filepath.Glob(filepath.Join(sysRoot, "class", "drm", "card*-*"))
	sort.Strings(conns)
	for _, c := range conns {
		base := filepath.Base(c) // card0-DSI-1
		cardName, conn, ok := strings.Cut(base, "-")
		if !ok || readTrim(filepath.Join(c, "status")) != "connected" {
			continue
		}
		w, h, ok := firstMode(filepath.Join(c, "modes"))
		if !ok {
			continue
		}
		dev := filepath.Join(devRoot, "dri", cardName)
		if _, err := os.Stat(dev); err != nil {
			continue
		}
		driver := cardDriver(filepath.Join(sysRoot, "class", "drm", cardName, "device", "uevent"))
		return Info{Kind: DRM, Width: w, Height: h, Connector: conn, Device: dev, Driver: driver}, nil
	}
	return Info{}, errors.New("no connected DRM connector with a mode")
}

// cardDriver is the DRIVER line of a card's device uevent, or "".
func cardDriver(uevent string) string {
	for line := range strings.Lines(readTrim(uevent)) {
		if d, ok := strings.CutPrefix(strings.TrimSpace(line), "DRIVER="); ok {
			return d
		}
	}
	return ""
}

func detectFB(sysRoot, devRoot string) (Info, error) {
	dir := filepath.Join(sysRoot, "class", "graphics", "fb0")
	vs := readTrim(filepath.Join(dir, "virtual_size")) // "480,1440": the visible size, or several pages of it
	if vs == "" {
		return Info{}, errors.New("no fb0")
	}
	ws, hs, ok := strings.Cut(vs, ",")
	w, err1 := strconv.Atoi(ws)
	h, err2 := strconv.Atoi(hs)
	if !ok || err1 != nil || err2 != nil || w <= 0 || h <= 0 {
		return Info{}, fmt.Errorf("fb0 virtual_size %q", vs)
	}
	// The visible size is the mode ("U:480x480p-0"); the virtual size can be pages of it stacked.
	if mw, mh, ok := fbMode(filepath.Join(dir, "modes")); ok {
		w, h = mw, mh
	}
	if bpp, err := strconv.Atoi(readTrim(filepath.Join(dir, "bits_per_pixel"))); err != nil || bpp < 16 {
		return Info{}, fmt.Errorf("fb0 bits_per_pixel %q is not usable", readTrim(filepath.Join(dir, "bits_per_pixel")))
	}
	return Info{Kind: FBDev, Width: w, Height: h, Device: filepath.Join(devRoot, "fb0")}, nil
}

// fbMode reads a framebuffer's first mode: "U:480x480p-0" is 480 by 480.
func fbMode(path string) (w, h int, ok bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, false
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
	if _, rest, found := strings.Cut(line, ":"); found {
		line = rest
	}
	line, _, _ = strings.Cut(line, "-")
	line = strings.TrimRight(line, "pi")
	ws, hs, found := strings.Cut(line, "x")
	w, err1 := strconv.Atoi(ws)
	h, err2 := strconv.Atoi(hs)
	if !found || err1 != nil || err2 != nil || w <= 0 || h <= 0 {
		return 0, 0, false
	}
	return w, h, true
}

// firstMode reads the first line of a connector's modes file ("800x1280", maybe "1920x1080i").
func firstMode(path string) (w, h int, ok bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, false
	}
	line, _, _ := strings.Cut(string(b), "\n")
	line = strings.TrimRight(strings.TrimSpace(line), "ip")
	ws, hs, found := strings.Cut(line, "x")
	w, err1 := strconv.Atoi(ws)
	h, err2 := strconv.Atoi(hs)
	if !found || err1 != nil || err2 != nil || w <= 0 || h <= 0 {
		return 0, 0, false
	}
	return w, h, true
}

func readTrim(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

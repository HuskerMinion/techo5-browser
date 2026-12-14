package main

import (
	"testing"

	"github.com/HuskerMinion/techo5-browser/internal/display"
)

// The cap applies on a framebuffer, and on DRM with no more than four cores: Chromium decodes in software.
func TestVideoCap(t *testing.T) {
	cases := []struct {
		flag  int
		info  display.Info
		cores int
		want  int
	}{
		{-1, display.Info{Kind: display.DRM, Width: 480, Height: 960, Rotation: 270}, 4, 480},  // Show 5 2nd gen
		{-1, display.Info{Kind: display.DRM, Width: 800, Height: 1280, Rotation: 270}, 8, 0},   // Show 8 2nd gen
		{-1, display.Info{Kind: display.FBDev, Width: 480, Height: 960, Rotation: 90}, 4, 480}, // Show 5
		{-1, display.Info{Kind: display.FBDev, Width: 800, Height: 1280, Rotation: 90}, 4, 720},
		{-1, display.Info{Kind: display.DRM, Width: 480, Height: 480}, 4, 480}, // Spot
		{-1, display.Info{Kind: display.DRM, Width: 800, Height: 1280, Rotation: 270}, 4, 720},
		{-1, display.Info{Kind: display.FBDev, Width: 480, Height: 960, Rotation: 90}, 8, 480}, // cores count on DRM only
		{0, display.Info{Kind: display.DRM, Width: 480, Height: 960, Rotation: 270}, 4, 0},
		{1080, display.Info{Kind: display.DRM, Width: 480, Height: 960}, 4, 1080},
	}
	for _, c := range cases {
		if got := videoCap(c.flag, c.info, c.cores); got != c.want {
			t.Errorf("videoCap(%d, %+v, %d) = %d, want %d", c.flag, c.info, c.cores, got, c.want)
		}
	}
}

func TestCountCPUList(t *testing.T) {
	for in, want := range map[string]int{"0-7": 8, "0-3": 4, "0": 1, "0-3,6,8-9": 7, "": 0, "x": 0, "3-1": 0} {
		if got := countCPUList(in); got != want {
			t.Errorf("countCPUList(%q) = %d, want %d", in, got, want)
		}
	}
}

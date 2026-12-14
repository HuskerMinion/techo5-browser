package main

import (
	"testing"

	"github.com/HuskerMinion/techo5-browser/internal/display"
)

// The cap applies on DRM as on a framebuffer: Chromium decodes in software on both.
func TestVideoCap(t *testing.T) {
	cases := []struct {
		flag int
		info display.Info
		want int
	}{
		{-1, display.Info{Kind: display.DRM, Width: 480, Height: 960, Rotation: 270}, 480},  // Show 5 2nd gen
		{-1, display.Info{Kind: display.DRM, Width: 800, Height: 1280, Rotation: 270}, 720}, // Show 8 2nd gen
		{-1, display.Info{Kind: display.FBDev, Width: 480, Height: 960, Rotation: 90}, 480}, // Show 5
		{-1, display.Info{Kind: display.FBDev, Width: 800, Height: 1280, Rotation: 90}, 720},
		{-1, display.Info{Kind: display.DRM, Width: 480, Height: 480}, 480}, // Spot
		{0, display.Info{Kind: display.DRM, Width: 480, Height: 960, Rotation: 270}, 0},
		{1080, display.Info{Kind: display.DRM, Width: 480, Height: 960}, 1080},
	}
	for _, c := range cases {
		if got := videoCap(c.flag, c.info); got != c.want {
			t.Errorf("videoCap(%d, %+v) = %d, want %d", c.flag, c.info, got, c.want)
		}
	}
}

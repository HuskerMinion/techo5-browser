package main

import (
	"slices"
	"testing"

	"github.com/HuskerMinion/techo5-browser/internal/addon"
	"github.com/HuskerMinion/techo5-browser/internal/display"
	"github.com/HuskerMinion/techo5-browser/internal/session"
)

func TestLeaseDisplay(t *testing.T) {
	drm := display.Info{Kind: display.DRM, Device: "/dev/dri/card0", Connector: "DSI-1", Width: 800, Height: 1280, Rotation: 270, Driver: "msm_dpu"}
	fb := display.Info{Kind: display.FBDev, Device: "/dev/fb0", Width: 480, Height: 480}
	thinkSmart := addon.Lease{Kind: "drm", Device: "/dev/dri/card1", Connector: "DSI-1", RenderNode: "/dev/dri/renderD128", Width: 800, Height: 1280, Rotation: 90}

	cases := []struct {
		name     string
		lease    addon.Lease
		detected display.Info
		rotate   int
		want     display.Info
	}{
		{"the lease wins", thinkSmart, drm, display.Auto,
			display.Info{Kind: display.DRM, Device: "/dev/dri/card1", Connector: "DSI-1", Width: 800, Height: 1280, Rotation: 90, Driver: "msm_dpu"}},
		{"-rotate overrides the lease", thinkSmart, drm, 180,
			display.Info{Kind: display.DRM, Device: "/dev/dri/card1", Connector: "DSI-1", Width: 800, Height: 1280, Rotation: 180, Driver: "msm_dpu"}},
		{"framebuffer, no connector", addon.Lease{Kind: "fbdev", Device: "/dev/fb0", Connector: "x", Width: 480, Height: 480}, fb, display.Auto, fb},
		{"no display in the lease (bench)", addon.Lease{AudioSocket: "/s"}, drm, display.Auto, drm},
		{"another kind", addon.Lease{Kind: "fbdev", Device: "/dev/fb0", Width: 800, Height: 1280, Rotation: 90}, drm, display.Auto, drm},
		{"unknown kind", addon.Lease{Kind: "wayland", Device: "/dev/dri/card0", Connector: "DSI-1", Width: 800, Height: 1280}, drm, display.Auto, drm},
		{"device outside /dev", addon.Lease{Kind: "drm", Device: "/tmp/card0", Connector: "DSI-1", Width: 800, Height: 1280}, drm, display.Auto, drm},
		{"connector with a space", addon.Lease{Kind: "drm", Device: "/dev/dri/card0", Connector: "DSI-1 --x", Width: 800, Height: 1280}, drm, display.Auto, drm},
		{"DRM with no connector", addon.Lease{Kind: "drm", Device: "/dev/dri/card0", Width: 800, Height: 1280}, drm, display.Auto, drm},
		{"no size", addon.Lease{Kind: "drm", Device: "/dev/dri/card0", Connector: "DSI-1"}, drm, display.Auto, drm},
		{"odd rotation", addon.Lease{Kind: "drm", Device: "/dev/dri/card0", Connector: "DSI-1", Width: 800, Height: 1280, Rotation: 45}, drm, display.Auto, drm},
		{"rotation -1", addon.Lease{Kind: "drm", Device: "/dev/dri/card0", Connector: "DSI-1", Width: 800, Height: 1280, Rotation: -1}, drm, display.Auto, drm},
	}
	for _, c := range cases {
		if got := leaseDisplay(c.lease, c.detected, c.rotate); got != c.want {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestSessionConfigSeatSocketGatedOnVideoTap(t *testing.T) {
	base := session.Config{
		Root:    "/r",
		Data:    "/d",
		Display: display.Info{Kind: display.DRM, Device: "/dev/dri/card0", Connector: "DSI-1", Width: 480, Height: 960, Rotation: 270},
	}
	lease := addon.Lease{
		Kind:       "drm",
		Device:     "/dev/dri/card0",
		Connector:  "DSI-1",
		Width:      480,
		Height:     960,
		Rotation:   270,
		SeatSocket: "/run/techo5-addons/techo5-browser/seat.sock",
	}

	// With -video-tap=false (tapURL returns ""), cage must stay on LIBSEAT_BACKEND=noop.
	off := sessionConfig(base, lease, session.DefaultURL, display.Auto, -1, func() string { return "" })
	if off.SeatSocket != "" {
		t.Fatalf("tap off: SeatSocket = %q, want empty", off.SeatSocket)
	}
	planOff, err := session.Build(off)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(planOff.Main.Env, "LIBSEAT_BACKEND=noop") {
		t.Fatalf("tap off: want LIBSEAT_BACKEND=noop in %v", planOff.Main.Env)
	}

	// With -video-tap=true, SeatSocket is passed so cage uses echod's seatd socket.
	tapURL := "ws://127.0.0.1:41234/tap?token=0123456789abcdef0123456789abcdef"
	on := sessionConfig(base, lease, session.DefaultURL, display.Auto, -1, func() string { return tapURL })
	if on.SeatSocket != lease.SeatSocket {
		t.Fatalf("tap on: SeatSocket = %q, want %q", on.SeatSocket, lease.SeatSocket)
	}
	planOn, err := session.Build(on)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(planOn.Main.Env, "LIBSEAT_BACKEND=seatd") || !slices.Contains(planOn.Main.Env, "SEATD_SOCK="+lease.SeatSocket) {
		t.Fatalf("tap on: want seatd env in %v", planOn.Main.Env)
	}
}

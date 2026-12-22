package addon

import (
	"fmt"
	"testing"
)

// On the Spot's round 480x480 screen the strip sits centered and lower, inside the circle; elsewhere at
// the top-left corner.
func TestStripOrigin(t *testing.T) {
	for _, c := range []struct{ w, h, x, y int }{
		{960, 480, 8, 8}, {480, 960, 8, 8}, {1280, 800, 8, 8}, {0, 0, 8, 8},
		{480, 480, (480 - stripWidth) / 2, 40},
	} {
		if x, y := stripOrigin(c.w, c.h); x != c.x || y != c.y {
			t.Errorf("stripOrigin(%d, %d) = %d, %d, want %d, %d", c.w, c.h, x, y, c.x, c.y)
		}
	}
	// Every corner of the strip on the Spot lies inside the 240-pixel circle.
	ox, oy := stripOrigin(480, 480)
	for _, p := range [][2]int{{ox, oy}, {ox + stripWidth, oy}, {ox, oy + stripButtonH}, {ox + stripWidth, oy + stripButtonH}} {
		dx, dy := p[0]-240, p[1]-240
		if dx*dx+dy*dy >= 240*240 {
			t.Errorf("strip corner %v is off the Spot's round screen", p)
		}
	}
	if b := stripHit(ox, oy, ox+10, oy+10); b != stripBack {
		t.Errorf("hit at the Spot strip's first button = %v, want Back", b)
	}
}

// A second finger is ignored while one is down; a press that leaves its button and comes back does
// nothing.
func TestStripOneFingerAndDragOff(t *testing.T) {
	h := newHarness(t)
	h.svc.Command(tctx(t), CmdYouTube, nil)
	h.waitStart(t)
	touch := func(id int, phase string, x, y int) {
		t.Helper()
		if err := h.svc.App.Touch(tctx(t), PanelTouch{ID: id, Phase: phase, X: x, Y: y}); err != nil {
			t.Fatal(err)
		}
	}
	touch(0, "down", 400, 300) // shows the strip
	touch(1, "down", 40, 30)   // second finger on Back: ignored
	touch(1, "up", 40, 30)
	touch(0, "up", 400, 300)
	if _, in := h.browser.state(); fmt.Sprint(in) != "[touchStart touchEnd]" {
		t.Fatalf("the page should see only the first finger's tap, got %v", in)
	}
	h.browser.waitEvals(t, 1)
	_, before := h.browser.state()
	touch(0, "down", 40, 30) // Back, while shown
	touch(0, "move", 300, 200)
	touch(0, "move", 41, 31)
	touch(0, "up", 41, 31)
	if _, after := h.browser.state(); len(after) != len(before) {
		t.Fatalf("a press dragged off Back and back pressed it: %v", after[len(before):])
	}
}

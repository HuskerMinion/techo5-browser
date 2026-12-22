package addon

import (
	"log/slog"
	"math"
	"time"
)

// Showing a stream only once the player has settled.
//
// YouTube often starts a video at 0 and seeks a moment later to where it was left: the hardware
// picture came up, the seek took it back, and it came up again (desk unit, 2026-12-14). A stream's
// first picture now waits until the page's clock has said playing (not paused, not seeking, enough
// data) for tapSteadyFor, or until tapSteadyMax after the open; the segments that come meanwhile are
// kept (segCache), and the picture starts from the kept run at the player's clock.

const (
	// tapSteadyFor is how long the page's clock must say playing before a stream shows.
	tapSteadyFor = 300 * time.Millisecond
	// tapSteadyMax is how long after the open a stream shows anyway (a page that sends no clock).
	tapSteadyMax = 3 * time.Second
)

// steadyToShow reports whether the open stream may show now.
func (t *Tap) steadyToShow(now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.steadyLocked(now)
}

func (t *Tap) steadyLocked(now time.Time) bool {
	if !t.openedAt.IsZero() && now.Sub(t.openedAt) >= tapSteadyMax {
		return true
	}
	if !t.pageClocks {
		// A page that sends no clock (an older one): nothing to wait for, so the picture shows at
		// once as before.
		return true
	}
	c := t.clock
	return !t.steadySince.IsZero() && !c.at.IsZero() && now.Sub(c.at) <= tapClockFresh &&
		!c.paused && now.Sub(t.steadySince) >= tapSteadyFor
}

// noteClockLocked follows the clock for steadyLocked. Caller holds t.mu.
func (t *Tap) noteClockLocked(c tapClock) {
	t.pageClocks = true
	if c.paused {
		t.steadySince = time.Time{}
	} else if t.steadySince.IsZero() {
		t.steadySince = c.at
	}
}

// keptRunLocked is where a stream that waited starts: the kept run from the keyframe before the
// player's clock, or else from the newest kept keyframe. Nil when nothing kept starts on one.
// Caller holds opMu (not t.mu).
func (t *Tap) keptRunLocked() [][]byte {
	t.mu.Lock()
	defer t.mu.Unlock()
	if run := t.reopenRunLocked(t.now()); run != nil {
		return run
	}
	return t.cache.from(math.MaxUint64)
}

// showIfSettled shows an open stream that waited, once the player has settled; the page's clock
// reports call it, so a stream need not wait for YouTube's next segment.
func (t *Tap) showIfSettled() {
	t.opMu.Lock()
	defer t.opMu.Unlock()
	t.mu.Lock()
	now := t.now()
	ok := !t.closed && t.state == tapOpen && t.showWait && t.sock != nil && t.steadyLocked(now)
	gen, id, sock := t.streamGen, t.streamID, t.sock
	t.mu.Unlock()
	if !ok {
		return
	}
	run := t.keptRunLocked()
	if run == nil {
		return // the next keyframe segment shows it (handleSeg)
	}
	t.mu.Lock()
	if t.streamGen != gen || t.state != tapOpen || !t.showWait {
		t.mu.Unlock()
		return
	}
	t.showWait = false
	t.mu.Unlock()
	slog.Info("tap: player settled, stream shows", "id", id)
	t.showLocked(gen, id, sock, run[0], run[1:])
}

// tapSeekReopenMax is how long after a seek's reset the stream from the new place may still come from
// the kept segments (seekReopen).
const tapSeekReopenMax = 10 * time.Second

// seekReopen opens the stream after a seek from what is kept, once the page's clock has said playing
// for tapSteadyFor: YouTube plays a place it has buffered without appending anything, so no init or
// segment would open one. Nothing when the kept segments do not cover the player's place.
func (t *Tap) seekReopen() {
	t.opMu.Lock()
	defer t.opMu.Unlock()
	t.mu.Lock()
	now := t.now()
	c := t.clock
	ok := !t.closed && t.state == tapIdle && t.streamID == "" && t.initBytes != nil &&
		!t.seekReopenUntil.IsZero() && now.Before(t.seekReopenUntil) &&
		!c.at.IsZero() && now.Sub(c.at) <= tapClockFresh && !c.paused &&
		!t.steadySince.IsZero() && now.Sub(t.steadySince) >= tapSteadyFor
	var run [][]byte
	if ok {
		ms := c.nowMS(now)
		ok = ms >= 0 && t.cache.covers(uint64(ms/1000*float64(t.timescale)))
	}
	if ok {
		run = t.reopenRunLocked(now)
		ok = run != nil
	}
	w, h, init := t.initWidth, t.initHeight, t.initBytes
	gen0 := t.reopenGen
	t.mu.Unlock()
	if !ok {
		return
	}
	slog.Info("tap: seek played from the buffer; stream from the kept segments", "segments", len(run))
	id, gen, err := t.openStreamLocked(w, h, init)
	t.mu.Lock()
	// Back or Home meanwhile (HandleCommand) ended the window: the video is being left. Another
	// seek meanwhile (reopenGen) moved the place: this run is not it.
	canceled := t.seekReopenUntil.IsZero()
	overtaken := t.reopenGen != gen0
	if err != nil {
		if !canceled && !t.closed && t.state == tapDetached && t.streamID == "" {
			t.state = tapIdle // the next clock report tries again while the window lasts
		}
		t.mu.Unlock()
		return
	}
	if !overtaken {
		t.seekReopenUntil = time.Time{}
	}
	t.mu.Unlock()
	switch {
	case canceled:
		t.closeStreamLocked("leave_wait")
		return
	case overtaken:
		t.closeStreamLocked("seeking") // the kept segments stay for the new place
		return
	}
	t.mu.Lock()
	sock := t.sock
	same := !t.closed && t.streamGen == gen && t.state == tapOpen && sock != nil
	t.mu.Unlock()
	if same {
		t.showLocked(gen, id, sock, run[0], run[1:])
	}
}

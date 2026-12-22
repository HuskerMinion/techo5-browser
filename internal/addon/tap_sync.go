package addon

import (
	"context"
	"encoding/binary"
	"log/slog"
	"math"
	"time"
)

// Keeping the hardware picture in time with Chromium's sound.
//
// The page reports its player's clock (tapTagClock: the stream time video.currentTime presents now,
// paused, rate) about twice a second and on play, pause, seek and buffering; the tap passes it to
// echod (video.stream "clock"), whose pictures follow it. The tap also keeps the recent segments
// (segCache) so a stream re-opened after a tap starts at the keyframe before where the sound is,
// rather than at the next segment YouTube appends, which can be a minute ahead.

const (
	// tapClockFresh is how old a clock report may be and still place a re-opened stream.
	tapClockFresh = 5 * time.Second
	// tapCacheMax bounds the recent segments kept for a re-open: YouTube keeps about a minute
	// ahead (about 7 MB at 480p). Below tapQueueMax, so a re-open's run always fits the queue.
	tapCacheMax = 12 << 20
	// tapClockCallWait bounds one clock call to echod.
	tapClockCallWait = time.Second
)

// tapClock is the page's last clock report.
type tapClock struct {
	ms     float64 // stream time presented at at
	durMS  float64 // how long the video runs on the stream's timeline (0: it does not say)
	paused bool
	rate   float64
	at     time.Time
}

// nowMS is where the clock is at now.
func (c tapClock) nowMS(now time.Time) float64 {
	if c.paused {
		return c.ms
	}
	return c.ms + float64(now.Sub(c.at))/float64(time.Millisecond)*c.rate
}

// parseTapClock reads a tapTagClock frame's body: float64BE(ms) + flags (bit 0 paused) + float32BE(rate),
// then, from a page that sends it, float64BE(duration ms).
func parseTapClock(b []byte) (tapClock, bool) {
	if len(b) < 13 {
		return tapClock{}, false
	}
	ms := math.Float64frombits(binary.BigEndian.Uint64(b[0:8]))
	paused := b[8]&1 != 0
	rate := float64(math.Float32frombits(binary.BigEndian.Uint32(b[9:13])))
	if math.IsNaN(ms) || math.IsInf(ms, 0) || ms < 0 || ms > 1e10 {
		return tapClock{}, false
	}
	if math.IsNaN(rate) || math.IsInf(rate, 0) || rate < 0 || rate > 4 {
		rate = 1
	}
	if rate == 0 {
		rate = 1
	}
	var dur float64
	if len(b) >= 21 {
		dur = math.Float64frombits(binary.BigEndian.Uint64(b[13:21]))
		if math.IsNaN(dur) || math.IsInf(dur, 0) || dur < 0 || dur > 1e10 {
			dur = 0
		}
	}
	return tapClock{ms: ms, durMS: dur, paused: paused, rate: rate}, true
}

// handleClock takes the page's clock report and wakes the sender.
func (t *Tap) handleClock(body []byte) {
	c, ok := parseTapClock(body)
	if !ok {
		return
	}
	c.at = t.now()
	t.mu.Lock()
	if c.paused || t.clock.paused {
		t.pausedAt = c.at // paused now, or this report ends a pause: the grace window starts here
	}
	t.clock = c
	t.noteClockLocked(c)
	waiting := t.state == tapOpen && t.showWait
	reopen := !c.paused && t.state == tapIdle && t.streamID == "" && !t.seekReopenUntil.IsZero()
	t.mu.Unlock()
	t.kickClock()
	if reopen {
		go t.seekReopen()
		time.AfterFunc(tapSteadyFor+10*time.Millisecond, t.seekReopen)
	}
	if waiting {
		go t.showIfSettled()
		if !c.paused {
			// Settled tapSteadyFor from now if it keeps playing, whenever the next report comes.
			time.AfterFunc(tapSteadyFor+10*time.Millisecond, t.showIfSettled)
		}
	}
}

func (t *Tap) kickClock() {
	select {
	case t.clockKick <- struct{}{}:
	default:
	}
}

// clockLoop sends the latest clock to echod for the showing stream, one call at a time, so a slow
// call never queues reports behind it (the newest is read when the call is done).
func (t *Tap) clockLoop(done <-chan struct{}) {
	for {
		select {
		case <-done:
			return
		case <-t.clockKick:
		}
		t.mu.Lock()
		c, id := t.clock, t.streamID
		ok := t.state == tapShowing && id != "" && !c.at.IsZero() && !t.closed
		t.mu.Unlock()
		if !ok {
			continue
		}
		ms := c.nowMS(t.now())
		ctx, cancel := context.WithTimeout(context.Background(), tapClockCallWait)
		err := t.vs.VideoStreamClock(ctx, id, ms, c.durMS, c.paused, c.rate)
		cancel()
		if err != nil {
			slog.Debug("tap: clock", "id", id, "err", err)
		}
	}
}

// moofTfdt is the first track fragment's baseMediaDecodeTime (in the track's timescale).
func moofTfdt(seg []byte) (uint64, bool) {
	var t uint64
	found := false
	iterMP4Boxes(seg, func(typ string, body, end int) {
		if typ != "moof" || found {
			return
		}
		moof := seg[body:end]
		iterMP4Boxes(moof, func(t2 string, b2, e2 int) {
			if t2 != "traf" || found {
				return
			}
			traf := moof[b2:e2]
			iterMP4Boxes(traf, func(t3 string, b3, e3 int) {
				box := traf[b3:e3]
				if t3 != "tfdt" || found || len(box) < 8 {
					return
				}
				if box[0] == 1 {
					if len(box) < 12 {
						return
					}
					t = binary.BigEndian.Uint64(box[4:12])
				} else {
					t = uint64(binary.BigEndian.Uint32(box[4:8]))
				}
				found = true
			})
		})
	})
	return t, found
}

// cachedSeg is one recent segment: its start (tfdt), whether it starts on a keyframe, its bytes.
type cachedSeg struct {
	start uint64
	key   bool
	data  []byte
}

// segCache keeps the recent segments of the current init, oldest first, up to max bytes.
type segCache struct {
	segs  []cachedSeg
	bytes int
	max   int
}

func (c *segCache) clear() {
	c.segs = nil
	c.bytes = 0
}

// add keeps seg (dropped when it has no tfdt), letting the oldest go past max.
func (c *segCache) add(seg []byte) {
	start, ok := moofTfdt(seg)
	if !ok {
		return
	}
	if n := len(c.segs); n > 0 && start < c.segs[n-1].start {
		c.clear() // the timeline went back without a reset: what was kept no longer leads here
	} else if n >= 2 {
		// A jump ahead (YouTube appending from a far place): what was kept no longer runs on into it.
		last, prev := c.segs[n-1].start, c.segs[n-2].start
		if last > prev && start-last > 4*(last-prev) {
			c.clear()
		}
	}
	c.segs = append(c.segs, cachedSeg{start: start, key: isMoofKeyframe(seg), data: seg})
	c.bytes += len(seg)
	for c.bytes > c.max && len(c.segs) > 1 {
		c.bytes -= len(c.segs[0].data)
		c.segs[0] = cachedSeg{}
		c.segs = c.segs[1:]
	}
}

// covers is whether the kept segments hold target: from the first kept one to the end of the newest
// (taken as long as the one before it).
func (c *segCache) covers(target uint64) bool {
	n := len(c.segs)
	if n == 0 || target < c.segs[0].start {
		return false
	}
	end := c.segs[n-1].start
	if n >= 2 {
		end += end - c.segs[n-2].start
	}
	return target <= end
}

// from is the run of segments to play from target (in timescale units): from the last keyframe
// segment starting at or before target to the newest. Nil when no kept keyframe segment starts at or
// before target.
func (c *segCache) from(target uint64) [][]byte {
	idx := -1
	for i, s := range c.segs {
		if s.start > target {
			break
		}
		if s.key {
			idx = i
		}
	}
	if idx < 0 {
		return nil
	}
	out := make([][]byte, 0, len(c.segs)-idx)
	for _, s := range c.segs[idx:] {
		out = append(out, s.data)
	}
	return out
}

// reopenRunLocked is where a re-opened stream should start: the cached run from the keyframe before
// the page's clock, when the clock is fresh and the cache covers it. Caller holds t.mu.
func (t *Tap) reopenRunLocked(now time.Time) [][]byte {
	c := t.clock
	if c.at.IsZero() || now.Sub(c.at) > tapClockFresh || t.timescale == 0 {
		return nil
	}
	ms := c.nowMS(now)
	if ms < 0 {
		return nil
	}
	target := uint64(ms / 1000 * float64(t.timescale))
	return t.cache.from(target)
}

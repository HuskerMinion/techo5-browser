package addon

import (
	"encoding/binary"
	"math"
	"strings"
	"testing"
	"time"
)

// moofAt is a moof+mdat with a tfdt (version 1) of start, keyframe or not.
func moofAt(start uint64, keyframe bool) []byte {
	box := func(typ string, parts ...[]byte) []byte {
		var body []byte
		for _, p := range parts {
			body = append(body, p...)
		}
		out := make([]byte, 8+len(body))
		binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
		copy(out[4:8], typ)
		copy(out[8:], body)
		return out
	}
	full := func(typ string, ver byte, flags uint32, parts ...[]byte) []byte {
		return box(typ, append([][]byte{{ver, byte(flags >> 16), byte(flags >> 8), byte(flags)}}, parts...)...)
	}
	u32 := func(v uint32) []byte { b := make([]byte, 4); binary.BigEndian.PutUint32(b, v); return b }
	u64 := func(v uint64) []byte { b := make([]byte, 8); binary.BigEndian.PutUint64(b, v); return b }
	flags := uint32(0x02000000)
	if !keyframe {
		flags = 0x01010000
	}
	traf := box("traf", full("tfhd", 0, 0, u32(1)), full("tfdt", 1, 0, u64(start)), full("trun", 0, 0x000004, u32(1), u32(flags)))
	return append(box("moof", traf), box("mdat", []byte("x"))...)
}

func clockFrame(ms float64, paused bool, rate float32) []byte {
	b := make([]byte, 13)
	binary.BigEndian.PutUint64(b[0:8], math.Float64bits(ms))
	if paused {
		b[8] = 1
	}
	binary.BigEndian.PutUint32(b[9:13], math.Float32bits(rate))
	return b
}

func TestParseTapClock(t *testing.T) {
	c, ok := parseTapClock(clockFrame(1234.5, true, 1.5))
	if !ok || c.ms != 1234.5 || !c.paused || c.rate != 1.5 {
		t.Fatalf("%+v %v", c, ok)
	}
	if _, ok := parseTapClock(clockFrame(-5, false, 1)); ok {
		t.Fatal("negative time accepted")
	}
	if _, ok := parseTapClock(clockFrame(math.Inf(1), false, 1)); ok {
		t.Fatal("infinite time accepted")
	}
	if c, ok := parseTapClock(clockFrame(10, false, 0)); !ok || c.rate != 1 {
		t.Fatalf("rate 0 should read as 1: %+v %v", c, ok)
	}
	if _, ok := parseTapClock([]byte{1, 2, 3}); ok {
		t.Fatal("short frame accepted")
	}
}

func TestMoofTfdt(t *testing.T) {
	if v, ok := moofTfdt(moofAt(900000, true)); !ok || v != 900000 {
		t.Fatalf("%d %v", v, ok)
	}
	if _, ok := moofTfdt(buildTestMoofMdat(true, []byte("x"))); ok {
		t.Fatal("a moof without tfdt gave a time")
	}
}

// The run starts at the last keyframe segment at or before the target and goes to the newest.
func TestSegCacheFrom(t *testing.T) {
	c := segCache{max: 1 << 20}
	c.add(moofAt(0, true))
	c.add(moofAt(1000, false))
	c.add(moofAt(2000, true))
	c.add(moofAt(3000, false))
	c.add(moofAt(4000, false))
	run := c.from(3500)
	if len(run) != 3 {
		t.Fatalf("run from 3500 has %d segments, want 3 (2000 key, 3000, 4000)", len(run))
	}
	if v, _ := moofTfdt(run[0]); v != 2000 {
		t.Fatalf("run starts at %d, want 2000", v)
	}
	if run := c.from(1500); len(run) != 5 {
		t.Fatalf("run from 1500 has %d segments, want all 5 from the 0 keyframe", len(run))
	}
	c2 := segCache{max: 1 << 20}
	c2.add(moofAt(5000, false))
	if run := c2.from(6000); run != nil {
		t.Fatal("no keyframe kept: no run")
	}
}

func TestSegCacheBounded(t *testing.T) {
	one := len(moofAt(0, true))
	c := segCache{max: 3 * one}
	for i := uint64(0); i < 10; i++ {
		c.add(moofAt(i*1000, true))
	}
	if c.bytes > c.max || len(c.segs) != 3 {
		t.Fatalf("kept %d bytes in %d segments, max %d", c.bytes, len(c.segs), c.max)
	}
	if v := c.segs[0].start; v != 7000 {
		t.Fatalf("oldest kept %d, want 7000", v)
	}
}

// A re-open uses the run before the page's clock, in the init's timescale; a stale clock gives none.
func TestReopenRunUsesFreshClock(t *testing.T) {
	now := time.Now()
	tap := &Tap{now: func() time.Time { return now }, timescale: 1000, cache: segCache{max: 1 << 20}}
	tap.cache.add(moofAt(10000, true))
	tap.cache.add(moofAt(15000, true))
	tap.cache.add(moofAt(20000, false))
	tap.clock = tapClock{ms: 17000, rate: 1, at: now.Add(-500 * time.Millisecond)} // now 17.5 s
	run := tap.reopenRunLocked(now)
	if len(run) != 2 {
		t.Fatalf("run has %d segments, want 2 (15 s key, 20 s)", len(run))
	}
	tap.clock.at = now.Add(-10 * time.Second)
	if run := tap.reopenRunLocked(now); run != nil {
		t.Fatal("a 10 s old clock should not place a re-open")
	}
}

// The clock reaches echod only while a stream is showing.
func TestClockLoopSendsOnlyWhileShowing(t *testing.T) {
	vs := newFakeVideoStreamer(t, false)
	tap := &Tap{vs: vs, now: time.Now, clockKick: make(chan struct{}, 1), done: make(chan struct{})}
	go tap.clockLoop(tap.done)
	defer close(tap.done)
	tap.handleClock(clockFrame(5000, false, 1))
	time.Sleep(50 * time.Millisecond)
	vs.mu.Lock()
	n := len(vs.clocks)
	vs.mu.Unlock()
	if n != 0 {
		t.Fatalf("clock sent with no stream showing: %d", n)
	}
	tap.mu.Lock()
	tap.state, tap.streamID = tapShowing, "vs-1"
	tap.mu.Unlock()
	tap.handleClock(clockFrame(6000, true, 1))
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		vs.mu.Lock()
		n = len(vs.clocks)
		vs.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	vs.mu.Lock()
	defer vs.mu.Unlock()
	if len(vs.clocks) != 1 || !strings.HasPrefix(vs.clocks[0], "vs-1:6000:true:") {
		t.Fatalf("clock calls %v, want one vs-1:6000:true", vs.clocks)
	}
}

// A segment earlier than the last kept one (the timeline went back without a reset) starts afresh.
func TestSegCacheBackwardsStartsAfresh(t *testing.T) {
	c := segCache{max: 1 << 20}
	c.add(moofAt(50000, true))
	c.add(moofAt(55000, false))
	c.add(moofAt(1000, true))
	if len(c.segs) != 1 || c.segs[0].start != 1000 {
		t.Fatalf("kept %d segments, first %d; want just the 1000 one", len(c.segs), c.segs[0].start)
	}
}

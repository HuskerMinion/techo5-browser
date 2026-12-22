package addon

import (
	"bytes"
	"errors"
	"io"
	"net"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestSegQueueOrderCapAndClose(t *testing.T) {
	q := newSegQueue(10)
	if err := q.push([]byte("abcd")); err != nil {
		t.Fatal(err)
	}
	if err := q.push([]byte("efgh")); err != nil {
		t.Fatal(err)
	}
	if err := q.push([]byte("ijk")); !errors.Is(err, errQueueFull) {
		t.Fatalf("push past the cap: %v, want errQueueFull", err)
	}
	if b, ok := q.pop(); !ok || string(b) != "abcd" {
		t.Fatalf("pop %q %v", b, ok)
	}
	if err := q.push([]byte("ijk")); err != nil { // room again
		t.Fatal(err)
	}
	done := make(chan bool)
	go func() {
		q.pop()          // efgh
		q.pop()          // ijk
		_, ok := q.pop() // waits until closed
		done <- ok
	}()
	time.Sleep(20 * time.Millisecond)
	q.close()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("pop after close should report closed")
		}
	case <-time.After(time.Second):
		t.Fatal("close did not wake the writer")
	}
	if err := q.push([]byte("x")); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("push after close: %v", err)
	}
}

func unixPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "s")
	ln, err := net.Listen("unix", p)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	acc := make(chan net.Conn, 1)
	go func() {
		c, _ := ln.Accept()
		acc <- c
	}()
	w, err := net.Dial("unix", p)
	if err != nil {
		t.Fatal(err)
	}
	r := <-acc
	t.Cleanup(func() { w.Close(); r.Close() })
	return w, r
}

// A reader slower than one stall window per segment but always moving is never cut off.
func TestWriteProgressSlowReaderIsNotAStall(t *testing.T) {
	w, r := unixPair(t)
	data := bytes.Repeat([]byte("v"), 2<<20)
	got := make(chan int, 1)
	go func() {
		buf := make([]byte, 64<<10)
		n := 0
		for n < len(data) {
			time.Sleep(15 * time.Millisecond)
			k, err := r.Read(buf)
			n += k
			if err != nil {
				break
			}
		}
		got <- n
	}()
	start := time.Now()
	if err := writeProgress(w, data, 100*time.Millisecond, nil); err != nil {
		t.Fatalf("slow but moving reader failed after %v: %v", time.Since(start), err)
	}
	if n := <-got; n != len(data) {
		t.Fatalf("reader got %d of %d", n, len(data))
	}
}

// A reader that stops is caught within about one stall window.
func TestWriteProgressStopIsAStall(t *testing.T) {
	w, _ := unixPair(t)
	data := bytes.Repeat([]byte("v"), 16<<20) // far more than the socket buffers
	start := time.Now()
	err := writeProgress(w, data, 100*time.Millisecond, nil)
	if err == nil {
		t.Fatal("a reader that never reads should fail the write")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("stall took %v to notice", d)
	}
}

// The writer writes queued segments in order and ends quietly when the queue closes.
func TestWriteLoopOrderAndQuietEnd(t *testing.T) {
	w, r := unixPair(t)
	tap := &Tap{now: time.Now}
	q := newSegQueue(tapQueueMax)
	done := make(chan struct{})
	go func() { tap.writeLoop(1, "vs-1", w, q, time.Second); close(done) }()
	for _, s := range []string{"one ", "two ", "three"} {
		if err := q.push([]byte(s)); err != nil {
			t.Fatal(err)
		}
	}
	buf := make([]byte, len("one two three"))
	if _, err := io.ReadFull(r, buf); err != nil || string(buf) != "one two three" {
		t.Fatalf("read %q %v", buf, err)
	}
	q.close()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("writer did not end on close")
	}
}

// While the player is paused, a reader that stops is echod holding the picture, not a stall; once
// the pause is over by more than the stall window, the stop counts again.
func TestWriteProgressHoldsWhilePaused(t *testing.T) {
	w, r := unixPair(t)
	data := bytes.Repeat([]byte("v"), 16<<20)
	var mu sync.Mutex
	paused := true
	holds := func(time.Duration) bool { mu.Lock(); defer mu.Unlock(); return paused }
	errc := make(chan error, 1)
	go func() { errc <- writeProgress(w, data, 50*time.Millisecond, holds) }()
	select {
	case err := <-errc:
		t.Fatalf("write ended while paused: %v", err)
	case <-time.After(400 * time.Millisecond):
	}
	// Reading again, then playing: the write completes.
	go func() {
		buf := make([]byte, 1<<20)
		n := 0
		for n < len(data) {
			k, err := r.Read(buf)
			n += k
			if err != nil {
				return
			}
		}
	}()
	mu.Lock()
	paused = false
	mu.Unlock()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatalf("write after the pause: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("write never finished after the pause")
	}
}

// The tap's hold follows the page's clock: paused, and for a stall window after the pause ends.
func TestClockHoldsAfterPause(t *testing.T) {
	now := time.Now()
	tap := &Tap{now: func() time.Time { return now }}
	if tap.clockHolds(time.Second) {
		t.Fatal("no clock yet should not hold")
	}
	tap.handleClock(clockFrame(1000, true, 1))
	if !tap.clockHolds(time.Second) {
		t.Fatal("a paused clock should hold")
	}
	now = now.Add(10 * time.Second) // a long pause; its last report came 2 s before it ended
	tap.handleClock(clockFrame(1000, true, 1))
	now = now.Add(2 * time.Second)
	tap.handleClock(clockFrame(1000, false, 1)) // the pause ends: the window starts now
	now = now.Add(500 * time.Millisecond)
	if !tap.clockHolds(time.Second) {
		t.Fatal("half a window after the pause should still hold")
	}
	now = now.Add(time.Second)
	if tap.clockHolds(time.Second) {
		t.Fatal("a window after the pause should not hold")
	}
}

// A paused clock the page stopped refreshing no longer holds.
func TestClockHoldsNotForever(t *testing.T) {
	now := time.Now()
	tap := &Tap{now: func() time.Time { return now }}
	tap.handleClock(clockFrame(1000, true, 1))
	now = now.Add(tapHoldFresh + time.Second)
	if tap.clockHolds(time.Second) {
		t.Fatal("a paused clock not refreshed for tapHoldFresh should not hold")
	}
}

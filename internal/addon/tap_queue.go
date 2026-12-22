package addon

import (
	"errors"
	"log/slog"
	"net"
	"os"
	"sync"
	"time"
)

// tapQueueMax bounds the video waiting for echod. YouTube appends tens of seconds ahead in bursts
// while echod reads at playback speed (about 110 KB/s at 480p): 16 MB is about two minutes, more
// than YouTube buffers ahead. A stream that would pass it goes back to the browser rather than
// blocking the page's messages.
const tapQueueMax = 16 << 20

// segQueue holds one stream's segments, in order, for its writer. The tap's reader pushes and never
// waits on echod; the writer pops and writes to video.sock at echod's pace.
type segQueue struct {
	mu     sync.Mutex
	cond   *sync.Cond
	bufs   [][]byte
	bytes  int
	max    int
	closed bool
}

func newSegQueue(max int) *segQueue {
	q := &segQueue{max: max}
	q.cond = sync.NewCond(&q.mu)
	return q
}

var errQueueFull = errors.New("tap: video queue full")

// push adds b. It reports errQueueFull past the bound and net.ErrClosed once the queue is closed.
func (q *segQueue) push(b []byte) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return net.ErrClosed
	}
	if q.bytes+len(b) > q.max {
		return errQueueFull
	}
	q.bufs = append(q.bufs, b)
	q.bytes += len(b)
	q.cond.Signal()
	return nil
}

// pop waits for the next segment; ok is false once the queue is closed (what was left is dropped).
func (q *segQueue) pop() (b []byte, ok bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.bufs) == 0 && !q.closed {
		q.cond.Wait()
	}
	if q.closed {
		return nil, false
	}
	b = q.bufs[0]
	q.bufs[0] = nil
	q.bufs = q.bufs[1:]
	q.bytes -= len(b)
	return b, true
}

// close drops what is queued and wakes the writer.
func (q *segQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.bufs = nil
	q.bytes = 0
	q.cond.Broadcast()
	q.mu.Unlock()
}

func (q *segQueue) isClosed() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.closed
}

// dropQueueLocked closes the current stream's queue (its writer ends). Caller holds t.mu.
func (t *Tap) dropQueueLocked() {
	if t.q != nil {
		t.q.close()
		t.q = nil
	}
}

// writeLoop writes one stream's queued segments to video.sock until the queue closes or echod stops
// taking video for stall (a wedged decoder: the stream is then closed so echod gives the screen
// back).
func (t *Tap) writeLoop(gen uint64, id string, sock net.Conn, q *segQueue, stall time.Duration) {
	for {
		b, ok := q.pop()
		if !ok {
			return
		}
		if err := writeProgress(sock, b, stall, t.clockHolds); err != nil {
			if q.isClosed() {
				return // the stream was ended on purpose; the socket closing is expected
			}
			t.mu.Lock()
			c, pausedAt := t.clock, t.pausedAt
			t.mu.Unlock()
			now := t.now()
			slog.Info("tap: stream write ended", "id", id, "err", err, "clock_paused", c.paused,
				"clock_age_ms", ageMS(now, c.at), "since_pause_ms", ageMS(now, pausedAt))
			t.detachAfterError(gen, true)
			return
		}
	}
}

// writeProgress writes all of data, failing only when no byte goes out for stall: echod reading at
// playback speed is slow but healthy, a stop is not. While holds says so (the player is paused or
// was within the last stall), a stop is not a stall either: echod holds the picture for the paused
// clock and stops taking video once its pipeline is full, so a pause or a rebuffer longer than stall
// otherwise dropped the stream.
func writeProgress(sock net.Conn, data []byte, stall time.Duration, holds func(time.Duration) bool) error {
	defer sock.SetWriteDeadline(time.Time{})
	for len(data) > 0 {
		_ = sock.SetWriteDeadline(time.Now().Add(stall))
		n, err := sock.Write(data)
		data = data[n:]
		if err == nil {
			continue
		}
		if n > 0 && errors.Is(err, os.ErrDeadlineExceeded) {
			continue // it moved: only a stall counts
		}
		if holds != nil && errors.Is(err, os.ErrDeadlineExceeded) && holds(stall) {
			continue // paused: echod is holding, not stuck
		}
		return err
	}
	return nil
}

// clockHolds reports whether the page's player is paused (buffering, seeking) or was within window:
// a write that stops then is echod holding the picture, not a stall.
func (t *Tap) clockHolds(window time.Duration) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	if t.clock.paused && !t.clock.at.IsZero() && now.Sub(t.clock.at) < tapHoldFresh {
		return true // a page that stopped reporting does not hold a wedged stream forever
	}
	return !t.pausedAt.IsZero() && now.Sub(t.pausedAt) < window
}

// tapHoldFresh is how old a paused clock report may be and still hold the writer: the page reports
// twice a second, so a longer silence means it is gone or hung.
const tapHoldFresh = 30 * time.Second

// ageMS is how long ago at was in milliseconds, -1 for never.
func ageMS(now, at time.Time) int64 {
	if at.IsZero() {
		return -1
	}
	return now.Sub(at).Milliseconds()
}

package addon

import (
	"errors"
	"sync"

	"github.com/HuskerMinion/techo5/echod/pkg/addonapi"
	"net/http"
	"strings"
	"testing"
	"time"
)

func steadyTestTap(t *testing.T) (*fakeVideoStreamer, *Tap, *testWSClient) {
	t.Helper()
	vs := newFakeVideoStreamer(t, false)
	tap, err := NewTap(vs)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tap.Close() })
	ws, code, err := dialTestWS(tap.URL())
	if err != nil || code != http.StatusSwitchingProtocols {
		t.Fatalf("dial ws: code=%d err=%v", code, err)
	}
	t.Cleanup(ws.close)
	return vs, tap, ws
}

func sendFrames(t *testing.T, ws *testWSClient, frames ...[]byte) {
	t.Helper()
	for _, f := range frames {
		if err := ws.sendBinary(f); err != nil {
			t.Fatal(err)
		}
	}
}

func tapClockMsg(ms float64, paused bool) []byte {
	return append([]byte{tapTagClock}, clockFrame(ms, paused, 1)...)
}

func noShow(t *testing.T, vs *fakeVideoStreamer, within time.Duration, why string) {
	t.Helper()
	select {
	case id := <-vs.showCh:
		t.Fatalf("%s: show called for %s", why, id)
	case <-time.After(within):
	}
}

// A stream whose page has just started playing waits until the clock has said playing for
// tapSteadyFor, then shows on the page's next clock report.
func TestTapStreamWaitsForSettledPlayer(t *testing.T) {
	vs, _, ws := steadyTestTap(t)
	initBytes := []byte("FTYP+MOOV-SYNTHETIC")
	sendFrames(t, ws, tapClockMsg(0, false), tapInitFrame(854, 480, 1000, initBytes), tapSegFrame(moofAt(0, true)))
	vs.waitDataLen(t, "vs-1", len(initBytes))
	noShow(t, vs, tapSteadyFor/2, "before the player settled")
	time.Sleep(tapSteadyFor)
	sendFrames(t, ws, tapClockMsg(float64(tapSteadyFor/time.Millisecond)+200, false))
	select {
	case id := <-vs.showCh:
		if id != "vs-1" {
			t.Fatalf("show id=%q, want vs-1", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stream never showed once the player settled")
	}
}

// YouTube's resume seek right after the start closes the stream before it ever shows: no flicker.
func TestTapSeekBeforeSettleNeverShows(t *testing.T) {
	vs, _, ws := steadyTestTap(t)
	initBytes := []byte("FTYP+MOOV-SYNTHETIC")
	sendFrames(t, ws, tapClockMsg(0, false), tapInitFrame(854, 480, 1000, initBytes), tapSegFrame(moofAt(0, true)))
	vs.waitDataLen(t, "vs-1", len(initBytes))
	sendFrames(t, ws, tapClockMsg(100, true), tapResetFrame("seek"))
	select {
	case <-vs.closeCh:
	case <-time.After(2 * time.Second):
		t.Fatal("seek did not close the stream")
	}
	for _, ev := range vs.eventList() {
		if strings.HasPrefix(ev, "control:vs-1:show") {
			t.Fatalf("vs-1 showed before the seek: %v", vs.eventList())
		}
	}
}

// A player that never settles (buffering, no more clock reports) still shows after tapSteadyMax.
func TestTapUnsettledStreamShowsAfterMax(t *testing.T) {
	if testing.Short() {
		t.Skip("waits tapSteadyMax")
	}
	vs, _, ws := steadyTestTap(t)
	initBytes := []byte("FTYP+MOOV-SYNTHETIC")
	sendFrames(t, ws, tapClockMsg(0, true), tapInitFrame(854, 480, 1000, initBytes), tapSegFrame(moofAt(0, true)))
	vs.waitDataLen(t, "vs-1", len(initBytes))
	noShow(t, vs, tapSteadyMax-time.Second, "while the player was still buffering")
	select {
	case id := <-vs.showCh:
		if id != "vs-1" {
			t.Fatalf("show id=%q, want vs-1", id)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stream never showed after tapSteadyMax")
	}
}

// A seek to a place YouTube has buffered appends nothing: once the page's clock says it plays there,
// the stream from there comes from the kept init and segments. After a reset that is not a seek, it
// does not.
func TestTapSeekIntoTheBufferReopensFromTheKept(t *testing.T) {
	vs, tap, ws := steadyTestTap(t)
	initBytes := []byte("FTYP+MOOV-SYNTHETIC")
	sendFrames(t, ws, tapClockMsg(0, false), tapInitFrame(854, 480, 1000, initBytes),
		tapSegFrame(moofAt(0, true)), tapSegFrame(moofAt(10000, true)), tapSegFrame(moofAt(20000, false)))
	time.Sleep(tapSteadyFor)
	sendFrames(t, ws, tapClockMsg(float64(tapSteadyFor/time.Millisecond)+200, false))
	if id := <-vs.showCh; id != "vs-1" {
		t.Fatalf("show %q", id)
	}
	tap.CloseStream("seeking")
	sendFrames(t, ws, tapClockMsg(12000, false))
	noShow(t, vs, tapSteadyFor/2, "before the player settled at the new place")
	time.Sleep(tapSteadyFor)
	sendFrames(t, ws, tapClockMsg(12000+float64(tapSteadyFor/time.Millisecond), false))
	select {
	case id := <-vs.showCh:
		if id != "vs-2" {
			t.Fatalf("show %q, want vs-2", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no stream from the kept segments after a seek into the buffer")
	}
	vs.waitDataLen(t, "vs-2", len(initBytes))

	// Leaving the video ends what was kept.
	tap.CloseStream("leave_watch")
	sendFrames(t, ws, tapClockMsg(13000, false))
	time.Sleep(tapSteadyFor)
	sendFrames(t, ws, tapClockMsg(13000+float64(tapSteadyFor/time.Millisecond), false))
	noShow(t, vs, 300*time.Millisecond, "after leaving the video")
}

// seekShown is a tap showing vs-1 from segments at 0, 10 and 20 seconds, then reset by a seek.
func seekShown(t *testing.T) (*fakeVideoStreamer, *Tap, *testWSClient) {
	t.Helper()
	vs, tap, ws := steadyTestTap(t)
	sendFrames(t, ws, tapClockMsg(0, false), tapInitFrame(854, 480, 1000, []byte("FTYP+MOOV-SYNTHETIC")),
		tapSegFrame(moofAt(0, true)), tapSegFrame(moofAt(10000, true)), tapSegFrame(moofAt(20000, false)))
	time.Sleep(tapSteadyFor)
	sendFrames(t, ws, tapClockMsg(float64(tapSteadyFor/time.Millisecond)+200, false))
	if id := <-vs.showCh; id != "vs-1" {
		t.Fatalf("show %q", id)
	}
	tap.CloseStream("seeking")
	return vs, tap, ws
}

// settle sends the page's clock playing at ms long enough for the player to count as settled.
func settle(t *testing.T, ws *testWSClient, ms float64) {
	t.Helper()
	sendFrames(t, ws, tapClockMsg(ms, false))
	time.Sleep(tapSteadyFor + 50*time.Millisecond)
	sendFrames(t, ws, tapClockMsg(ms+float64(tapSteadyFor/time.Millisecond), false))
}

// An open from the kept segments that fails is tried again on a later clock report.
func TestTapSeekReopenRetriesAFailedOpen(t *testing.T) {
	vs, _, ws := seekShown(t)
	var mu sync.Mutex
	fails := 1
	vs.mu.Lock()
	vs.openErr = func() error {
		mu.Lock()
		defer mu.Unlock()
		if fails > 0 {
			fails--
			return errors.New("busy for a moment")
		}
		return nil
	}
	vs.mu.Unlock()
	settle(t, ws, 12000)
	time.Sleep(100 * time.Millisecond)
	sendFrames(t, ws, tapClockMsg(12600, false))
	select {
	case <-vs.showCh:
	case <-time.After(2 * time.Second):
		t.Fatal("no second try after a failed open")
	}
}

// Home while the open from the kept segments is under way: the stream it opens never shows.
func TestTapSeekReopenHomeWhileOpening(t *testing.T) {
	vs, tap, ws := seekShown(t)
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	vs.mu.Lock()
	vs.openErr = func() error {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		return nil
	}
	vs.mu.Unlock()
	settle(t, ws, 12000)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the open from the kept segments never started")
	}
	tap.HandleCommand(addonapi.VideoStreamCommand{ID: "vs-1", Action: addonapi.VideoStreamCommandHome})
	close(release)
	noShow(t, vs, 500*time.Millisecond, "after Home while opening")
}

// Another seek while the open from the kept segments is under way: that open never shows, and the
// kept segments stay for the new place.
func TestTapSeekReopenSeekWhileOpening(t *testing.T) {
	vs, tap, ws := seekShown(t)
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	var once sync.Once
	vs.mu.Lock()
	vs.openErr = func() error {
		block := false
		once.Do(func() { block = true })
		if block {
			entered <- struct{}{}
			<-release
		}
		return nil
	}
	vs.mu.Unlock()
	settle(t, ws, 12000)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the open from the kept segments never started")
	}
	pos := 15000.0
	tap.HandleCommand(addonapi.VideoStreamCommand{ID: "vs-1", Action: addonapi.VideoStreamCommandSeek, PositionMS: &pos})
	close(release)
	noShow(t, vs, 300*time.Millisecond, "the overtaken open")
	settle(t, ws, 15000)
	select {
	case <-vs.showCh:
	case <-time.After(2 * time.Second):
		t.Fatal("no stream from the kept segments at the new place")
	}
}

// A seek from TECHO5's controls closes the stream before the page's own seeking reset comes: that
// reset finds nothing open and must leave what was kept for the seek's place.
func TestTapSeekPageResetAfterControlsSeekKeeps(t *testing.T) {
	vs, _, ws := seekShown(t)
	sendFrames(t, ws, tapResetFrame("seeking"))
	settle(t, ws, 12000)
	select {
	case id := <-vs.showCh:
		if id != "vs-2" {
			t.Fatalf("show %q, want vs-2", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the page's second seeking reset dropped what was kept")
	}
}

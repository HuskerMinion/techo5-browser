package addon

import (
	"encoding/binary"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/pkg/addonapi"
)

// showingTap opens a stream and waits until it shows and the page has been told the hardware
// picture is on.
func showingTap(t *testing.T) (*Tap, *fakeVideoStreamer, *testWSClient) {
	t.Helper()
	vs := newFakeVideoStreamer(t, false)
	tap, err := NewTap(vs)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tap.Close)
	ws, _, err := dialTestWS(tap.URL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ws.close)
	_ = ws.sendBinary(tapInitFrame(854, 480, 1000, []byte("INIT")))
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("K1"))))
	if id := <-vs.showCh; id != "vs-1" {
		t.Fatalf("show %q", id)
	}
	expectHW(t, ws, tapTagHWOn)
	return tap, vs, ws
}

// TECHO5's play, pause and seek reach the page; a command for another stream does not.
func TestTapCommandsReachThePage(t *testing.T) {
	tap, _, ws := showingTap(t)
	tap.HandleCommand(addonapi.VideoStreamCommand{ID: "vs-1", Action: addonapi.VideoStreamCommandPause})
	if _, body, ok := ws.readServerFrame(t, 2*time.Second); !ok || !slices.Equal(body, []byte{tapTagCmdPause}) {
		t.Fatalf("pause frame %x", body)
	}
	pos := 90500.0
	tap.HandleCommand(addonapi.VideoStreamCommand{ID: "vs-1", Action: addonapi.VideoStreamCommandSeek, PositionMS: &pos})
	_, body, ok := ws.readServerFrame(t, 2*time.Second)
	if !ok || len(body) != 9 || body[0] != tapTagCmdSeek || math.Float64frombits(binary.BigEndian.Uint64(body[1:])) != pos {
		t.Fatalf("seek frame %x", body)
	}
	tap.HandleCommand(addonapi.VideoStreamCommand{ID: "vs-9", Action: addonapi.VideoStreamCommandPlay})
	if _, body, ok := ws.readServerFrame(t, 100*time.Millisecond); ok {
		t.Fatalf("a command for another stream reached the page: %x", body)
	}
}

// Back on TECHO5's controls runs the browser's Back (which leaves the video, and that ends the
// stream); a stream still showing after tapBrowseStop is stopped by the tap itself.
func TestTapBrowseRunsBack(t *testing.T) {
	orig := tapBrowseStop
	tapBrowseStop = 50 * time.Millisecond
	t.Cleanup(func() { tapBrowseStop = orig })
	tap, vs, ws := showingTap(t)
	backs := make(chan string, 2)
	tap.SetOnLeave(func(action string) { backs <- action })
	tap.HandleCommand(addonapi.VideoStreamCommand{ID: "vs-1", Action: addonapi.VideoStreamCommandBrowse})
	select {
	case a := <-backs:
		if a != addonapi.VideoStreamCommandBrowse {
			t.Fatalf("leave %q, want browse", a)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("back not run")
	}
	if _, body, ok := ws.readServerFrame(t, 100*time.Millisecond); ok {
		t.Fatalf("browse wrote to the page: %x", body)
	}
	deadline := time.Now().Add(2 * time.Second)
	for !slices.Contains(vs.eventList(), "control:vs-1:stop") {
		if time.Now().After(deadline) {
			t.Fatalf("no stop after back: %v", vs.eventList())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A stream that leaving the video already ended is not stopped again.
func TestTapBrowseStopSkipsAnEndedStream(t *testing.T) {
	orig := tapBrowseStop
	tapBrowseStop = 300 * time.Millisecond
	t.Cleanup(func() { tapBrowseStop = orig })
	tap, vs, _ := showingTap(t)
	closed := make(chan struct{})
	tap.SetOnLeave(func(string) { tap.CloseStream("leave_watch"); close(closed) })
	tap.HandleCommand(addonapi.VideoStreamCommand{ID: "vs-1", Action: addonapi.VideoStreamCommandBrowse})
	<-closed
	time.Sleep(500 * time.Millisecond)
	if slices.Contains(vs.eventList(), "control:vs-1:stop") {
		t.Fatalf("stopped a stream already closed: %v", vs.eventList())
	}
}

// A clock report with the video's length passes it on; an old page's shorter report has none.
func TestParseTapClockDuration(t *testing.T) {
	b := make([]byte, 21)
	binary.BigEndian.PutUint64(b[0:], math.Float64bits(1500))
	binary.BigEndian.PutUint32(b[9:], math.Float32bits(1))
	binary.BigEndian.PutUint64(b[13:], math.Float64bits(600000))
	c, ok := parseTapClock(b)
	if !ok || c.durMS != 600000 || c.ms != 1500 {
		t.Fatalf("clock %+v ok=%v", c, ok)
	}
	c, ok = parseTapClock(b[:13])
	if !ok || c.durMS != 0 {
		t.Fatalf("short clock %+v ok=%v", c, ok)
	}
	binary.BigEndian.PutUint64(b[13:], math.Float64bits(math.Inf(1)))
	if c, _ = parseTapClock(b); c.durMS != 0 {
		t.Fatalf("infinite duration kept: %v", c.durMS)
	}
}

// The event loop hands video.stream.command events to the commands and state events to the state.
func TestRouteVideoEvent(t *testing.T) {
	var cmds []string
	var states []string
	route := func(ev addonapi.Event) {
		routeVideoEvent(ev, func(c addonapi.VideoStreamCommand) { cmds = append(cmds, c.Action) },
			func(s addonapi.VideoStreamState) { states = append(states, s.State) })
	}
	route(addonapi.Event{Event: addonapi.EventVideoStreamCommand, Data: []byte(`{"id":"vs-1","action":"pause"}`)})
	route(addonapi.Event{Event: addonapi.EventVideoStreamState, Data: []byte(`{"id":"vs-1","state":"stopped","reason":"tap"}`)})
	route(addonapi.Event{Event: "other", Data: []byte(`{}`)})
	if !slices.Equal(cmds, []string{"pause"}) || !slices.Equal(states, []string{"stopped"}) {
		t.Fatalf("commands %v, states %v", cmds, states)
	}
}

// Home on TECHO5's controls runs the strip's Home the same way.
func TestTapHomeRunsHome(t *testing.T) {
	tap, _, _ := showingTap(t)
	got := make(chan string, 1)
	tap.SetOnLeave(func(action string) { got <- action })
	tap.HandleCommand(addonapi.VideoStreamCommand{ID: "vs-1", Action: addonapi.VideoStreamCommandHome})
	select {
	case a := <-got:
		if a != addonapi.VideoStreamCommandHome {
			t.Fatalf("leave %q, want home", a)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("home not run")
	}
}

// With the stream closed for a seek's restart, TECHO5's controls over its kept place still reach the
// page (a seek, Back); a command for any other stream does not.
func TestTapCommandsForTheStreamASeekClosed(t *testing.T) {
	tap, vs, ws := showingTap(t)
	tap.CloseStream("seeking")
	pos := 120000.0
	tap.HandleCommand(addonapi.VideoStreamCommand{ID: "vs-1", Action: addonapi.VideoStreamCommandSeek, PositionMS: &pos})
	var body []byte
	for {
		_, b, ok := ws.readServerFrame(t, 2*time.Second)
		if !ok {
			t.Fatal("the seek while waiting never reached the page")
		}
		if len(b) > 0 && b[0] == tapTagCmdSeek {
			body = b
			break
		}
	}
	if len(body) != 9 || math.Float64frombits(binary.BigEndian.Uint64(body[1:])) != pos {
		t.Fatalf("seek frame %x", body)
	}
	tap.HandleCommand(addonapi.VideoStreamCommand{ID: "vs-2", Action: addonapi.VideoStreamCommandPlay})
	if _, b, ok := ws.readServerFrame(t, 100*time.Millisecond); ok && len(b) > 0 && b[0] == tapTagCmdPlay {
		t.Fatalf("a command for another stream reached the page: %x", b)
	}
	// The stream after it opens but has not shown yet: the controls on the screen are still the kept
	// place's.
	_ = ws.sendBinary(tapInitFrame(854, 480, 1000, []byte("INIT")))
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		tap.mu.Lock()
		opened := tap.streamID == "vs-2"
		tap.mu.Unlock()
		if opened {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the next stream never opened")
		}
	}
	backs := make(chan string, 1)
	tap.SetOnLeave(func(action string) { backs <- action })
	tap.HandleCommand(addonapi.VideoStreamCommand{ID: "vs-1", Action: addonapi.VideoStreamCommandHome})
	select {
	case a := <-backs:
		if a != addonapi.VideoStreamCommandHome {
			t.Fatalf("leave %q, want home", a)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Home while waiting not run")
	}
	// The stream that opened for the video being left goes without ever showing.
	for deadline := time.Now().Add(2 * time.Second); !slices.Contains(vs.eventList(), "close:vs-2"); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the next stream was not closed on Home: %v", vs.eventList())
		}
	}
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("K2"))))
	select {
	case id := <-vs.showCh:
		t.Fatalf("%s showed after Home", id)
	case <-time.After(200 * time.Millisecond):
	}
}

// A second seek while the first one's restart is open but not showing: TECHO5 still keeps the first
// stream's place, so its controls keep reaching the page.
func TestTapSecondSeekKeepsTheWaitingPlace(t *testing.T) {
	tap, _, ws := showingTap(t)
	tap.CloseStream("seeking")
	_ = ws.sendBinary(tapInitFrame(854, 480, 1000, []byte("INIT")))
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		tap.mu.Lock()
		opened := tap.streamID == "vs-2"
		tap.mu.Unlock()
		if opened {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the next stream never opened")
		}
	}
	tap.CloseStream("seeking") // vs-2 closed before it showed
	pos := 30000.0
	tap.HandleCommand(addonapi.VideoStreamCommand{ID: "vs-1", Action: addonapi.VideoStreamCommandSeek, PositionMS: &pos})
	for {
		_, b, ok := ws.readServerFrame(t, 2*time.Second)
		if !ok {
			t.Fatal("a control for the kept place was dropped after a second seek")
		}
		if len(b) > 0 && b[0] == tapTagCmdSeek {
			return
		}
	}
}

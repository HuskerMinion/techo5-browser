package addon

import (
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/pkg/addonapi"
)

// readServerFrame reads one unmasked frame the add-on sent to the page.
func (c *testWSClient) readServerFrame(t *testing.T, wait time.Duration) (byte, []byte, bool) {
	t.Helper()
	_ = c.conn.SetReadDeadline(time.Now().Add(wait))
	defer func() { _ = c.conn.SetReadDeadline(time.Time{}) }()
	var hdr [2]byte
	if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
		return 0, nil, false
	}
	n := int(hdr[1] & 0x7f)
	if n >= 126 {
		t.Fatalf("unexpected long frame from the add-on (%d)", n)
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(c.br, body); err != nil {
		t.Fatalf("frame body: %v", err)
	}
	return hdr[0] & 0x0f, body, true
}

func expectHW(t *testing.T, ws *testWSClient, want byte) {
	t.Helper()
	op, body, ok := ws.readServerFrame(t, 2*time.Second)
	if !ok {
		t.Fatalf("no frame from the add-on, want %#x", want)
	}
	if op != wsOpBinary || len(body) != 1 || body[0] != want {
		t.Fatalf("frame op=%d body=%x, want binary %#x", op, body, want)
	}
}

func waitShow(t *testing.T, vs *fakeVideoStreamer, want string) {
	t.Helper()
	select {
	case id := <-vs.showCh:
		if id != want {
			t.Fatalf("show %q, want %q", id, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("no show for %s", want)
	}
}

func expectNoFrame(t *testing.T, ws *testWSClient) {
	t.Helper()
	if op, body, ok := ws.readServerFrame(t, 80*time.Millisecond); ok {
		t.Fatalf("unexpected frame op=%d body=%x", op, body)
	}
}

// The page is told on when a stream shows, off when it stops, and on again for the next stream.
func TestTapTellsPageWhenHardwareShows(t *testing.T) {
	orig := TapReshowAfter
	TapReshowAfter = time.Hour
	t.Cleanup(func() { TapReshowAfter = orig })

	vs := newFakeVideoStreamer(t, false)
	tap, err := NewTap(vs)
	if err != nil {
		t.Fatal(err)
	}
	defer tap.Close()
	ws, code, err := dialTestWS(tap.URL())
	if err != nil || code != http.StatusSwitchingProtocols {
		t.Fatalf("dial ws: code=%d err=%v", code, err)
	}
	defer ws.close()
	expectNoFrame(t, ws) // a fresh page is off already

	_ = ws.sendBinary(tapInitFrame(854, 480, 1000, []byte("INIT1")))
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("SEG1"))))
	waitShow(t, vs, "vs-1")
	expectHW(t, ws, tapTagHWOn)
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(false, []byte("SEG2"))))
	expectNoFrame(t, ws) // no repeat while it stays on

	vs.stopStream("vs-1")
	tap.HandleState(addonapi.VideoStreamState{ID: "vs-1", State: addonapi.VideoStreamStateStopped, Reason: addonapi.VideoStreamReasonTap})
	expectHW(t, ws, tapTagHWOff)

	_ = ws.sendBinary(tapResetFrame("leave_watch")) // a new video: no re-show wait
	expectNoFrame(t, ws)                            // already off
	_ = ws.sendBinary(tapInitFrame(854, 480, 1000, []byte("INIT2")))
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("SEG3"))))
	waitShow(t, vs, "vs-2")
	expectHW(t, ws, tapTagHWOn)

	// The page's own reset closes the stream: off.
	_ = ws.sendBinary(tapResetFrame("seeking"))
	expectHW(t, ws, tapTagHWOff)
}

// The video's end gives the screen back for good: no re-show after it, even one pending from a tap.
func TestTapEndedResetNeverReshows(t *testing.T) {
	if !isLeaveWatchReset("ended") || isLeaveWatchReset("seeking") {
		t.Fatal("ended must end the video for good, seeking must not")
	}
	orig := TapReshowAfter
	TapReshowAfter = 20 * time.Millisecond
	t.Cleanup(func() { TapReshowAfter = orig })
	vs := newFakeVideoStreamer(t, false)
	tap, err := NewTap(vs)
	if err != nil {
		t.Fatal(err)
	}
	defer tap.Close()
	ws, _, err := dialTestWS(tap.URL())
	if err != nil {
		t.Fatal(err)
	}
	defer ws.close()
	_ = ws.sendBinary(tapInitFrame(854, 480, 1000, []byte("INIT1")))
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("SEG1"))))
	waitShow(t, vs, "vs-1")
	vs.stopStream("vs-1")
	tap.HandleState(addonapi.VideoStreamState{ID: "vs-1", State: addonapi.VideoStreamStateStopped, Reason: addonapi.VideoStreamReasonTap})
	_ = ws.sendBinary(tapResetFrame("ended"))
	time.Sleep(TapReshowAfter + 30*time.Millisecond)
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("AFTER-END"))))
	select {
	case id := <-vs.showCh:
		t.Fatalf("re-show after the video's end: %s", id)
	case <-time.After(100 * time.Millisecond):
	}
}

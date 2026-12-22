package addon

import (
	"log/slog"
	"time"
)

// Telling the page when the hardware picture is on screen, so Chromium stops decoding the video.
//
// While echod shows the stream, the page gives Chromium a 16x16 black stand-in for every segment
// instead of YouTube's real video (sound, buffering and the player's clock stay real), and puts the
// real segments back when the picture returns to the browser: a tap, a stop, an error. The tap
// sends the page tapTagHWOn when its stream starts showing and tapTagHWOff when it stops, read from
// the stream's state each time it may have changed (hwLoop), so the page always ends on the right
// one even when changes come close together.

// Frame tags sent by the add-on to page.js (binary WebSocket frames, one byte).
const (
	tapTagHWOn  byte = 0x10 // the hardware picture is showing: stand-ins for Chromium
	tapTagHWOff byte = 0x11 // the browser shows the video: real segments back
)

// tapHWRetry is how soon a failed on/off write is tried again.
const tapHWRetry = 250 * time.Millisecond

// kickHW wakes hwLoop to compare the stream's state with what the page was last told.
func (t *Tap) kickHW() {
	select {
	case t.hwKick <- struct{}{}:
	default:
	}
}

// hwLoop tells the page whether the hardware picture is showing, one write at a time and only on
// a change. A new page connection starts from off (the page starts with real segments).
func (t *Tap) hwLoop(done <-chan struct{}) {
	// told is the connection last told on and toldID the stream it was told for (nil: off). A new
	// stream is told on again even when no off came between, so the page stands in for its
	// segments too (it stops by itself on its own resets: seek, abort, leaving the video).
	var told *wsConn
	toldID := ""
	for {
		select {
		case <-done:
			return
		case <-t.hwKick:
		}
		t.mu.Lock()
		wc := t.ws
		id := t.streamID
		on := t.state == tapShowing && id != "" && !t.closed
		t.mu.Unlock()
		if wc == nil || wc.conn == nil { // none, or the placeholder held during an upgrade
			told, toldID = nil, ""
			continue
		}
		var tag byte
		switch {
		case on && (wc != told || id != toldID):
			tag = tapTagHWOn
		case !on && wc == told:
			tag = tapTagHWOff
		default:
			if wc != told {
				told, toldID = nil, "" // a fresh connection is off already
			}
			continue
		}
		if err := wc.writeControl(wsOpBinary, []byte{tag}); err != nil {
			// Try again shortly: an off left unsaid would keep the page on stand-ins. A dead
			// connection ends its reader, which clears t.ws, and the retry then stops.
			slog.Debug("tap: telling the page", "on", on, "err", err)
			time.AfterFunc(tapHWRetry, t.kickHW)
			continue
		}
		if on {
			told, toldID = wc, id
		} else {
			told, toldID = nil, ""
		}
		slog.Info("tap: page told", "hardware", on, "id", id)
	}
}

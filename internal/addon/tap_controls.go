package addon

import (
	"context"
	"encoding/binary"
	"log/slog"
	"math"
	"time"

	"github.com/HuskerMinion/techo5/echod/pkg/addonapi"
)

// TECHO5's own controls over the hardware picture. The stream is opened with Controls, so a tap on
// the picture brings up TECHO5's controls over it instead of ending the stream: play, pause and seek
// come back here as video.stream.command events and go to the page's player. Back and Home on the
// controls ("browse", "home") are the control strip's Back and Home (onLeave): YouTube leaves the
// video while the hardware picture is still up, leaving the watch page ends the stream (the page's
// reset), and TECHO5 hands the screen back on YouTube's list or home, with no black between.

// Frame tags from the add-on to page.js for the controls.
const (
	tapTagCmdPlay  byte = 0x12 // play
	tapTagCmdPause byte = 0x13 // pause
	tapTagCmdSeek  byte = 0x14 // 1 + float64BE(stream ms to move to)
)

// tapBrowseStop is how long after Back or Home on the controls the tap stops the stream itself when
// leaving the video has not ended it (TECHO5 waits addonapi.VideoStreamBrowseHandover).
var tapBrowseStop = 2500 * time.Millisecond

// HandleCommand carries out a video.stream.command from TECHO5 for the showing stream.
func (t *Tap) HandleCommand(cmd addonapi.VideoStreamCommand) {
	var frame []byte
	switch cmd.Action {
	case addonapi.VideoStreamCommandPlay:
		frame = []byte{tapTagCmdPlay}
	case addonapi.VideoStreamCommandPause:
		frame = []byte{tapTagCmdPause}
	case addonapi.VideoStreamCommandSeek:
		if cmd.PositionMS == nil || math.IsNaN(*cmd.PositionMS) || math.IsInf(*cmd.PositionMS, 0) || *cmd.PositionMS < 0 {
			return
		}
		frame = make([]byte, 9)
		frame[0] = tapTagCmdSeek
		binary.BigEndian.PutUint64(frame[1:], math.Float64bits(*cmd.PositionMS))
	case addonapi.VideoStreamCommandBrowse, addonapi.VideoStreamCommandHome:
	default:
		return
	}
	leave := cmd.Action == addonapi.VideoStreamCommandBrowse || cmd.Action == addonapi.VideoStreamCommandHome
	t.mu.Lock()
	wc := t.ws
	// The showing stream's, or, with none showing yet, the one the page last closed, whose place
	// TECHO5 keeps while a seek's restart is on its way (lastID): until the next one shows, the
	// controls on the screen are that place's.
	ours := cmd.ID != "" && !t.closed && (cmd.ID == t.streamID || (t.state != tapShowing && cmd.ID == t.lastID))
	onLeave := t.onLeave
	// Back, Home or another seek over the kept place while the seek's restart is open but not yet
	// showing: that stream is for a place being left, so it must never take the screen.
	seek := cmd.Action == addonapi.VideoStreamCommandSeek
	dropNext := ours && (leave || seek) && cmd.ID != t.streamID && t.streamID != ""
	if ours && (leave || seek) && cmd.ID != t.streamID {
		t.reopenGen++ // an open from what was kept, under way now, is for a place being left
	}
	if ours && leave {
		t.seekReopenUntil = time.Time{} // the video is being left: no stream from what was kept
		t.browseID = cmd.ID
		t.pauseCanceledReshow = false
		t.reshowPending = false
	}
	t.mu.Unlock()
	if dropNext {
		if seek {
			t.CloseStream("seeking") // what is kept stays for the place the seek goes to
		} else {
			t.CloseStream("leave_wait")
		}
	}
	slog.Info("tap: command", "id", cmd.ID, "action", cmd.Action, "ours", ours)
	if !ours {
		return
	}
	if leave {
		if onLeave != nil {
			go onLeave(cmd.Action)
		}
		id := cmd.ID
		time.AfterFunc(tapBrowseStop, func() { t.browseStop(id) })
		return
	}
	if wc == nil || wc.conn == nil {
		return
	}
	// One writer at a time, in the order they came: a seek then a play must not cross.
	t.mu.Lock()
	t.cmdQ = append(t.cmdQ, tapCmd{wc: wc, frame: frame})
	start := !t.cmdRunning
	t.cmdRunning = true
	t.mu.Unlock()
	if start {
		go t.sendCmds()
	}
}

// tapCmd is a command waiting to be written to the page.
type tapCmd struct {
	wc    *wsConn
	frame []byte
}

// sendCmds writes the queued commands to the page in order, until none are left.
func (t *Tap) sendCmds() {
	for {
		t.mu.Lock()
		if len(t.cmdQ) == 0 {
			t.cmdRunning = false
			t.mu.Unlock()
			return
		}
		c := t.cmdQ[0]
		t.cmdQ = t.cmdQ[1:]
		t.mu.Unlock()
		if err := c.wc.writeControl(wsOpBinary, c.frame); err != nil {
			slog.Info("tap: command not passed to the page", "tag", c.frame[0], "err", err)
		}
	}
}

// browseStop stops stream id, browsed tapBrowseStop ago, when it is still showing (leaving the video
// normally ends it first), so TECHO5 gives the browser its screen back. Another stream, or one
// browsed later, is left alone.
func (t *Tap) browseStop(id string) {
	t.mu.Lock()
	ours := id != "" && t.browseID == id && id == t.streamID && !t.closed
	if t.browseID == id {
		t.browseID = ""
	}
	t.mu.Unlock()
	if !ours {
		return
	}
	slog.Info("tap: still showing after back; stopping it", "id", id)
	ctx, cancel := context.WithTimeout(context.Background(), tapAPITimeout)
	defer cancel()
	if err := t.vs.VideoStreamControl(ctx, id, addonapi.VideoStreamActionStop); err != nil {
		slog.Info("tap: stopping the stream for the hand-back", "id", id, "err", err)
	}
}

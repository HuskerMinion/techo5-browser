package addon

import (
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/pkg/addonapi"
)

func detachedTapWithReshow() *Tap {
	return &Tap{
		now:           time.Now,
		state:         tapDetached,
		initBytes:     []byte("INIT"),
		reshowPending: true,
	}
}

// A pause cancels a pending re-show and the next play arms it again.
func TestTapPlayRearmsReshowAPauseCanceled(t *testing.T) {
	tap := detachedTapWithReshow()
	tap.handlePause()
	if tap.reshowPending {
		t.Fatal("pause should cancel the re-show")
	}
	tap.handlePlay()
	if !tap.reshowPending {
		t.Fatal("play should arm the re-show again")
	}
	// Only once: a second play with nothing canceled does nothing new.
	tap.reshowPending = false
	tap.handlePlay()
	if tap.reshowPending {
		t.Fatal("a play without a canceled re-show must not arm one")
	}
}

// A re-show canceled for another reason (the Back swipe) stays canceled through pause and play.
func TestTapPlayKeepsOtherCancels(t *testing.T) {
	tap := detachedTapWithReshow()
	tap.handlePause()
	tap.CancelReshow("edge back swipe")
	tap.handlePlay()
	if tap.reshowPending {
		t.Fatal("play must not undo a cancel that was not the pause's")
	}
}

// A play with no pending re-show before the pause (the first play of a video) arms nothing.
func TestTapPlayWithoutPendingDoesNothing(t *testing.T) {
	tap := detachedTapWithReshow()
	tap.reshowPending = false
	tap.handlePause()
	tap.handlePlay()
	if tap.reshowPending {
		t.Fatal("nothing was pending, nothing to re-arm")
	}
}

// Two pauses before the play (a repeated event) still let the play re-arm the re-show.
func TestTapPlayAfterTwoPauses(t *testing.T) {
	tap := detachedTapWithReshow()
	tap.handlePause()
	tap.handlePause()
	tap.handlePlay()
	if !tap.reshowPending {
		t.Fatal("play after two pauses should arm the re-show again")
	}
}

// A stop by a tap on this tap's stream calls the tap-ended hook (the browser shows its controls);
// another reason, or another stream, does not.
func TestTapEndedHookOnlyForOurTapStops(t *testing.T) {
	calls := make(chan struct{}, 4)
	tap := &Tap{now: time.Now, state: tapDetached, detachedID: "vs-1", initBytes: []byte("INIT")}
	tap.SetOnTapEnded(func() { calls <- struct{}{} })
	tap.HandleState(addonapi.VideoStreamState{ID: "vs-2", State: addonapi.VideoStreamStateStopped, Reason: addonapi.VideoStreamReasonTap})
	tap.HandleState(addonapi.VideoStreamState{ID: "vs-1", State: addonapi.VideoStreamStateStopped, Reason: "eof"})
	select {
	case <-calls:
		t.Fatal("hook called for another stream or reason")
	case <-time.After(50 * time.Millisecond):
	}
	tap.detachedID = "vs-1"
	tap.HandleState(addonapi.VideoStreamState{ID: "vs-1", State: addonapi.VideoStreamStateStopped, Reason: addonapi.VideoStreamReasonTap})
	select {
	case <-calls:
	case <-time.After(time.Second):
		t.Fatal("hook not called for our tap stop")
	}
}

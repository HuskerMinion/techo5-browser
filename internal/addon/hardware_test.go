package addon

import (
	"context"
	"errors"
	"testing"

	"github.com/HuskerMinion/techo5-browser/internal/cdp"
	"github.com/HuskerMinion/techo5/echod/pkg/addonapi"
)

// A DRM panel comes with a seat socket whether or not the device has a decoder: without one the page
// gets no tap, so it plays, seeks and buffers as in any browser.
func TestTapOnlyWithADecoder(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		tap  bool
	}{
		{"decoder, no lease yet", nil, true},
		{"no decoder", addonapi.Errorf(addonapi.CodeUnavailable, "hardware video decoding is not available on this device"), false},
		{"not agreed to", addonapi.Errorf(addonapi.CodeDenied, "no video.stream"), false},
		{"a TECHO5 without it", addonapi.Errorf(addonapi.CodeUnknownOp, "no op"), false},
		{"no answer in time", errors.New("timeout"), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			vs := newFakeVideoStreamer(t, false)
			vs.askErr = c.err
			url := make(chan string, 1)
			var app *App
			app = &App{
				Panel:       &drmFakePanel{lease: Lease{Kind: addonapi.PanelDRM, Width: 960, Height: 480, SeatSocket: "/run/seat.sock"}},
				VideoStream: vs, VideoTap: true,
				Run: func(ctx context.Context, _ Lease, _ string, _ func(*cdp.Conn)) error {
					url <- app.TapURL()
					<-ctx.Done()
					return nil
				},
			}
			t.Cleanup(app.Close)
			if err := app.Show(tctx(t), YouTubeURL); err != nil {
				t.Fatal(err)
			}
			if got := <-url != ""; got != c.tap {
				t.Errorf("tap = %v, want %v", got, c.tap)
			}
			if vs.asked != 1 {
				t.Errorf("asked %d times, want once", vs.asked)
			}
		})
	}
}

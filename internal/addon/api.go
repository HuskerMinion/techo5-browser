package addon

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/HuskerMinion/techo5/echod/pkg/addonapi"
)

// Commands, as addon.json declares them.
const (
	CmdYouTube = "youtube" // args: search (optional)
	CmdOpen    = "open"    // args: page (a saved page's name) or url
	CmdBack    = "back"
	CmdClose   = "close"
)

// Entities, as addon.json declares them.
const (
	EntityShowing = "showing" // binary_sensor: the browser holds the screen
	EntityPage    = "page"    // sensor: the page's title while it does
)

// Tile page buttons: "open_youtube", and "open_1" to "open_5" for the saved pages.
const (
	buttonYouTube = "open_youtube"
	buttonPage    = "open_"
)

// Service is the add-on on TECHO5's API: it answers commands, draws the tile page and keeps the
// entities, with App doing the work.
type Service struct {
	App *App

	mu    sync.Mutex
	pages []Page
	api   *addonapi.Client
}

// apiPanel is the Panel over the API.
type apiPanel struct{ s *Service }

func (p apiPanel) client() (*addonapi.Client, error) {
	p.s.mu.Lock()
	defer p.s.mu.Unlock()
	if p.s.api == nil {
		return nil, errors.New("TECHO5 is not connected")
	}
	return p.s.api, nil
}

func (p apiPanel) Take(ctx context.Context) (Lease, error) {
	c, err := p.client()
	if err != nil {
		return Lease{}, err
	}
	return c.PanelTake(ctx)
}

func (p apiPanel) Release(ctx context.Context) error {
	c, err := p.client()
	if err != nil {
		return err
	}
	return c.PanelRelease(ctx)
}

// Panel is the screen as TECHO5 lends it, for App.
func (s *Service) Panel() Panel { return apiPanel{s} }

// apiVideoStream is the hardware video stream API over TECHO5's add-on client.
type apiVideoStream struct{ s *Service }

func (v apiVideoStream) VideoStreamOpen(ctx context.Context, req addonapi.VideoStreamOpen) (addonapi.VideoStreamOpened, error) {
	c, err := apiPanel{v.s}.client()
	if err != nil {
		return addonapi.VideoStreamOpened{}, err
	}
	return c.VideoStreamOpen(ctx, req)
}

func (v apiVideoStream) VideoStreamControl(ctx context.Context, id, action string) error {
	c, err := apiPanel{v.s}.client()
	if err != nil {
		return err
	}
	return c.VideoStreamControl(ctx, id, action)
}

func (v apiVideoStream) VideoStreamClock(ctx context.Context, id string, clockMS, durationMS float64, paused bool, rate float64) error {
	c, err := apiPanel{v.s}.client()
	if err != nil {
		return err
	}
	return c.VideoStreamClockDuration(ctx, id, clockMS, durationMS, paused, rate)
}

func (v apiVideoStream) VideoStreamClose(ctx context.Context, id string) error {
	c, err := apiPanel{v.s}.client()
	if err != nil {
		return err
	}
	return c.VideoStreamClose(ctx, id)
}

// VideoStream is TECHO5's hardware video stream API, for App.
func (s *Service) VideoStream() VideoStreamer { return apiVideoStream{s} }

// Serve runs on one connection to TECHO5 until it ends: the tile page and the entities are set,
// then commands, taps and the panel's events are answered. The browser is closed when the connection
// goes (TECHO5 has taken the screen back by then).
func (s *Service) Serve(ctx context.Context, c *addonapi.Client) {
	s.mu.Lock()
	s.api = c
	s.pages = PagesFrom(c.Welcome().Settings)
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.api = nil
		s.mu.Unlock()
		s.App.Close()
	}()
	go func() {
		select {
		case <-ctx.Done():
			c.Close()
		case <-c.Done():
		}
	}()
	s.drawTile(ctx)
	s.Publish(s.App.Showing(), "")
	// Touches go to the page one at a time, off this loop: each waits on the page, and the panel's
	// state (the screen taken back) must never queue behind them.
	touches := make(chan PanelTouch, 64)
	defer close(touches)
	go func() {
		for t := range touches {
			tctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
			if err := s.App.Touch(tctx, t); err != nil && !errors.Is(err, ErrNotShowing) {
				slog.Debug("browser: a touch was not passed on", "err", err)
			}
			cancel()
		}
	}()
	for ev := range c.Events() {
		switch ev.Event {
		case addonapi.EventCommand:
			var ce addonapi.CommandEvent
			if ev.Decode(&ce) == nil {
				go s.answer(c, ce)
			}
		case addonapi.EventTouch:
			var te addonapi.TouchEvent
			if ev.Decode(&te) == nil {
				go s.tapped(ctx, te.ID)
			}
		case addonapi.EventSettings:
			var v addonapi.Values
			if ev.Decode(&v) == nil {
				s.mu.Lock()
				s.pages = PagesFrom(v.Values)
				s.mu.Unlock()
				s.drawTile(ctx)
			}
		case addonapi.EventPanelState:
			var st PanelState
			if ev.Decode(&st) == nil && !st.Active {
				// TECHO5 took the screen back (a swipe, the buttons, the wake word, an alarm): the
				// browser stops at once, then the panel is given back.
				slog.Info("browser: the screen was taken back", "reason", st.Reason)
				go s.App.Close()
			}
		case addonapi.EventPanelTouch:
			var t PanelTouch
			if ev.Decode(&t) == nil {
				select {
				case touches <- t:
				default:
					// The page is behind: a move is dropped; a finger down or up takes the oldest
					// queued touch's place, so this loop never waits.
					if t.Phase != addonapi.PanelTouchMove {
						select {
						case <-touches:
						default:
						}
						select {
						case touches <- t:
						default:
						}
					}
				}
			}
		case addonapi.EventPanelInput:
			// Keyboards and mice TECHO5 lends come and go: vinput starts again with the new list.
			var in addonapi.PanelInputs
			if ev.Decode(&in) == nil {
				logInputs("browser: keyboards changed", in.Inputs)
				s.App.SetInputs(in.Inputs)
			}
		case addonapi.EventPanelKey:
			var k PanelKey
			if ev.Decode(&k) == nil && k.Key == addonapi.PanelKeyBack {
				go func() {
					bctx, cancel := context.WithTimeout(ctx, 2*time.Second)
					defer cancel()
					s.App.Back(bctx)
				}()
			}
		case addonapi.EventVideoStreamCommand, addonapi.EventVideoStreamState:
			routeVideoEvent(ev, s.App.VideoStreamCommand, s.App.VideoStreamState)
		}
	}
}

// Publish sets the entities.
func (s *Service) Publish(showing bool, title string) {
	s.mu.Lock()
	c := s.api
	s.mu.Unlock()
	if c == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if !showing {
		title = ""
	}
	if len([]rune(title)) > 200 {
		title = string([]rune(title)[:200])
	}
	if err := c.SetEntity(ctx, EntityShowing, showing); err != nil {
		slog.Debug("browser: entity", "id", EntityShowing, "err", err)
	}
	if err := c.SetEntity(ctx, EntityPage, title); err != nil {
		slog.Debug("browser: entity", "id", EntityPage, "err", err)
	}
}

// drawTile sets the add-on's page under the Add-ons tab: a button for YouTube and one per saved page.
func (s *Service) drawTile(ctx context.Context) {
	s.mu.Lock()
	c, pages := s.api, s.pages
	s.mu.Unlock()
	if c == nil {
		return
	}
	buttons := []addonapi.Block{addonapi.Button(buttonYouTube, "YouTube", "mdi:youtube")}
	for i, p := range pages {
		buttons = append(buttons, addonapi.Button(buttonPage+strconv.Itoa(i+1), p.Name, "mdi:web"))
	}
	words := "Open on this screen. Swipe down from the top edge to come back."
	if len(pages) == 0 {
		words += " Pages of your own can be added in the add-on's settings."
	}
	sctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := c.SetScene(sctx, addonapi.OnPage, addonapi.Column(append([]addonapi.Block{addonapi.Text(words)}, buttons...)...)); err != nil {
		slog.Warn("browser: the tile page was not taken", "err", err)
	}
}

// tapped opens what a tile page button names.
func (s *Service) tapped(ctx context.Context, id string) {
	u := ""
	switch {
	case id == buttonYouTube:
		u = YouTubeURL
	case strings.HasPrefix(id, buttonPage):
		i, err := strconv.Atoi(strings.TrimPrefix(id, buttonPage))
		s.mu.Lock()
		if err == nil && i >= 1 && i <= len(s.pages) {
			u = s.pages[i-1].URL
		}
		s.mu.Unlock()
	}
	if u == "" {
		return
	}
	sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := s.App.Show(sctx, u); err != nil {
		slog.Warn("browser: could not open", "err", err)
	}
}

// answer carries out a command and answers it with words for Home Assistant to say.
func (s *Service) answer(c *addonapi.Client, ce addonapi.CommandEvent) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ok, text := s.Command(ctx, ce.Command, ce.Args)
	if ce.Call == 0 {
		return // a button in Home Assistant: nothing waits for words
	}
	rctx, rcancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer rcancel()
	if err := c.ReplyCommand(rctx, ce.Call, ok, text); err != nil {
		slog.Debug("browser: a command's answer was not taken", "err", err)
	}
}

// Command carries out one command: whether it worked, and what to say.
func (s *Service) Command(ctx context.Context, name string, args map[string]any) (bool, string) {
	str := func(k string) string { v, _ := args[k].(string); return strings.TrimSpace(v) }
	switch name {
	case CmdYouTube:
		q := str("search")
		if err := s.show(ctx, YouTubeSearch(q)); err != nil {
			return false, couldNot(err)
		}
		if q != "" {
			return true, "Searching YouTube for " + q + "."
		}
		return true, "Opening YouTube."
	case CmdOpen:
		var target Page
		if name := str("page"); name != "" {
			s.mu.Lock()
			p, found := Find(s.pages, name)
			s.mu.Unlock()
			if !found {
				return false, "There's no saved page called " + name + "."
			}
			target = p
		} else if u := str("url"); WebAddress(u) {
			target = Page{Name: "the page", URL: u}
		} else {
			return false, "Which page? Say its name as it's saved in the add-on."
		}
		if err := s.show(ctx, target.URL); err != nil {
			return false, couldNot(err)
		}
		return true, "Opening " + target.Name + "."
	case CmdBack:
		if err := s.App.Back(ctx); err != nil {
			return false, couldNot(err)
		}
		return true, ""
	case CmdClose:
		if !s.App.Showing() {
			return true, "The browser isn't open."
		}
		s.App.Close()
		return true, "Closed."
	}
	return false, "I don't know that one."
}

// Voice turns: a command said to the device reaches the add-on while the device's own voice turn
// (thinking, then speaking the answer) still has the screen, and TECHO5 refuses the panel until it
// ends. The command is answered at once, so the answer can be spoken, and the screen is taken when
// the turn is over, trying every VoiceRetry for up to VoiceWait.
var (
	VoiceRetry = 300 * time.Millisecond
	VoiceWait  = 8 * time.Second
)

// show opens u for a command: at once, or after the device's voice turn (see VoiceRetry).
func (s *Service) show(ctx context.Context, u string) error {
	err := s.App.Show(ctx, u)
	if !voiceBusy(err) {
		return err
	}
	go func() {
		deadline := time.Now().Add(VoiceWait)
		for time.Now().Before(deadline) {
			time.Sleep(VoiceRetry)
			sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			err = s.App.Show(sctx, u)
			cancel()
			if !voiceBusy(err) {
				if err != nil {
					slog.Warn("browser: could not open after the voice turn", "err", err)
				}
				return
			}
		}
		slog.Warn("browser: the voice turn kept the screen", "err", err)
	}()
	return nil
}

// voiceBusy says whether TECHO5 refused the panel because its voice turn has the screen.
func voiceBusy(err error) bool {
	var ae *addonapi.Error
	return errors.As(err, &ae) && ae.Code == addonapi.CodeBusy && strings.Contains(ae.Message, "("+addonapi.PanelReasonVoice+")")
}

func couldNot(err error) string {
	if errors.Is(err, ErrNotShowing) {
		return "The browser isn't open."
	}
	var ae *addonapi.Error
	if errors.As(err, &ae) && (ae.Code == addonapi.CodeDenied || ae.Code == addonapi.CodeBusy || ae.Code == addonapi.CodeRateLimited) {
		return "The screen isn't free right now."
	}
	slog.Warn("browser: command failed", "err", err)
	return "The browser couldn't do that."
}

// logInputs logs the input devices TECHO5 lends: their names and kinds, not their paths.
func logInputs(msg string, in []addonapi.PanelInput) {
	names := make([]string, 0, len(in))
	for _, i := range in {
		names = append(names, i.Name+" ("+i.Kind+")")
	}
	slog.Info(msg, "count", len(in), "devices", names)
}

// routeVideoEvent hands a video.stream.command event to command and a video.stream.state event to
// state; anything else, or one that does not decode, to neither.
func routeVideoEvent(ev addonapi.Event, command func(addonapi.VideoStreamCommand), state func(addonapi.VideoStreamState)) {
	if cmd, ok := addonapi.VideoStreamCommandOf(ev); ok {
		command(cmd)
		return
	}
	if st, ok := addonapi.VideoStreamStateOf(ev); ok {
		state(st)
	}
}

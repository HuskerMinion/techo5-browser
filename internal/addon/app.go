// Package addon is the browser as a TECHO5 add-on: commands from Home Assistant and voice (open a
// page, YouTube, back, close), its tile page, and the screen it takes from TECHO5 and gives back.
package addon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/HuskerMinion/techo5-browser/internal/cdp"
	"github.com/HuskerMinion/techo5/echod/pkg/addonapi"
)

// Panel is TECHO5's screen: taken for the browser and given back.
type Panel interface {
	Take(ctx context.Context) (Lease, error)
	Release(ctx context.Context) error
}

// Runner runs the browser on the leased screen, opening url, until ctx ends or it gives up; it hands
// onControl each control connection (one per browser start).
type Runner func(ctx context.Context, lease Lease, url string, onControl func(*cdp.Conn)) error

// App shows pages in the browser, starting it on the first and stopping it on Close.
type App struct {
	Panel Panel
	Run   Runner
	// OnChange is told when the browser starts or stops showing, and the page's title as it changes.
	OnChange func(showing bool, title string)
	// PageWait is how long a command waits for a starting browser's page; 30 seconds if zero.
	PageWait time.Duration
	// Inputs starts vinput on lent devices' paths in the running session and returns its standard
	// input (closing it ends vinput); lent keyboards and mice are not used if nil.
	Inputs func(paths []string) (io.WriteCloser, error)
	// VideoStream is TECHO5's hardware video stream API, used when VideoTap is enabled on a DRM
	// panel lease with a seat socket.
	VideoStream VideoStreamer
	// VideoTap enables the Stage 1 YouTube H.264 MSE tap on DRM panel leases.
	VideoTap bool

	mu           sync.Mutex
	hardware     bool // TECHO5 plays an add-on's video on hardware here (hasHardwareVideo), as asked before this run's lease
	running      bool
	stop         context.CancelFunc
	ended        chan struct{}
	page         *cdp.Page
	ready        chan struct{} // closed when page is set, for each browser start
	homeURL      string        // the URL passed to Show when this browser run started
	down         bool          // a finger is on the screen
	edge         bool          // and it went down at the left edge (the Back gesture, see EdgeZone)
	from         PanelTouch    // where it went down
	tv           bool          // and the page was YouTube's TV app (see SwipeStep)
	anchor       PanelTouch    // the point the next arrow key is measured from: where it went down, moved on by SwipeStep for each key
	swiped       bool          // and it has moved beyond TapSlop
	stripVisible bool          // whether the on-screen control strip is currently shown
	stripBtn     stripButton   // the strip button the active touch went down on, if any
	stripTimer   *time.Timer   // hides the strip StripHideAfter after the last touch ends
	navGen       uint64        // bumped by every Back and Home: a pending second Back fires only if unchanged
	stripGen     uint64        // incremented on strip state changes to ignore stale timer callbacks
	drawing      bool          // a strip draw is under way (drawStrip)
	drawAgain    bool          // and the state changed since it read it: draw once more
	stripX       int           // the strip's top-left corner in page pixels (stripOrigin), for this lease
	stripY       int
	finger       int            // the ID of the finger that is down: others are ignored until it lifts
	touchAt      time.Time      // when that finger was last heard from (a lost "up" must not leave touch dead)
	inputs       []string       // the lent input devices' paths (inputs.go)
	vin          io.WriteCloser // vinput's input, while it runs
	tap          *Tap           // active loopback MSE tap for the current DRM run, if enabled
}

// tapLogBinding is the CDP Runtime.addBinding callback name used by page.js on YouTube to report
// CSP/WS blocks into the add-on's log even when the loopback WebSocket cannot connect.
const (
	tapLogBinding     = "__techo5TapLog"
	tapLogMaxBytes    = 256
	tapLogBurst       = 4
	tapLogRefillEvery = time.Minute
)

// tapVideoPlayingJS reports whether any <video> on the page is actively playing (not paused or
// ended). Used before automatically re-opening hardware video after a tap.
const tapVideoPlayingJS = `(function(){var vs=document.querySelectorAll("video");for(var i=0;i<vs.length;i++){if(!vs[i].paused&&!vs[i].ended)return true;}return false;})()`

// ErrNotShowing is returned for what needs the browser on the screen.
var ErrNotShowing = errors.New("the browser is not open")

// Showing says whether the browser holds the screen.
func (a *App) Showing() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.running
}

// Show opens u: in the browser already on the screen, or by taking the screen and starting it. Call
// it at once on a command or a tap: TECHO5 gives the screen only right after one.
func (a *App) Show(ctx context.Context, u string) error {
	a.mu.Lock()
	if !a.running {
		a.hardware = a.hasHardwareVideo(ctx)
		lease, err := a.Panel.Take(ctx)
		if err != nil {
			a.mu.Unlock()
			return err
		}
		runCtx, stop := context.WithCancel(context.Background())
		a.running, a.stop, a.ended, a.page, a.ready = true, stop, make(chan struct{}), nil, make(chan struct{})
		a.homeURL = u
		a.resetStripLocked()
		a.stripX, a.stripY = stripOrigin(lease.Width, lease.Height)
		a.inputs = inputPaths(lease.Inputs)
		ended := a.ended
		a.mu.Unlock()
		a.changed(true, "")
		go a.run(runCtx, lease, u, ended)
		return nil
	}
	page, ready := a.page, a.ready
	a.mu.Unlock()
	if page == nil {
		wait := a.PageWait
		if wait == 0 {
			wait = 30 * time.Second
		}
		select {
		case <-ready:
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
			return errors.New("the browser did not start in time")
		}
		a.mu.Lock()
		page = a.page
		a.mu.Unlock()
		if page == nil {
			return ErrNotShowing
		}
	}
	if !isYouTubeWatchURL(u) {
		a.closeTapStream("navigate")
	} else {
		a.cancelTapReshow("navigate")
	}
	return page.Navigate(ctx, u)
}

// hasHardwareVideo asks TECHO5, before the screen is taken, whether this device plays an add-on's video
// on a hardware decoder. Every DRM panel comes with a seat socket, decoder or not, and without one the
// tap would only cost: each seek would download the video again. With no lease held, video.stream.open
// opens nothing: it answers unavailable where there is no decoder, and busy (no lease) where there is.
func (a *App) hasHardwareVideo(ctx context.Context) bool {
	if !a.VideoTap || a.VideoStream == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	opened, err := a.VideoStream.VideoStreamOpen(ctx, addonapi.VideoStreamOpen{
		Codec: "h264", Container: "fmp4", Width: addonapi.VideoStreamMinWidth, Height: addonapi.VideoStreamMinHeight, FPS: 30,
	})
	if err == nil {
		// The last lease was still ending: a stream did open, so there is a decoder.
		if err := a.VideoStream.VideoStreamClose(ctx, opened.ID); err != nil {
			slog.Warn("tap: closing the stream opened to ask for a decoder", "err", err)
		}
		return true
	}
	var ae *addonapi.Error
	if errors.As(err, &ae) {
		switch ae.Code {
		case addonapi.CodeUnavailable, addonapi.CodeDenied, addonapi.CodeUnknownOp:
			slog.Info("browser: no hardware video here, the browser plays it", "reason", ae.Message)
			return false
		}
	}
	return true
}

// TapURL returns the active loopback WebSocket tap URL for the current browser run, or "".
func (a *App) TapURL() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.tap == nil {
		return ""
	}
	return a.tap.URL()
}

// VideoStreamState delivers a video.stream.state event from TECHO5 to the active tap, if any.
func (a *App) VideoStreamState(st addonapi.VideoStreamState) {
	a.mu.Lock()
	tap := a.tap
	a.mu.Unlock()
	if tap != nil {
		tap.HandleState(st)
	}
}

// VideoStreamCommand delivers a video.stream.command event (TECHO5's controls over the hardware
// picture) to the active tap, if any.
func (a *App) VideoStreamCommand(cmd addonapi.VideoStreamCommand) {
	a.mu.Lock()
	tap := a.tap
	a.mu.Unlock()
	if tap != nil {
		tap.HandleCommand(cmd)
	}
}

func (a *App) closeTapStream(reason string) {
	a.mu.Lock()
	tap := a.tap
	a.mu.Unlock()
	if tap != nil {
		tap.CloseStream(reason)
	}
}

func (a *App) noteTapTouch() {
	a.mu.Lock()
	tap := a.tap
	a.mu.Unlock()
	if tap != nil {
		tap.NoteTouch()
	}
}

func (a *App) cancelTapReshow(reason string) {
	a.mu.Lock()
	tap := a.tap
	a.mu.Unlock()
	if tap != nil {
		tap.CancelReshow(reason)
	}
}

// showStripAfterTap brings the control strip up for its full StripHideAfter when a tap ended
// hardware video: echod took that touch, so it never reached Touch, and the first tap should still
// give the controls (Back) as a tap on the page does.
func (a *App) showStripAfterTap() {
	a.mu.Lock()
	if !a.running || a.page == nil {
		a.mu.Unlock()
		return
	}
	a.cancelStripTimerLocked()
	a.stripVisible = true
	if !a.down {
		a.armStripHideLocked()
	}
	a.mu.Unlock()
	a.drawStrip()
}

func (a *App) canReshowTap() bool {
	p, err := a.current()
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	cur, err := p.Current(ctx)
	if err != nil || !isYouTubeWatchURL(cur.URL) {
		return false
	}
	playing, err := p.EvalBool(ctx, tapVideoPlayingJS)
	if err != nil {
		return false
	}
	return playing
}

func (a *App) hasTap() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.tap != nil
}

// tapLogBinder serializes Runtime.addBinding and Runtime.removeBinding calls for one CDP page
// using a single desired-state worker (like drawStrip), so rapid redirects between YouTube and
// non-YouTube pages cannot apply bind and unbind out of order.
type tapLogBinder struct {
	mu      sync.Mutex
	want    bool
	running bool
	dirty   bool
}

func (b *tapLogBinder) set(ctx context.Context, p *cdp.Page, want bool) {
	b.mu.Lock()
	b.want = want
	b.dirty = true
	if b.running {
		b.mu.Unlock()
		return
	}
	b.running = true
	b.mu.Unlock()
	go func() {
		for {
			b.mu.Lock()
			if !b.dirty || ctx.Err() != nil {
				b.running = false
				b.mu.Unlock()
				return
			}
			b.dirty = false
			bind := b.want
			b.mu.Unlock()
			bctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			if bind {
				if err := p.AddBinding(bctx, tapLogBinding); err != nil {
					slog.Debug("tap: could not add page log binding", "err", err)
				}
			} else {
				if err := p.RemoveBinding(bctx, tapLogBinding); err != nil {
					slog.Debug("tap: could not remove page log binding", "err", err)
				}
			}
			cancel()
		}
	}()
}

func (a *App) run(ctx context.Context, lease Lease, u string, ended chan struct{}) {
	var tap *Tap
	a.mu.Lock()
	hardware := a.hardware
	a.mu.Unlock()
	if hardware && lease.Kind == addonapi.PanelDRM && lease.SeatSocket != "" {
		var err error
		tap, err = NewTap(a.VideoStream)
		if err != nil {
			slog.Warn("tap: disabled for this session", "err", err)
		} else {
			tap.SetCanReshow(a.canReshowTap)
			tap.SetOnTapEnded(a.showStripAfterTap)
			tap.SetOnLeave(func(action string) { a.controlsLeave(ctx, action) })
			a.mu.Lock()
			a.tap = tap
			a.mu.Unlock()
		}
	}
	err := a.Run(ctx, lease, u, a.control)
	if err != nil && ctx.Err() == nil {
		slog.Error("browser: ended", "err", err)
	}
	if tap != nil {
		a.mu.Lock()
		if a.tap == tap {
			a.tap = nil
		}
		a.mu.Unlock()
		tap.Close()
	}
	// The panel is given back before running is cleared, under the lock, so a Show meanwhile waits
	// and takes it afresh: TECHO5's release is the add-on's, and would end a lease taken before it.
	a.mu.Lock()
	a.page = nil
	a.homeURL = ""
	a.resetStripLocked()
	a.down, a.edge = false, false
	a.closeInputsLocked()
	a.inputs = nil
	rctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	if err := a.Panel.Release(rctx); err != nil {
		slog.Debug("browser: panel.release", "err", err)
	}
	cancel()
	a.running, a.stop = false, nil
	a.changed(false, "") // before a Show can start the next one, so the two never cross
	a.mu.Unlock()
	close(ended)
}

// control takes a new browser start's control connection: the page to drive, and its title as it
// changes.
func (a *App) control(c *cdp.Conn) {
	// Before anything waiting on ready can send the page to YouTube, so the page's first tap
	// WebSocket already has the permission and Chromium never shows its prompt.
	if a.hasTap() {
		// control runs in the supervisor's start path: wait for the grant only briefly so a Stop
		// is never held up; a grant that lands later is picked up by the page's 5 s socket retry.
		done := make(chan struct{})
		go func() { grantTapLoopback(c); close(done) }()
		select {
		case <-done:
		case <-c.Done():
		case <-time.After(tapGrantHold):
			slog.Info("tap: permission grant still pending, carrying on")
		}
	}
	p := cdp.NewPage(c)
	a.mu.Lock()
	a.page = p
	a.resetStripLocked()
	a.down, a.edge = false, false
	select {
	case <-a.ready:
		a.ready = make(chan struct{}) // a restart: a fresh one, closed below
	default:
	}
	close(a.ready)
	a.startInputsLocked() // Chromium answers: cage is up
	a.mu.Unlock()
	go a.follow(c, p)
}

// follow reports the page's title as it changes, closes any active video tap stream on navigation
// away from a watch page, and forwards page tap log bindings, until the browser goes.
func (a *App) follow(c *cdp.Conn, p *cdp.Page) {
	// No time limit: on a slow first start Chromium can take a while to answer; the call ends when
	// the browser goes.
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-c.Done(); cancel() }()
	err := c.Call(ctx, "", "Target.setDiscoverTargets", map[string]any{"discover": true}, nil)
	if err != nil {
		cancel()
		return
	}
	last, lastURL, lastFullURL := "", "", ""
	bound := false
	var logBinder tapLogBinder
	tapLogLimit := newLogRateLimiter(tapLogBurst, tapLogRefillEvery)
	for ev := range c.Events() {
		if ev.Method == "Runtime.bindingCalled" {
			if !bound {
				continue
			}
			var b struct {
				Name    string `json:"name"`
				Payload string `json:"payload"`
			}
			if json.Unmarshal(ev.Params, &b) == nil && b.Name == tapLogBinding {
				if ok, suppressed := tapLogLimit.allow(time.Now()); ok {
					msg := sanitizeTapLog(b.Payload)
					if suppressed > 0 {
						slog.Warn("tap: page", "msg", msg, "suppressed", suppressed)
					} else {
						slog.Warn("tap: page", "msg", msg)
					}
				}
			}
			continue
		}
		if ev.Method != "Target.targetInfoChanged" && ev.Method != "Target.targetCreated" {
			continue
		}
		var info struct {
			TargetInfo cdp.Target `json:"targetInfo"`
		}
		if json.Unmarshal(ev.Params, &info) != nil || info.TargetInfo.Type != "page" {
			continue
		}
		full := info.TargetInfo.URL
		if full != "" && full != lastFullURL {
			if lastFullURL != "" && !isYouTubeWatchURL(full) {
				go a.closeTapStream("left watch page")
			}
			lastFullURL = full
		}
		// The address without its #fragment: YouTube's TV app moves between its screens by the
		// fragment alone, in the same document, where the strip stays (so Back can be tapped again).
		u, _, _ := strings.Cut(full, "#")
		docChanged := u != "" && u != lastURL
		if docChanged {
			// A link, a redirect or the Back swipe may have loaded a new document, which takes the
			// drawn strip with it: its corner must not go on catching taps as if it were there.
			if lastURL != "" {
				a.forgetStrip()
			}
			lastURL = u
		}
		if a.hasTap() && full != "" {
			if isYouTubeURL(full) {
				if !bound || docChanged {
					bound = true
					logBinder.set(ctx, p, true)
				}
			} else if bound {
				bound = false
				logBinder.set(ctx, p, false)
			}
		}
		if info.TargetInfo.Title == last {
			continue
		}
		last = info.TargetInfo.Title
		if a.Showing() {
			a.changed(true, last)
		}
	}
}

// tapLoopbackOrigins are the YouTube page origins whose script opens the tap's loopback WebSocket.
var tapLoopbackOrigins = []string{"https://www.youtube.com", "https://m.youtube.com", "https://youtube.com"}

// tapGrantWait bounds all of grantTapLoopback's calls together: generous for a slow first start,
// short enough not to hold the browser start for long if Chromium never answers.
const tapGrantWait = 10 * time.Second

// tapGrantHold is how long the browser start waits for the grant before carrying on.
const tapGrantHold = 3 * time.Second

// grantTapLoopback grants Chromium's loopback-network permission (Local Network Access) to the
// YouTube origins only, for this browser session. Without it Chromium asks with a permission box
// that cage's kiosk window cannot be tapped through, and holds the tap's WebSocket until it is
// answered: no video ever reaches the tap. Other sites keep Chromium's normal checks. Scope: it
// lets these origins' scripts reach any service on 127.0.0.1, not only the token-checked tap. On
// the Show 5 2nd gen (checked 2026-12-14) those were one add-on's loopback port plus services that
// listen on all interfaces anyway (SSH, the ESPHome API, TECHO5's own pages, add-on pages).
func grantTapLoopback(c *cdp.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), tapGrantWait)
	defer cancel()
	go func() {
		select {
		case <-c.Done():
			cancel()
		case <-ctx.Done():
		}
	}()
	for _, origin := range tapLoopbackOrigins {
		err := c.Call(ctx, "", "Browser.setPermission", map[string]any{
			"permission": map[string]any{"name": "loopback-network"},
			"setting":    "granted",
			"origin":     origin,
		}, nil)
		if err != nil {
			// Older protocol shape: the PermissionType enum name.
			err2 := c.Call(ctx, "", "Browser.grantPermissions", map[string]any{
				"permissions": []string{"loopbackNetwork"},
				"origin":      origin,
			}, nil)
			if err2 != nil {
				slog.Warn("tap: could not allow YouTube to reach the tap", "origin", origin, "err", err, "fallback_err", err2)
				continue
			}
		}
		slog.Info("tap: YouTube allowed to reach the tap", "origin", origin)
	}
}

// isYouTubeURL reports whether u is an http(s) URL on a YouTube host.
func isYouTubeURL(u string) bool {
	pu, err := url.Parse(u)
	if err != nil || (pu.Scheme != "http" && pu.Scheme != "https") {
		return false
	}
	return isYouTubeHost(pu.Hostname())
}

// sanitizeTapLog caps a page-supplied diagnostic message to tapLogMaxBytes and replaces control
// characters so flash logs stay bounded and single-line.
func sanitizeTapLog(s string) string {
	var b strings.Builder
	b.Grow(min(len(s), tapLogMaxBytes))
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			r = ' '
		}
		n := len(string(r))
		if b.Len()+n > tapLogMaxBytes {
			break
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

// isYouTubeWatchURL reports whether u is a YouTube watch/shorts/live page (including YouTube TV's
// #/watch fragment routes).
func isYouTubeWatchURL(u string) bool {
	pu, err := url.Parse(u)
	if err != nil {
		return false
	}
	if !isYouTubeHost(pu.Hostname()) {
		return false
	}
	if pu.Path == "/watch" || strings.HasPrefix(pu.Path, "/watch/") ||
		strings.HasPrefix(pu.Path, "/shorts/") || strings.HasPrefix(pu.Path, "/live/") {
		return true
	}
	if pu.Path == "/tv" || strings.HasPrefix(pu.Path, "/tv/") {
		frag := strings.TrimPrefix(strings.ToLower(pu.Fragment), "/")
		return frag == "watch" || strings.HasPrefix(frag, "watch?") || strings.HasPrefix(frag, "watch/")
	}
	return false
}

func (a *App) changed(showing bool, title string) {
	if a.OnChange != nil {
		a.OnChange(showing, title)
	}
}

// Close stops the browser and gives the screen back, waiting until both are done.
func (a *App) Close() {
	a.mu.Lock()
	stop, ended := a.stop, a.ended
	a.resetStripLocked() // the page goes with the browser: nothing to fade
	a.mu.Unlock()
	if stop == nil {
		return
	}
	stop()
	<-ended
}

// current is the page to drive, or ErrNotShowing.
func (a *App) current() (*cdp.Page, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.running || a.page == nil {
		return nil, ErrNotShowing
	}
	return a.page, nil
}

// Back goes one step back in the page.
func (a *App) Back(ctx context.Context) error {
	_, err := a.back(ctx)
	return err
}

// back is Back, also returning the navigation generation this Back set.
func (a *App) back(ctx context.Context) (uint64, error) {
	a.cancelTapReshow("back")
	a.mu.Lock()
	a.navGen++
	gen := a.navGen
	a.mu.Unlock()
	p, err := a.current()
	if err != nil {
		return gen, err
	}
	return gen, p.Back(ctx)
}

// The Back gesture: a swipe right from the screen's left edge, as the Shows have no Back key. A touch
// that starts within EdgeZone pixels of the left edge (48 px so it is easy to catch next to the
// bezel) is held back from the page until it is either that swipe (EdgeSwipe pixels to the right,
// more across than down) or lets go elsewhere, when the page gets it as the tap it was.
const (
	EdgeZone  = 48
	EdgeSwipe = 72
	// TapSlop is how far a held edge touch, YouTube TV tap, or control-strip touch may move and
	// still count as a tap; one that moved further is dropped.
	TapSlop = 24
)

// SwipeStep is how far a finger moves on YouTube's TV app for each arrow key it presses. That app is
// made for a TV remote: it moves between rows and tiles only with the arrow keys and ignores a drag,
// so a swipe there becomes arrow keys, as a scroll would move: up a step is Down, left a step is Right.
// A touch that stays within TapSlop is passed on as the tap it was.
const SwipeStep = 80

// staleTouch is how long a finger that is down may go unheard before another finger's down is taken as
// a new touch: an "up" that never came must not leave the screen dead.
const staleTouch = time.Second

// maxKeys bounds the arrow keys one touch event can press, for a jump in the reported position.
const maxKeys = 8

// Touch passes a touch from TECHO5 to the page, or acts on the on-screen control strip (see
// strip.go), or makes it Back (see EdgeZone), or arrow keys on YouTube's TV app (see SwipeStep).
// A move or an up with no finger down is dropped.
func (a *App) Touch(ctx context.Context, t PanelTouch) error {
	p, err := a.current()
	if err != nil {
		return err
	}
	a.noteTapTouch()
	if t.Phase == "down" {
		a.mu.Lock()
		if a.down && t.ID != a.finger && time.Since(a.touchAt) < staleTouch {
			// A second finger: the page and the gestures follow one touch at a time, so it is ignored
			// rather than left half-sent (a touchStart with no end) or taken for the first one's.
			a.mu.Unlock()
			return nil
		}
		// Claimed here, before the lock is let go for the page's address, so two downs at once cannot
		// both start a touch. (The same finger down again, or one after a lost "up", starts afresh.)
		a.down, a.finger, a.touchAt = true, t.ID, time.Now()
		if a.stripVisible {
			if btn := stripHit(a.stripX, a.stripY, t.X, t.Y); btn != stripNone {
				// Strip hits take priority over the edge gesture and YouTube TV swipes.
				a.cancelStripTimerLocked()
				a.down = true
				a.stripBtn = btn
				a.edge = false
				a.from = t
				a.tv, a.anchor, a.swiped = false, t, false
				a.mu.Unlock()
				return nil
			}
		}
		a.mu.Unlock()

		tv := false
		if cur, err := p.Current(ctx); err == nil {
			tv = cdp.IsYouTubeTV(cur.URL)
		}

		a.mu.Lock()
		if !a.running || a.page != p {
			a.down = false
			a.mu.Unlock()
			return ErrNotShowing
		}
		if !a.stripVisible {
			if btn := stripHit(a.stripX, a.stripY, t.X, t.Y); btn != stripNone {
				// The strip was hidden: this tap brings it up and is not a press (the next one is).
				slog.Info("browser: tap on the hidden strip brings it up", "button", btn)
			}
		}
		a.cancelStripTimerLocked()
		a.stripVisible = true
		a.down = true
		a.stripBtn = stripNone
		a.edge = t.X < EdgeZone
		a.from = t
		a.tv, a.anchor, a.swiped = tv, t, false
		edge := a.edge
		a.mu.Unlock()

		a.drawStrip() // in the background: the touch never waits on the page
		if edge || tv {
			return nil // held until it is a swipe or lets go
		}
		return p.Touch(ctx, t.Phase, float64(t.X), float64(t.Y))
	}

	a.mu.Lock()
	if !a.down || t.ID != a.finger {
		a.mu.Unlock()
		return nil
	}
	a.touchAt = time.Now()
	if a.stripBtn != stripNone && (abs(t.X-a.from.X) > TapSlop || abs(t.Y-a.from.Y) > TapSlop) {
		a.swiped = true // left the button: no press, even if it comes back before lifting
	}
	btn, edge, from, home, moved := a.stripBtn, a.edge, a.from, a.homeURL, a.swiped
	if t.Phase == "up" || t.Phase == "cancel" {
		a.down, a.edge, a.stripBtn = false, false, stripNone
		if a.stripVisible {
			a.armStripHideLocked()
		}
	}
	if btn != stripNone {
		a.mu.Unlock()
		if t.Phase == "up" && moved {
			slog.Info("browser: strip press dropped, the finger moved off", "button", btn)
		}
		if t.Phase != "up" || moved {
			return nil
		}
		return a.stripAct(ctx, p, btn, home)
	}
	if !edge && a.tv {
		return a.swipe(ctx, p, t) // unlocks a.mu
	}
	a.mu.Unlock()
	if !edge {
		return p.Touch(ctx, t.Phase, float64(t.X), float64(t.Y))
	}
	if t.Phase != "up" {
		return nil // held until it is a swipe or lets go, or dropped on cancel
	}
	dx, dy := t.X-from.X, t.Y-from.Y
	if dy < 0 {
		dy = -dy
	}
	if dx >= EdgeSwipe && dx > dy {
		// Cancel any pending tap re-show just like App.Back and strip Back, even if Back
		// stays on a watch URL (such as dismissing a YouTube TV overlay).
		a.cancelTapReshow("edge back")
		return p.Back(ctx)
	}
	// Not the gesture: the page gets the tap where the finger went down, if it was one.
	if dx < 0 {
		dx = -dx
	}
	if dx > TapSlop || dy > TapSlop {
		return nil
	}
	return p.Tap(ctx, float64(from.X), float64(from.Y), float64(t.X), float64(t.Y))
}

// arrow is one arrow key: its name and key code.
type arrow struct {
	key  string
	code int
}

var (
	arrowUp    = arrow{"ArrowUp", 38}
	arrowDown  = arrow{"ArrowDown", 40}
	arrowLeft  = arrow{"ArrowLeft", 37}
	arrowRight = arrow{"ArrowRight", 39}
)

// swipe handles a touch on YouTube's TV app (see SwipeStep). It is called with a.mu held, and
// unlocks it.
func (a *App) swipe(ctx context.Context, p *cdp.Page, t PanelTouch) error {
	from := a.from
	if t.Phase == "cancel" {
		a.mu.Unlock()
		return nil
	}
	if t.Phase == "down" {
		a.mu.Unlock()
		return nil // held until it is a swipe or a tap
	}
	if abs(t.X-from.X) > TapSlop || abs(t.Y-from.Y) > TapSlop {
		a.swiped = true
	}
	var keys []arrow
	for len(keys) < maxKeys {
		dx, dy := t.X-a.anchor.X, t.Y-a.anchor.Y
		switch {
		case abs(dx) >= SwipeStep && abs(dx) >= abs(dy):
			if dx < 0 {
				keys = append(keys, arrowRight)
				a.anchor.X -= SwipeStep
			} else {
				keys = append(keys, arrowLeft)
				a.anchor.X += SwipeStep
			}
			a.anchor.Y = t.Y
			continue
		case abs(dy) >= SwipeStep:
			if dy < 0 {
				keys = append(keys, arrowDown)
				a.anchor.Y -= SwipeStep
			} else {
				keys = append(keys, arrowUp)
				a.anchor.Y += SwipeStep
			}
			a.anchor.X = t.X
			continue
		}
		break
	}
	if len(keys) == maxKeys {
		a.anchor = t // the rest of a jump that large is dropped, not pressed later
	}
	tap := t.Phase == "up" && !a.swiped
	a.mu.Unlock()
	for _, k := range keys {
		if err := p.Key(ctx, k.key, k.code); err != nil {
			return err
		}
	}
	if !tap {
		return nil
	}
	return p.Tap(ctx, float64(from.X), float64(from.Y), float64(t.X), float64(t.Y))
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

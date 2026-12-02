// Package addon is the browser as a TECHO5 add-on: commands from Home Assistant and voice (open a
// page, YouTube, back, close), its tile page, and the screen it takes from TECHO5 and gives back.
package addon

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/HuskerMinion/techo5-browser/internal/cdp"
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

	mu      sync.Mutex
	running bool
	stop    context.CancelFunc
	ended   chan struct{}
	page    *cdp.Page
	ready   chan struct{} // closed when page is set, for each browser start
	down    bool          // a finger is on the screen
	edge    bool          // and it went down at the left edge (the Back gesture, see EdgeZone)
	from    PanelTouch    // where it went down
}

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
		lease, err := a.Panel.Take(ctx)
		if err != nil {
			a.mu.Unlock()
			return err
		}
		runCtx, stop := context.WithCancel(context.Background())
		a.running, a.stop, a.ended, a.page, a.ready = true, stop, make(chan struct{}), nil, make(chan struct{})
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
	return page.Navigate(ctx, u)
}

func (a *App) run(ctx context.Context, lease Lease, u string, ended chan struct{}) {
	err := a.Run(ctx, lease, u, a.control)
	if err != nil && ctx.Err() == nil {
		slog.Error("browser: ended", "err", err)
	}
	// The panel is given back before running is cleared, under the lock, so a Show meanwhile waits
	// and takes it afresh: TECHO5's release is the add-on's, and would end a lease taken before it.
	a.mu.Lock()
	a.page = nil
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
	p := cdp.NewPage(c)
	a.mu.Lock()
	a.page = p
	select {
	case <-a.ready:
		a.ready = make(chan struct{}) // a restart: a fresh one, closed below
	default:
	}
	close(a.ready)
	a.mu.Unlock()
	go a.follow(c)
}

// follow reports the page's title as it changes, until the browser goes.
func (a *App) follow(c *cdp.Conn) {
	// No time limit: on a slow first start Chromium can take a while to answer; the call ends when
	// the browser goes.
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-c.Done(); cancel() }()
	err := c.Call(ctx, "", "Target.setDiscoverTargets", map[string]any{"discover": true}, nil)
	if err != nil {
		cancel()
		return
	}
	last := ""
	for ev := range c.Events() {
		if ev.Method != "Target.targetInfoChanged" && ev.Method != "Target.targetCreated" {
			continue
		}
		var info struct {
			TargetInfo cdp.Target `json:"targetInfo"`
		}
		if json.Unmarshal(ev.Params, &info) != nil || info.TargetInfo.Type != "page" || info.TargetInfo.Title == last {
			continue
		}
		last = info.TargetInfo.Title
		if a.Showing() {
			a.changed(true, last)
		}
	}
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
	p, err := a.current()
	if err != nil {
		return err
	}
	return p.Back(ctx)
}

// The Back gesture: a swipe right from the screen's left edge, as the Shows have no Back key. A touch
// that starts within EdgeZone pixels of the left edge is held back from the page until it is either
// that swipe (EdgeSwipe pixels to the right, more across than down) or lets go elsewhere, when the
// page gets it as the tap it was.
const (
	EdgeZone  = 24
	EdgeSwipe = 72
	// TapSlop is how far a held edge touch may move and still be the tap it is passed on as; one that
	// moved further (a scroll near the edge) is dropped.
	TapSlop = 24
)

// Touch passes a touch from TECHO5 to the page, or makes it Back (see EdgeZone). A move or an up with
// no finger down is dropped.
func (a *App) Touch(ctx context.Context, t PanelTouch) error {
	p, err := a.current()
	if err != nil {
		return err
	}
	a.mu.Lock()
	edge, from := a.edge, a.from
	switch t.Phase {
	case "down":
		a.down = true
		a.edge = t.X < EdgeZone
		a.from = t
		edge = a.edge
	case "move":
		if !a.down {
			a.mu.Unlock()
			return nil
		}
	case "up", "cancel":
		if !a.down {
			a.mu.Unlock()
			return nil
		}
		a.down, a.edge = false, false
	}
	a.mu.Unlock()
	if !edge {
		return p.Touch(ctx, t.Phase, float64(t.X), float64(t.Y))
	}
	switch t.Phase {
	case "down", "move":
		return nil // held until it is a swipe or lets go
	case "cancel":
		return nil
	}
	dx, dy := t.X-from.X, t.Y-from.Y
	if dy < 0 {
		dy = -dy
	}
	if dx >= EdgeSwipe && dx > dy {
		return p.Back(ctx)
	}
	// Not the gesture: the page gets the tap where the finger went down, if it was one.
	if dx < 0 {
		dx = -dx
	}
	if dx > TapSlop || dy > TapSlop {
		return nil
	}
	if err := p.Touch(ctx, "down", float64(from.X), float64(from.Y)); err != nil {
		return err
	}
	return p.Touch(ctx, "up", float64(t.X), float64(t.Y))
}

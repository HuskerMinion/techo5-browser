package cdp

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Page drives the browser's one page (the --app window): what it shows, going back, keys.
type Page struct {
	c       *Conn
	mu      sync.Mutex
	session string
}

// NewPage drives the page of the browser at the other end of c.
func NewPage(c *Conn) *Page { return &Page{c: c} }

// Target is a page as Chromium lists it.
type Target struct {
	ID    string `json:"targetId"`
	Type  string `json:"type"`
	Title string `json:"title"`
	URL   string `json:"url"`
}

// ErrNoPage is returned while the browser has no page open yet.
var ErrNoPage = errors.New("cdp: the browser has no page")

// Current is the page shown: its title and address.
func (p *Page) Current(ctx context.Context) (Target, error) {
	var r struct {
		TargetInfos []Target `json:"targetInfos"`
	}
	if err := p.c.Call(ctx, "", "Target.getTargets", nil, &r); err != nil {
		return Target{}, err
	}
	for _, t := range r.TargetInfos {
		if t.Type == "page" {
			return t, nil
		}
	}
	return Target{}, ErrNoPage
}

// attach returns a session on the page, attaching once.
func (p *Page) attach(ctx context.Context) (string, error) {
	p.mu.Lock()
	s := p.session
	p.mu.Unlock()
	if s != "" {
		return s, nil
	}
	t, err := p.Current(ctx)
	if err != nil {
		return "", err
	}
	var r struct {
		SessionID string `json:"sessionId"`
	}
	if err := p.c.Call(ctx, "", "Target.attachToTarget", map[string]any{"targetId": t.ID, "flatten": true}, &r); err != nil {
		return "", err
	}
	p.mu.Lock()
	p.session = r.SessionID
	p.mu.Unlock()
	return r.SessionID, nil
}

// call runs a command on the page, attaching again once if the session was lost (the page was
// replaced, which a cross-site navigation can do).
func (p *Page) call(ctx context.Context, method string, params, result any) error {
	for try := 0; ; try++ {
		s, err := p.attach(ctx)
		if err != nil {
			return err
		}
		err = p.c.Call(ctx, s, method, params, result)
		var ce *Error
		if try == 0 && errors.As(err, &ce) {
			p.mu.Lock()
			if p.session == s {
				p.session = ""
			}
			p.mu.Unlock()
			continue
		}
		return err
	}
}

// Navigate shows u.
func (p *Page) Navigate(ctx context.Context, u string) error {
	var r struct {
		ErrorText string `json:"errorText"`
	}
	if err := p.call(ctx, "Page.navigate", map[string]any{"url": u}, &r); err != nil {
		return err
	}
	if r.ErrorText != "" {
		return errors.New("cdp: " + r.ErrorText)
	}
	return nil
}

// Eval runs a JavaScript expression in the page's top frame, ignoring its value.
func (p *Page) Eval(ctx context.Context, expr string) error {
	return p.call(ctx, "Runtime.evaluate", map[string]any{"expression": expr}, nil)
}

// EvalBool runs a JavaScript expression in the page's top frame and returns its boolean value.
func (p *Page) EvalBool(ctx context.Context, expr string) (bool, error) {
	var r struct {
		Result struct {
			Value any `json:"value"`
		} `json:"result"`
		ExceptionDetails any `json:"exceptionDetails"`
	}
	if err := p.call(ctx, "Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true}, &r); err != nil {
		return false, err
	}
	if r.ExceptionDetails != nil {
		return false, errors.New("cdp: script threw an exception")
	}
	b, _ := r.Result.Value.(bool)
	return b, nil
}

// AddBinding exposes a CSP-immune JS callback name on the page; invocations arrive as
// Runtime.bindingCalled events on the underlying Conn.
func (p *Page) AddBinding(ctx context.Context, name string) error {
	if err := p.call(ctx, "Runtime.enable", nil, nil); err != nil {
		return err
	}
	return p.call(ctx, "Runtime.addBinding", map[string]any{"name": name}, nil)
}

// RemoveBinding removes a previously registered JS callback and disables the Runtime domain so
// pages that no longer need the binding do not keep it or stream Runtime events.
func (p *Page) RemoveBinding(ctx context.Context, name string) error {
	_ = p.call(ctx, "Runtime.removeBinding", map[string]any{"name": name}, nil)
	return p.call(ctx, "Runtime.disable", nil, nil)
}

// Back goes one step back: in YouTube's TV app, its own Back (the Escape key, as a TV remote's
// Back reaches it); on any other page, the browser's history.
func (p *Page) Back(ctx context.Context) error {
	t, err := p.Current(ctx)
	if err != nil {
		return err
	}
	if IsYouTubeTV(t.URL) {
		return p.Key(ctx, "Escape", 27)
	}
	return p.Eval(ctx, "history.back()")
}

// Key presses and lets go of one key, as a keyboard or a TV remote would. A key that went down is
// let go of even when ctx ends in between, so the page never holds it down.
func (p *Page) Key(ctx context.Context, key string, code int) error {
	ev := func(typ string) map[string]any {
		return map[string]any{"type": typ, "key": key, "code": key, "windowsVirtualKeyCode": code, "nativeVirtualKeyCode": code}
	}
	if err := p.call(ctx, "Input.dispatchKeyEvent", ev("rawKeyDown"), nil); err != nil {
		return err
	}
	if err := p.call(ctx, "Input.dispatchKeyEvent", ev("keyUp"), nil); err != nil {
		up, cancel := context.WithTimeout(context.Background(), cleanupWait)
		defer cancel()
		p.call(up, "Input.dispatchKeyEvent", ev("keyUp"), nil)
		return err
	}
	return nil
}

// Tap passes a tap to the page: a finger down at x0, y0 and up at x1, y1. A touch that went down is
// canceled when it can't be lifted, so the page is never left with a finger on it.
func (p *Page) Tap(ctx context.Context, x0, y0, x1, y1 float64) error {
	if err := p.Touch(ctx, "down", x0, y0); err != nil {
		return err
	}
	if err := p.Touch(ctx, "up", x1, y1); err != nil {
		c, cancel := context.WithTimeout(context.Background(), cleanupWait)
		defer cancel()
		p.Touch(c, "cancel", x1, y1)
		return err
	}
	return nil
}

// cleanupWait bounds the call that lets go of a key or a touch after the one asked for failed.
const cleanupWait = 200 * time.Millisecond

// IsYouTubeTV says whether u is YouTube's TV app.
func IsYouTubeTV(u string) bool {
	pu, err := url.Parse(u)
	if err != nil {
		return false
	}
	h := strings.TrimPrefix(pu.Hostname(), "www.")
	return h == "youtube.com" && (pu.Path == "/tv" || strings.HasPrefix(pu.Path, "/tv/"))
}

// Touch passes one touch to the page, as a touch screen would: phase "down", "move", "up" or
// "cancel", at x, y in the page's pixels (the screen's, upright).
func (p *Page) Touch(ctx context.Context, phase string, x, y float64) error {
	typ := map[string]string{"down": "touchStart", "move": "touchMove", "up": "touchEnd", "cancel": "touchCancel"}[phase]
	if typ == "" {
		return errors.New("cdp: touch phase " + phase)
	}
	points := []map[string]float64{{"x": x, "y": y}}
	if typ == "touchEnd" || typ == "touchCancel" {
		points = []map[string]float64{} // the finger is gone
	}
	return p.call(ctx, "Input.dispatchTouchEvent", map[string]any{"type": typ, "touchPoints": points}, nil)
}

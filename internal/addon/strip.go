package addon

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/HuskerMinion/techo5-browser/internal/cdp"
	"github.com/HuskerMinion/techo5/echod/pkg/addonapi"
)

// On-screen control strip geometry, in page pixels (at the top-left corner; see stripOrigin for square screens). Hit testing in Go and
// the overlay injected into the page share these numbers so taps land where the buttons are drawn.
// Three buttons sit in a row:
//   - Back:       x [8, 80),   y [8, 64)
//   - Home:       x [88, 160), y [8, 64)
//   - Play/Pause: x [168, 240), y [8, 64)
const (
	stripMargin  = 8
	stripButtonW = 72
	stripButtonH = 56
	stripGap     = 8

	stripElementID = "techo5-browser-controls"
	stripEvalWait  = 2 * time.Second
)

// StripHideAfter is how long the on-screen control strip stays up after the last touch ends.
// Tests shorten it to keep timeout checks fast.
var StripHideAfter = 4 * time.Second

type stripButton int

const (
	stripNone stripButton = iota
	stripBack
	stripHome
	stripPlay
)

// String names the button for the log.
func (b stripButton) String() string {
	switch b {
	case stripBack:
		return "back"
	case stripHome:
		return "home"
	case stripPlay:
		return "play"
	}
	return "none"
}

// stripWidth is the whole strip's width: three buttons and the two gaps between them.
const stripWidth = 3*stripButtonW + 2*stripGap

// stripOrigin is where the strip's top-left corner goes on a w x h screen: the top-left corner, but on a
// square screen (the Echo Spot's round one, 480x480) centered and lower, inside the circle, where the
// corner would be off the glass.
func stripOrigin(w, h int) (int, int) {
	if w > 0 && w == h && w > stripWidth {
		return (w - stripWidth) / 2, w / 12
	}
	return stripMargin, stripMargin
}

// stripHit returns which control-strip button, with the strip's corner at (ox, oy), contains page pixel
// (x, y), or stripNone.
func stripHit(ox, oy, x, y int) stripButton {
	if y < oy || y >= oy+stripButtonH {
		return stripNone
	}
	step := stripButtonW + stripGap
	for i, btn := range []stripButton{stripBack, stripHome, stripPlay} {
		left := ox + i*step
		if x >= left && x < left+stripButtonW {
			return btn
		}
	}
	return stripNone
}

// stripJS builds an idempotent top-frame script that creates the control strip once and fades it
// in or out. It builds elements with createElement/createElementNS (never innerHTML) so it works
// on pages that enforce Trusted Types, such as YouTube.
func stripJS(show bool, ox, oy int) string {
	vis := "false"
	if show {
		vis = "true"
	}
	return fmt.Sprintf(`(function(show){`+
		`var id=%q;`+
		`var el=document.getElementById(id);`+
		`if(!el){`+
		`if(!show)return;`+
		`var root=document.documentElement||document.body;`+
		`if(!root)return;`+
		`el=document.createElement("div");`+
		`el.id=id;`+
		`el.style.cssText="all:initial;position:fixed;left:%dpx;top:%dpx;z-index:2147483647;pointer-events:none;display:flex;flex-direction:row;gap:%dpx;opacity:0;transition:opacity 180ms ease;font-family:sans-serif;";`+
		`var ns="http://www.w3.org/2000/svg";`+
		`var items=[`+
		`["Back","M15 5l-7 7 7 7",1],`+
		`["Home","M4 11l8-7 8 7M6.5 9.5V19.5h11V9.5",1],`+
		`["Play/Pause","M3 6l8 6-8 6zM14 6h2.8v12H14zM18.6 6h2.8v12h-2.8z",0]`+
		`];`+
		`for(var i=0;i<items.length;i++){`+
		`var b=document.createElement("div");`+
		`b.style.cssText="all:initial;box-sizing:border-box;width:%dpx;height:%dpx;border-radius:12px;background:rgba(20,20,20,0.82);border:1px solid rgba(255,255,255,0.28);color:#fff;display:flex;flex-direction:column;align-items:center;justify-content:center;gap:3px;font-family:sans-serif;pointer-events:none;user-select:none;box-shadow:0 2px 8px rgba(0,0,0,0.45);";`+
		`var svg=document.createElementNS(ns,"svg");`+
		`svg.setAttribute("viewBox","0 0 24 24");`+
		`svg.setAttribute("width","22");`+
		`svg.setAttribute("height","22");`+
		`svg.style.cssText="display:block;flex:0 0 auto;pointer-events:none;";`+
		`var path=document.createElementNS(ns,"path");`+
		`path.setAttribute("d",items[i][1]);`+
		`if(items[i][2]){`+
		`path.setAttribute("fill","none");`+
		`path.setAttribute("stroke","#fff");`+
		`path.setAttribute("stroke-width","2.2");`+
		`path.setAttribute("stroke-linecap","round");`+
		`path.setAttribute("stroke-linejoin","round");`+
		`}else{`+
		`path.setAttribute("fill","#fff");`+
		`}`+
		`svg.appendChild(path);`+
		`var lb=document.createElement("div");`+
		`lb.textContent=items[i][0];`+
		`lb.style.cssText="all:initial;font-family:sans-serif;font-size:11px;line-height:13px;font-weight:600;color:#fff;white-space:nowrap;pointer-events:none;user-select:none;";`+
		`b.appendChild(svg);`+
		`b.appendChild(lb);`+
		`el.appendChild(b);`+
		`}`+
		`root.appendChild(el);`+
		`void el.offsetWidth;`+
		`}`+
		`el.style.opacity=show?"1":"0";`+
		`})(%s);`,
		stripElementID, ox, oy, stripGap, stripButtonW, stripButtonH, vis,
	)
}

// stripPlayPauseJS toggles the video currently playing, or else the largest visible <video> on the
// page.
const stripPlayPauseJS = `(function(){` +
	`var vs=document.querySelectorAll("video");` +
	`var best=null,area=-1;` +
	`for(var i=0;i<vs.length;i++){` +
	`var v=vs[i];` +
	`if(!v.paused&&!v.ended){best=v;break;}` +
	`var r=v.getBoundingClientRect();` +
	`var a=r.width*r.height;` +
	`if(a>0&&a>area){` +
	`var st=getComputedStyle(v);` +
	`if(st.display!=="none"&&st.visibility!=="hidden"&&st.opacity!=="0"){area=a;best=v;}` +
	`}` +
	`}` +
	`if(!best)return;` +
	`if(best.paused){var p=best.play();if(p&&p.catch)p.catch(function(){});}else{best.pause();}` +
	`})();`

// cancelStripTimerLocked stops any pending hide timer and bumps stripGen so an already-fired
// callback waiting on a.mu becomes a no-op. Caller holds a.mu.
func (a *App) cancelStripTimerLocked() {
	if a.stripTimer != nil {
		a.stripTimer.Stop()
		a.stripTimer = nil
	}
	a.stripGen++
}

// resetStripLocked clears strip visibility and cancels any pending hide timer. Caller holds a.mu.
func (a *App) resetStripLocked() {
	a.cancelStripTimerLocked()
	a.stripVisible = false
	a.stripBtn = stripNone
}

// armStripHideLocked schedules hiding the strip StripHideAfter from now. Caller holds a.mu.
func (a *App) armStripHideLocked() {
	a.cancelStripTimerLocked()
	gen := a.stripGen
	delay := StripHideAfter
	a.stripTimer = time.AfterFunc(delay, func() {
		a.hideStrip(gen)
	})
}

// hideStrip is the auto-hide timer callback: it clears visibility under a.mu and fades out the
// overlay without holding the lock.
func (a *App) hideStrip(gen uint64) {
	a.mu.Lock()
	if a.stripGen != gen || !a.running || a.page == nil || a.down {
		a.mu.Unlock()
		return
	}
	a.stripTimer = nil
	a.stripVisible = false
	a.mu.Unlock()
	a.drawStrip()
}

// drawStrip brings the page's strip in line with stripVisible, in the background. One draw runs at a
// time and reads the state when it starts; a change meanwhile asks for one more draw rather than
// another goroutine, so a show and a hide can never reach the page in the wrong order, the last draw
// always shows the latest state, and a stalled page never piles up draws behind it.
func (a *App) drawStrip() {
	a.mu.Lock()
	if a.drawing {
		a.drawAgain = true
		a.mu.Unlock()
		return
	}
	a.drawing = true
	a.mu.Unlock()
	go func() {
		for {
			a.mu.Lock()
			a.drawAgain = false
			p, show, running, ox, oy := a.page, a.stripVisible, a.running, a.stripX, a.stripY
			a.mu.Unlock()
			if running && p != nil {
				a.evalStrip(p, show, ox, oy)
			}
			a.mu.Lock()
			if !a.drawAgain {
				a.drawing = false
				a.mu.Unlock()
				return
			}
			a.mu.Unlock()
		}
	}()
}

// evalStrip shows or hides the overlay in the page with a short timeout; failures are non-fatal
// because the strip is an aid on top of normal browsing. Never called while holding a.mu.
func (a *App) evalStrip(p *cdp.Page, show bool, ox, oy int) {
	ctx, cancel := context.WithTimeout(context.Background(), stripEvalWait)
	defer cancel()
	if err := p.Eval(ctx, stripJS(show, ox, oy)); err != nil {
		slog.Debug("browser: control strip", "show", show, "err", err)
	}
}

// stripAct carries out a tap on a control-strip button. Never called while holding a.mu.
func (a *App) stripAct(ctx context.Context, p *cdp.Page, btn stripButton, home string) error {
	slog.Info("browser: strip button pressed", "button", btn)
	switch btn {
	case stripBack:
		a.cancelTapReshow("strip back")
		// Outside YouTube's TV app, Back loads another document, which takes the drawn strip with it:
		// its corner must not keep catching taps for the rest of StripHideAfter.
		t, curErr := p.Current(ctx)
		if curErr == nil && !cdp.IsYouTubeTV(t.URL) {
			a.forgetStrip()
		}
		gen, err := a.back(ctx)
		if err != nil {
			return err
		}
		if curErr == nil && isYouTubeWatchURL(t.URL) {
			// On a video, YouTube's TV app spends the first Back closing its player controls (which
			// the tap that ended hardware video brought up): if the video is still there a moment
			// later, Back again, so one press leaves the video.
			go a.backAgainIfStill(p, t.URL, gen)
		}
		return nil
	case stripHome:
		a.cancelTapReshow("strip home")
		a.mu.Lock()
		a.navGen++
		a.mu.Unlock()
		if home == "" {
			return nil
		}
		a.forgetStrip() // a new document, as above
		return p.Navigate(ctx, home)
	case stripPlay:
		return p.Eval(ctx, stripPlayPauseJS)
	}
	return nil
}

// StripBackAgainAfter is how long after a strip Back on a video the add-on checks whether YouTube is
// still on that video. Tests shorten it.
var StripBackAgainAfter = 600 * time.Millisecond

// backAgainIfStill sends a second Back when the page is still at watchURL StripBackAgainAfter after
// the first, the browser is still the same one, and no Back or Home came in meanwhile (gen).
func (a *App) backAgainIfStill(p *cdp.Page, watchURL string, gen uint64) {
	time.Sleep(StripBackAgainAfter)
	a.mu.Lock()
	same := a.running && a.page == p && a.navGen == gen
	a.mu.Unlock()
	if !same {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	t, err := p.Current(ctx)
	if err != nil || t.URL != watchURL {
		return
	}
	// Checked again now, after the page call, and claimed under the lock, so a Back, Home or restart
	// that came in meanwhile wins.
	a.mu.Lock()
	if !a.running || a.page != p || a.navGen != gen {
		a.mu.Unlock()
		return
	}
	a.navGen++
	a.mu.Unlock()
	a.cancelTapReshow("back")
	slog.Info("browser: still on the video after Back, Back again")
	if err := p.Back(ctx); err != nil {
		slog.Debug("browser: second back", "err", err)
	}
}

// forgetStrip marks the strip hidden, for a navigation that may have removed it from the page (and
// fades it in a page that kept it).
func (a *App) forgetStrip() {
	a.mu.Lock()
	was := a.stripVisible
	btn := a.stripBtn
	a.resetStripLocked()
	if a.down {
		a.stripBtn = btn // a press on the strip stays the strip's to its end, never half-sent to the page
	}
	a.mu.Unlock()
	if was {
		a.drawStrip()
	}
}

// controlsLeave is Back ("browse") or Home ("home") on TECHO5's controls over the hardware picture:
// the control strip's own Back or Home, so both do the same (Back leaves a video in one press).
func (a *App) controlsLeave(ctx context.Context, action string) {
	btn := stripBack
	if action == addonapi.VideoStreamCommandHome {
		btn = stripHome
	}
	p, err := a.current()
	if err != nil {
		return
	}
	a.mu.Lock()
	home := a.homeURL
	a.mu.Unlock()
	actx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := a.stripAct(actx, p, btn, home); err != nil {
		slog.Info("tap: TECHO5's controls", "action", action, "err", err)
	}
}

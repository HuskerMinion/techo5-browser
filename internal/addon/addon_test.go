package addon

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5-browser/internal/cdp"
	"github.com/HuskerMinion/techo5/echod/pkg/addonapi"
)

func TestPagesFromSettings(t *testing.T) {
	got := PagesFrom(map[string]any{
		"page1_name": "Cameras", "page1_url": "http://192.0.2.10:8080/",
		"page2_name": "No address", "page2_url": "",
		"page3_name": "", "page3_url": "https://example.com/",
		"page4_name": "Script", "page4_url": "javascript:alert(1)",
		"page5_name": " Recipes ", "page5_url": " https://example.org/r ",
	})
	if len(got) != 2 || got[0] != (Page{"Cameras", "http://192.0.2.10:8080/"}) || got[1] != (Page{"Recipes", "https://example.org/r"}) {
		t.Errorf("got %+v", got)
	}
}

func TestFindAsSaid(t *testing.T) {
	pages := []Page{{"Cameras", "http://c/"}, {"Recipe box", "https://r/"}}
	for said, want := range map[string]string{
		"cameras": "http://c/", "the Cameras": "http://c/", "cameras page": "http://c/", "Recipe  Box.": "https://r/",
		"YouTube": YouTubeURL, "camera": "", "": "",
	} {
		p, ok := Find(pages, said)
		if ok != (want != "") || p.URL != want {
			t.Errorf("%q: %+v %v", said, p, ok)
		}
	}
}

func TestYouTubeSearch(t *testing.T) {
	if YouTubeSearch("  ") != YouTubeURL {
		t.Error("an empty search")
	}
	if got := YouTubeSearch("lofi & chill"); got != YouTubeURL+"#/search?q=lofi+%26+chill" {
		t.Error(got)
	}
	if got := YouTubeSearch(strings.Repeat("é", 300)); got != YouTubeURL+"#/search?q="+url.QueryEscape(strings.Repeat("é", MaxSearch)) {
		t.Error("a long search is not cut at MaxSearch characters")
	}
	if WebAddress("https://example.com/" + strings.Repeat("a", MaxAddress)) {
		t.Error("an address longer than MaxAddress was taken")
	}
	if !WebAddress("https://example.com/") || WebAddress("javascript:alert(1)") || WebAddress("file:///etc/passwd") {
		t.Error("WebAddress takes http and https only")
	}
}

// fakePanel is TECHO5's screen: Take and Release are counted.
type fakePanel struct {
	mu             sync.Mutex
	takes, release int
	refuse         error
}

func (p *fakePanel) Take(context.Context) (Lease, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.refuse != nil {
		return Lease{}, p.refuse
	}
	p.takes++
	return Lease{AudioSocket: "/run/techo5-addons/techo5-browser/audio.sock"}, nil
}

func (p *fakePanel) Release(context.Context) error {
	p.mu.Lock()
	p.release++
	p.mu.Unlock()
	return nil
}

func (p *fakePanel) counts() (int, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.takes, p.release
}

// browser is a fake Chromium on the control pipe: it keeps the page's address and the keys and touches
// it was sent.
type browser struct {
	mu     sync.Mutex
	url    string
	inputs []string
}

func (b *browser) serve(r io.Reader, w io.WriteCloser) {
	defer w.Close()
	br := bufio.NewReader(r)
	for {
		line, err := br.ReadBytes(0)
		if err != nil {
			return
		}
		var m struct {
			ID     int64           `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		json.Unmarshal(line[:len(line)-1], &m)
		result := `{}`
		b.mu.Lock()
		switch m.Method {
		case "Target.getTargets":
			out, _ := json.Marshal(map[string]any{"targetInfos": []cdp.Target{{ID: "p", Type: "page", URL: b.url}}})
			result = string(out)
		case "Target.attachToTarget":
			result = `{"sessionId":"s"}`
		case "Page.navigate":
			var p struct{ URL string }
			json.Unmarshal(m.Params, &p)
			b.url = p.URL
		case "Input.dispatchKeyEvent", "Input.dispatchTouchEvent":
			var p struct{ Type, Key string }
			json.Unmarshal(m.Params, &p)
			b.inputs = append(b.inputs, p.Type+p.Key)
		}
		b.mu.Unlock()
		out, _ := json.Marshal(map[string]any{"id": m.ID, "result": json.RawMessage(result)})
		w.Write(append(out, 0))
		if m.Method == "Target.setDiscoverTargets" {
			ev, _ := json.Marshal(map[string]any{"method": "Target.targetInfoChanged", "params": map[string]any{"targetInfo": map[string]string{"targetId": "p", "type": "page", "title": "YouTube"}}})
			w.Write(append(ev, 0))
		}
	}
}

func (b *browser) state() (string, []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.url, append([]string(nil), b.inputs...)
}

type harness struct {
	panel   *fakePanel
	browser *browser
	svc     *Service
	starts  chan string // the address each browser start opened
	sockets chan string
	mu      sync.Mutex
	changes []string
}

func newHarness(t *testing.T) *harness {
	h := &harness{panel: &fakePanel{}, browser: &browser{}, starts: make(chan string, 4), sockets: make(chan string, 4)}
	app := &App{
		Panel: h.panel,
		Run: func(ctx context.Context, lease Lease, u string, onControl func(*cdp.Conn)) error {
			h.browser.mu.Lock()
			h.browser.url = u
			h.browser.mu.Unlock()
			toR, toW := io.Pipe()
			fromR, fromW := io.Pipe()
			go h.browser.serve(toR, fromW)
			c := cdp.New(fromR, toW)
			onControl(c)
			h.starts <- u
			h.sockets <- lease.AudioSocket
			<-ctx.Done()
			c.Close()
			return nil
		},
		OnChange: func(showing bool, title string) {
			h.mu.Lock()
			if showing {
				h.changes = append(h.changes, "on:"+title)
			} else {
				h.changes = append(h.changes, "off")
			}
			h.mu.Unlock()
		},
	}
	h.svc = &Service{App: app, pages: []Page{{"Cameras", "http://192.0.2.10/"}}}
	t.Cleanup(app.Close)
	return h
}

func tctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return c
}

func (h *harness) waitStart(t *testing.T) string {
	t.Helper()
	select {
	case u := <-h.starts:
		return u
	case <-time.After(5 * time.Second):
		t.Fatal("the browser did not start")
		return ""
	}
}

func TestCommandsOpenNavigateBackClose(t *testing.T) {
	h := newHarness(t)
	ok, say := h.svc.Command(tctx(t), CmdYouTube, nil)
	if !ok || say != "Opening YouTube." {
		t.Fatalf("youtube: %v %q", ok, say)
	}
	if u := h.waitStart(t); u != YouTubeURL {
		t.Errorf("started on %s", u)
	}
	if s := <-h.sockets; s != "/run/techo5-addons/techo5-browser/audio.sock" {
		t.Errorf("sound to %q", s)
	}
	// The browser is up: the next command navigates it rather than starting another.
	ok, say = h.svc.Command(tctx(t), CmdOpen, map[string]any{"page": "the cameras"})
	if !ok || say != "Opening Cameras." {
		t.Fatalf("open: %v %q", ok, say)
	}
	if u, _ := h.browser.state(); u != "http://192.0.2.10/" {
		t.Errorf("page %s", u)
	}
	if ok, say = h.svc.Command(tctx(t), CmdOpen, map[string]any{"page": "kitchen"}); ok || say != "There's no saved page called kitchen." {
		t.Errorf("unknown page: %v %q", ok, say)
	}
	ok, _ = h.svc.Command(tctx(t), CmdYouTube, map[string]any{"search": "bluey"})
	if u, _ := h.browser.state(); !ok || u != YouTubeURL+"#/search?q=bluey" {
		t.Errorf("search: %v %s", ok, u)
	}
	if ok, _ = h.svc.Command(tctx(t), CmdBack, nil); !ok {
		t.Error("back failed")
	}
	if _, in := h.browser.state(); len(in) != 2 || in[0] != "rawKeyDownEscape" {
		t.Errorf("back on YouTube TV sent %v", in)
	}
	if takes, _ := h.panel.counts(); takes != 1 {
		t.Errorf("the screen was taken %d times", takes)
	}
	ok, say = h.svc.Command(tctx(t), CmdClose, nil)
	if !ok || say != "Closed." || h.svc.App.Showing() {
		t.Errorf("close: %v %q showing %v", ok, say, h.svc.App.Showing())
	}
	if takes, releases := h.panel.counts(); takes != 1 || releases != 1 {
		t.Errorf("takes %d releases %d", takes, releases)
	}
	h.mu.Lock()
	changes := h.changes
	h.mu.Unlock()
	if len(changes) < 2 || changes[0] != "on:" || changes[len(changes)-1] != "off" {
		t.Errorf("entity changes %v", changes)
	}
	if ok, say = h.svc.Command(tctx(t), CmdBack, nil); ok || say != "The browser isn't open." {
		t.Errorf("back when closed: %v %q", ok, say)
	}
}

func TestTouchNeedsAFingerDown(t *testing.T) {
	h := newHarness(t)
	h.svc.Command(tctx(t), CmdOpen, map[string]any{"url": "https://example.com/"})
	h.waitStart(t)
	for _, tc := range []PanelTouch{{Phase: "move", X: 1, Y: 1}, {Phase: "down", X: 50, Y: 6}, {Phase: "move", X: 70, Y: 8}, {Phase: "up"}, {Phase: "up"}} {
		if err := h.svc.App.Touch(tctx(t), tc); err != nil {
			t.Fatal(err)
		}
	}
	if _, in := h.browser.state(); len(in) != 3 || in[0] != "touchStart" || in[1] != "touchMove" || in[2] != "touchEnd" {
		t.Errorf("touches %v", in)
	}
}

func TestRefusedScreen(t *testing.T) {
	h := newHarness(t)
	h.panel.refuse = io.ErrUnexpectedEOF
	if ok, say := h.svc.Command(tctx(t), CmdYouTube, nil); ok || say != "The browser couldn't do that." || h.svc.App.Showing() {
		t.Errorf("%v %q", ok, say)
	}
}

// A command said to the device comes while its voice turn has the screen: it is answered at once,
// and the screen is taken when the turn is over. Another add-on holding it is "not free".
func TestVoiceTurnThenOpen(t *testing.T) {
	VoiceRetry = 10 * time.Millisecond
	t.Cleanup(func() { VoiceRetry = 300 * time.Millisecond })
	h := newHarness(t)
	h.panel.mu.Lock()
	h.panel.refuse = &addonapi.Error{Code: addonapi.CodeBusy, Message: "the screen is busy (voice)"}
	h.panel.mu.Unlock()
	if ok, say := h.svc.Command(tctx(t), CmdYouTube, nil); !ok || say != "Opening YouTube." {
		t.Fatalf("%v %q", ok, say)
	}
	time.Sleep(50 * time.Millisecond)
	h.panel.mu.Lock()
	h.panel.refuse = nil
	h.panel.mu.Unlock()
	h.waitStart(t)

	h2 := newHarness(t)
	h2.panel.refuse = &addonapi.Error{Code: addonapi.CodeBusy, Message: "another add-on is holding the screen"}
	if ok, say := h2.svc.Command(tctx(t), CmdYouTube, nil); ok || say != "The screen isn't free right now." {
		t.Errorf("%v %q", ok, say)
	}
}

func TestLeftEdgeSwipeIsBack(t *testing.T) {
	h := newHarness(t)
	h.svc.Command(tctx(t), CmdYouTube, nil)
	h.waitStart(t)
	touch := func(phase string, x, y int) {
		if err := h.svc.App.Touch(tctx(t), PanelTouch{Phase: phase, X: x, Y: y}); err != nil {
			t.Fatal(err)
		}
	}
	// A swipe right from the edge: Back (Escape on YouTube TV), and the page sees no touch.
	touch("down", 5, 300)
	touch("move", 40, 305)
	touch("up", 120, 310)
	// A tap at the edge: the page gets it as a tap.
	touch("down", 10, 200)
	touch("up", 12, 201)
	// Down the edge rather than across: not Back, and not a tap either (a scroll), so dropped.
	touch("down", 3, 100)
	touch("up", 80, 400)
	_, in := h.browser.state()
	want := []string{"rawKeyDownEscape", "keyUpEscape", "touchStart", "touchEnd"}
	if len(in) != len(want) {
		t.Fatalf("got %v, want %v", in, want)
	}
	for i := range want {
		if in[i] != want[i] {
			t.Fatalf("got %v, want %v", in, want)
		}
	}
}

// On YouTube's TV app a swipe is arrow keys, one for each SwipeStep, as a scroll would move; a tap is
// still a tap. Another page gets the touches as they come.
func TestSwipeOnYouTubeTVIsArrowKeys(t *testing.T) {
	h := newHarness(t)
	h.svc.Command(tctx(t), CmdYouTube, nil)
	h.waitStart(t)
	if u, _ := h.browser.state(); !cdp.IsYouTubeTV(u) {
		t.Fatalf("opened %q", u)
	}
	touch := func(phase string, x, y int) {
		if err := h.svc.App.Touch(tctx(t), PanelTouch{Phase: phase, X: x, Y: y}); err != nil {
			t.Fatal(err)
		}
	}
	// Up two steps: Down twice.
	touch("down", 400, 400)
	touch("move", 402, 330)
	touch("move", 405, 230)
	touch("up", 405, 220)
	// Left one step: Right.
	touch("down", 400, 300)
	touch("move", 310, 310)
	touch("up", 300, 310)
	// Right a little past TapSlop but short of a step: nothing.
	touch("down", 400, 300)
	touch("up", 440, 300)
	// A tap.
	touch("down", 400, 300)
	touch("up", 405, 302)
	// Moved away and back: not a tap.
	touch("down", 400, 300)
	touch("move", 400, 350)
	touch("up", 400, 300)
	// A cancel presses nothing.
	touch("down", 400, 300)
	touch("cancel", 0, 0)
	_, in := h.browser.state()
	want := []string{"rawKeyDownArrowDown", "keyUpArrowDown", "rawKeyDownArrowDown", "keyUpArrowDown",
		"rawKeyDownArrowRight", "keyUpArrowRight", "touchStart", "touchEnd"}
	if fmt.Sprint(in) != fmt.Sprint(want) {
		t.Fatalf("got %v, want %v", in, want)
	}

	// Another page: touches pass as they come.
	h.svc.Command(tctx(t), CmdOpen, map[string]any{"url": "https://example.com/"})
	touch("down", 400, 300)
	touch("move", 400, 200)
	touch("up", 400, 100)
	_, in = h.browser.state()
	if got := fmt.Sprint(in[len(want):]); got != "[touchStart touchMove touchEnd]" {
		t.Errorf("other page: %v", got)
	}
}

// A jump past maxKeys steps in one event presses maxKeys keys and drops the rest.
func TestSwipeJumpIsCapped(t *testing.T) {
	h := newHarness(t)
	h.svc.Command(tctx(t), CmdYouTube, nil)
	h.waitStart(t)
	for _, tc := range []PanelTouch{{Phase: "down", X: 400, Y: 1200}, {Phase: "move", X: 400, Y: 0}, {Phase: "up", X: 400, Y: 0}} {
		if err := h.svc.App.Touch(tctx(t), tc); err != nil {
			t.Fatal(err)
		}
	}
	if _, in := h.browser.state(); len(in) != 2*maxKeys {
		t.Errorf("got %d inputs %v, want %d", len(in), in, 2*maxKeys)
	}
}

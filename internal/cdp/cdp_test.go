package cdp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"testing"
	"time"
)

// fake is a browser at the other end of the pipes: it answers the few commands Page uses and
// records them.
type fake struct {
	mu       sync.Mutex
	calls    []message
	url      string
	sessions int
	lose     bool // the next session call fails as a lost session
}

func (f *fake) serve(r io.Reader, w io.WriteCloser) {
	defer w.Close()
	br := bufio.NewReader(r)
	for {
		b, err := br.ReadBytes(0)
		if err != nil {
			return
		}
		var m message
		json.Unmarshal(b[:len(b)-1], &m)
		f.mu.Lock()
		f.calls = append(f.calls, m)
		reply := message{ID: m.ID, Result: json.RawMessage(`{}`)}
		switch m.Method {
		case "Target.getTargets":
			b, _ := json.Marshal(map[string]any{"targetInfos": []Target{
				{ID: "w", Type: "service_worker", URL: "https://x/sw.js"},
				{ID: "p1", Type: "page", Title: "YouTube", URL: f.url},
			}})
			reply.Result = b
		case "Target.attachToTarget":
			f.sessions++
			reply.Result = json.RawMessage(`{"sessionId":"s` + string(rune('0'+f.sessions)) + `"}`)
		case "Page.navigate":
			var p struct{ URL string }
			json.Unmarshal(m.Params, &p)
			if f.lose {
				f.lose = false
				reply = message{ID: m.ID, Error: &Error{Code: -32001, Message: "Session with given id not found."}}
				break
			}
			f.url = p.URL
			if p.URL == "https://bad.invalid/" {
				reply.Result = json.RawMessage(`{"frameId":"f","errorText":"net::ERR_NAME_NOT_RESOLVED"}`)
			}
		case "Nope.nothing":
			reply = message{ID: m.ID, Error: &Error{Code: -32601, Message: "'Nope.nothing' wasn't found"}}
		case "Runtime.evaluate":
			var p struct {
				Expression    string `json:"expression"`
				ReturnByValue bool   `json:"returnByValue"`
			}
			json.Unmarshal(m.Params, &p)
			if p.ReturnByValue {
				switch p.Expression {
				case "true":
					reply.Result = json.RawMessage(`{"result":{"type":"boolean","value":true}}`)
				case "false":
					reply.Result = json.RawMessage(`{"result":{"type":"boolean","value":false}}`)
				case "throw":
					reply.Result = json.RawMessage(`{"result":{"type":"object"},"exceptionDetails":{"text":"boom"}}`)
				}
			}
		}
		f.mu.Unlock()
		out, _ := json.Marshal(reply)
		w.Write(append(out, 0))
		if m.Method == "Page.navigate" && reply.Error == nil {
			ev, _ := json.Marshal(message{Method: "Page.frameNavigated", SessionID: m.SessionID, Params: json.RawMessage(`{}`)})
			w.Write(append(ev, 0))
		}
	}
}

func (f *fake) methods() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var s []string
	for _, c := range f.calls {
		s = append(s, c.Method+"@"+c.SessionID)
	}
	return s
}

func connect(t *testing.T, f *fake) *Conn {
	t.Helper()
	toR, toW := io.Pipe()     // commands: Conn writes, fake reads
	fromR, fromW := io.Pipe() // replies: fake writes, Conn reads
	go f.serve(toR, fromW)
	c := New(fromR, toW)
	t.Cleanup(func() { c.Close() })
	return c
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return c
}

func TestNavigateAttachesOnceAndFollowsEvents(t *testing.T) {
	f := &fake{url: "https://www.youtube.com/tv"}
	c := connect(t, f)
	p := NewPage(c)
	for _, u := range []string{"https://example.com/", "https://example.org/"} {
		if err := p.Navigate(ctx(t), u); err != nil {
			t.Fatal(err)
		}
	}
	got := f.methods()
	want := []string{"Target.getTargets@", "Target.attachToTarget@", "Page.navigate@s1", "Page.navigate@s1"}
	if len(got) != len(want) {
		t.Fatalf("calls %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("calls %v, want %v", got, want)
		}
	}
	select {
	case ev := <-c.Events():
		if ev.Method != "Page.frameNavigated" || ev.SessionID != "s1" {
			t.Errorf("event %+v", ev)
		}
	case <-time.After(time.Second):
		t.Error("no event")
	}
	cur, err := p.Current(ctx(t))
	if err != nil || cur.URL != "https://example.org/" || cur.ID != "p1" {
		t.Errorf("current %+v %v", cur, err)
	}
}

func TestLostSessionIsAttachedAgain(t *testing.T) {
	f := &fake{url: "https://example.com/"}
	p := NewPage(connect(t, f))
	if err := p.Navigate(ctx(t), "https://example.org/"); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.lose = true
	f.mu.Unlock()
	if err := p.Navigate(ctx(t), "https://example.net/"); err != nil {
		t.Fatal(err)
	}
	if f.sessions != 2 || f.url != "https://example.net/" {
		t.Errorf("sessions %d, url %s", f.sessions, f.url)
	}
}

func TestNavigateError(t *testing.T) {
	p := NewPage(connect(t, &fake{url: "https://example.com/"}))
	if err := p.Navigate(ctx(t), "https://bad.invalid/"); err == nil || err.Error() != "cdp: net::ERR_NAME_NOT_RESOLVED" {
		t.Errorf("got %v", err)
	}
	var ce *Error
	if err := p.c.Call(ctx(t), "", "Nope.nothing", nil, nil); !errors.As(err, &ce) || ce.Code != -32601 {
		t.Errorf("got %v", err)
	}
}

func TestBackIsEscapeOnYouTubeTV(t *testing.T) {
	f := &fake{url: "https://www.youtube.com/tv#/watch?v=x"}
	p := NewPage(connect(t, f))
	if err := p.Back(ctx(t)); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	var keys []string
	for _, c := range f.calls {
		if c.Method == "Input.dispatchKeyEvent" {
			var e struct{ Type, Key string }
			json.Unmarshal(c.Params, &e)
			keys = append(keys, e.Type+":"+e.Key)
		}
	}
	f.url = "https://example.com/a"
	f.mu.Unlock()
	if len(keys) != 2 || keys[0] != "rawKeyDown:Escape" || keys[1] != "keyUp:Escape" {
		t.Errorf("keys %v", keys)
	}
	if err := p.Back(ctx(t)); err != nil {
		t.Fatal(err)
	}
	if m := f.methods(); m[len(m)-1] != "Runtime.evaluate@s1" {
		t.Errorf("calls %v", m)
	}
}

func TestEvalRunsInTopFrame(t *testing.T) {
	f := &fake{url: "https://example.com/"}
	p := NewPage(connect(t, f))
	if err := p.Eval(ctx(t), "1+1"); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	last := f.calls[len(f.calls)-1]
	if last.Method != "Runtime.evaluate" || last.SessionID != "s1" {
		t.Fatalf("got %s@%s", last.Method, last.SessionID)
	}
	var params struct {
		Expression string `json:"expression"`
	}
	if err := json.Unmarshal(last.Params, &params); err != nil || params.Expression != "1+1" {
		t.Errorf("params %s", last.Params)
	}
}

func TestClosedBrowser(t *testing.T) {
	toR, toW := io.Pipe()
	fromR, fromW := io.Pipe()
	c := New(fromR, toW)
	go func() {
		br := bufio.NewReader(toR)
		br.ReadBytes(0) // take one command, then the browser goes
		fromW.Close()
	}()
	if err := c.Call(ctx(t), "", "Target.getTargets", nil, nil); !errors.Is(err, ErrClosed) {
		t.Errorf("got %v", err)
	}
	<-c.Done()
	if err := c.Call(ctx(t), "", "Target.getTargets", nil, nil); !errors.Is(err, ErrClosed) {
		t.Errorf("after close: %v", err)
	}
}

func TestIsYouTubeTV(t *testing.T) {
	for u, want := range map[string]bool{
		"https://www.youtube.com/tv":              true,
		"https://youtube.com/tv#/watch?v=x":       true,
		"https://www.youtube.com/tv/":             true,
		"https://www.youtube.com/watch?v=x":       false,
		"https://www.youtube.com.evil.example/tv": false,
		"https://www.youtube.com/tvshows":         false,
	} {
		if IsYouTubeTV(u) != want {
			t.Errorf("%s: %v", u, !want)
		}
	}
}

func TestRuntimeEventsDoNotStarveTargetEvents(t *testing.T) {
	toR, toW := io.Pipe()
	fromR, fromW := io.Pipe()
	c := New(fromR, toW)
	t.Cleanup(func() {
		c.Close()
		toR.Close()
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		defer fromW.Close()
		writeEv := func(method string) {
			b, _ := json.Marshal(message{Method: method, Params: json.RawMessage(`{}`)})
			_, _ = fromW.Write(append(b, 0))
		}
		// Flood console, context, and binding events before the consumer drains Events().
		for range 120 {
			writeEv("Runtime.consoleAPICalled")
			writeEv("Runtime.executionContextCreated")
			writeEv("Runtime.exceptionThrown")
		}
		for range 100 {
			writeEv("Runtime.bindingCalled")
		}
		writeEv("Target.targetInfoChanged")
	}()

	<-done
	gotTarget := false
	bindingCount := 0
	for ev := range c.Events() {
		switch ev.Method {
		case "Target.targetInfoChanged":
			gotTarget = true
		case "Runtime.bindingCalled":
			bindingCount++
		case "Runtime.consoleAPICalled", "Runtime.executionContextCreated", "Runtime.exceptionThrown":
			t.Fatalf("unexpected noisy runtime event delivered: %s", ev.Method)
		}
	}
	if !gotTarget {
		t.Fatal("Target.targetInfoChanged was starved by Runtime events")
	}
	if bindingCount == 0 || bindingCount > 32 {
		t.Fatalf("bindingCount = %d, want 1..32", bindingCount)
	}
}

func TestEvalBoolAndBindings(t *testing.T) {
	f := &fake{url: "https://www.youtube.com/tv#/watch?v=x"}
	p := NewPage(connect(t, f))

	v, err := p.EvalBool(ctx(t), "true")
	if err != nil || !v {
		t.Fatalf("EvalBool(true) = %v, %v", v, err)
	}
	v, err = p.EvalBool(ctx(t), "false")
	if err != nil || v {
		t.Fatalf("EvalBool(false) = %v, %v", v, err)
	}
	if _, err := p.EvalBool(ctx(t), "throw"); err == nil {
		t.Fatal("EvalBool(throw) succeeded, want error")
	}

	if err := p.AddBinding(ctx(t), "__testBind"); err != nil {
		t.Fatal(err)
	}
	if err := p.RemoveBinding(ctx(t), "__testBind"); err != nil {
		t.Fatal(err)
	}
	methods := f.methods()
	wantTail := []string{"Runtime.enable@s1", "Runtime.addBinding@s1", "Runtime.removeBinding@s1", "Runtime.disable@s1"}
	gotTail := methods[len(methods)-len(wantTail):]
	for i := range wantTail {
		if gotTail[i] != wantTail[i] {
			t.Fatalf("binding calls = %v, want tail %v", methods, wantTail)
		}
	}
}

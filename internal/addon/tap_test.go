package addon

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5-browser/internal/cdp"
	"github.com/HuskerMinion/techo5/echod/pkg/addonapi"
)

// fakeVideoStreamer simulates echod's video.stream ops backed by real temp Unix sockets and
// enforces echod's single-open-stream (CodeBusy) and no-show-after-stop (CodeBadRequest) rules.
type fakeVideoStreamer struct {
	dir          string
	waitShowRead bool // when true, do not read from video.sock until VideoStreamControl("show") runs
	stallRead    bool // when true, accept video.sock but never drain it (simulates wedged decoder)
	onOpen       func(id string)
	openErr      func() error
	askErr       error // the answer to App asking for a decoder; nil is busy
	asked        int
	mu           sync.Mutex
	seq          int
	activeID     string
	events       []string
	openReqs     []addonapi.VideoStreamOpen
	streams      map[string]*fakeStream
	showCh       chan string
	closeCh      chan string
	clocks       []string // VideoStreamClock calls, apart from events so other tests' event lists stay as they were
}

type fakeStream struct {
	id        string
	path      string
	ln        net.Listener
	startRead chan struct{}
	readOnce  sync.Once
	mu        sync.Mutex
	state     string
	conn      net.Conn
	data      bytes.Buffer
	done      chan struct{}
}

func newFakeVideoStreamer(t *testing.T, waitShowRead bool) *fakeVideoStreamer {
	t.Helper()
	return &fakeVideoStreamer{
		dir:          t.TempDir(),
		waitShowRead: waitShowRead,
		streams:      map[string]*fakeStream{},
		showCh:       make(chan string, 16),
		closeCh:      make(chan string, 16),
	}
}

// ask is echod's answer to an open with no panel lease: busy where there is a decoder.
func (f *fakeVideoStreamer) ask() (addonapi.VideoStreamOpened, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked++
	if f.askErr != nil {
		return addonapi.VideoStreamOpened{}, f.askErr
	}
	return addonapi.VideoStreamOpened{}, addonapi.Errorf(addonapi.CodeBusy, "video.stream.open requires an active DRM panel lease")
}

func (f *fakeVideoStreamer) VideoStreamOpen(_ context.Context, req addonapi.VideoStreamOpen) (addonapi.VideoStreamOpened, error) {
	if req.Width == addonapi.VideoStreamMinWidth && req.Height == addonapi.VideoStreamMinHeight { // App asking for a decoder before the lease
		return f.ask()
	}
	f.mu.Lock()
	openErr := f.openErr
	f.mu.Unlock()
	if openErr != nil {
		if err := openErr(); err != nil {
			return addonapi.VideoStreamOpened{}, err
		}
	}
	f.mu.Lock()
	if f.activeID != "" {
		if prev := f.streams[f.activeID]; prev != nil {
			prev.mu.Lock()
			stillOpen := prev.state != addonapi.VideoStreamStateStopped
			prev.mu.Unlock()
			if stillOpen {
				f.mu.Unlock()
				return addonapi.VideoStreamOpened{}, addonapi.Errorf(addonapi.CodeBusy, "a video stream is already open")
			}
		}
	}
	f.seq++
	id := fmt.Sprintf("vs-%d", f.seq)
	path := filepath.Join(f.dir, id+".sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		f.mu.Unlock()
		return addonapi.VideoStreamOpened{}, err
	}
	fs := &fakeStream{
		id:        id,
		path:      path,
		ln:        ln,
		startRead: make(chan struct{}),
		state:     addonapi.VideoStreamStateReady,
		done:      make(chan struct{}),
	}
	if !f.waitShowRead && !f.stallRead {
		close(fs.startRead)
	}
	f.streams[id] = fs
	f.activeID = id
	f.openReqs = append(f.openReqs, req)
	f.events = append(f.events, "open:"+id)
	onOpen := f.onOpen
	stall := f.stallRead
	f.mu.Unlock()

	go func() {
		defer close(fs.done)
		nc, err := ln.Accept()
		if err != nil {
			return
		}
		fs.mu.Lock()
		fs.conn = nc
		stopped := fs.state == addonapi.VideoStreamStateStopped
		fs.mu.Unlock()
		defer nc.Close()
		if stopped {
			return
		}
		if stall {
			<-fs.startRead
			return
		}
		<-fs.startRead
		buf := make([]byte, 32*1024)
		for {
			n, err := nc.Read(buf)
			if n > 0 {
				fs.mu.Lock()
				first := fs.data.Len() == 0
				fs.data.Write(buf[:n])
				fs.mu.Unlock()
				if first {
					f.mu.Lock()
					f.events = append(f.events, "data:"+id)
					f.mu.Unlock()
				}
			}
			if err != nil {
				return
			}
		}
	}()

	if onOpen != nil {
		onOpen(id)
	}
	return addonapi.VideoStreamOpened{ID: id, Socket: path}, nil
}

func (f *fakeVideoStreamer) VideoStreamControl(_ context.Context, id, action string) error {
	f.mu.Lock()
	fs := f.streams[id]
	if fs == nil {
		f.mu.Unlock()
		return addonapi.Errorf(addonapi.CodeNotFound, "no stream %q", id)
	}
	fs.mu.Lock()
	if fs.state == addonapi.VideoStreamStateStopped {
		fs.mu.Unlock()
		f.mu.Unlock()
		return addonapi.Errorf(addonapi.CodeBadRequest, "stream %q already stopped", id)
	}
	f.events = append(f.events, "control:"+id+":"+action)
	stall := f.stallRead
	switch action {
	case addonapi.VideoStreamActionShow:
		fs.state = addonapi.VideoStreamStatePlaying
	case addonapi.VideoStreamActionHide, addonapi.VideoStreamActionStop:
		fs.state = addonapi.VideoStreamStateStopped
		if f.activeID == id {
			f.activeID = ""
		}
		_ = fs.ln.Close()
		if fs.conn != nil {
			_ = fs.conn.Close()
		}
	}
	fs.mu.Unlock()
	f.mu.Unlock()

	if action == addonapi.VideoStreamActionShow {
		if !stall {
			fs.readOnce.Do(func() {
				select {
				case <-fs.startRead:
				default:
					close(fs.startRead)
				}
			})
		}
		select {
		case f.showCh <- id:
		default:
		}
	}
	return nil
}

func (f *fakeVideoStreamer) VideoStreamClock(_ context.Context, id string, clockMS, _ float64, paused bool, rate float64) error {
	f.mu.Lock()
	f.clocks = append(f.clocks, fmt.Sprintf("%s:%.0f:%v:%g", id, clockMS, paused, rate))
	f.mu.Unlock()
	return nil
}

func (f *fakeVideoStreamer) VideoStreamClose(_ context.Context, id string) error {
	f.mu.Lock()
	f.events = append(f.events, "close:"+id)
	fs := f.streams[id]
	if f.activeID == id {
		f.activeID = ""
	}
	f.mu.Unlock()
	if fs != nil {
		f.stopFakeStream(fs)
	}
	select {
	case f.closeCh <- id:
	default:
	}
	return nil
}

// stopStream simulates echod ending a stream on tap/error/preemption (marking it stopped and
// closing video.sock).
func (f *fakeVideoStreamer) stopStream(id string) {
	f.mu.Lock()
	fs := f.streams[id]
	if f.activeID == id {
		f.activeID = ""
	}
	f.mu.Unlock()
	if fs != nil {
		f.stopFakeStream(fs)
	}
}

func (f *fakeVideoStreamer) stopFakeStream(fs *fakeStream) {
	fs.mu.Lock()
	fs.state = addonapi.VideoStreamStateStopped
	conn := fs.conn
	fs.mu.Unlock()
	_ = fs.ln.Close()
	if conn != nil {
		_ = conn.Close()
	}
	fs.readOnce.Do(func() {
		select {
		case <-fs.startRead:
		default:
			close(fs.startRead)
		}
	})
}

func (f *fakeVideoStreamer) streamData(id string) []byte {
	f.mu.Lock()
	fs := f.streams[id]
	f.mu.Unlock()
	if fs == nil {
		return nil
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return append([]byte(nil), fs.data.Bytes()...)
}

func (f *fakeVideoStreamer) waitDataLen(t *testing.T, id string, want int) []byte {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if b := f.streamData(id); len(b) >= want {
			return b
		}
		time.Sleep(5 * time.Millisecond)
	}
	b := f.streamData(id)
	t.Fatalf("stream %s got %d bytes, want at least %d", id, len(b), want)
	return nil
}

func (f *fakeVideoStreamer) eventList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.events...)
}

// testWSClient dials a ws://127.0.0.1:... endpoint using raw RFC 6455 frames for unit tests.
type testWSClient struct {
	conn net.Conn
	br   *bufio.Reader
}

func dialTestWS(rawURL string) (*testWSClient, int, error) {
	return dialTestWSWithOrigin(rawURL, "https://www.youtube.com")
}

func dialTestWSWithOrigin(rawURL, origin string) (*testWSClient, int, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, 0, err
	}
	conn, err := net.DialTimeout("tcp", u.Host, 2*time.Second)
	if err != nil {
		return nil, 0, err
	}
	var keyRaw [16]byte
	_, _ = rand.Read(keyRaw[:])
	key := base64.StdEncoding.EncodeToString(keyRaw[:])
	originLine := ""
	if origin != "" {
		originLine = "Origin: " + origin + "\r\n"
	}
	req := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\n%sUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
		u.RequestURI(), u.Host, originLine, key)
	if _, err := conn.Write([]byte(req)); err != nil {
		conn.Close()
		return nil, 0, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		conn.Close()
		return nil, 0, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		conn.Close()
		return nil, resp.StatusCode, nil
	}
	sum := sha1.Sum([]byte(key + wsGUID))
	wantAccept := base64.StdEncoding.EncodeToString(sum[:])
	if resp.Header.Get("Sec-WebSocket-Accept") != wantAccept {
		conn.Close()
		return nil, resp.StatusCode, fmt.Errorf("bad Sec-WebSocket-Accept")
	}
	return &testWSClient{conn: conn, br: br}, resp.StatusCode, nil
}

func (c *testWSClient) sendBinary(payload []byte) error {
	var hdr []byte
	hdr = append(hdr, 0x80|wsOpBinary)
	n := len(payload)
	switch {
	case n < 126:
		hdr = append(hdr, 0x80|byte(n))
	case n <= 0xffff:
		hdr = append(hdr, 0x80|126, byte(n>>8), byte(n))
	default:
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		hdr = append(hdr, 0x80|127)
		hdr = append(hdr, ext[:]...)
	}
	mask := [4]byte{0x12, 0x34, 0x56, 0x78}
	hdr = append(hdr, mask[:]...)
	masked := make([]byte, n)
	for i := range payload {
		masked[i] = payload[i] ^ mask[i&3]
	}
	if _, err := c.conn.Write(hdr); err != nil {
		return err
	}
	_, err := c.conn.Write(masked)
	return err
}

func (c *testWSClient) close() { _ = c.conn.Close() }

func tapInitFrame(w, h uint16, timescale uint32, body []byte) []byte {
	out := make([]byte, 9+len(body))
	out[0] = tapTagInit
	binary.BigEndian.PutUint16(out[1:3], w)
	binary.BigEndian.PutUint16(out[3:5], h)
	binary.BigEndian.PutUint32(out[5:9], timescale)
	copy(out[9:], body)
	return out
}

func tapSegFrame(body []byte) []byte {
	out := make([]byte, 1+len(body))
	out[0] = tapTagSeg
	copy(out[1:], body)
	return out
}

func tapResetFrame(reason string) []byte {
	return append([]byte{tapTagReset}, []byte(reason)...)
}

func tapPauseFrame() []byte {
	return []byte{tapTagPause}
}

// buildTestMoofMdat builds a minimal valid ISO-BMFF moof+mdat segment with explicit first-sample
// keyframe/non-keyframe flags for testing isMoofKeyframe and re-show behavior.
func buildTestMoofMdat(keyframe bool, payload []byte) []byte {
	box := func(typ string, parts ...[]byte) []byte {
		var body []byte
		for _, p := range parts {
			body = append(body, p...)
		}
		out := make([]byte, 8+len(body))
		binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
		copy(out[4:8], typ)
		copy(out[8:], body)
		return out
	}
	fullBox := func(typ string, ver byte, flags uint32, parts ...[]byte) []byte {
		vf := []byte{ver, byte(flags >> 16), byte(flags >> 8), byte(flags)}
		return box(typ, append([][]byte{vf}, parts...)...)
	}
	u32 := func(v uint32) []byte {
		b := make([]byte, 4)
		binary.BigEndian.PutUint32(b, v)
		return b
	}
	firstFlags := uint32(0x02000000)
	if !keyframe {
		firstFlags = 0x01010000 // bit 16 = sample_is_non_sync_sample
	}
	tfhd := fullBox("tfhd", 0, 0, u32(1))
	trun := fullBox("trun", 0, 0x000004, u32(1), u32(firstFlags))
	moof := box("moof", box("traf", tfhd, trun))
	mdat := box("mdat", payload)
	return append(moof, mdat...)
}

func TestTapWebSocketTokenOriginAndSingleConnection(t *testing.T) {
	vs := newFakeVideoStreamer(t, false)
	tap, err := NewTap(vs)
	if err != nil {
		t.Fatal(err)
	}
	defer tap.Close()

	u, err := url.Parse(tap.URL())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(u.Host, "127.0.0.1:") {
		t.Fatalf("expected loopback host, got %q", u.Host)
	}
	if len(u.Query().Get("token")) != 32 {
		t.Fatalf("expected 128-bit hex token, got %q", u.Query().Get("token"))
	}

	// Disallowed origins are rejected even with the valid token.
	for _, badOrigin := range []string{
		"",
		"null",
		"http://www.youtube.com",
		"https://evil.example",
		"https://youtube.com.evil.example",
		"https://www.youtube.com:8443",
		"https://www.youtube.com/path",
	} {
		if _, code, err := dialTestWSWithOrigin(tap.URL(), badOrigin); err != nil || code != http.StatusForbidden {
			t.Fatalf("origin %q: code=%d err=%v, want 403", badOrigin, code, err)
		}
	}

	// Missing token -> 403.
	if _, code, err := dialTestWS("ws://" + u.Host + "/tap"); err != nil || code != http.StatusForbidden {
		t.Fatalf("missing token: code=%d err=%v, want 403", code, err)
	}
	// Wrong token -> 403.
	if _, code, err := dialTestWS("ws://" + u.Host + "/tap?token=" + strings.Repeat("0", 32)); err != nil || code != http.StatusForbidden {
		t.Fatalf("wrong token: code=%d err=%v, want 403", code, err)
	}

	// Valid token + YouTube origin -> 101.
	c1, code, err := dialTestWSWithOrigin(tap.URL(), "https://m.youtube.com")
	if err != nil || code != http.StatusSwitchingProtocols {
		t.Fatalf("valid token: code=%d err=%v, want 101", code, err)
	}
	defer c1.close()

	// Second concurrent connection -> 409 Conflict.
	if _, code, err := dialTestWS(tap.URL()); err != nil || code != http.StatusConflict {
		t.Fatalf("second concurrent ws: code=%d err=%v, want 409", code, err)
	}

	// Once the first disconnects, a new valid connection succeeds.
	c1.close()
	deadline := time.Now().Add(2 * time.Second)
	for {
		c2, code, err := dialTestWSWithOrigin(tap.URL(), "https://youtu.be")
		if err == nil && code == http.StatusSwitchingProtocols {
			c2.close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("reconnect after close failed: code=%d err=%v", code, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestTapConnectionCapAndRateLimiter(t *testing.T) {
	// Verify logRateLimiter bounds burst, tracks suppressed count, and refills after interval.
	lim := newLogRateLimiter(2, 10*time.Second)
	t0 := time.Unix(1000, 0)
	if ok, sup := lim.allow(t0); !ok || sup != 0 {
		t.Fatalf("1st allow = %v, %d", ok, sup)
	}
	if ok, sup := lim.allow(t0); !ok || sup != 0 {
		t.Fatalf("2nd allow = %v, %d", ok, sup)
	}
	if ok, _ := lim.allow(t0); ok {
		t.Fatal("3rd allow should be rate-limited")
	}
	if ok, _ := lim.allow(t0.Add(5 * time.Second)); ok {
		t.Fatal("4th allow before interval should be rate-limited")
	}
	if ok, sup := lim.allow(t0.Add(10 * time.Second)); !ok || sup != 2 {
		t.Fatalf("after refill: allow=%v sup=%d, want true, 2", ok, sup)
	}

	// Verify limitListener enforces tapMaxConns and closes cleanly while saturated.
	vs := newFakeVideoStreamer(t, false)
	tap, err := NewTap(vs)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(tap.URL())

	// Hold tapMaxConns idle TCP connections open (never sending headers yet).
	held := make([]net.Conn, 0, tapMaxConns)
	for range tapMaxConns {
		c, err := net.DialTimeout("tcp", u.Host, time.Second)
		if err != nil {
			t.Fatalf("dial held conn: %v", err)
		}
		held = append(held, c)
	}
	t.Cleanup(func() {
		for _, c := range held {
			_ = c.Close()
		}
	})

	// Wait briefly so all tapMaxConns slots are accepted by the server.
	time.Sleep(40 * time.Millisecond)

	// An extra HTTP request should block until a slot frees up.
	done := make(chan int, 1)
	go func() {
		_, code, _ := dialTestWS(tap.URL())
		done <- code
	}()
	select {
	case code := <-done:
		t.Fatalf("connection beyond tapMaxConns was served immediately (code=%d)", code)
	case <-time.After(80 * time.Millisecond):
	}

	// Closing one held connection unblocks the waiting request.
	_ = held[0].Close()
	select {
	case code := <-done:
		if code != http.StatusSwitchingProtocols {
			t.Fatalf("unblocked ws code = %d, want 101", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiting request did not unblock after slot freed")
	}

	// Closing Tap while connections remain open must not deadlock.
	closeDone := make(chan struct{})
	go func() {
		tap.Close()
		close(closeDone)
	}()
	select {
	case <-closeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Tap.Close deadlocked with saturated listener")
	}
}

func TestTapStreamOpenWriteShowSequence(t *testing.T) {
	vs := newFakeVideoStreamer(t, false)
	tap, err := NewTap(vs)
	if err != nil {
		t.Fatal(err)
	}
	defer tap.Close()

	ws, code, err := dialTestWS(tap.URL())
	if err != nil || code != http.StatusSwitchingProtocols {
		t.Fatalf("dial ws: code=%d err=%v", code, err)
	}
	defer ws.close()

	initBytes := []byte("FTYP+MOOV-SYNTHETIC")
	seg1 := []byte("MOOF1+MDAT1-KEYFRAME")
	seg2 := []byte("MOOF2+MDAT2-NEXT")

	if err := ws.sendBinary(tapInitFrame(854, 480, 90000, initBytes)); err != nil {
		t.Fatal(err)
	}
	// init alone opens and writes init bytes, but does NOT send control "show" yet.
	vs.waitDataLen(t, "vs-1", len(initBytes))
	select {
	case id := <-vs.showCh:
		t.Fatalf("show called before first moof+mdat: %s", id)
	case <-time.After(50 * time.Millisecond):
	}

	// First moof+mdat writes bytes and sends control "show".
	if err := ws.sendBinary(tapSegFrame(seg1)); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-vs.showCh:
		if id != "vs-1" {
			t.Fatalf("show id=%q, want vs-1", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for control show")
	}

	// Second moof+mdat appends cleanly without calling show again.
	if err := ws.sendBinary(tapSegFrame(seg2)); err != nil {
		t.Fatal(err)
	}
	wantAll := append(append(append([]byte(nil), initBytes...), seg1...), seg2...)
	got := vs.waitDataLen(t, "vs-1", len(wantAll))
	if !bytes.Equal(got, wantAll) {
		t.Fatalf("socket bytes = %q, want %q", got, wantAll)
	}

	// Verify open request fields and ordering: open -> data -> control:show.
	vs.mu.Lock()
	reqs := append([]addonapi.VideoStreamOpen(nil), vs.openReqs...)
	vs.mu.Unlock()
	if len(reqs) != 1 || reqs[0].Codec != "h264" || reqs[0].Container != "fmp4" || reqs[0].Width != 854 || reqs[0].Height != 480 {
		t.Fatalf("open reqs = %+v", reqs)
	}
	evs := vs.eventList()
	wantEvs := []string{"open:vs-1", "data:vs-1", "control:vs-1:show"}
	if fmt.Sprint(evs) != fmt.Sprint(wantEvs) {
		t.Fatalf("events = %v, want %v", evs, wantEvs)
	}
}

func TestTapStoppedThenReopenOnReset(t *testing.T) {
	orig := TapReshowAfter
	TapReshowAfter = 50 * time.Millisecond
	t.Cleanup(func() { TapReshowAfter = orig })

	vs := newFakeVideoStreamer(t, false)
	tap, err := NewTap(vs)
	if err != nil {
		t.Fatal(err)
	}
	defer tap.Close()

	ws, _, err := dialTestWS(tap.URL())
	if err != nil {
		t.Fatal(err)
	}
	defer ws.close()

	init1 := []byte("INIT1")
	seg1 := buildTestMoofMdat(true, []byte("SEG1"))
	_ = ws.sendBinary(tapInitFrame(854, 480, 1000, init1))
	_ = ws.sendBinary(tapSegFrame(seg1))
	if id := <-vs.showCh; id != "vs-1" {
		t.Fatalf("got show %q", id)
	}

	// User taps video -> echod emits stopped with reason "tap". Before TapReshowAfter, segments
	// are ignored; a leave_watch reset clears pending re-show so picking a new video opens vs-2
	// right away.
	vs.stopStream("vs-1")
	tap.HandleState(addonapi.VideoStreamState{ID: "vs-1", State: addonapi.VideoStreamStateStopped, Reason: addonapi.VideoStreamReasonTap})
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("SEG1-IGNORED"))))
	select {
	case id := <-vs.showCh:
		t.Fatalf("did not expect immediate reshow before TapReshowAfter, got %s", id)
	case <-time.After(15 * time.Millisecond):
	}

	_ = ws.sendBinary(tapResetFrame("leave_watch"))
	_ = ws.sendBinary(tapInitFrame(1280, 720, 1000, []byte("INIT2")))
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("SEG2"))))
	select {
	case id := <-vs.showCh:
		if id != "vs-2" {
			t.Fatalf("show %q, want vs-2", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reopened stream did not show")
	}

	// Error stop does NOT auto-reshow even after TapReshowAfter; a new video's init opens vs-3.
	vs.stopStream("vs-2")
	tap.HandleState(addonapi.VideoStreamState{ID: "vs-2", State: addonapi.VideoStreamStateStopped, Reason: addonapi.VideoStreamReasonError})
	time.Sleep(TapReshowAfter + 20*time.Millisecond)
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("NO-RESHOW"))))
	select {
	case id := <-vs.showCh:
		t.Fatalf("error-stopped stream should not auto-reshow, got %s", id)
	case <-time.After(40 * time.Millisecond):
	}

	_ = ws.sendBinary(tapInitFrame(854, 480, 1000, []byte("INIT3")))
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("SEG3"))))
	select {
	case id := <-vs.showCh:
		if id != "vs-3" {
			t.Fatalf("show %q, want vs-3", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("third stream did not show")
	}
}

func TestTapReshowAfterTapAndTouchInactivity(t *testing.T) {
	orig := TapReshowAfter
	TapReshowAfter = 5 * time.Second
	t.Cleanup(func() { TapReshowAfter = orig })

	vs := newFakeVideoStreamer(t, false)
	tap, err := NewTap(vs)
	if err != nil {
		t.Fatal(err)
	}
	defer tap.Close()

	var clockMu sync.Mutex
	curTime := time.Unix(1000, 0)
	tap.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		curTime = curTime.Add(d)
		clockMu.Unlock()
	}

	ws, _, err := dialTestWS(tap.URL())
	if err != nil {
		t.Fatal(err)
	}
	defer ws.close()

	init1 := []byte("FTYP+MOOV-CACHED")
	seg1 := buildTestMoofMdat(true, []byte("KEY1"))
	_ = ws.sendBinary(tapInitFrame(854, 480, 1000, init1))
	_ = ws.sendBinary(tapSegFrame(seg1))
	if id := <-vs.showCh; id != "vs-1" {
		t.Fatalf("show %q", id)
	}

	// Tap ends vs-1 at t=0.
	vs.stopStream("vs-1")
	tap.HandleState(addonapi.VideoStreamState{ID: "vs-1", State: addonapi.VideoStreamStateStopped, Reason: addonapi.VideoStreamReasonTap})

	// At t=3s (< 5s): keyframe does not re-show.
	advance(3 * time.Second)
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("TOO-EARLY"))))
	select {
	case id := <-vs.showCh:
		t.Fatalf("reshowed too early at 3s: %s", id)
	case <-time.After(40 * time.Millisecond):
	}

	// Touch in Chromium at t=3s pushes the 5s timer to t=8s.
	tap.NoteTouch()
	advance(4 * time.Second) // t=7s (4s after last touch < 5s)
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("STILL-EARLY"))))
	select {
	case id := <-vs.showCh:
		t.Fatalf("reshowed 4s after NoteTouch: %s", id)
	case <-time.After(40 * time.Millisecond):
	}

	// At t=8s (5s after last touch): non-keyframe is skipped; next keyframe re-opens from cached init.
	advance(1 * time.Second)
	nonKey := buildTestMoofMdat(false, []byte("DELTA-SKIP"))
	_ = ws.sendBinary(tapSegFrame(nonKey))
	select {
	case id := <-vs.showCh:
		t.Fatalf("reshowed on non-keyframe: %s", id)
	case <-time.After(40 * time.Millisecond):
	}

	keyReshow := buildTestMoofMdat(true, []byte("KEY-RESHOW"))
	segNext := buildTestMoofMdat(false, []byte("FOLLOWUP"))
	_ = ws.sendBinary(tapSegFrame(keyReshow))
	select {
	case id := <-vs.showCh:
		if id != "vs-2" {
			t.Fatalf("reshow id = %q, want vs-2", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("did not re-open and show after 5s idle + keyframe")
	}

	_ = ws.sendBinary(tapSegFrame(segNext))
	want := append(append(append([]byte(nil), init1...), keyReshow...), segNext...)
	got := vs.waitDataLen(t, "vs-2", len(want))
	if !bytes.Equal(got, want) {
		t.Fatalf("reshowed stream bytes mismatch (got %d, want %d)", len(got), len(want))
	}
}

func TestTapReshowCanceledByPauseCanReshowAndCloseStream(t *testing.T) {
	orig := TapReshowAfter
	TapReshowAfter = 10 * time.Millisecond
	t.Cleanup(func() { TapReshowAfter = orig })

	cases := []struct {
		name   string
		cancel func(tap *Tap, ws *testWSClient)
	}{
		{
			name: "video pause frame cancels reshow",
			cancel: func(_ *Tap, ws *testWSClient) {
				_ = ws.sendBinary(tapPauseFrame())
				time.Sleep(20 * time.Millisecond)
			},
		},
		{
			name: "canReshow false (video.paused / non-watch) skips reshow",
			cancel: func(tap *Tap, _ *testWSClient) {
				tap.SetCanReshow(func() bool { return false })
			},
		},
		{
			name: "CancelReshow cancels reshow",
			cancel: func(tap *Tap, _ *testWSClient) {
				tap.CancelReshow("strip back")
			},
		},
		{
			name: "CloseStream cancels reshow",
			cancel: func(tap *Tap, _ *testWSClient) {
				tap.CloseStream("left watch page")
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vs := newFakeVideoStreamer(t, false)
			tap, err := NewTap(vs)
			if err != nil {
				t.Fatal(err)
			}
			defer tap.Close()

			ws, _, err := dialTestWS(tap.URL())
			if err != nil {
				t.Fatal(err)
			}
			defer ws.close()

			_ = ws.sendBinary(tapInitFrame(854, 480, 1000, []byte("INIT")))
			_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("K1"))))
			if id := <-vs.showCh; id != "vs-1" {
				t.Fatalf("show %q", id)
			}

			vs.stopStream("vs-1")
			tap.HandleState(addonapi.VideoStreamState{ID: "vs-1", State: addonapi.VideoStreamStateStopped, Reason: addonapi.VideoStreamReasonTap})

			tc.cancel(tap, ws)
			time.Sleep(TapReshowAfter + 20*time.Millisecond)
			_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("K2"))))
			select {
			case id := <-vs.showCh:
				t.Fatalf("unexpected reshow after cancel: %s", id)
			case <-time.After(50 * time.Millisecond):
			}
		})
	}
}

func TestTapEarlyStoppedEventBeforeOpenReturns(t *testing.T) {
	vs := newFakeVideoStreamer(t, false)
	tap, err := NewTap(vs)
	if err != nil {
		t.Fatal(err)
	}
	defer tap.Close()

	// Fire HandleState(Stopped) synchronously inside VideoStreamOpen before it returns to Tap.
	vs.onOpen = func(id string) {
		vs.stopStream(id)
		tap.HandleState(addonapi.VideoStreamState{
			ID:     id,
			State:  addonapi.VideoStreamStateStopped,
			Reason: addonapi.VideoStreamReasonPreempted,
		})
	}

	ws, _, err := dialTestWS(tap.URL())
	if err != nil {
		t.Fatal(err)
	}
	defer ws.close()

	_ = ws.sendBinary(tapInitFrame(854, 480, 1000, []byte("INIT")))
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("K1"))))

	select {
	case id := <-vs.showCh:
		t.Fatalf("show called on stream stopped before open returned: %s", id)
	case <-time.After(80 * time.Millisecond):
	}
}

func TestTapStalledWriteInShowingCallsVideoStreamClose(t *testing.T) {
	vs := newFakeVideoStreamer(t, false)
	vs.stallRead = true
	tap, err := NewTap(vs)
	if err != nil {
		t.Fatal(err)
	}
	tap.writeTimeout = 60 * time.Millisecond
	defer tap.Close()

	ws, _, err := dialTestWS(tap.URL())
	if err != nil {
		t.Fatal(err)
	}
	defer ws.close()

	// Small init + first seg fit into the 1 MiB socket send buffer so stream enters tapShowing.
	_ = ws.sendBinary(tapInitFrame(854, 480, 1000, []byte("INIT")))
	_ = ws.sendBinary(tapSegFrame([]byte("SEG1")))
	select {
	case id := <-vs.showCh:
		if id != "vs-1" {
			t.Fatalf("show %q", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stream did not show")
	}

	// Send large segments to fill the stalled Unix socket buffer until writeAllDeadline times out.
	chunk := bytes.Repeat([]byte("X"), 512*1024)
	for range 12 {
		if err := ws.sendBinary(tapSegFrame(chunk)); err != nil {
			t.Fatal(err)
		}
	}

	select {
	case id := <-vs.closeCh:
		if id != "vs-1" {
			t.Fatalf("closed %q, want vs-1", id)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stalled write in tapShowing did not call VideoStreamClose")
	}
}

// A large first keyframe segment (> Unix socket buffer) must still trigger show and deliver all
// bytes cleanly when the peer only starts reading video.sock after control "show" (real echod).
func TestTapLargeFirstSegDoesNotDeadlock(t *testing.T) {
	vs := newFakeVideoStreamer(t, true)
	tap, err := NewTap(vs)
	if err != nil {
		t.Fatal(err)
	}
	defer tap.Close()

	ws, _, err := dialTestWS(tap.URL())
	if err != nil {
		t.Fatal(err)
	}
	defer ws.close()

	initBytes := []byte("INIT-HDR")
	bigSeg := bytes.Repeat([]byte("K"), 1<<20) // 1 MiB > default Linux Unix socket buffer
	if err := ws.sendBinary(tapInitFrame(1280, 720, 90000, initBytes)); err != nil {
		t.Fatal(err)
	}
	if err := ws.sendBinary(tapSegFrame(bigSeg)); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-vs.showCh:
		if id != "vs-1" {
			t.Fatalf("show %q", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("deadlocked waiting for show on large first segment")
	}
	got := vs.waitDataLen(t, "vs-1", len(initBytes)+len(bigSeg))
	if !bytes.Equal(got[:len(initBytes)], initBytes) || !bytes.Equal(got[len(initBytes):], bigSeg) {
		t.Fatalf("large segment bytes corrupted (got %d bytes)", len(got))
	}
}

func TestTapNavigationAwayClosesStreamAndFBDevNeverTaps(t *testing.T) {
	vs := newFakeVideoStreamer(t, false)
	evCh := make(chan map[string]any, 4)

	panel := &drmFakePanel{lease: Lease{
		Kind:        addonapi.PanelDRM,
		Device:      "/dev/dri/card0",
		Connector:   "DSI-1",
		Width:       480,
		Height:      960,
		Rotation:    270,
		AudioSocket: "/run/techo5-addons/techo5-browser/audio.sock",
		SeatSocket:  "/run/techo5-addons/techo5-browser/seat.sock",
	}}

	tapURLCh := make(chan string, 1)
	var app *App
	app = &App{
		Panel:       panel,
		VideoStream: vs,
		VideoTap:    true,
		Run: func(ctx context.Context, lease Lease, u string, onControl func(*cdp.Conn)) error {
			tapURLCh <- app.TapURL()
			toR, toW := io.Pipe()
			fromR, fromW := io.Pipe()
			var wmu sync.Mutex
			writeMsg := func(b []byte) {
				wmu.Lock()
				_, _ = fromW.Write(append(b, 0))
				wmu.Unlock()
			}
			evDone := make(chan struct{})
			go func() {
				defer close(evDone)
				for {
					select {
					case <-ctx.Done():
						return
					case ev, ok := <-evCh:
						if !ok {
							return
						}
						b, _ := json.Marshal(ev)
						writeMsg(b)
					}
				}
			}()
			go func() {
				defer func() {
					<-evDone
					fromW.Close()
				}()
				br := bufio.NewReader(toR)
				for {
					line, err := br.ReadBytes(0)
					if err != nil {
						return
					}
					var m struct {
						ID     int64  `json:"id"`
						Method string `json:"method"`
					}
					_ = json.Unmarshal(line[:len(line)-1], &m)
					res := `{}`
					switch m.Method {
					case "Target.getTargets":
						res = `{"targetInfos":[{"targetId":"p","type":"page","url":"https://www.youtube.com/tv#/watch?v=abc"}]}`
					case "Target.attachToTarget":
						res = `{"sessionId":"s1"}`
					}
					out, _ := json.Marshal(map[string]any{"id": m.ID, "result": json.RawMessage(res)})
					writeMsg(out)
				}
			}()
			c := cdp.New(fromR, toW)
			onControl(c)
			<-ctx.Done()
			c.Close()
			return nil
		},
	}
	t.Cleanup(app.Close)

	if err := app.Show(tctx(t), YouTubeURL+"#/watch?v=abc"); err != nil {
		t.Fatal(err)
	}
	tapURL := <-tapURLCh
	if tapURL == "" {
		t.Fatal("expected non-empty TapURL on DRM lease with SeatSocket")
	}

	ws, code, err := dialTestWS(tapURL)
	if err != nil || code != http.StatusSwitchingProtocols {
		t.Fatalf("dial tap ws: code=%d err=%v", code, err)
	}
	defer ws.close()

	_ = ws.sendBinary(tapInitFrame(854, 480, 1000, []byte("INIT")))
	_ = ws.sendBinary(tapSegFrame([]byte("SEG1")))
	select {
	case id := <-vs.showCh:
		if id != "vs-1" {
			t.Fatalf("show %q", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stream did not show")
	}

	// Simulate page on watch page, then navigating back to YouTube TV home (#/).
	evCh <- map[string]any{
		"method": "Target.targetInfoChanged",
		"params": map[string]any{"targetInfo": map[string]string{
			"targetId": "p", "type": "page", "url": "https://www.youtube.com/tv#/watch?v=abc",
		}},
	}
	evCh <- map[string]any{
		"method": "Target.targetInfoChanged",
		"params": map[string]any{"targetInfo": map[string]string{
			"targetId": "p", "type": "page", "url": "https://www.youtube.com/tv#/",
		}},
	}

	select {
	case id := <-vs.closeCh:
		if id != "vs-1" {
			t.Fatalf("closed %q, want vs-1", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("navigating away from watch page did not close video.stream")
	}
	app.Close()

	// Framebuffer leases never start a tap even when VideoTap is true.
	fbPanel := &drmFakePanel{lease: Lease{Kind: addonapi.PanelFBDev, Device: "/dev/fb0", Width: 480, Height: 960}}
	fbURLCh := make(chan string, 1)
	var fbApp *App
	fbApp = &App{
		Panel:       fbPanel,
		VideoStream: vs,
		VideoTap:    true,
		Run: func(ctx context.Context, _ Lease, _ string, _ func(*cdp.Conn)) error {
			fbURLCh <- fbApp.TapURL()
			<-ctx.Done()
			return nil
		},
	}
	t.Cleanup(fbApp.Close)
	if err := fbApp.Show(tctx(t), YouTubeURL); err != nil {
		t.Fatal(err)
	}
	if u := <-fbURLCh; u != "" {
		t.Fatalf("framebuffer lease got TapURL %q, want empty", u)
	}
}

func TestAppTouchReshowStripCancelAndLogBindingGating(t *testing.T) {
	origReshow := TapReshowAfter
	TapReshowAfter = 80 * time.Millisecond
	t.Cleanup(func() { TapReshowAfter = origReshow })

	vs := newFakeVideoStreamer(t, false)
	evCh := make(chan map[string]any, 16)

	var cdpMu sync.Mutex
	curURL := "https://example.com/"
	videoPlaying := true
	var methods []string

	panel := &drmFakePanel{lease: Lease{
		Kind:        addonapi.PanelDRM,
		Device:      "/dev/dri/card0",
		Connector:   "DSI-1",
		Width:       960,
		Height:      480,
		Rotation:    0,
		AudioSocket: "/run/techo5-addons/techo5-browser/audio.sock",
		SeatSocket:  "/run/techo5-addons/techo5-browser/seat.sock",
	}}

	tapURLCh := make(chan string, 1)
	var app *App
	app = &App{
		Panel:       panel,
		VideoStream: vs,
		VideoTap:    true,
		Run: func(ctx context.Context, _ Lease, _ string, onControl func(*cdp.Conn)) error {
			tapURLCh <- app.TapURL()
			toR, toW := io.Pipe()
			fromR, fromW := io.Pipe()
			var wmu sync.Mutex
			writeMsg := func(b []byte) {
				wmu.Lock()
				_, _ = fromW.Write(append(b, 0))
				wmu.Unlock()
			}
			evDone := make(chan struct{})
			go func() {
				defer close(evDone)
				for {
					select {
					case <-ctx.Done():
						return
					case ev := <-evCh:
						b, _ := json.Marshal(ev)
						writeMsg(b)
					}
				}
			}()
			go func() {
				defer func() {
					<-evDone
					fromW.Close()
				}()
				br := bufio.NewReader(toR)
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
					_ = json.Unmarshal(line[:len(line)-1], &m)
					cdpMu.Lock()
					methods = append(methods, m.Method)
					u := curURL
					playing := videoPlaying
					cdpMu.Unlock()
					res := `{}`
					switch m.Method {
					case "Target.getTargets":
						b, _ := json.Marshal(map[string]any{"targetInfos": []cdp.Target{{ID: "p", Type: "page", URL: u}}})
						res = string(b)
					case "Target.attachToTarget":
						res = `{"sessionId":"s1"}`
					case "Runtime.evaluate":
						var p struct {
							ReturnByValue bool `json:"returnByValue"`
						}
						_ = json.Unmarshal(m.Params, &p)
						if p.ReturnByValue {
							if playing {
								res = `{"result":{"type":"boolean","value":true}}`
							} else {
								res = `{"result":{"type":"boolean","value":false}}`
							}
						}
					}
					out, _ := json.Marshal(map[string]any{"id": m.ID, "result": json.RawMessage(res)})
					writeMsg(out)
				}
			}()
			c := cdp.New(fromR, toW)
			onControl(c)
			<-ctx.Done()
			c.Close()
			return nil
		},
	}
	t.Cleanup(app.Close)

	if err := app.Show(tctx(t), "https://example.com/"); err != nil {
		t.Fatal(err)
	}
	tapURL := <-tapURLCh

	// Non-YouTube page must NOT bind Runtime.addBinding.
	evCh <- map[string]any{
		"method": "Target.targetInfoChanged",
		"params": map[string]any{"targetInfo": map[string]string{
			"targetId": "p", "type": "page", "url": "https://example.com/",
		}},
	}
	time.Sleep(40 * time.Millisecond)
	cdpMu.Lock()
	for _, m := range methods {
		if m == "Runtime.addBinding" || m == "Runtime.enable" {
			cdpMu.Unlock()
			t.Fatalf("unexpected %s on non-YouTube page", m)
		}
	}
	cdpMu.Unlock()

	// Navigating to YouTube watch binds Runtime.addBinding.
	cdpMu.Lock()
	curURL = "https://www.youtube.com/tv#/watch?v=abc"
	cdpMu.Unlock()
	evCh <- map[string]any{
		"method": "Target.targetInfoChanged",
		"params": map[string]any{"targetInfo": map[string]string{
			"targetId": "p", "type": "page", "url": "https://www.youtube.com/tv#/watch?v=abc",
		}},
	}
	waitMethod := func(want string) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			cdpMu.Lock()
			for _, m := range methods {
				if m == want {
					cdpMu.Unlock()
					return
				}
			}
			cdpMu.Unlock()
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for CDP method %s", want)
	}
	waitMethod("Runtime.addBinding")

	// Start stream vs-1, tap to end it, verify App.Touch pushes reshow back and reshow works when
	// playing on watch page, and verify strip Home cancels reshow.
	ws, _, err := dialTestWS(tapURL)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.close()

	_ = ws.sendBinary(tapInitFrame(854, 480, 1000, []byte("INIT")))
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("K1"))))
	if id := <-vs.showCh; id != "vs-1" {
		t.Fatalf("show %q", id)
	}

	// Tap hardware video -> ends vs-1.
	vs.stopStream("vs-1")
	app.VideoStreamState(addonapi.VideoStreamState{ID: "vs-1", State: addonapi.VideoStreamStateStopped, Reason: addonapi.VideoStreamReasonTap})

	// Touch in Chromium while YouTube UI is up: passes through normally and delays reshow.
	time.Sleep(50 * time.Millisecond)
	if err := app.Touch(tctx(t), PanelTouch{Phase: "down", ID: 1, X: 400, Y: 240}); err != nil {
		t.Fatal(err)
	}
	if err := app.Touch(tctx(t), PanelTouch{Phase: "up", ID: 1, X: 400, Y: 240}); err != nil {
		t.Fatal(err)
	}
	// Right after touch (< TapReshowAfter), keyframe must not reshow.
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("K-EARLY"))))
	select {
	case id := <-vs.showCh:
		t.Fatalf("reshowed right after App.Touch: %s", id)
	case <-time.After(30 * time.Millisecond):
	}

	// After TapReshowAfter elapses with no touch, keyframe re-opens vs-2 because videoPlaying==true.
	time.Sleep(TapReshowAfter)
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("K-RESHOW"))))
	select {
	case id := <-vs.showCh:
		if id != "vs-2" {
			t.Fatalf("show %q, want vs-2", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("did not reshow after touch inactivity")
	}

	// Tap again -> ends vs-2. Now tap strip Back button -> cancels pending reshow.
	vs.stopStream("vs-2")
	app.VideoStreamState(addonapi.VideoStreamState{ID: "vs-2", State: addonapi.VideoStreamStateStopped, Reason: addonapi.VideoStreamReasonTap})
	// First touch shows strip, second touch taps Back button at (20, 20).
	_ = app.Touch(tctx(t), PanelTouch{Phase: "down", ID: 2, X: 400, Y: 240})
	_ = app.Touch(tctx(t), PanelTouch{Phase: "up", ID: 2, X: 400, Y: 240})
	_ = app.Touch(tctx(t), PanelTouch{Phase: "down", ID: 3, X: 20, Y: 20})
	_ = app.Touch(tctx(t), PanelTouch{Phase: "up", ID: 3, X: 20, Y: 20})
	time.Sleep(TapReshowAfter + 20*time.Millisecond)
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("K-AFTER-BACK"))))
	select {
	case id := <-vs.showCh:
		t.Fatalf("strip Back should cancel reshow, got %s", id)
	case <-time.After(50 * time.Millisecond):
	}

	// Open vs-3, tap to end it, then tap strip Home button at (100, 20) -> cancels pending reshow.
	_ = ws.sendBinary(tapInitFrame(854, 480, 1000, []byte("INIT3")))
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("K3"))))
	if id := <-vs.showCh; id != "vs-3" {
		t.Fatalf("show %q, want vs-3", id)
	}
	vs.stopStream("vs-3")
	app.VideoStreamState(addonapi.VideoStreamState{ID: "vs-3", State: addonapi.VideoStreamStateStopped, Reason: addonapi.VideoStreamReasonTap})
	_ = app.Touch(tctx(t), PanelTouch{Phase: "down", ID: 4, X: 400, Y: 240})
	_ = app.Touch(tctx(t), PanelTouch{Phase: "up", ID: 4, X: 400, Y: 240})
	_ = app.Touch(tctx(t), PanelTouch{Phase: "down", ID: 5, X: 100, Y: 20})
	_ = app.Touch(tctx(t), PanelTouch{Phase: "up", ID: 5, X: 100, Y: 20})
	time.Sleep(TapReshowAfter + 20*time.Millisecond)
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("K-AFTER-HOME"))))
	select {
	case id := <-vs.showCh:
		t.Fatalf("strip Home should cancel reshow, got %s", id)
	case <-time.After(50 * time.Millisecond):
	}

	// Open vs-4, tap to end it, pause video (videoPlaying=false) -> canReshowTap cancels reshow.
	_ = ws.sendBinary(tapInitFrame(854, 480, 1000, []byte("INIT4")))
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("K4"))))
	if id := <-vs.showCh; id != "vs-4" {
		t.Fatalf("show %q, want vs-4", id)
	}
	vs.stopStream("vs-4")
	app.VideoStreamState(addonapi.VideoStreamState{ID: "vs-4", State: addonapi.VideoStreamStateStopped, Reason: addonapi.VideoStreamReasonTap})
	cdpMu.Lock()
	videoPlaying = false
	cdpMu.Unlock()
	time.Sleep(TapReshowAfter + 20*time.Millisecond)
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("K-PAUSED"))))
	select {
	case id := <-vs.showCh:
		t.Fatalf("paused video should cancel reshow, got %s", id)
	case <-time.After(50 * time.Millisecond):
	}

	// Navigating off YouTube removes binding and disables Runtime.
	cdpMu.Lock()
	curURL = "https://example.org/"
	cdpMu.Unlock()
	evCh <- map[string]any{
		"method": "Target.targetInfoChanged",
		"params": map[string]any{"targetInfo": map[string]string{
			"targetId": "p", "type": "page", "url": "https://example.org/",
		}},
	}
	waitMethod("Runtime.removeBinding")
	waitMethod("Runtime.disable")
}

func TestSanitizeTapLogAndKeyframeParser(t *testing.T) {
	long := strings.Repeat("a", 500)
	if got := sanitizeTapLog(long); len(got) != tapLogMaxBytes {
		t.Fatalf("sanitizeTapLog len = %d, want %d", len(got), tapLogMaxBytes)
	}
	if got := sanitizeTapLog("line1\nline2\r\t\x00end"); got != "line1 line2   end" {
		t.Fatalf("sanitizeTapLog = %q", got)
	}
	if !isMoofKeyframe(buildTestMoofMdat(true, []byte("k"))) {
		t.Error("expected keyframe moof to return true")
	}
	if isMoofKeyframe(buildTestMoofMdat(false, []byte("p"))) {
		t.Error("expected non-keyframe moof to return false")
	}
	if !isMoofKeyframe([]byte("synthetic-without-flags")) {
		t.Error("expected payload without sample flags to default true")
	}
}

func TestIsYouTubeWatchURL(t *testing.T) {
	cases := map[string]bool{
		"https://www.youtube.com/tv#/watch?v=abc": true,
		"https://www.youtube.com/tv#/watch/v=abc": true,
		"https://www.youtube.com/watch?v=abc":     true,
		"https://m.youtube.com/shorts/xyz":        true,
		"https://www.youtube.com/live/123":        true,
		"https://www.youtube.com/tv#/":            false,
		"https://www.youtube.com/tv#/search?q=hi": false,
		"https://www.youtube.com/":                false,
		"https://example.com/watch?v=abc":         false,
	}
	for u, want := range cases {
		if got := isYouTubeWatchURL(u); got != want {
			t.Errorf("isYouTubeWatchURL(%q) = %v, want %v", u, got, want)
		}
	}
}

type drmFakePanel struct {
	lease Lease
}

func (p *drmFakePanel) Take(context.Context) (Lease, error) { return p.lease, nil }
func (p *drmFakePanel) Release(context.Context) error       { return nil }

// echod closes video.sock before emitting video.stream.state stopped(tap), so a segment write can
// fail and trigger detachAfterError before HandleState arrives. Re-show must still arm when
// stopped(tap) arrives, while a non-tap stop on the detached ID must not arm it.
func TestTapWriteErrorBeforeHandleStateStillReshows(t *testing.T) {
	orig := TapReshowAfter
	TapReshowAfter = 5 * time.Second
	t.Cleanup(func() { TapReshowAfter = orig })

	vs := newFakeVideoStreamer(t, false)
	tap, err := NewTap(vs)
	if err != nil {
		t.Fatal(err)
	}
	defer tap.Close()

	var clockMu sync.Mutex
	curTime := time.Unix(2000, 0)
	tap.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		curTime = curTime.Add(d)
		clockMu.Unlock()
	}

	ws, _, err := dialTestWS(tap.URL())
	if err != nil {
		t.Fatal(err)
	}
	defer ws.close()

	init1 := []byte("INIT-TAP-RACE")
	_ = ws.sendBinary(tapInitFrame(854, 480, 1000, init1))
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("K1"))))
	if id := <-vs.showCh; id != "vs-1" {
		t.Fatalf("show %q, want vs-1", id)
	}

	// Simulate echod closing video.sock first (before emitting stopped(tap)).
	vs.stopStream("vs-1")

	// Send segments until handleSeg observes the broken pipe and calls detachAfterError -> close.
	closedBeforeState := false
	for range 10 {
		_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(false, bytes.Repeat([]byte("P"), 4096))))
		select {
		case id := <-vs.closeCh:
			if id == "vs-1" {
				closedBeforeState = true
			}
		case <-time.After(30 * time.Millisecond):
		}
		if closedBeforeState {
			break
		}
	}
	if !closedBeforeState {
		t.Fatal("expected segment write failure to call VideoStreamClose before HandleState")
	}

	// Now echod's stopped(tap) arrives after streamID was already cleared by detachAfterError.
	tap.HandleState(addonapi.VideoStreamState{
		ID:     "vs-1",
		State:  addonapi.VideoStreamStateStopped,
		Reason: addonapi.VideoStreamReasonTap,
	})

	// Before TapReshowAfter, keyframes must not re-show.
	advance(3 * time.Second)
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("TOO-EARLY"))))
	select {
	case id := <-vs.showCh:
		t.Fatalf("reshowed before TapReshowAfter: %s", id)
	case <-time.After(40 * time.Millisecond):
	}

	// After TapReshowAfter, the next keyframe re-opens vs-2 from the cached init.
	advance(2 * time.Second)
	keyReshow := buildTestMoofMdat(true, []byte("KEY-AFTER-RACE"))
	_ = ws.sendBinary(tapSegFrame(keyReshow))
	select {
	case id := <-vs.showCh:
		if id != "vs-2" {
			t.Fatalf("reshow id = %q, want vs-2", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("did not re-show after write error + delayed stopped(tap)")
	}
	want := append(append([]byte(nil), init1...), keyReshow...)
	got := vs.waitDataLen(t, "vs-2", len(want))
	if !bytes.Equal(got, want) {
		t.Fatalf("reshowed bytes mismatch (got %d, want %d)", len(got), len(want))
	}

	// Negative check: write error followed by stopped(error) must NOT arm re-show.
	vs.stopStream("vs-2")
	closed2 := false
	for range 10 {
		_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(false, bytes.Repeat([]byte("Q"), 4096))))
		select {
		case id := <-vs.closeCh:
			if id == "vs-2" {
				closed2 = true
			}
		case <-time.After(30 * time.Millisecond):
		}
		if closed2 {
			break
		}
	}
	if !closed2 {
		t.Fatal("expected segment write failure on vs-2")
	}
	tap.HandleState(addonapi.VideoStreamState{
		ID:     "vs-2",
		State:  addonapi.VideoStreamStateStopped,
		Reason: addonapi.VideoStreamReasonError,
	})
	advance(TapReshowAfter + time.Second)
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("NO-RESHOW-ON-ERR"))))
	select {
	case id := <-vs.showCh:
		t.Fatalf("error-stopped detached stream should not re-show, got %s", id)
	case <-time.After(50 * time.Millisecond):
	}
}

// After a tap-ended stream, an in-video reset and new init (seek, ABR quality switch, or ad buffer
// switch) must preserve reshowPending, cache the new init, and wait for TapReshowAfter of touch
// inactivity instead of reopening immediately.
func TestTapInVideoResetAndInitRespectsReshowWait(t *testing.T) {
	orig := TapReshowAfter
	TapReshowAfter = 5 * time.Second
	t.Cleanup(func() { TapReshowAfter = orig })

	cases := []struct {
		name        string
		resetReason string // empty means direct TAG_INIT without preceding TAG_RESET
		newW, newH  uint16
		newInit     []byte
	}{
		{name: "seeking", resetReason: "seeking", newW: 1280, newH: 720, newInit: []byte("INIT-SEEK-720P")},
		{name: "abr init_change", resetReason: "init_change", newW: 1920, newH: 1080, newInit: []byte("INIT-ABR-1080P")},
		{name: "ad switch_buffer", resetReason: "switch_buffer", newW: 640, newH: 360, newInit: []byte("INIT-AD-360P")},
		{name: "direct init without reset", resetReason: "", newW: 1280, newH: 720, newInit: []byte("INIT-DIRECT")},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vs := newFakeVideoStreamer(t, false)
			tap, err := NewTap(vs)
			if err != nil {
				t.Fatal(err)
			}
			defer tap.Close()

			var clockMu sync.Mutex
			curTime := time.Unix(3000, 0)
			tap.now = func() time.Time {
				clockMu.Lock()
				defer clockMu.Unlock()
				return curTime
			}
			advance := func(d time.Duration) {
				clockMu.Lock()
				curTime = curTime.Add(d)
				clockMu.Unlock()
			}

			ws, _, err := dialTestWS(tap.URL())
			if err != nil {
				t.Fatal(err)
			}
			defer ws.close()

			_ = ws.sendBinary(tapInitFrame(854, 480, 1000, []byte("INIT-ORIG")))
			_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("K1"))))
			if id := <-vs.showCh; id != "vs-1" {
				t.Fatalf("show %q, want vs-1", id)
			}

			// User taps hardware video at t=0.
			vs.stopStream("vs-1")
			tap.HandleState(addonapi.VideoStreamState{
				ID:     "vs-1",
				State:  addonapi.VideoStreamStateStopped,
				Reason: addonapi.VideoStreamReasonTap,
			})

			// At t=1s (< 5s), seek / ABR / ad sends reset + new init + keyframe: must NOT show yet.
			advance(1 * time.Second)
			if tc.resetReason != "" {
				_ = ws.sendBinary(tapResetFrame(tc.resetReason))
			}
			_ = ws.sendBinary(tapInitFrame(tc.newW, tc.newH, 1000, tc.newInit))
			_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("K-EARLY"))))
			select {
			case id := <-vs.showCh:
				t.Fatalf("%s bypassed 5s reshow wait and showed %s", tc.name, id)
			case <-time.After(50 * time.Millisecond):
			}

			// At t=5s, the next keyframe opens vs-2 using the replacement init and dimensions.
			advance(4 * time.Second)
			keyLater := buildTestMoofMdat(true, []byte("K-AFTER-WAIT"))
			_ = ws.sendBinary(tapSegFrame(keyLater))
			select {
			case id := <-vs.showCh:
				if id != "vs-2" {
					t.Fatalf("reshow id = %q, want vs-2", id)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("%s did not re-show after TapReshowAfter", tc.name)
			}

			want := append(append([]byte(nil), tc.newInit...), keyLater...)
			got := vs.waitDataLen(t, "vs-2", len(want))
			if !bytes.Equal(got, want) {
				t.Fatalf("reshowed stream bytes mismatch (got %d, want %d)", len(got), len(want))
			}
			vs.mu.Lock()
			req := vs.openReqs[len(vs.openReqs)-1]
			vs.mu.Unlock()
			if req.Width != int(tc.newW) || req.Height != int(tc.newH) {
				t.Fatalf("reshow dimensions = %dx%d, want %dx%d", req.Width, req.Height, tc.newW, tc.newH)
			}
		})
	}
}

// An openStreamLocked failure during automatic re-show must back off and retry on later keyframes
// (bounded by tapReshowMaxRetries) instead of canceling re-show on the first error.
func TestTapReshowOpenErrorRetriesWithBoundedBackoff(t *testing.T) {
	orig := TapReshowAfter
	TapReshowAfter = 5 * time.Second
	t.Cleanup(func() { TapReshowAfter = orig })

	vs := newFakeVideoStreamer(t, false)
	tap, err := NewTap(vs)
	if err != nil {
		t.Fatal(err)
	}
	defer tap.Close()

	var clockMu sync.Mutex
	curTime := time.Unix(4000, 0)
	tap.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		curTime = curTime.Add(d)
		clockMu.Unlock()
	}

	ws, _, err := dialTestWS(tap.URL())
	if err != nil {
		t.Fatal(err)
	}
	defer ws.close()

	init1 := []byte("INIT-RETRY")
	_ = ws.sendBinary(tapInitFrame(854, 480, 1000, init1))
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("K1"))))
	if id := <-vs.showCh; id != "vs-1" {
		t.Fatalf("show %q, want vs-1", id)
	}

	// Tap ends vs-1. Inject 2 transient open errors before the 3rd attempt succeeds.
	vs.stopStream("vs-1")
	tap.HandleState(addonapi.VideoStreamState{
		ID:     "vs-1",
		State:  addonapi.VideoStreamStateStopped,
		Reason: addonapi.VideoStreamReasonTap,
	})

	var errMu sync.Mutex
	openAttempts := 0
	failRemaining := 2
	attemptCh := make(chan int, 16)
	vs.mu.Lock()
	vs.openErr = func() error {
		errMu.Lock()
		openAttempts++
		n := openAttempts
		fail := failRemaining > 0
		if fail {
			failRemaining--
		}
		errMu.Unlock()
		attemptCh <- n
		if fail {
			return addonapi.Errorf(addonapi.CodeBusy, "decoder busy")
		}
		return nil
	}
	vs.mu.Unlock()

	waitFailureRecorded := func(wantFailures int, wantPending bool) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			tap.mu.Lock()
			gotFailures := tap.reshowFailures
			gotPending := tap.reshowPending
			tap.mu.Unlock()
			if gotFailures == wantFailures && gotPending == wantPending {
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
		tap.mu.Lock()
		gotFailures, gotPending := tap.reshowFailures, tap.reshowPending
		tap.mu.Unlock()
		t.Fatalf("reshow state = (failures=%d, pending=%v), want (%d, %v)", gotFailures, gotPending, wantFailures, wantPending)
	}

	// t=5s: attempt 1 fails. Wait until handleSeg records the retry deadline before advancing
	// the fake clock.
	advance(5 * time.Second)
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("K-TRY1"))))
	select {
	case n := <-attemptCh:
		if n != 1 {
			t.Fatalf("attempt = %d, want 1", n)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first reshow open attempt")
	}
	waitFailureRecorded(1, true)

	// t=6s (< tapReshowRetryBackoff): keyframe is skipped during backoff without calling open.
	advance(1 * time.Second)
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("K-BACKOFF"))))
	select {
	case n := <-attemptCh:
		t.Fatalf("unexpected open attempt %d during retry backoff", n)
	case <-time.After(50 * time.Millisecond):
	}

	// t=8s (3s after attempt 1): attempt 2 fails.
	advance(tapReshowRetryBackoff - time.Second)
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("K-TRY2"))))
	select {
	case n := <-attemptCh:
		if n != 2 {
			t.Fatalf("attempt = %d, want 2", n)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for second reshow open attempt")
	}
	waitFailureRecorded(2, true)

	// t=11s (3s after attempt 2): attempt 3 succeeds and shows vs-2.
	advance(tapReshowRetryBackoff)
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("K-TRY3"))))
	select {
	case id := <-vs.showCh:
		if id != "vs-2" {
			t.Fatalf("reshow id = %q, want vs-2", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("did not recover on third reshow open attempt")
	}
	<-attemptCh

	// Now verify retries are bounded: persistent errors stop after tapReshowMaxRetries attempts.
	vs.stopStream("vs-2")
	tap.HandleState(addonapi.VideoStreamState{
		ID:     "vs-2",
		State:  addonapi.VideoStreamStateStopped,
		Reason: addonapi.VideoStreamReasonTap,
	})
	errMu.Lock()
	openAttempts = 0
	failRemaining = 100
	errMu.Unlock()

	advance(TapReshowAfter)
	for wantAttempt := 1; wantAttempt <= tapReshowMaxRetries; wantAttempt++ {
		if wantAttempt > 1 {
			advance(tapReshowRetryBackoff)
		}
		_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("K-FAIL"))))
		select {
		case n := <-attemptCh:
			if n != wantAttempt {
				t.Fatalf("bounded attempt = %d, want %d", n, wantAttempt)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for attempt %d", wantAttempt)
		}
		if wantAttempt < tapReshowMaxRetries {
			waitFailureRecorded(wantAttempt, true)
		} else {
			waitFailureRecorded(0, false)
		}
	}

	// Further keyframes after exhausting retries must not call VideoStreamOpen again.
	advance(tapReshowRetryBackoff * 2)
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("K-GAVE-UP"))))
	select {
	case n := <-attemptCh:
		t.Fatalf("expected retries to stop at %d, got attempt %d", tapReshowMaxRetries, n)
	case <-time.After(50 * time.Millisecond):
	}
}

// A momentary canReshow() == false (such as a brief CDP timeout or transient pause) must only skip
// that keyframe and re-check on later keyframes instead of permanently canceling re-show.
func TestTapCanReshowMomentaryFalseRecoversOnLaterKeyframe(t *testing.T) {
	orig := TapReshowAfter
	TapReshowAfter = 10 * time.Millisecond
	t.Cleanup(func() { TapReshowAfter = orig })

	vs := newFakeVideoStreamer(t, false)
	tap, err := NewTap(vs)
	if err != nil {
		t.Fatal(err)
	}
	defer tap.Close()

	var mu sync.Mutex
	allow := false
	checks := 0
	checkedCh := make(chan int, 4)
	tap.SetCanReshow(func() bool {
		mu.Lock()
		checks++
		n := checks
		ok := allow
		mu.Unlock()
		checkedCh <- n
		return ok
	})

	ws, _, err := dialTestWS(tap.URL())
	if err != nil {
		t.Fatal(err)
	}
	defer ws.close()

	_ = ws.sendBinary(tapInitFrame(854, 480, 1000, []byte("INIT")))
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("K1"))))
	if id := <-vs.showCh; id != "vs-1" {
		t.Fatalf("show %q, want vs-1", id)
	}

	vs.stopStream("vs-1")
	tap.HandleState(addonapi.VideoStreamState{
		ID:     "vs-1",
		State:  addonapi.VideoStreamStateStopped,
		Reason: addonapi.VideoStreamReasonTap,
	})

	time.Sleep(TapReshowAfter + 20*time.Millisecond)
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("K-SKIP"))))
	select {
	case n := <-checkedCh:
		if n != 1 {
			t.Fatalf("check = %d, want 1", n)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first canReshow check")
	}
	select {
	case id := <-vs.showCh:
		t.Fatalf("unexpected show while canReshow returned false: %s", id)
	case <-time.After(40 * time.Millisecond):
	}

	// Next keyframe when canReshow returns true must still re-open and show vs-2.
	mu.Lock()
	allow = true
	mu.Unlock()
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("K-RECOVER"))))
	select {
	case id := <-vs.showCh:
		if id != "vs-2" {
			t.Fatalf("reshow id = %q, want vs-2", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("momentary canReshow false permanently canceled reshow")
	}
}

// Rapid navigations between YouTube and non-YouTube pages must serialize Runtime.addBinding and
// Runtime.removeBinding so unbind never executes before or concurrently with an in-flight bind.
func TestAppTapLogBindingSerializedOnFastNavigations(t *testing.T) {
	vs := newFakeVideoStreamer(t, false)
	evCh := make(chan map[string]any, 16)

	var cdpMu sync.Mutex
	var runtimeMethods []string
	blockFirstAdd := true
	addStarted := make(chan struct{}, 1)
	releaseAdd := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(releaseAdd) }) })

	panel := &drmFakePanel{lease: Lease{
		Kind:       addonapi.PanelDRM,
		Device:     "/dev/dri/card0",
		Connector:  "DSI-1",
		Width:      960,
		Height:     480,
		SeatSocket: "/run/techo5-addons/techo5-browser/seat.sock",
	}}

	var app *App
	app = &App{
		Panel:       panel,
		VideoStream: vs,
		VideoTap:    true,
		Run: func(ctx context.Context, _ Lease, _ string, onControl func(*cdp.Conn)) error {
			toR, toW := io.Pipe()
			fromR, fromW := io.Pipe()
			var wmu sync.Mutex
			writeMsg := func(b []byte) {
				wmu.Lock()
				_, _ = fromW.Write(append(b, 0))
				wmu.Unlock()
			}
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-ctx.Done():
						return
					case ev := <-evCh:
						b, _ := json.Marshal(ev)
						writeMsg(b)
					}
				}
			}()
			go func() {
				defer func() {
					wg.Wait()
					fromW.Close()
				}()
				br := bufio.NewReader(toR)
				for {
					line, err := br.ReadBytes(0)
					if err != nil {
						return
					}
					var m struct {
						ID     int64  `json:"id"`
						Method string `json:"method"`
					}
					_ = json.Unmarshal(line[:len(line)-1], &m)
					wg.Add(1)
					go func(id int64, method string) {
						defer wg.Done()
						res := `{}`
						switch method {
						case "Target.getTargets":
							res = `{"targetInfos":[{"targetId":"p","type":"page","url":"https://www.youtube.com/watch?v=1"}]}`
						case "Target.attachToTarget":
							res = `{"sessionId":"s1"}`
						case "Runtime.enable", "Runtime.addBinding", "Runtime.removeBinding", "Runtime.disable":
							cdpMu.Lock()
							runtimeMethods = append(runtimeMethods, method)
							shouldBlock := method == "Runtime.addBinding" && blockFirstAdd
							if shouldBlock {
								blockFirstAdd = false
							}
							cdpMu.Unlock()
							if shouldBlock {
								addStarted <- struct{}{}
								select {
								case <-releaseAdd:
								case <-ctx.Done():
									return
								}
							}
						}
						out, _ := json.Marshal(map[string]any{"id": id, "result": json.RawMessage(res)})
						writeMsg(out)
					}(m.ID, m.Method)
				}
			}()
			c := cdp.New(fromR, toW)
			onControl(c)
			<-ctx.Done()
			c.Close()
			return nil
		},
	}
	t.Cleanup(app.Close)

	if err := app.Show(tctx(t), "https://www.youtube.com/watch?v=1"); err != nil {
		t.Fatal(err)
	}

	// Trigger bind on YouTube and wait until Runtime.addBinding is in flight.
	evCh <- map[string]any{
		"method": "Target.targetInfoChanged",
		"params": map[string]any{"targetInfo": map[string]string{
			"targetId": "p", "type": "page", "url": "https://www.youtube.com/watch?v=1",
		}},
	}
	select {
	case <-addStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Runtime.addBinding")
	}

	// Navigate away to a non-YouTube URL while Runtime.addBinding is still blocked.
	evCh <- map[string]any{
		"method": "Target.targetInfoChanged",
		"params": map[string]any{"targetInfo": map[string]string{
			"targetId": "p", "type": "page", "url": "https://example.com/",
		}},
	}
	// Unbind must wait for the in-flight bind instead of racing ahead of it.
	time.Sleep(40 * time.Millisecond)
	cdpMu.Lock()
	snapshot := append([]string(nil), runtimeMethods...)
	cdpMu.Unlock()
	for _, m := range snapshot {
		if m == "Runtime.removeBinding" || m == "Runtime.disable" {
			t.Fatalf("unbind raced ahead of in-flight bind: %v", snapshot)
		}
	}

	// Release the in-flight bind; unbind must run cleanly afterward in exact order.
	releaseOnce.Do(func() { close(releaseAdd) })
	want := []string{"Runtime.enable", "Runtime.addBinding", "Runtime.removeBinding", "Runtime.disable"}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		cdpMu.Lock()
		got := append([]string(nil), runtimeMethods...)
		cdpMu.Unlock()
		if len(got) >= len(want) {
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("runtime methods = %v, want %v", got, want)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	cdpMu.Lock()
	got := append([]string(nil), runtimeMethods...)
	cdpMu.Unlock()
	t.Fatalf("timed out waiting for serialized unbind; got %v", got)
}

// A left-edge Back swipe must cancel pending tap re-show just like App.Back and strip Back, even
// if Back keeps the browser on a watch URL.
func TestAppEdgeBackSwipeCancelsTapReshow(t *testing.T) {
	origReshow := TapReshowAfter
	TapReshowAfter = 60 * time.Millisecond
	t.Cleanup(func() { TapReshowAfter = origReshow })

	vs := newFakeVideoStreamer(t, false)
	panel := &drmFakePanel{lease: Lease{
		Kind:       addonapi.PanelDRM,
		Device:     "/dev/dri/card0",
		Connector:  "DSI-1",
		Width:      960,
		Height:     480,
		SeatSocket: "/run/techo5-addons/techo5-browser/seat.sock",
	}}

	tapURLCh := make(chan string, 1)
	var app *App
	app = &App{
		Panel:       panel,
		VideoStream: vs,
		VideoTap:    true,
		Run: func(ctx context.Context, _ Lease, _ string, onControl func(*cdp.Conn)) error {
			tapURLCh <- app.TapURL()
			toR, toW := io.Pipe()
			fromR, fromW := io.Pipe()
			go func() {
				defer fromW.Close()
				br := bufio.NewReader(toR)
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
					_ = json.Unmarshal(line[:len(line)-1], &m)
					res := `{}`
					switch m.Method {
					case "Target.getTargets":
						res = `{"targetInfos":[{"targetId":"p","type":"page","url":"https://www.youtube.com/tv#/watch?v=abc"}]}`
					case "Target.attachToTarget":
						res = `{"sessionId":"s1"}`
					case "Runtime.evaluate":
						res = `{"result":{"type":"boolean","value":true}}`
					}
					out, _ := json.Marshal(map[string]any{"id": m.ID, "result": json.RawMessage(res)})
					_, _ = fromW.Write(append(out, 0))
				}
			}()
			c := cdp.New(fromR, toW)
			onControl(c)
			<-ctx.Done()
			c.Close()
			return nil
		},
	}
	t.Cleanup(app.Close)

	if err := app.Show(tctx(t), YouTubeURL+"#/watch?v=abc"); err != nil {
		t.Fatal(err)
	}
	tapURL := <-tapURLCh
	app.mu.Lock()
	ready := app.ready
	app.mu.Unlock()
	<-ready // a touch before the page is there answers ErrNotShowing

	ws, _, err := dialTestWS(tapURL)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.close()

	_ = ws.sendBinary(tapInitFrame(854, 480, 1000, []byte("INIT")))
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("K1"))))
	if id := <-vs.showCh; id != "vs-1" {
		t.Fatalf("show %q, want vs-1", id)
	}

	// Tap hardware video to arm reshowPending, then perform a left-edge Back swipe while staying
	// on the watch URL (simulating dismissing an overlay on YouTube TV).
	vs.stopStream("vs-1")
	app.VideoStreamState(addonapi.VideoStreamState{
		ID:     "vs-1",
		State:  addonapi.VideoStreamStateStopped,
		Reason: addonapi.VideoStreamReasonTap,
	})
	if err := app.Touch(tctx(t), PanelTouch{Phase: "down", ID: 1, X: 10, Y: 200}); err != nil {
		t.Fatal(err)
	}
	if err := app.Touch(tctx(t), PanelTouch{Phase: "up", ID: 1, X: 120, Y: 200}); err != nil {
		t.Fatal(err)
	}

	time.Sleep(TapReshowAfter + 30*time.Millisecond)
	_ = ws.sendBinary(tapSegFrame(buildTestMoofMdat(true, []byte("K-AFTER-EDGE-BACK"))))
	select {
	case id := <-vs.showCh:
		t.Fatalf("left-edge Back swipe should cancel pending reshow, got %s", id)
	case <-time.After(60 * time.Millisecond):
	}
}

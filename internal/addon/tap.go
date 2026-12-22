package addon

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/HuskerMinion/techo5/echod/pkg/addonapi"
)

// Binary WebSocket frame tags sent by page.js (see internal/session/tap_script.go).
const (
	tapTagInit  byte = 1 // 1 + uint16BE(width) + uint16BE(height) + uint32BE(timescale) + ftyp+moov
	tapTagSeg   byte = 2 // 1 + moof+mdat
	tapTagReset byte = 3 // 1 + ASCII reason
	tapTagPause byte = 4 // 1 (video paused; cancels any pending re-show)
	tapTagPlay  byte = 5 // 1 (video playing again; re-arms a re-show the pause canceled)
	tapTagClock byte = 6 // 1 + float64BE(stream ms now) + flags (bit 0 paused) + float32BE(rate)
)

// Defaults used when moov does not carry dimensions and bounds for the loopback server and
// video.sock operations.
const (
	tapDefaultWidth  = 854
	tapDefaultHeight = 480
	tapAPITimeout    = 3 * time.Second
	tapWriteTimeout  = 5 * time.Second
	// tapFirstSegProbe bounds the initial write of the first moof+mdat before calling show: small
	// segments finish writing into the kernel socket buffer before show, while a large keyframe
	// (> SO_SNDBUF) triggers show immediately so echod begins draining video.sock instead of
	// deadlocking.
	tapFirstSegProbe = 50 * time.Millisecond

	// Loopback HTTP/WebSocket server resource bounds (1 GB board).
	tapMaxConns        = 8
	tapMaxHeaderBytes  = 8 << 10
	tapReadHeaderWait  = 5 * time.Second
	tapReadWait        = 10 * time.Second
	tapWriteWait       = 10 * time.Second
	tapIdleWait        = 15 * time.Second
	tapWarnBurst       = 5
	tapWarnRefillEvery = 30 * time.Second
	// Bounded backoff for transient openStreamLocked errors during automatic re-show so a single
	// busy/socket hiccup retries on a later keyframe without hammering echod indefinitely.
	tapReshowRetryBackoff = 3 * time.Second
	tapReshowMaxRetries   = 3
)

// TapReshowAfter is how long after the last touch a tap-ended hardware video waits before
// re-opening from the cached init at the next keyframe segment (if still on a watch page and
// playing). Tests shorten it to keep timeout checks fast.
var TapReshowAfter = 5 * time.Second

// VideoStreamer is TECHO5's hardware video stream API (video.stream.open, control, close).
// *addonapi.Client implements it directly.
type VideoStreamer interface {
	VideoStreamOpen(ctx context.Context, req addonapi.VideoStreamOpen) (addonapi.VideoStreamOpened, error)
	VideoStreamControl(ctx context.Context, id, action string) error
	VideoStreamClose(ctx context.Context, id string) error
	// VideoStreamClock reports the player's clock; durationMS is how long the video runs (0 when
	// it does not say).
	VideoStreamClock(ctx context.Context, id string, clockMS, durationMS float64, paused bool, rate float64) error
}

type tapState int

const (
	tapIdle tapState = iota
	tapOpening
	tapOpen
	tapShowing
	tapDetached
)

// Tap receives framed H.264 fMP4 bytes from page.js over a loopback WebSocket (127.0.0.1, random
// port, 128-bit random token, YouTube Origin check, single active connection) and streams them to
// echod via video.stream.
type Tap struct {
	vs           VideoStreamer
	ln           net.Listener
	srv          *http.Server
	token        string
	url          string
	now          func() time.Time
	writeTimeout time.Duration

	// opMu serializes stream lifecycle operations (init, seg, reset, close).
	// Lock order: always acquire opMu before mu, never the reverse.
	opMu sync.Mutex

	mu       sync.Mutex
	closed   bool
	ws       *wsConn
	state    tapState
	streamID string
	// lastID is the stream the page's reset last closed (closeStreamLocked): TECHO5 keeps its place on
	// the screen while a seek's restart is on its way, and its controls meanwhile come addressed to it
	// (HandleCommand). Cleared once the next stream shows.
	lastID string
	// seekReopenUntil is a seek's reset keeping the init and the kept segments: YouTube plays a place
	// it has buffered without appending anything new, so the stream from there is opened from what is
	// kept once the page's clock says it plays (seekReopen), up to then. Zero otherwise. Under mu.
	seekReopenUntil time.Time
	// reopenGen counts TECHO5's seeks and leaves over the kept place: an open from what was kept
	// that one of them overtook never shows (seekReopen). Under mu.
	reopenGen     uint64
	detachedID    string // stream ID detached on write error, kept so a delayed stopped(tap) still arms reshow
	sock          net.Conn
	q             *segQueue     // the open stream's segments waiting for echod (writeLoop)
	clock         tapClock      // the page's last clock report (tap_sync.go)
	clockKick     chan struct{} // wakes clockLoop
	showWait      bool          // the open stream waits for the player to settle before it shows (tap_steady.go)
	openedAt      time.Time     // when the open stream was opened
	steadySince   time.Time     // since when the page's clock has said playing, zero while it does not
	pageClocks    bool          // the page has sent a clock report: streams wait for a settled player
	pausedAt      time.Time     // the page's last clock report that said paused (writeLoop: a stop then is not a stall)
	hwKick        chan struct{} // wakes hwLoop (tap_stub.go)
	done          chan struct{} // closed by Close: ends clockLoop
	timescale     uint32        // the current init's track timescale
	cache         segCache      // recent segments of the current init, for a re-open
	streamGen     uint64
	lastStoppedID string
	canReshow     func() bool
	onTapEnded    func()
	// pauseCanceledReshow: a pause canceled a pending re-show, which the next play re-arms.
	pauseCanceledReshow bool
	// browseID is the stream TECHO5 asked for the browser's own screen back on ("browse", "home");
	// onLeave does the control strip's Back or Home for it, which leaves the video (tap_controls.go).
	browseID string
	onLeave  func(action string)
	// cmdQ holds TECHO5's commands waiting to be written to the page, in order; cmdRunning is
	// whether sendCmds is writing them.
	cmdQ       []tapCmd
	cmdRunning bool

	// Cached init segment for the active video so a tap-ended stream can re-open cleanly after
	// TapReshowAfter of touch inactivity.
	initWidth  int
	initHeight int
	initBytes  []byte

	// Pending automatic re-show state after echod stops a stream with reason "tap".
	reshowPending  bool
	lastTouch      time.Time
	reshowRetryAt  time.Time
	reshowFailures int

	warnLimit logRateLimiter
}

// NewTap starts a bounded loopback binary WebSocket listener with a fresh 128-bit token.
func NewTap(vs VideoStreamer) (*Tap, error) {
	if vs == nil {
		return nil, errors.New("tap: VideoStreamer is required")
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, fmt.Errorf("tap: generating token: %w", err)
	}
	token := hex.EncodeToString(raw[:])
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("tap: listen loopback: %w", err)
	}
	ln := newLimitListener(rawLn, tapMaxConns)
	t := &Tap{
		vs:           vs,
		ln:           ln,
		token:        token,
		url:          fmt.Sprintf("ws://%s/tap?token=%s", rawLn.Addr().String(), token),
		now:          time.Now,
		writeTimeout: tapWriteTimeout,
		warnLimit:    newLogRateLimiter(tapWarnBurst, tapWarnRefillEvery),
		clockKick:    make(chan struct{}, 1),
		hwKick:       make(chan struct{}, 1),
		done:         make(chan struct{}),
		cache:        segCache{max: tapCacheMax},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/tap", t.handleWS)
	t.srv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: tapReadHeaderWait,
		ReadTimeout:       tapReadWait,
		WriteTimeout:      tapWriteWait,
		IdleTimeout:       tapIdleWait,
		MaxHeaderBytes:    tapMaxHeaderBytes,
	}
	go func() {
		if err := t.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Warn("tap: ws server ended", "err", err)
		}
	}()
	go t.clockLoop(t.done)
	go t.hwLoop(t.done)
	slog.Info("tap: listening", "addr", rawLn.Addr().String())
	return t, nil
}

// URL is the full loopback WebSocket URL (including token) to give to page.js.
func (t *Tap) URL() string { return t.url }

// SetOnTapEnded sets what to call when echod ends this tap's stream because the screen was tapped:
// that touch went to echod, not to the browser, so the browser shows its controls itself.
func (t *Tap) SetOnTapEnded(fn func()) {
	t.mu.Lock()
	t.onTapEnded = fn
	t.mu.Unlock()
}

// SetOnLeave sets what Back ("browse") and Home ("home") on TECHO5's controls do in the browser:
// the control strip's Back and Home.
func (t *Tap) SetOnLeave(fn func(action string)) {
	t.mu.Lock()
	t.onLeave = fn
	t.mu.Unlock()
}

// SetCanReshow registers a callback checked right before re-opening a tap-ended stream to verify
// the browser is still on a YouTube watch page with the video playing.
func (t *Tap) SetCanReshow(fn func() bool) {
	t.mu.Lock()
	t.canReshow = fn
	t.mu.Unlock()
}

// NoteTouch records touch activity in Chromium so a tap-ended video waits TapReshowAfter of
// inactivity before re-showing.
func (t *Tap) NoteTouch() {
	t.mu.Lock()
	t.lastTouch = t.now()
	t.mu.Unlock()
}

// CancelReshow cancels any pending automatic re-show after a tap (for example when leaving the
// watch page, pausing the video, or pressing Back/Home on the control strip).
func (t *Tap) CancelReshow(reason string) {
	t.mu.Lock()
	was := t.reshowPending
	t.reshowPending = false
	t.reshowRetryAt = time.Time{}
	t.reshowFailures = 0
	t.detachedID = ""
	t.pauseCanceledReshow = false
	t.mu.Unlock()
	if was {
		slog.Info("tap: reshow canceled", "reason", reason)
	}
}

func (t *Tap) warnRateLimited(msg string, args ...any) {
	ok, suppressed := t.warnLimit.allow(t.now())
	if !ok {
		return
	}
	if suppressed > 0 {
		args = append(args, "suppressed", suppressed)
	}
	slog.Warn(msg, args...)
}

func (t *Tap) handleWS(w http.ResponseWriter, r *http.Request) {
	if !isAllowedTapOrigin(r.Header.Get("Origin")) {
		t.warnRateLimited("tap: rejected ws with disallowed origin", "remote", r.RemoteAddr)
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	got := r.URL.Query().Get("token")
	if len(got) != len(t.token) || subtle.ConstantTimeCompare([]byte(got), []byte(t.token)) != 1 {
		t.warnRateLimited("tap: rejected ws with bad token", "remote", r.RemoteAddr)
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		http.Error(w, "closed", http.StatusServiceUnavailable)
		return
	}
	if t.ws != nil {
		t.mu.Unlock()
		t.warnRateLimited("tap: rejected extra ws connection")
		http.Error(w, "already connected", http.StatusConflict)
		return
	}
	// Reserve the single connection slot across upgrade so two handshakes cannot race.
	placeholder := &wsConn{}
	t.ws = placeholder
	t.mu.Unlock()

	wc, err := upgradeWebSocket(w, r)
	if err != nil {
		t.mu.Lock()
		if t.ws == placeholder {
			t.ws = nil
		}
		t.mu.Unlock()
		t.warnRateLimited("tap: ws upgrade failed", "err", err)
		return
	}

	t.mu.Lock()
	if t.closed {
		if t.ws == placeholder {
			t.ws = nil
		}
		t.mu.Unlock()
		_ = wc.Close()
		return
	}
	t.ws = wc
	t.mu.Unlock()
	t.kickHW()

	slog.Info("tap: ws connected")
	defer func() {
		_ = wc.Close()
		t.mu.Lock()
		if t.ws == wc {
			t.ws = nil
		}
		t.mu.Unlock()
		t.CloseStream("ws closed")
		t.kickHW()
		slog.Info("tap: ws disconnected")
	}()

	for {
		op, payload, err := wc.ReadMessage()
		if err != nil {
			return
		}
		if op != wsOpBinary || len(payload) == 0 {
			continue
		}
		switch payload[0] {
		case tapTagInit:
			if len(payload) < 10 {
				continue
			}
			w := int(binary.BigEndian.Uint16(payload[1:3]))
			h := int(binary.BigEndian.Uint16(payload[3:5]))
			ts := binary.BigEndian.Uint32(payload[5:9])
			t.handleInit(w, h, ts, payload[9:])
		case tapTagSeg:
			if len(payload) > 1 {
				t.handleSeg(payload[1:])
			}
		case tapTagReset:
			reason := sanitizeTapLog(string(payload[1:]))
			if reason == "" {
				reason = "page"
			}
			t.handleReset(reason)
		case tapTagPause:
			t.handlePause()
		case tapTagPlay:
			t.handlePlay()
		case tapTagClock:
			t.handleClock(payload[1:])
		}
	}
}

func (t *Tap) handleInit(width, height int, timescale uint32, initBytes []byte) {
	t.opMu.Lock()
	defer t.opMu.Unlock()

	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	preserveReshow := t.reshowPending
	// A stream opened from what was kept after a seek into YouTube's buffer (seekReopen) goes on
	// through YouTube's next append, which comes with the init again: the same one keeps it.
	same := (t.state == tapOpen || t.state == tapShowing) && t.streamID != "" &&
		t.timescale == timescale && bytes.Equal(t.initBytes, initBytes)
	t.mu.Unlock()
	if same {
		return
	}

	if !preserveReshow {
		t.closeStreamLocked("new init")
		t.mu.Lock()
		if t.closed {
			t.mu.Unlock()
			return
		}
		t.mu.Unlock()
	}

	if width == 0 || height == 0 {
		width, height = tapDefaultWidth, tapDefaultHeight
	}
	if width < addonapi.VideoStreamMinWidth || width > addonapi.VideoStreamMaxWidth ||
		height < addonapi.VideoStreamMinHeight || height > addonapi.VideoStreamMaxHeight {
		slog.Info("tap: skipping unsupported dimensions", "width", width, "height", height)
		t.mu.Lock()
		t.initWidth = 0
		t.initHeight = 0
		t.initBytes = nil
		t.state = tapDetached
		t.mu.Unlock()
		return
	}

	cached := append([]byte(nil), initBytes...)
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	// Segments kept so far belong to the old init: a re-open sends this one, so they go.
	t.cache.clear()
	t.seekReopenUntil = time.Time{}
	t.timescale = timescale
	t.initWidth = width
	t.initHeight = height
	t.initBytes = cached
	if preserveReshow {
		// Keep waiting through the touch-inactivity window after a tap-ended stream: a seek,
		// ABR quality switch, or ad replaces the cached init without bypassing TapReshowAfter.
		t.state = tapDetached
		t.reshowRetryAt = time.Time{}
		t.reshowFailures = 0
		t.mu.Unlock()
		slog.Info("tap: cached init while reshow pending", "width", width, "height", height, "init_bytes", len(cached))
		return
	}
	t.mu.Unlock()

	_, _, _ = t.openStreamLocked(width, height, cached)
}

// openStreamLocked opens a fresh video.stream, dials video.sock, writes initBytes, and transitions
// the tap to tapOpen. Caller holds opMu.
func (t *Tap) openStreamLocked(width, height int, initBytes []byte) (string, uint64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), tapAPITimeout)
	opened, err := t.vs.VideoStreamOpen(ctx, addonapi.VideoStreamOpen{
		Codec:     addonapi.VideoStreamCodecH264,
		Container: addonapi.VideoStreamContainerFMP4,
		Width:     width,
		Height:    height,
		// TECHO5's own controls over the picture on a tap (tap_controls.go): the stream plays on.
		Controls: true,
	})
	cancel()
	if err != nil {
		slog.Info("tap: stream open refused", "width", width, "height", height, "err", err)
		t.mu.Lock()
		t.state = tapDetached
		t.mu.Unlock()
		return "", 0, err
	}

	// Record streamID immediately so a stopped event arriving during dial/init write is never
	// ignored, and bail out if a stopped event for this ID already arrived before Open returned.
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		t.closeByID(opened.ID)
		return "", 0, errors.New("tap: closed")
	}
	if t.lastStoppedID == opened.ID {
		t.state = tapDetached
		t.mu.Unlock()
		return "", 0, errors.New("tap: stream stopped before open completed")
	}
	t.streamGen++
	gen := t.streamGen
	t.streamID = opened.ID
	t.detachedID = ""
	t.state = tapOpening
	t.mu.Unlock()

	sock, err := net.DialTimeout("unix", opened.Socket, 2*time.Second)
	if err != nil {
		slog.Info("tap: video socket dial failed", "id", opened.ID, "err", err)
		t.detachAfterError(gen, true)
		return "", 0, err
	}
	if uc, ok := sock.(*net.UnixConn); ok {
		_ = uc.SetWriteBuffer(1 << 20)
	}

	t.mu.Lock()
	if t.closed || t.streamGen != gen || t.state != tapOpening {
		t.mu.Unlock()
		_ = sock.Close()
		return "", 0, errors.New("tap: stream canceled while opening")
	}
	t.sock = sock
	t.mu.Unlock()

	if err := writeAllDeadline(sock, initBytes, 2*time.Second); err != nil {
		slog.Info("tap: init write failed", "id", opened.ID, "err", err)
		t.detachAfterError(gen, true)
		return "", 0, err
	}

	t.mu.Lock()
	if t.closed || t.streamGen != gen || t.state != tapOpening {
		t.mu.Unlock()
		return "", 0, errors.New("tap: stream canceled during init write")
	}
	t.state = tapOpen
	t.openedAt = t.now()
	t.showWait = false
	t.mu.Unlock()
	slog.Info("tap: stream open", "id", opened.ID, "width", width, "height", height, "init_bytes", len(initBytes))
	return opened.ID, gen, nil
}

func (t *Tap) handleSeg(segBytes []byte) {
	t.opMu.Lock()
	defer t.opMu.Unlock()

	t.mu.Lock()
	if !t.closed {
		t.cache.add(segBytes)
	}
	closed := t.closed
	state, id, sock, gen := t.state, t.streamID, t.sock, t.streamGen
	reshow := t.reshowPending
	lastTouch := t.lastTouch
	retryAt := t.reshowRetryAt
	initW, initH, initBytes := t.initWidth, t.initHeight, t.initBytes
	canReshow := t.canReshow
	t.mu.Unlock()

	if closed {
		return
	}

	// What a stream opened here sends first (with show) and then queues: just this segment, or on a
	// re-open the kept run from the keyframe before where the sound is.
	first := segBytes
	var rest [][]byte

	if state == tapDetached && reshow && len(initBytes) > 0 {
		now := t.now()
		if now.Sub(lastTouch) < TapReshowAfter {
			return
		}
		if !retryAt.IsZero() && now.Before(retryAt) {
			return
		}
		t.mu.Lock()
		run := t.reopenRunLocked(now)
		t.mu.Unlock()
		if n := len(run); n > 0 && (len(run[n-1]) != len(segBytes) || &run[n-1][0] != &segBytes[0]) {
			run = nil // this segment was not kept (no tfdt): the run would leave a gap before it
		}
		if run == nil {
			// No fresh clock or nothing kept that covers it: as before, start at the next keyframe
			// YouTube appends.
			if !isMoofKeyframe(segBytes) {
				return
			}
			run = [][]byte{segBytes}
		}
		first, rest = run[0], run[1:]
		if canReshow != nil && !canReshow() {
			// A momentary false (such as a brief CDP timeout or transient pause during a seek or
			// ad switch) skips this keyframe and re-checks on later keyframes; explicit pauses
			// already cancel re-show via TAG_PAUSE.
			slog.Debug("tap: skipping reshow on keyframe; not ready")
			return
		}
		t.mu.Lock()
		now = t.now()
		stillEligible := !t.closed && t.reshowPending &&
			now.Sub(t.lastTouch) >= TapReshowAfter &&
			(t.reshowRetryAt.IsZero() || !now.Before(t.reshowRetryAt))
		t.mu.Unlock()
		if !stillEligible {
			return
		}
		var err error
		id, gen, err = t.openStreamLocked(initW, initH, initBytes)
		if err != nil {
			t.mu.Lock()
			if t.reshowPending {
				t.reshowFailures++
				if t.reshowFailures >= tapReshowMaxRetries {
					t.reshowPending = false
					t.reshowRetryAt = time.Time{}
					t.reshowFailures = 0
					t.mu.Unlock()
					slog.Info("tap: reshow canceled after open failures", "attempts", tapReshowMaxRetries, "err", err)
					return
				}
				t.reshowRetryAt = t.now().Add(tapReshowRetryBackoff)
			}
			t.mu.Unlock()
			return
		}
		t.mu.Lock()
		if t.closed || t.streamGen != gen || t.state != tapOpen || !t.reshowPending {
			t.mu.Unlock()
			t.detachAfterError(gen, true)
			return
		}
		if t.now().Sub(t.lastTouch) < TapReshowAfter {
			// User touched the screen while re-opening: close the fresh stream and keep waiting
			// until TapReshowAfter elapses from the new touch.
			t.reshowRetryAt = time.Time{}
			t.reshowFailures = 0
			t.mu.Unlock()
			t.detachAfterError(gen, true)
			return
		}
		t.reshowPending = false
		t.reshowRetryAt = time.Time{}
		t.reshowFailures = 0
		state = t.state
		sock = t.sock
		t.mu.Unlock()
	}

	if (state != tapOpen && state != tapShowing) || sock == nil {
		return
	}

	if state == tapOpen {
		// The first picture waits until the player has settled (tap_steady.go): YouTube often starts a
		// video at 0 and seeks to where it was left a moment later, which showed and took back the
		// screen at once.
		if !t.steadyToShow(t.now()) {
			t.mu.Lock()
			if t.streamGen == gen && t.state == tapOpen {
				if !t.showWait {
					slog.Info("tap: stream waits for the player to settle", "id", id)
					// A page whose clock stops still shows after tapSteadyMax, without waiting for
					// YouTube's next segment.
					wait := tapSteadyMax - t.now().Sub(t.openedAt)
					if wait < 0 {
						wait = 0
					}
					time.AfterFunc(wait+10*time.Millisecond, t.showIfSettled)
				}
				t.showWait = true
			}
			t.mu.Unlock()
			return
		}
		t.mu.Lock()
		waited := t.showWait
		t.showWait = false
		t.mu.Unlock()
		if waited {
			// Segments came while it waited: start from the kept run at the player's clock, or
			// failing that from the newest kept keyframe, never from a segment that is not one.
			run := t.keptRunLocked()
			if run == nil {
				if !isMoofKeyframe(segBytes) {
					t.mu.Lock()
					t.showWait = true
					t.mu.Unlock()
					return
				}
				run = [][]byte{segBytes}
			}
			first, rest = run[0], run[1:]
		}
		t.showLocked(gen, id, sock, first, rest)
		return
	}

	t.mu.Lock()
	var q *segQueue
	if t.streamGen == gen {
		q = t.q
	}
	t.mu.Unlock()
	if q == nil {
		return
	}
	if err := q.push(segBytes); err != nil {
		if errors.Is(err, errQueueFull) {
			// echod has fallen far behind: the video goes back to the browser (which still has it)
			// rather than the page's messages waiting on echod.
			slog.Info("tap: video queue full, video back to the browser", "id", id, "max_bytes", tapQueueMax)
			t.detachAfterError(gen, true)
		}
	}
}

// showLocked writes a stream's first segment, shows it, and queues the rest; the stream then shows
// (tapShowing). Caller holds opMu.
func (t *Tap) showLocked(gen uint64, id string, sock net.Conn, first []byte, rest [][]byte) {
	shown := false
	sendShow := func() error {
		if shown {
			return nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), tapAPITimeout)
		err := t.vs.VideoStreamControl(ctx, id, addonapi.VideoStreamActionShow)
		cancel()
		if err == nil {
			shown = true
		}
		return err
	}
	if err := writeFirstSegAndShow(sock, first, sendShow); err != nil {
		slog.Info("tap: stream show failed", "id", id, "err", err)
		t.detachAfterError(gen, true)
		return
	}
	overflow := false
	t.mu.Lock()
	if t.streamGen == gen && t.state == tapOpen && t.sock == sock {
		t.state = tapShowing
		t.lastID = "" // the stream after it is on the screen: TECHO5 no longer keeps its place
		// From here segments go through a queue to their own writer, so a burst from YouTube
		// waits for echod there instead of holding up the page's messages (pause, seek, reset).
		t.dropQueueLocked()
		t.q = newSegQueue(tapQueueMax)
		go t.writeLoop(gen, id, sock, t.q, t.writeTimeout)
		for _, b := range rest {
			if err := t.q.push(b); err != nil {
				overflow = true // a gap would break the picture: back to the browser instead
				break
			}
		}
	}
	t.mu.Unlock()
	if overflow {
		slog.Info("tap: kept segments do not fit the queue, video back to the browser", "id", id)
		t.detachAfterError(gen, true)
		return
	}
	t.kickClock() // echod gets the clock at once, not at the page's next report
	t.kickHW()
	if len(rest) > 0 {
		slog.Info("tap: stream showing from the kept segments", "id", id, "segments", len(rest)+1)
	} else {
		slog.Info("tap: stream showing", "id", id, "bytes", len(first))
	}
}

func (t *Tap) detachAfterError(gen uint64, closeAPI bool) {
	t.mu.Lock()
	if t.streamGen != gen {
		t.mu.Unlock()
		return
	}
	sock := t.sock
	t.sock = nil
	t.dropQueueLocked()
	id := ""
	if closeAPI {
		id = t.streamID
		t.streamID = ""
		if id != "" {
			// Remember the detached ID so a video.stream.state stopped(tap) event arriving after
			// echod closed video.sock can still arm automatic re-show.
			t.detachedID = id
		}
	}
	t.state = tapDetached
	t.streamGen++
	t.mu.Unlock()
	t.kickHW()
	if sock != nil {
		_ = sock.Close()
	}
	if id != "" {
		t.closeByID(id)
	}
}

// isLeaveWatchReset reports resets after which no re-show is to come: leaving the video, the page
// going, or the video at its end (YouTube's end screen is the browser's to show).
func isLeaveWatchReset(reason string) bool {
	return reason == "leave_watch" || reason == "pagehide" || reason == "ended"
}

func (t *Tap) handleReset(reason string) {
	t.opMu.Lock()
	defer t.opMu.Unlock()
	t.mu.Lock()
	hadStream := t.streamID != "" || t.state != tapIdle || t.reshowPending
	if t.reshowPending && !isLeaveWatchReset(reason) {
		// In-video resets (seek, ABR quality change, ad switch, abort/remove) during the
		// post-tap touch window must not cancel reshowPending or immediately reopen on the next
		// TAG_INIT; clear stale init bytes and wait for the replacement init + TapReshowAfter.
		t.initWidth = 0
		t.initHeight = 0
		t.initBytes = nil
		t.cache.clear()
		t.clock = tapClock{}
		t.state = tapDetached
		t.mu.Unlock()
		if hadStream {
			slog.Info("tap: reset (keeping pending reshow)", "reason", reason)
		}
		return
	}
	t.mu.Unlock()
	if hadStream {
		slog.Info("tap: reset", "reason", reason)
	}
	t.closeStreamLocked(reason)
}

func (t *Tap) handlePause() {
	// As CancelReshow, but in one locked section that also notes the pause was the cancel, so a
	// cancel landing in between (the Back swipe) is never undone by the next play.
	t.mu.Lock()
	was := t.reshowPending
	t.reshowPending = false
	t.reshowRetryAt = time.Time{}
	t.reshowFailures = 0
	t.detachedID = ""
	// A second pause before the play keeps the first one's mark.
	t.pauseCanceledReshow = was || t.pauseCanceledReshow
	t.mu.Unlock()
	if was {
		slog.Info("tap: reshow canceled", "reason", "video paused")
	}
}

// handlePlay re-arms the re-show a pause canceled: the video goes back to the hardware after
// TapReshowAfter without a touch, as after a tap. Nothing happens if no pause canceled one.
func (t *Tap) handlePlay() {
	t.mu.Lock()
	armed := false
	if t.pauseCanceledReshow && !t.closed && t.streamID == "" && t.state == tapDetached && len(t.initBytes) > 0 {
		t.reshowPending = true
		t.lastTouch = t.now()
		t.reshowRetryAt = time.Time{}
		t.reshowFailures = 0
		armed = true
	}
	t.pauseCanceledReshow = false
	t.mu.Unlock()
	if armed {
		slog.Info("tap: reshow armed again", "reason", "video playing")
	}
}

// HandleState processes a video.stream.state event from echod without blocking the event loop.
// echod ends the stream (state "stopped") on tap, hide, stop, end of stream, error, or preemption.
// On a tap, Chromium keeps playing its own UI and the tap waits TapReshowAfter of touch inactivity
// before re-opening from the cached init at the next keyframe.
func (t *Tap) HandleState(st addonapi.VideoStreamState) {
	slog.Info("tap: stream state", "id", st.ID, "state", st.State, "reason", st.Reason)
	if st.State != addonapi.VideoStreamStateStopped {
		return
	}
	defer t.kickHW()
	if st.Reason == addonapi.VideoStreamReasonTap {
		t.mu.Lock()
		fn := t.onTapEnded
		ours := st.ID != "" && (st.ID == t.streamID || st.ID == t.detachedID)
		t.mu.Unlock()
		if ours && fn != nil {
			go fn()
		}
	}
	t.mu.Lock()
	if st.ID != "" {
		t.lastStoppedID = st.ID
	}
	if t.streamID == "" {
		// echod closes video.sock before emitting stopped(tap), so a segment write often hits
		// EPIPE and calls detachAfterError before HandleState arrives. Match detachedID so
		// tap-ended streams still arm re-show while non-tap stops leave reshowPending untouched.
		if t.state == tapDetached && t.detachedID != "" && t.detachedID == st.ID {
			t.detachedID = ""
			if st.Reason == addonapi.VideoStreamReasonTap && len(t.initBytes) > 0 {
				t.reshowPending = true
				t.lastTouch = t.now()
				t.reshowRetryAt = time.Time{}
				t.reshowFailures = 0
			}
		}
		t.mu.Unlock()
		return
	}
	if t.streamID != st.ID {
		t.mu.Unlock()
		return
	}
	wasOpening := t.state == tapOpening
	t.state = tapDetached
	t.streamID = ""
	t.detachedID = ""
	t.streamGen++
	sock := t.sock
	t.sock = nil
	t.dropQueueLocked()
	if st.Reason == addonapi.VideoStreamReasonTap && len(t.initBytes) > 0 {
		t.reshowPending = true
		t.lastTouch = t.now()
		t.reshowRetryAt = time.Time{}
		t.reshowFailures = 0
	} else if !wasOpening {
		t.reshowPending = false
		t.reshowRetryAt = time.Time{}
		t.reshowFailures = 0
	}
	t.mu.Unlock()
	if sock != nil {
		_ = sock.Close()
	}
}

// CloseStream closes any open or detached video.stream and cancels any pending re-show (for
// example when leaving a watch page).
func (t *Tap) CloseStream(reason string) {
	// Abort any blocked socket write and pending re-show before taking opMu so callers never wait
	// on a stalled pipe or race an in-flight re-open.
	t.mu.Lock()
	t.reshowPending = false
	t.reshowRetryAt = time.Time{}
	t.reshowFailures = 0
	t.detachedID = ""
	// The queue first: its writer must see it closed before the socket error, or it would take
	// the close for a failed write.
	t.dropQueueLocked()
	if t.sock != nil {
		_ = t.sock.Close()
		t.sock = nil
	}
	t.mu.Unlock()

	t.opMu.Lock()
	defer t.opMu.Unlock()
	t.closeStreamLocked(reason)
}

func (t *Tap) closeStreamLocked(reason string) {
	t.mu.Lock()
	id := t.streamID
	sock := t.sock
	t.streamID = ""
	// The stream TECHO5 keeps the place of is the last one that showed: one closed before it showed
	// (a second seek while the first restart was on its way) leaves that place as it is.
	if id != "" && (t.lastID == "" || t.state == tapShowing) {
		t.lastID = id
	}
	t.detachedID = ""
	t.sock = nil
	t.dropQueueLocked()
	// A seek keeps the init and what is kept of its segments: a place YouTube has buffered plays with
	// nothing appended, and the stream from there comes from them (seekReopen). A new init replaces
	// them; leaving the video, or any other reset, ends them.
	// Only a seek over the hardware picture: one on the browser's own screen (after a tap) goes back
	// to the hardware by the re-show's own rules.
	keep := reason == "seeking" && (t.state == tapShowing || t.state == tapOpen) && t.initBytes != nil && t.timescale != 0
	// The page's own seeking reset after a seek from TECHO5's controls already closed the stream (or
	// a second seek): what was kept stays kept, its window as it was.
	again := reason == "seeking" && t.state == tapIdle && t.initBytes != nil && t.timescale != 0 &&
		!t.seekReopenUntil.IsZero() && t.now().Before(t.seekReopenUntil)
	if again {
		keep = true
	} else if keep {
		t.seekReopenUntil = t.now().Add(tapSeekReopenMax)
	} else {
		t.seekReopenUntil = time.Time{}
		t.cache.clear()
	}
	t.clock = tapClock{}
	t.pausedAt = time.Time{}
	t.steadySince = time.Time{}
	t.showWait = false
	t.state = tapIdle
	t.streamGen++
	t.reshowPending = false
	t.reshowRetryAt = time.Time{}
	t.reshowFailures = 0
	if !keep {
		t.initWidth = 0
		t.initHeight = 0
		t.initBytes = nil
	}
	t.mu.Unlock()
	t.kickHW()

	if sock != nil {
		_ = sock.Close()
	}
	if id != "" {
		t.closeByID(id)
		slog.Info("tap: stream closed", "id", id, "reason", reason)
	}
}

func (t *Tap) closeByID(id string) {
	ctx, cancel := context.WithTimeout(context.Background(), tapAPITimeout)
	err := t.vs.VideoStreamClose(ctx, id)
	cancel()
	if err != nil {
		slog.Debug("tap: video.stream.close", "id", id, "err", err)
	}
}

// Close shuts down the loopback WebSocket server, closes any active WebSocket, and closes any open
// video.stream.
func (t *Tap) Close() {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	t.closed = true
	close(t.done)
	t.reshowPending = false
	t.reshowRetryAt = time.Time{}
	t.reshowFailures = 0
	t.detachedID = ""
	wc := t.ws
	sock := t.sock
	t.sock = nil
	t.dropQueueLocked()
	t.mu.Unlock()

	if sock != nil {
		_ = sock.Close()
	}
	if wc != nil {
		_ = wc.Close()
	}
	_ = t.srv.Close()

	t.opMu.Lock()
	t.closeStreamLocked("tap closed")
	t.opMu.Unlock()
}

// isAllowedTapOrigin accepts only HTTPS YouTube origins so non-YouTube pages cannot connect to
// the loopback WebSocket even if they somehow discover the token.
func isAllowedTapOrigin(origin string) bool {
	if origin == "" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	if port := u.Port(); port != "" && port != "443" {
		return false
	}
	return isYouTubeHost(u.Hostname())
}

func isYouTubeHost(host string) bool {
	h := strings.ToLower(host)
	return h == "youtube.com" || strings.HasSuffix(h, ".youtube.com") || h == "youtu.be" || strings.HasSuffix(h, ".youtu.be")
}

// isMoofKeyframe reports whether the first sample of the leading moof box in seg is a sync sample
// (keyframe), matching page.js's parseMoof logic. Segments without sample flags default to true.
func isMoofKeyframe(seg []byte) bool {
	hasFirstFlags, hasDefaultFlags := false, false
	var firstFlags, defaultFlags uint32
	foundMoof := false

	iterMP4Boxes(seg, func(typ string, body, end int) {
		if typ != "moof" || foundMoof {
			return
		}
		foundMoof = true
		iterMP4Boxes(seg[body:end], func(t2 string, b2, e2 int) {
			if t2 != "traf" {
				return
			}
			traf := seg[body+b2 : body+e2]
			iterMP4Boxes(traf, func(t3 string, b3, e3 int) {
				box := traf[b3:e3]
				switch t3 {
				case "tfhd":
					if len(box) < 8 || hasDefaultFlags {
						return
					}
					flags := uint32(box[1])<<16 | uint32(box[2])<<8 | uint32(box[3])
					p := 8
					if flags&0x000001 != 0 {
						p += 8
					}
					if flags&0x000002 != 0 {
						p += 4
					}
					if flags&0x000008 != 0 {
						p += 4
					}
					if flags&0x000010 != 0 {
						p += 4
					}
					if flags&0x000020 != 0 && p+4 <= len(box) {
						defaultFlags = binary.BigEndian.Uint32(box[p : p+4])
						hasDefaultFlags = true
					}
				case "trun":
					if len(box) < 8 || hasFirstFlags {
						return
					}
					flags := uint32(box[1])<<16 | uint32(box[2])<<8 | uint32(box[3])
					count := binary.BigEndian.Uint32(box[4:8])
					p := 8
					if flags&0x000001 != 0 {
						p += 4
					}
					if flags&0x000004 != 0 {
						if p+4 <= len(box) {
							firstFlags = binary.BigEndian.Uint32(box[p : p+4])
							hasFirstFlags = true
						}
					} else if flags&0x000400 != 0 && count > 0 {
						if flags&0x000100 != 0 {
							p += 4
						}
						if flags&0x000200 != 0 {
							p += 4
						}
						if p+4 <= len(box) {
							firstFlags = binary.BigEndian.Uint32(box[p : p+4])
							hasFirstFlags = true
						}
					}
				}
			})
		})
	})

	if hasFirstFlags {
		return firstFlags&0x00010000 == 0
	}
	if hasDefaultFlags {
		return defaultFlags&0x00010000 == 0
	}
	return true
}

func iterMP4Boxes(b []byte, fn func(typ string, body, end int)) {
	pos := 0
	for pos+8 <= len(b) {
		size := uint64(binary.BigEndian.Uint32(b[pos : pos+4]))
		typ := string(b[pos+4 : pos+8])
		hdr := uint64(8)
		switch size {
		case 1:
			if pos+16 > len(b) {
				return
			}
			size = binary.BigEndian.Uint64(b[pos+8 : pos+16])
			hdr = 16
		case 0:
			size = uint64(len(b) - pos)
		}
		if size < hdr || size > uint64(len(b)-pos) {
			return
		}
		fn(typ, pos+int(hdr), pos+int(size))
		pos += int(size)
	}
}

// limitListener caps concurrent accepted connections so a hostile page probing loopback cannot
// exhaust file descriptors or goroutines.
type limitListener struct {
	net.Listener
	sem       chan struct{}
	done      chan struct{}
	closeOnce sync.Once
}

func newLimitListener(ln net.Listener, max int) net.Listener {
	return &limitListener{
		Listener: ln,
		sem:      make(chan struct{}, max),
		done:     make(chan struct{}),
	}
}

func (l *limitListener) Accept() (net.Conn, error) {
	select {
	case <-l.done:
		return nil, net.ErrClosed
	case l.sem <- struct{}{}:
	}
	c, err := l.Listener.Accept()
	if err != nil {
		<-l.sem
		return nil, err
	}
	return &limitConn{Conn: c, release: func() { <-l.sem }}, nil
}

func (l *limitListener) Close() error {
	l.closeOnce.Do(func() { close(l.done) })
	return l.Listener.Close()
}

type limitConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *limitConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}

// logRateLimiter bounds warning logs written to flash using a burst + interval token bucket.
type logRateLimiter struct {
	mu         sync.Mutex
	burst      int
	interval   time.Duration
	tokens     int
	lastRefill time.Time
	suppressed int
}

func newLogRateLimiter(burst int, interval time.Duration) logRateLimiter {
	return logRateLimiter{burst: burst, interval: interval}
}

func (l *logRateLimiter) allow(now time.Time) (bool, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.lastRefill.IsZero() {
		l.tokens = l.burst
		l.lastRefill = now
	} else if l.interval > 0 {
		if elapsed := now.Sub(l.lastRefill); elapsed >= l.interval {
			add := int(elapsed / l.interval)
			l.tokens += add
			if l.tokens > l.burst {
				l.tokens = l.burst
			}
			l.lastRefill = l.lastRefill.Add(time.Duration(add) * l.interval)
		}
	}
	if l.tokens > 0 {
		l.tokens--
		sup := l.suppressed
		l.suppressed = 0
		return true, sup
	}
	l.suppressed++
	return false, 0
}

// writeFirstSegAndShow writes the first moof+mdat to sock and invokes sendShow. For segments that
// fit in the socket buffer (or when the peer is already draining), the entire segment is written
// before sendShow runs; if the kernel socket buffer fills before the peer starts reading, sendShow
// is invoked immediately so the peer begins draining and the rest of the segment is written.
func writeFirstSegAndShow(sock net.Conn, data []byte, sendShow func() error) error {
	rem := data
	shown := false
	for len(rem) > 0 {
		if !shown {
			_ = sock.SetWriteDeadline(time.Now().Add(tapFirstSegProbe))
		} else {
			_ = sock.SetWriteDeadline(time.Now().Add(tapWriteTimeout))
		}
		n, err := sock.Write(rem)
		rem = rem[n:]
		if err == nil {
			continue
		}
		if !shown && errors.Is(err, os.ErrDeadlineExceeded) {
			if serr := sendShow(); serr != nil {
				_ = sock.SetWriteDeadline(time.Time{})
				return serr
			}
			shown = true
			continue
		}
		_ = sock.SetWriteDeadline(time.Time{})
		return err
	}
	_ = sock.SetWriteDeadline(time.Time{})
	if !shown {
		return sendShow()
	}
	return nil
}

func writeAllDeadline(sock net.Conn, data []byte, timeout time.Duration) error {
	_ = sock.SetWriteDeadline(time.Now().Add(timeout))
	defer sock.SetWriteDeadline(time.Time{})
	for len(data) > 0 {
		n, err := sock.Write(data)
		data = data[n:]
		if err != nil {
			return err
		}
	}
	return nil
}

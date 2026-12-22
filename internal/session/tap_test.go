package session

import (
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/HuskerMinion/techo5-browser/internal/display"
)

func TestSeatSocketEnv(t *testing.T) {
	c := drmCfg()
	c.SeatSocket = "/run/techo5-addons/techo5-browser/seat.sock"
	p, err := Build(c)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(p.Main.Env, "LIBSEAT_BACKEND=seatd") {
		t.Errorf("missing LIBSEAT_BACKEND=seatd in %v", p.Main.Env)
	}
	if !slices.Contains(p.Main.Env, "SEATD_SOCK="+c.SeatSocket) {
		t.Errorf("missing SEATD_SOCK in %v", p.Main.Env)
	}
	if slices.Contains(p.Main.Env, "LIBSEAT_BACKEND=noop") {
		t.Errorf("LIBSEAT_BACKEND=noop still present with SeatSocket: %v", p.Main.Env)
	}

	// Without SeatSocket, keep noop.
	c.SeatSocket = ""
	p, err = Build(c)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(p.Main.Env, "LIBSEAT_BACKEND=noop") || slices.ContainsFunc(p.Main.Env, func(s string) bool { return strings.HasPrefix(s, "SEATD_SOCK=") }) {
		t.Errorf("without SeatSocket, want noop and no SEATD_SOCK: %v", p.Main.Env)
	}

	// Framebuffer never uses seatd env.
	fb := drmCfg()
	fb.Display = display.Info{Kind: display.FBDev, Width: 480, Height: 960, Device: "/dev/fb0"}
	fb.SeatSocket = "/run/techo5-addons/techo5-browser/seat.sock"
	p, err = Build(fb)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(p.Main.Env, func(s string) bool {
		return strings.HasPrefix(s, "SEATD_SOCK=") || strings.HasPrefix(s, "LIBSEAT_BACKEND=")
	}) {
		t.Errorf("fbdev should not get seatd env: %v", p.Main.Env)
	}

	for _, bad := range []string{"run/seat.sock", "/run/seat sock", "/run/" + strings.Repeat("a", 110)} {
		c.SeatSocket = bad
		if _, err := Build(c); err == nil {
			t.Errorf("bad SeatSocket %q accepted", bad)
		}
	}
}

func TestVideoTapURLInSession(t *testing.T) {
	validURL := "ws://127.0.0.1:41234/tap?token=0123456789abcdef0123456789abcdef"

	c := drmCfg()
	c.PreferH264 = false
	c.VideoTapURL = validURL
	p, err := Build(c)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(p.Main.Argv, "--load-extension=/d/extensions/techo5") {
		t.Error("extension not loaded when VideoTapURL is set on DRM")
	}
	js := p.Files["/d/extensions/techo5/page.js"]
	if !strings.Contains(js, `const tapURL = "`+validURL+`";`) {
		t.Error("tapURL not embedded in page.js")
	}

	// Framebuffer boards never activate the tap.
	fb := drmCfg()
	fb.Display = display.Info{Kind: display.FBDev, Width: 480, Height: 960, Device: "/dev/fb0"}
	fb.PreferH264 = false
	fb.VideoTapURL = validURL
	p, err = Build(fb)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(p.Main.Argv, func(a string) bool { return strings.HasPrefix(a, "--load-extension") }) {
		t.Error("extension loaded on fbdev for VideoTapURL alone")
	}
	if !strings.Contains(PageScript(fb), `const tapURL = "";`) {
		t.Error("fbdev PageScript should leave tapURL empty")
	}

	// Non-loopback or malformed URLs are rejected.
	for _, bad := range []string{
		"ws://192.0.2.1:1234/tap?token=0123456789abcdef0123456789abcdef",
		"ws://127.0.0.1:1234/tap?token=short",
		`ws://127.0.0.1:1234/tap?token=0123456789abcdef0123456789abcdef";alert(1)//`,
	} {
		c.VideoTapURL = bad
		if _, err := Build(c); err == nil {
			t.Errorf("bad VideoTapURL %q accepted", bad)
		}
		if !strings.Contains(PageScript(c), `const tapURL = "";`) {
			t.Errorf("bad VideoTapURL %q reached PageScript", bad)
		}
	}
}

// TestPageTapFramerJS executes the generated PageScript inside Node's vm module against a synthetic
// fMP4 stream to verify split-box framing, overlap drop, avcC init change -> reset, abort/seeking/
// remove/backward-jump reset, backpressure, host/MIME filtering, and CSP error reporting.
func TestPageTapFramerJS(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	c := drmCfg()
	c.PreferH264 = true
	c.VideoTapURL = "ws://127.0.0.1:41234/tap?token=0123456789abcdef0123456789abcdef"
	script := PageScript(c)

	harness := `
const vm = require("vm");
const assert = require("assert");
const fs = require("fs");
const pageScript = fs.readFileSync(0, "utf8");

// --- Synthetic ISO-BMFF builders (tiny, valid box headers) ---
function u16(v) { const b = Buffer.alloc(2); b.writeUInt16BE(v, 0); return b; }
function u32(v) { const b = Buffer.alloc(4); b.writeUInt32BE(v >>> 0, 0); return b; }
function u64(v) { const b = Buffer.alloc(8); b.writeBigUInt64BE(BigInt(v), 0); return b; }
function box(type, ...parts) {
  const body = Buffer.concat(parts);
  return Buffer.concat([u32(8 + body.length), Buffer.from(type, "ascii"), body]);
}
function largeBox(type, ...parts) {
  const body = Buffer.concat(parts);
  return Buffer.concat([u32(1), Buffer.from(type, "ascii"), u64(16 + body.length), body]);
}
function fullBox(type, ver, flags, ...parts) {
  const vf = Buffer.from([ver & 0xff, (flags >> 16) & 0xff, (flags >> 8) & 0xff, flags & 0xff]);
  return box(type, vf, ...parts);
}
function makeInit({ timescale = 1000, width = 854, height = 480, avcC = Buffer.from([1, 0x4d, 0x40, 0x1f]) } = {}) {
  const ftyp = box("ftyp", Buffer.from("iso5", "ascii"), u32(0), Buffer.from("iso5avc1", "ascii"));
  const mdhd = fullBox("mdhd", 0, 0, u32(0), u32(0), u32(timescale), u32(0), u32(0));
  // VisualSampleEntry: 78 bytes after 8-byte box header (total 86 bytes before child boxes).
  const vse = Buffer.alloc(78);
  vse.writeUInt16BE(1, 6);        // data_reference_index
  vse.writeUInt16BE(width, 24);   // offset 32 from avc1 start
  vse.writeUInt16BE(height, 26);  // offset 34 from avc1 start
  const avc1 = avcC ? box("avc1", vse, box("avcC", avcC)) : box("avc1", vse);
  const stsd = fullBox("stsd", 0, 0, u32(1), avc1);
  const moov = box("moov", box("trak", box("mdia", mdhd, box("minf", box("stbl", stsd)))));
  return { ftyp, moov, all: Buffer.concat([ftyp, moov]) };
}
function makeSeg({ tfdt = 0, tfdtVer = 0, keyframe = true, payload = Buffer.from([0xaa, 0xbb, 0xcc, 0xdd]), useLargeMdat = false } = {}) {
  const tfhd = fullBox("tfhd", 0, 0, u32(1));
  const tfdtBox = tfdtVer === 1
    ? fullBox("tfdt", 1, 0, u64(tfdt))
    : fullBox("tfdt", 0, 0, u32(tfdt));
  const firstSampleFlags = keyframe ? 0x02000000 : 0x01010000; // bit 16 = sample_is_non_sync_sample
  const trun = fullBox("trun", 0, 0x000004, u32(1), u32(firstSampleFlags));
  const moof = box("moof", box("traf", tfhd, tfdtBox, trun));
  const mdat = useLargeMdat ? largeBox("mdat", payload) : box("mdat", payload);
  return { moof, mdat, all: Buffer.concat([moof, mdat]) };
}

function decodeFrames(rawList) {
  return rawList.map((u8) => {
    const b = Buffer.from(u8);
    const tag = b[0];
    if (tag === 1) {
      return { type: "init", width: b.readUInt16BE(1), height: b.readUInt16BE(3), timescale: b.readUInt32BE(5), data: b.subarray(9) };
    }
    if (tag === 2) {
      return { type: "seg", data: b.subarray(1) };
    }
    if (tag === 3) {
      return { type: "reset", reason: b.subarray(1).toString("utf8") };
    }
    if (tag === 4) {
      return { type: "pause" };
    }
    if (tag === 5) {
      return { type: "play" };
    }
    if (tag === 6 && b.length === 22) {
      return { type: "clock", ms: b.readDoubleBE(1), paused: (b[9] & 1) === 1, rate: b.readFloatBE(10), dur: b.readDoubleBE(14) };
    }
    return { type: "unknown", tag };
  });
}

function runEnv(opts = {}) {
  const sent = [];
  const consoleErrs = [];
  const bindingLogs = [];
  const docListeners = {};
  const winListeners = {};
  const appendedRaw = [];
  let lastWS = null;
  let wsConstructs = 0;

  class MockSourceBuffer {
    constructor(mime) {
      this.mime = mime;
      this._tsOffset = 0;
      this.throwAppend = null;
      this.throwAbort = null;
      this.throwRemove = null;
      this.throwTs = null;
    }
    get timestampOffset() { return this._tsOffset; }
    set timestampOffset(v) {
      if (this.throwTs) throw this.throwTs;
      this._tsOffset = v;
    }
    appendBuffer(d) {
      if (this.throwAppend) throw this.throwAppend;
      appendedRaw.push(d);
    }
    abort() {
      if (this.throwAbort) throw this.throwAbort;
    }
    remove() {
      if (this.throwRemove) throw this.throwRemove;
    }
  }
  class MockMediaSource {
    static isTypeSupported() { return true; }
    addSourceBuffer(mime) { return new MockSourceBuffer(mime); }
  }
  class MockWebSocket {
    constructor(url) {
      wsConstructs++;
      if (opts.throwCSP) {
        const e = new Error("Refused to connect to " + url);
        e.name = "SecurityError";
        throw e;
      }
      this.url = url;
      this.readyState = opts.startConnecting ? 0 : 1;
      this.bufferedAmount = 0;
      lastWS = this;
    }
    send(data) {
      const u = data instanceof Uint8Array ? new Uint8Array(data) : new Uint8Array(data);
      sent.push(u);
    }
    openNow() {
      this.readyState = 1;
      if (this.onopen) this.onopen();
    }
  }

  const videoEl = { currentTime: 0, videoWidth: 0, videoHeight: 0, mediaKeys: null, tagName: "VIDEO" };
  const sandbox = {
    location: {
      hostname: opts.hostname || "www.youtube.com",
      pathname: opts.pathname !== undefined ? opts.pathname : "/tv",
      hash: opts.hash !== undefined ? opts.hash : "#/watch?v=test1",
    },
    navigator: {},
    document: {
      addEventListener(ev, fn) { (docListeners[ev] = docListeners[ev] || []).push(fn); },
      querySelector(sel) { return sel === "video" ? videoEl : null; },
    },
    addEventListener(ev, fn) { (winListeners[ev] = winListeners[ev] || []).push(fn); },
    MediaSource: MockMediaSource,
    SourceBuffer: MockSourceBuffer,
    WebSocket: MockWebSocket,
    console: { error: (m) => consoleErrs.push(String(m)), warn: () => {}, log: () => {} },
    __techo5TapLog: (m) => bindingLogs.push(String(m)),
    Date, Math, Number, String, Array, Object, RegExp, WeakMap, WeakSet, Promise,
    Uint8Array, ArrayBuffer, DataView, isNaN, isFinite, parseFloat,
    setInterval: () => 1, clearInterval: () => {},
  };
  sandbox.window = sandbox;
  sandbox.top = opts.isIframe ? {} : sandbox;
  vm.runInNewContext(pageScript, sandbox);
  return {
    sandbox, sent, consoleErrs, bindingLogs, docListeners, winListeners, appendedRaw, videoEl,
    getWS: () => lastWS,
    getWSConstructs: () => wsConstructs,
  };
}

// 1. Split boxes across appends + noise boxes (sidx/free) + 64-bit largesize & v1 tfdt
{
  const env = runEnv();
  const ms = new env.sandbox.MediaSource();
  const sb = ms.addSourceBuffer('video/mp4; codecs="avc1.4d401f"');
  const init = makeInit({ timescale: 90000, width: 854, height: 480 });
  const sidx = box("sidx", Buffer.alloc(12));
  const free = box("free", Buffer.alloc(6));
  const s1 = makeSeg({ tfdt: 0, payload: Buffer.from("frame1") });
  const s2 = makeSeg({ tfdt: 450000, tfdtVer: 1, useLargeMdat: true, payload: Buffer.from("frame2") });
  const stream = Buffer.concat([init.all, sidx, s1.all, free, s2.all]);

  // Feed in tiny uneven chunks that split headers, largesize, and box payloads.
  const sizes = [3, 1, 5, 7, 11, 2, 13, 17];
  let off = 0, i = 0;
  while (off < stream.length) {
    const n = sizes[i++ % sizes.length];
    const slice = stream.subarray(off, Math.min(off + n, stream.length));
    sb.appendBuffer(new Uint8Array(slice));
    off += slice.length;
  }

  const frames = decodeFrames(env.sent);
  assert.strictEqual(frames.length, 3, "expected init + 2 segs, got " + frames.length);
  assert.strictEqual(frames[0].type, "init");
  assert.strictEqual(frames[0].width, 854);
  assert.strictEqual(frames[0].height, 480);
  assert.strictEqual(frames[0].timescale, 90000);
  assert.ok(frames[0].data.equals(init.all), "init bytes mismatch");
  assert.strictEqual(frames[1].type, "seg");
  assert.ok(frames[1].data.equals(s1.all), "seg1 bytes mismatch");
  assert.strictEqual(frames[2].type, "seg");
  assert.ok(frames[2].data.equals(s2.all), "seg2 bytes mismatch");
}

// 2. Overlap drop + identical init re-append ignored + init change (avcC) -> reset + keyframe wait
{
  const env = runEnv();
  const ms = new env.sandbox.MediaSource();
  const sb = ms.addSourceBuffer('video/mp4; codecs="avc1.64001f"');
  const init480 = makeInit({ timescale: 1000, width: 854, height: 480, avcC: Buffer.from([1, 0x4d, 0x40, 0x1f]) });
  const init720 = makeInit({ timescale: 1000, width: 1280, height: 720, avcC: Buffer.from([1, 0x64, 0x00, 0x20]) });

  const s0 = makeSeg({ tfdt: 0, payload: Buffer.from("s0") });
  const s5 = makeSeg({ tfdt: 5000, payload: Buffer.from("s5") });
  const s5dup = makeSeg({ tfdt: 5000, payload: Buffer.from("s5dup") });
  const s3ovl = makeSeg({ tfdt: 3000, payload: Buffer.from("s3ovl") });
  const s10 = makeSeg({ tfdt: 10000, payload: Buffer.from("s10") });
  const sNonKey = makeSeg({ tfdt: 15000, keyframe: false, payload: Buffer.from("nonkey") });
  const s16Key = makeSeg({ tfdt: 16000, keyframe: true, payload: Buffer.from("s16key") });

  sb.appendBuffer(init480.all);
  sb.appendBuffer(s0.all);
  sb.appendBuffer(s5.all);
  sb.appendBuffer(init480.all); // identical avcC: must NOT reset or re-emit init
  sb.appendBuffer(s5dup.all);   // duplicate tfdt: drop
  sb.appendBuffer(s3ovl.all);   // overlapping re-append within window: drop
  sb.appendBuffer(s10.all);     // forward progress: emit
  sb.appendBuffer(init720.all); // different avcC: reset!
  sb.appendBuffer(sNonKey.all); // non-keyframe right after reset: drop
  sb.appendBuffer(s16Key.all);  // keyframe: emit init720 + seg

  const frames = decodeFrames(env.sent);
  assert.deepStrictEqual(
    frames.map((f) => f.type === "reset" ? "reset:" + f.reason : f.type),
    ["init", "seg", "seg", "seg", "reset:init_change", "init", "seg"]
  );
  assert.strictEqual(frames[5].width, 1280);
  assert.strictEqual(frames[5].height, 720);
  assert.ok(frames[5].data.equals(init720.all));
  assert.ok(frames[6].data.equals(s16Key.all));
}

// 3. abort(), seeking, playhead remove(), old-buffer remove(), backward jump, and backpressure
{
  const env = runEnv();
  const ms = new env.sandbox.MediaSource();
  const sb = ms.addSourceBuffer('video/mp4; codecs="avc1.4d401f"');
  const init = makeInit({ timescale: 1000, width: 854, height: 480 });

  sb.appendBuffer(init.all);
  sb.appendBuffer(makeSeg({ tfdt: 20000, payload: Buffer.from("t20") }).all);
  env.videoEl.currentTime = 20;

  // Routine eviction of old watched range [0, 5] must NOT reset.
  sb.remove(0, 5);
  assert.strictEqual(decodeFrames(env.sent).length, 2);

  // Removing across playhead [15, 25] MUST reset.
  sb.remove(15, 25);
  sb.appendBuffer(makeSeg({ tfdt: 25000, payload: Buffer.from("t25") }).all);

  // Large backward jump (25s -> 0s) without seeking/abort MUST reset and restart on keyframe.
  sb.appendBuffer(makeSeg({ tfdt: 0, payload: Buffer.from("t0") }).all);

  // abort() resets and discards partial box bytes.
  sb.appendBuffer(new Uint8Array([0, 0, 0, 99, 0x6d, 0x6f])); // partial header
  sb.abort();
  sb.appendBuffer(makeSeg({ tfdt: 5000, payload: Buffer.from("t5") }).all);

  // Backpressure: bufferedAmount above cap triggers reset and drops until drained.
  env.getWS().bufferedAmount = 3 * 1024 * 1024;
  sb.appendBuffer(makeSeg({ tfdt: 10000, payload: Buffer.from("t10drop") }).all);
  env.getWS().bufferedAmount = 0;
  sb.appendBuffer(makeSeg({ tfdt: 15000, payload: Buffer.from("t15resume") }).all);

  const tags = decodeFrames(env.sent).map((f) => f.type === "reset" ? "reset:" + f.reason : f.type);
  assert.deepStrictEqual(tags, [
    "init", "seg",
    "reset:remove", "init", "seg",
    "reset:backward_jump", "init", "seg",
    "reset:abort", "init", "seg",
    "reset:backpressure", "init", "seg",
  ]);
}

// 4. Non-YouTube host and non-avc1 buffers are ignored
{
  const env = runEnv({ hostname: "example.com" });
  const ms = new env.sandbox.MediaSource();
  const sb = ms.addSourceBuffer('video/mp4; codecs="avc1.4d401f"');
  sb.appendBuffer(makeInit().all);
  sb.appendBuffer(makeSeg().all);
  assert.strictEqual(env.sent.length, 0, "non-YouTube host should not tap");

  const yt = runEnv();
  const ms2 = new yt.sandbox.MediaSource();
  const audio = ms2.addSourceBuffer('audio/webm; codecs="opus"');
  const vp9 = ms2.addSourceBuffer('video/mp4; codecs="vp09.00.10.08"');
  audio.appendBuffer(makeInit().all);
  vp9.appendBuffer(makeInit().all);
  assert.strictEqual(yt.sent.length, 0, "audio/vp9 buffers should not tap");
}

// 5. CSP SecurityError logs to console + __techo5TapLog and leaves appendBuffer working
{
  const env = runEnv({ throwCSP: true });
  const ms = new env.sandbox.MediaSource();
  const sb = ms.addSourceBuffer('video/mp4; codecs="avc1.4d401f"');
  const init = makeInit().all;
  sb.appendBuffer(init);
  assert.strictEqual(env.appendedRaw.length, 1, "original appendBuffer must still run");
  assert.ok(env.consoleErrs.some((s) => /CSP|SecurityError/i.test(s)), "expected CSP console error: " + env.consoleErrs);
  assert.ok(env.bindingLogs.some((s) => /CSP|SecurityError/i.test(s)), "expected CSP binding log: " + env.bindingLogs);
}

// 6. Top-frame and watch-page gating: iframes and YouTube TV home/search previews never tap
{
  const iframeEnv = runEnv({ isIframe: true });
  const msI = new iframeEnv.sandbox.MediaSource();
  const sbI = msI.addSourceBuffer('video/mp4; codecs="avc1.4d401f"');
  sbI.appendBuffer(makeInit().all);
  sbI.appendBuffer(makeSeg({ tfdt: 0 }).all);
  assert.strictEqual(iframeEnv.sent.length, 0, "iframe must never tap");
  assert.strictEqual(iframeEnv.getWSConstructs(), 0, "iframe must never open WebSocket");

  const homeEnv = runEnv({ pathname: "/tv", hash: "#/" });
  const msH = new homeEnv.sandbox.MediaSource();
  const sbH = msH.addSourceBuffer('video/mp4; codecs="avc1.4d401f"');
  sbH.appendBuffer(makeInit().all);
  sbH.appendBuffer(makeSeg({ tfdt: 0, payload: Buffer.from("preview") }).all);
  assert.strictEqual(homeEnv.sent.length, 0, "home grid preview must never tap");
  assert.strictEqual(homeEnv.getWSConstructs(), 0, "home grid preview must not open WebSocket");

  // Navigating to a watch page starts tapping; leaving watch resets.
  homeEnv.sandbox.location.hash = "#/watch?v=real1";
  const sbW = msH.addSourceBuffer('video/mp4; codecs="avc1.4d401f"');
  sbW.appendBuffer(makeInit().all);
  sbW.appendBuffer(makeSeg({ tfdt: 0, payload: Buffer.from("real1") }).all);
  assert.deepStrictEqual(decodeFrames(homeEnv.sent).map((f) => f.type), ["init", "seg"]);

  homeEnv.sandbox.location.hash = "#/search?q=cats";
  sbW.appendBuffer(makeSeg({ tfdt: 5000, payload: Buffer.from("after_leave") }).all);
  assert.deepStrictEqual(
    decodeFrames(homeEnv.sent).map((f) => f.type === "reset" ? "reset:" + f.reason : f.type),
    ["init", "seg", "reset:leave_watch"]
  );
}

// 7. Native MSE runs first: QuotaExceededError / InvalidStateError never corrupts tap state
{
  const env = runEnv();
  const ms = new env.sandbox.MediaSource();
  const sb = ms.addSourceBuffer('video/mp4; codecs="avc1.4d401f"');
  const init = makeInit({ timescale: 1000, width: 854, height: 480 });
  const s1 = makeSeg({ tfdt: 0, payload: Buffer.from("first") });
  const s2 = makeSeg({ tfdt: 5000, payload: Buffer.from("second") });

  sb.appendBuffer(init.all);
  sb.appendBuffer(s1.all);

  // Split s2 across two chunks; fail the first chunk with QuotaExceededError, then retry both.
  const partA = s2.all.subarray(0, 12);
  const partB = s2.all.subarray(12);
  sb.throwAppend = new Error("QuotaExceededError");
  assert.throws(() => sb.appendBuffer(partA), /QuotaExceededError/);
  sb.throwAppend = null;
  sb.appendBuffer(partA);
  sb.appendBuffer(partB);

  // Throwing abort / remove / timestampOffset must not reset or change timestampOffset.
  sb.throwAbort = new Error("InvalidStateError");
  assert.throws(() => sb.abort(), /InvalidStateError/);
  sb.throwAbort = null;

  sb.throwRemove = new Error("InvalidStateError");
  env.videoEl.currentTime = 5;
  assert.throws(() => sb.remove(0, 10), /InvalidStateError/);
  sb.throwRemove = null;

  sb.throwTs = new Error("InvalidStateError");
  assert.throws(() => { sb.timestampOffset = 100; }, /InvalidStateError/);
  sb.throwTs = null;

  // Next segment at tfdt=10s should still stream cleanly with no spurious reset.
  const s3 = makeSeg({ tfdt: 10000, payload: Buffer.from("third") });
  sb.appendBuffer(s3.all);

  const frames = decodeFrames(env.sent);
  assert.deepStrictEqual(frames.map((f) => f.type), ["init", "seg", "seg", "seg"]);
  assert.ok(frames[2].data.equals(s2.all), "retried split segment must arrive intact");
  assert.ok(frames[3].data.equals(s3.all), "subsequent segment must arrive intact");
}

// 8. Concurrent avc1 SourceBuffers never interleave without reset + init
{
  const env = runEnv();
  const ms = new env.sandbox.MediaSource();
  const sb1 = ms.addSourceBuffer('video/mp4; codecs="avc1.4d401f"');
  const init1 = makeInit({ timescale: 1000, width: 854, height: 480, avcC: Buffer.from([1, 1, 1, 1]) });
  const init2 = makeInit({ timescale: 1000, width: 640, height: 360, avcC: Buffer.from([1, 2, 2, 2]) });

  sb1.appendBuffer(init1.all);
  sb1.appendBuffer(makeSeg({ tfdt: 0, payload: Buffer.from("b1s0") }).all);

  // Preloading a second SourceBuffer with init only must not disrupt sb1.
  const sb2 = ms.addSourceBuffer('video/mp4; codecs="avc1.4d401f"');
  sb2.appendBuffer(init2.all);
  sb1.appendBuffer(makeSeg({ tfdt: 5000, payload: Buffer.from("b1s5") }).all);

  // Once sb2 emits a real keyframe segment, sb1 is cleanly reset before sb2's init+seg.
  sb2.appendBuffer(makeSeg({ tfdt: 0, payload: Buffer.from("b2s0") }).all);
  // A non-keyframe stray chunk on sb1 after switching is dropped without resetting sb2.
  sb1.appendBuffer(makeSeg({ tfdt: 10000, keyframe: false, payload: Buffer.from("b1nonkey") }).all);
  // A keyframe on sb1 switches back cleanly with reset + init1 + seg.
  sb1.appendBuffer(makeSeg({ tfdt: 15000, keyframe: true, payload: Buffer.from("b1s15") }).all);

  const tags = decodeFrames(env.sent).map((f) => f.type === "reset" ? "reset:" + f.reason : f.type);
  assert.deepStrictEqual(tags, [
    "init", "seg", "seg",
    "reset:switch_buffer", "init", "seg",
    "reset:switch_buffer", "init", "seg",
  ]);
}

// 9. moov change detection catches timescale, dimension, and null avcC changes
{
  const env = runEnv();
  const ms = new env.sandbox.MediaSource();
  const sb = ms.addSourceBuffer('video/mp4; codecs="avc1.4d401f"');
  const sameAvc = Buffer.from([1, 0x4d, 0x40, 0x1f]);
  const i1 = makeInit({ timescale: 1000, width: 854, height: 480, avcC: sameAvc });
  const i2 = makeInit({ timescale: 90000, width: 854, height: 480, avcC: sameAvc });
  const i3 = makeInit({ timescale: 90000, width: 1280, height: 720, avcC: sameAvc });
  const iNoAvc = makeInit({ timescale: 90000, width: 1280, height: 720, avcC: null });

  sb.appendBuffer(i1.all);
  sb.appendBuffer(makeSeg({ tfdt: 0 }).all);
  sb.appendBuffer(i2.all); // timescale changed
  sb.appendBuffer(makeSeg({ tfdt: 90000 }).all);
  sb.appendBuffer(i3.all); // dimensions changed
  sb.appendBuffer(makeSeg({ tfdt: 180000 }).all);
  sb.appendBuffer(iNoAvc.all); // null avcC must trigger init_change
  sb.appendBuffer(makeSeg({ tfdt: 270000 }).all);
  sb.appendBuffer(iNoAvc.all); // second null avcC must also trigger init_change
  sb.appendBuffer(makeSeg({ tfdt: 360000 }).all);

  const frames = decodeFrames(env.sent);
  const tags = frames.map((f) => f.type === "reset" ? "reset:" + f.reason : f.type);
  assert.deepStrictEqual(tags, [
    "init", "seg",
    "reset:init_change", "init", "seg",
    "reset:init_change", "init", "seg",
    "reset:init_change", "init", "seg",
    "reset:init_change", "init", "seg",
  ]);
  assert.strictEqual(frames[3].timescale, 90000);
  assert.strictEqual(frames[6].width, 1280);
  assert.strictEqual(frames[6].height, 720);
}

// 10. <video> pause event emits TAG_PAUSE (4) on watch page; ignores audio elements
{
  const env = runEnv();
  const ms = new env.sandbox.MediaSource();
  const sb = ms.addSourceBuffer('video/mp4; codecs="avc1.4d401f"');
  sb.appendBuffer(makeInit().all);
  sb.appendBuffer(makeSeg({ tfdt: 0 }).all);

  for (const fn of (env.docListeners["pause"] || [])) {
    fn({ target: { tagName: "AUDIO" } });
    fn({ target: env.videoEl });
  }
  const frames = decodeFrames(env.sent);
  assert.deepStrictEqual(frames.filter((f) => f.type !== "clock").map((f) => f.type), ["init", "seg", "pause"]);
  // The pause also reports the player's clock (TAG_CLOCK 6), once for the video, not for the audio.
  const clocks = frames.filter((f) => f.type === "clock");
  assert.strictEqual(clocks.length, 1);
  assert.ok(Number.isFinite(clocks[0].ms) && clocks[0].ms >= 0);
  assert.ok(clocks[0].rate > 0);
}

// 11. The clock reports currentTime less the tapped buffer's timestampOffset, paused while buffering.
{
  const env = runEnv();
  const ms = new env.sandbox.MediaSource();
  const sb = ms.addSourceBuffer('video/mp4; codecs="avc1.4d401f"');
  sb.timestampOffset = 2;
  sb.appendBuffer(makeInit().all);
  sb.appendBuffer(makeSeg({ tfdt: 0 }).all);
  env.videoEl.currentTime = 12.5;
  env.videoEl.paused = false;
  env.videoEl.readyState = 2; // HAVE_CURRENT_DATA: buffering
  env.videoEl.playbackRate = 1;
  for (const fn of (env.docListeners["waiting"] || [])) fn({ target: env.videoEl });
  const clocks = decodeFrames(env.sent).filter((f) => f.type === "clock");
  assert.strictEqual(clocks.length, 1);
  assert.strictEqual(clocks[0].ms, 10500);
  assert.strictEqual(clocks[0].paused, true);
  env.videoEl.readyState = 4;
  for (const fn of (env.docListeners["playing"] || [])) fn({ target: env.videoEl });
  const clocks2 = decodeFrames(env.sent).filter((f) => f.type === "clock");
  assert.strictEqual(clocks2.length, 2);
  assert.strictEqual(clocks2[1].paused, false);
}

// 12. A timestampOffset change on the tapped buffer starts a fresh stream (reset "offset").
{
  const env = runEnv();
  const ms = new env.sandbox.MediaSource();
  const sb = ms.addSourceBuffer('video/mp4; codecs="avc1.4d401f"');
  sb.timestampOffset = 0;
  sb.appendBuffer(makeInit().all);
  sb.appendBuffer(makeSeg({ tfdt: 0 }).all);
  sb.timestampOffset = 30;
  sb.appendBuffer(makeSeg({ tfdt: 90000 }).all);
  const resets = decodeFrames(env.sent).filter((f) => f.type === "reset").map((f) => f.reason);
  assert.deepStrictEqual(resets, ["offset"]);
}

// 13. The video's end resets the stream ("ended"), so the browser shows YouTube's end screen.
{
  const env = runEnv();
  const ms = new env.sandbox.MediaSource();
  const sb = ms.addSourceBuffer('video/mp4; codecs="avc1.4d401f"');
  sb.appendBuffer(makeInit().all);
  sb.appendBuffer(makeSeg({ tfdt: 0 }).all);
  for (const fn of env.docListeners["ended"] || []) fn({ target: { tagName: "VIDEO" } }); // another video: not ours
  for (const fn of env.docListeners["ended"] || []) fn({ target: { tagName: "AUDIO" } });
  assert.strictEqual(decodeFrames(env.sent).filter((f) => f.type === "reset").length, 0, "another element's end ignored");
  for (const fn of env.docListeners["ended"] || []) fn({ target: env.videoEl });
  const resets = decodeFrames(env.sent).filter((f) => f.type === "reset").map((f) => f.reason);
  assert.deepStrictEqual(resets, ["ended"]);
}

// 14. A connection the page's rules block, once the tap's own socket is open or when it is not the
// tap's, leaves the tap on; the tap's own blocked before it ever opened turns it off, and the log
// has no key of its.
{
  const violate = (env, uri) => {
    for (const fn of env.docListeners["securitypolicyviolation"] || [])
      fn({ blockedURI: uri, violatedDirective: "connect-src", disposition: "enforce" });
  };
  const segs = (env) => decodeFrames(env.sent).filter((f) => f.type === "seg").length;
  const env = runEnv();
  const ms = new env.sandbox.MediaSource();
  const sb = ms.addSourceBuffer('video/mp4; codecs="avc1.4d401f"');
  sb.appendBuffer(makeInit().all);
  sb.appendBuffer(makeSeg({ tfdt: 0 }).all);
  const n = segs(env);
  assert.ok(n > 0, "the tap runs");
  violate(env, "https://ads.example/track");
  sb.appendBuffer(makeSeg({ tfdt: 90000 }).all);
  assert.strictEqual(segs(env), n + 1, "an unrelated block leaves the tap on");

  const off = runEnv();
  violate(off, "ws://127.0.0.1:4000/tap?token=SECRETKEY");
  const sb2 = new off.sandbox.MediaSource().addSourceBuffer('video/mp4; codecs="avc1.4d401f"');
  sb2.appendBuffer(makeInit().all);
  sb2.appendBuffer(makeSeg({ tfdt: 0 }).all);
  assert.strictEqual(off.sent.length, 0, "the tap's own block turns it off");
  assert.ok(!JSON.stringify([off.bindingLogs, off.consoleErrs]).includes("SECRETKEY"), "no key in the log");
}

// 15. Another element's seek (a preview, a sound) is not the video's: no reset. The video's is.
{
  const env = runEnv();
  const ms = new env.sandbox.MediaSource();
  const sb = ms.addSourceBuffer('video/mp4; codecs="avc1.4d401f"');
  sb.appendBuffer(makeInit().all);
  sb.appendBuffer(makeSeg({ tfdt: 0 }).all);
  const resets = () => decodeFrames(env.sent).filter((f) => f.type === "reset").map((f) => f.reason);
  for (const fn of env.docListeners["seeking"] || []) fn({ target: { tagName: "VIDEO" } });
  for (const fn of env.docListeners["seeking"] || []) fn({ target: { tagName: "AUDIO" } });
  assert.deepStrictEqual(resets(), [], "another element's seek ignored");
  for (const fn of env.docListeners["seeking"] || []) fn({ target: env.videoEl });
  assert.deepStrictEqual(resets(), ["seeking"]);
}

console.log("OK");
`
	cmd := exec.Command(node, "-e", harness)
	cmd.Stdin = strings.NewReader(script)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node framer test failed: %v\n%s", err, out)
	}
	if strings.TrimSpace(string(out)) != "OK" {
		t.Fatalf("unexpected node output: %q", string(out))
	}
}

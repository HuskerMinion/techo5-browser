package session

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestPageTapStubJS runs the page script's stand-ins (16x16 frames for Chromium while the hardware
// shows the picture) against a SourceBuffer mock that runs one update at a time and fires its
// events, as Chromium does. STUB_DUMP=<file> also writes the stand-in stream Chromium got, for a
// decode check with ffmpeg.
func TestPageTapStubJS(t *testing.T) {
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

function u32(v) { const b = Buffer.alloc(4); b.writeUInt32BE(v >>> 0, 0); return b; }
function u64(v) { const b = Buffer.alloc(8); b.writeBigUInt64BE(BigInt(v), 0); return b; }
function box(type, ...parts) {
  const body = Buffer.concat(parts);
  return Buffer.concat([u32(8 + body.length), Buffer.from(type, "ascii"), body]);
}
function fullBox(type, ver, flags, ...parts) {
  return box(type, Buffer.from([ver, (flags >> 16) & 255, (flags >> 8) & 255, flags & 255]), ...parts);
}
// A real-looking init: tkhd with a track ID, mdhd timescale, avc1/avcC, mvex/trex default duration.
function makeInit({ timescale = 90000, trackId = 2, trexDur = 3000, width = 854, height = 480 } = {}) {
  const ftyp = box("ftyp", Buffer.from("iso5", "ascii"), u32(0), Buffer.from("iso5avc1", "ascii"));
  const tkhd = fullBox("tkhd", 0, 3, u32(0), u32(0), u32(trackId), Buffer.alloc(68));
  const mdhd = fullBox("mdhd", 0, 0, u32(0), u32(0), u32(timescale), u32(0), u32(0));
  const vse = Buffer.alloc(78);
  vse.writeUInt16BE(1, 6);
  vse.writeUInt16BE(width, 24);
  vse.writeUInt16BE(height, 26);
  const avc1 = box("avc1", vse, box("avcC", Buffer.from([1, 0x4d, 0x40, 0x1e])));
  const stsd = fullBox("stsd", 0, 0, u32(1), avc1);
  const trak = box("trak", tkhd, box("mdia", mdhd, box("minf", box("stbl", stsd))));
  const trex = fullBox("trex", 0, 0, u32(trackId), u32(1), u32(trexDur), u32(0), u32(0));
  const moov = box("moov", trak, box("mvex", trex));
  return Buffer.concat([ftyp, moov]);
}
// A fragment of n samples of dur each (per-sample durations, flags and composition offsets).
function makeSeg({ trackId = 2, tfdt = 0, n = 2, dur = 225000, cto = 6000, key = true, payload = "frames", noTfdt = false } = {}) {
  const tfhd = fullBox("tfhd", 0, 0x020000, u32(trackId));
  const tfdtBox = noTfdt ? Buffer.alloc(0) : fullBox("tfdt", 1, 0, u64(tfdt));
  const samples = [];
  for (let i = 0; i < n; i++) {
    const flags = i === 0 && key ? 0x02000000 : 0x01010000;
    samples.push(u32(dur), u32(3), u32(flags), u32(i === 0 ? cto : 0));
  }
  const trun = fullBox("trun", 0, 0x000f01, u32(n), u32(0), ...samples);
  const moof = box("moof", box("mfhd", Buffer.alloc(8)), box("traf", tfhd, tfdtBox, trun));
  return Buffer.concat([moof, box("mdat", Buffer.from(payload))]);
}
function boxTypes(b) {
  const out = [];
  let p = 0;
  while (p + 8 <= b.length) { const sz = b.readUInt32BE(p); out.push(b.toString("ascii", p + 4, p + 8)); if (sz < 8) break; p += sz; }
  return out;
}
// isStub: a stand-in moof+mdat (its mdat holds only the 19-byte stand-in frame, repeated).
const STUB_FRAME_HEX = "0000000f65888405739fffff0f45000142df80";
function isStub(b) {
  if (b.length < 131 || boxTypes(b).join() !== "moof,mdat") return false;
  const moofLen = b.readUInt32BE(0);
  const mdat = b.subarray(moofLen + 8);
  return mdat.length > 0 && mdat.length % 19 === 0 && mdat.toString("hex") === STUB_FRAME_HEX.repeat(mdat.length / 19);
}
// Fields of a stand-in moof+mdat: its header, the first sample, and every sample's duration.
function stubFields(b) {
  assert.ok(isStub(b), "a stand-in");
  const count = b.readUInt32BE(80);
  assert.strictEqual(b.length, 88 + 16 * count + 8 + 19 * count, "stand-in size");
  const durs = [], ctos = [];
  for (let i = 0; i < count; i++) {
    durs.push(b.readUInt32BE(88 + 16 * i));
    assert.strictEqual(b.readUInt32BE(92 + 16 * i), 19, "sample size");
    assert.strictEqual(b.readUInt32BE(96 + 16 * i), 0x02000000, "sample flags");
    ctos.push(b.readInt32BE(100 + 16 * i));
  }
  return { trackId: b.readUInt32BE(44), tfdt: Number(b.readBigUInt64BE(60)), trunVer: b[76], count,
    dataOffset: b.readUInt32BE(84), dur: durs.reduce((a, d) => a + d, 0), durs, size: b.readUInt32BE(92),
    flags: b.readUInt32BE(96), cto: b.readInt32BE(100), ctos };
}

function runEnv() {
  const timers = [];
  const later = []; // timers with a delay: run by env.later(upTo)
  const pending = []; // buffers with an update running, oldest first
  const sent = [];
  const logs = [];
  const docLs = {};
  const rafs = [];
  let lastWS = null;
  class Ev { constructor(type, trusted) { this.type = type; this.isTrusted = !!trusted; } }
  class MockSB {
    constructor(mime) { this.mime = mime; this._ts = 0; this._upd = false; this.ls = {}; this.log = []; this.mode = "segments"; }
    get updating() { return this._upd; }
    get buffered() { const r = this._buf || []; return { length: r.length, start: (i) => r[i][0], end: (i) => r[i][1] }; }
    get timestampOffset() { return this._ts; }
    set timestampOffset(v) { if (this._upd) throw new Error("InvalidStateError: timestampOffset while updating"); this._ts = v; }
    addEventListener(t, f) { (this.ls[t] = this.ls[t] || []).push(f); }
    dispatchEvent(e) {
      let stop = false;
      e.stopImmediatePropagation = () => { stop = true; };
      for (const f of (this.ls[e.type] || []).slice()) { f.call(this, e); if (stop) return true; }
      if (typeof this["on" + e.type] === "function") this["on" + e.type](e);
      return true;
    }
    appendBuffer(d) {
      if (this._upd) throw new Error("InvalidStateError: append while updating");
      if (this.refuse && this.refuse(Buffer.from(d))) { this.refuse = null; const e = new Error("refused"); e.name = "QuotaExceededError"; throw e; }
      this._upd = true;
      this.log.push({ op: "append", bytes: Buffer.from(d), ts: this._ts });
      pending.push(this);
      this.dispatchEvent(new Ev("updatestart", true));
    }
    remove(s, e) {
      if (this._upd) throw new Error("InvalidStateError: remove while updating");
      this._upd = true;
      this.log.push({ op: "remove", s, e });
      pending.push(this);
    }
    abort() {
      this.aborts = (this.aborts || 0) + 1;
      if (this._upd && this.log.length && this.log[this.log.length - 1].op === "remove") {
        throw new Error("InvalidStateError: abort during a remove"); // as Chromium
      }
      if (!this._upd) return;
      this._upd = false;
      pending.splice(pending.indexOf(this), 1);
      this.log.push({ op: "abort" });
      timers.push(() => { this.dispatchEvent(new Ev("abort", true)); this.dispatchEvent(new Ev("updateend", true)); });
    }
    finish() {
      this._upd = false;
      this.dispatchEvent(new Ev("update", true));
      this.dispatchEvent(new Ev("updateend", true));
    }
  }
  class MockMS {
    constructor() { this.readyState = "open"; this.calls = []; }
    static isTypeSupported() { return true; }
    addSourceBuffer(mime) { return new MockSB(mime); }
    endOfStream() { this.calls.push("endOfStream"); this.readyState = "ended"; }
  }
  class MockWS {
    constructor(url) { this.url = url; this.readyState = 1; this.bufferedAmount = 0; lastWS = this; }
    send(d) { sent.push(new Uint8Array(d)); }
  }
  class HVE {}
  Object.defineProperty(HVE.prototype, "videoWidth", { configurable: true, get() { return this._w; } });
  Object.defineProperty(HVE.prototype, "videoHeight", { configurable: true, get() { return this._h; } });
  const videoEl = Object.create(HVE.prototype);
  Object.assign(videoEl, { currentTime: 0, _w: 854, _h: 480, mediaKeys: null, tagName: "VIDEO", paused: false, readyState: 4, playbackRate: 1 });
  const sandbox = {
    location: { hostname: "www.youtube.com", pathname: "/tv", hash: "#/watch?v=t" },
    navigator: {},
    document: { addEventListener(t, f) { (docLs[t] = docLs[t] || []).push(f); }, querySelector(sel) { return sel === "video" ? videoEl : null; },
      body: { children: [], appendChild(c) { this.children.push(c); } }, createElement() { return { style: {} }; } },
    requestAnimationFrame: (fn) => { rafs.push(fn); return rafs.length; },
    addEventListener() {},
    MediaSource: MockMS, SourceBuffer: MockSB, WebSocket: MockWS, HTMLVideoElement: HVE, Event: Ev,
    console: { error: () => {}, warn: () => {}, log: () => {} },
    __techo5TapLog: (m) => logs.push(String(m)),
    Date, Math, Number, String, Array, Object, RegExp, WeakMap, WeakSet, Promise, Buffer,
    Uint8Array, ArrayBuffer, DataView, isNaN, isFinite, parseFloat, parseInt,
    setInterval: () => 1, clearInterval: () => {},
    setTimeout: (fn, ms) => { if (!ms) timers.push(fn); else later.push({ fn, ms }); return 1; }, clearTimeout: () => {},
  };
  sandbox.window = sandbox;
  sandbox.top = sandbox;
  vm.runInNewContext(pageScript, sandbox);
  const env = {
    sandbox, sent, logs, videoEl,
    frame() { const due = rafs.splice(0); for (const f of due) f(); },
    docFire(type, target) { for (const f of (docLs[type] || []).slice()) f({ type, target: target || videoEl }); env.timers(); },
    hw(on) { lastWS.onmessage({ data: new Uint8Array([on ? 0x10 : 0x11]).buffer }); },
    send(bytes) { lastWS.onmessage({ data: new Uint8Array(bytes).buffer }); },
    // later runs the delayed timers due within upTo ms (each once), oldest first.
    later(upTo) { const due = later.filter((t) => t.ms <= upTo); for (const t of due) later.splice(later.indexOf(t), 1); for (const t of due) t.fn(); env.timers(); },
    closeSocket() { lastWS.readyState = 3; lastWS.onclose({ code: 1006 }); },
    // tick finishes the oldest running update and runs what that queued.
    tick() { const sb = pending.shift(); assert.ok(sb, "no update running"); sb.finish(); env.timers(); },
    timers() { while (timers.length) timers.shift()(); },
    settle() { let n = 0; while (pending.length) { env.tick(); assert.ok(++n < 100, "updates never end"); } env.timers(); },
  };
  return env;
}
// The page's side: appends only when the buffer says it is not updating, as YouTube does.
function page(env) {
  const ms = new env.sandbox.MediaSource();
  const sb = ms.addSourceBuffer('video/mp4; codecs="avc1.4d401e"');
  const seen = [];
  sb.addEventListener("updateend", () => seen.push("updateend"));
  sb.addEventListener("abort", () => seen.push("abort"));
  return { ms, sb, seen, append(b) { assert.strictEqual(sb.updating, false, "page appended while updating"); sb.appendBuffer(new Uint8Array(b)); } };
}

const init = makeInit();
const seg = (i, opts = {}) => makeSeg(Object.assign({ tfdt: i * 450000, payload: "seg" + i }, opts));

// 1. Stand-ins on: segments ahead swapped out of the page's sight, new ones go in as stand-ins,
//    part of a box gives Chromium nothing; off: real segments back from the playhead, the held
//    part of a box goes first in the page's next append, which waits behind the own ops.
{
  const env = runEnv();
  const p = page(env);
  p.append(init); env.tick();
  p.append(seg(0)); env.tick();
  p.append(seg(1)); env.tick();
  assert.deepStrictEqual(p.sb.log.map((l) => l.bytes.length), [init.length, seg(0).length, seg(1).length], "real until on");
  assert.strictEqual(p.seen.length, 3);
  env.videoEl.currentTime = 1;

  env.hw(true);
  // Own ops: stand-in init, then segment 1 (starts 5.07 s, past the 1 s lead); segment 0 is at the playhead.
  assert.strictEqual(p.sb.updating, false, "own ops are not the page's update");
  env.settle();
  const own = p.sb.log.slice(3);
  assert.strictEqual(own.length, 2, "stand-in init + segment 1");
  assert.ok(boxTypes(own[0].bytes).join() === "ftyp,moov" && own[0].bytes.length === 752, "stand-in init");
  assert.strictEqual(own[0].bytes.readUInt32BE(272), 90000, "stand-in timescale");
  assert.strictEqual(own[0].bytes.readUInt32BE(172), 2, "stand-in tkhd track");
  assert.strictEqual(own[0].bytes.readUInt32BE(671), 2, "stand-in trex track");
  const f1 = stubFields(own[1].bytes);
  assert.deepStrictEqual([f1.trackId, f1.tfdt, f1.count, f1.dataOffset, f1.dur, f1.size, f1.flags, f1.cto, f1.trunVer],
    [2, 450000, 20, 416, 450000, 19, 0x02000000, 6000, 0]);
  assert.ok(f1.durs.every((d) => d === 22500), "a frame every quarter second");
  assert.ok(f1.ctos.every((c) => c === 6000), "every frame at the first sample's offset");
  assert.strictEqual(p.seen.length, 3, "own ops' events stopped");

  p.append(seg(2)); env.tick();
  const f2 = stubFields(p.sb.log[5].bytes);
  assert.strictEqual(f2.tfdt, 900000);
  assert.strictEqual(p.seen.length, 4, "the page's append still ends for it");

  const s3 = seg(3);
  const half = Math.floor(s3.length / 2);
  p.append(s3.subarray(0, half)); env.tick();
  assert.strictEqual(p.sb.log[6].bytes.length, 0, "part of a box: empty append");
  assert.strictEqual(p.seen.length, 5);

  if (process.env.STUB_DUMP) {
    fs.writeFileSync(process.env.STUB_DUMP, Buffer.concat([own[0].bytes, own[1].bytes, p.sb.log[5].bytes]));
  }

  env.hw(false);
  // Real init, segments 1 and 2 (0 was never swapped); the page's next append waits behind them.
  assert.strictEqual(p.sb.updating, false);
  p.append(s3.subarray(half));
  assert.strictEqual(p.sb.updating, true, "the page's queued append counts as its update");
  env.settle();
  const back = p.sb.log.slice(7).map((l) => l.bytes);
  assert.strictEqual(back.length, 4, "init, seg1, seg2, then the page's append");
  assert.ok(back[0].equals(init));
  assert.ok(back[1].equals(seg(1)));
  assert.ok(back[2].equals(seg(2)));
  assert.ok(back[3].equals(s3), "held half + rest = the whole real segment");
  assert.strictEqual(p.seen.length, 6, "one updateend for the page's one append");

  // Back to real: the page's appends go straight through again.
  p.append(seg(4)); env.tick();
  assert.ok(p.sb.log[p.sb.log.length - 1].bytes.equals(seg(4)));
}

// 2. timestampOffset set and endOfStream called while own ops run wait for them; videoWidth stays real.
{
  const env = runEnv();
  const p = page(env);
  p.append(init); env.tick();
  for (let i = 0; i < 4; i++) { p.append(seg(i)); env.tick(); }
  env.hw(true);
  assert.ok(p.sb._upd, "own op running");
  p.sb.timestampOffset = 7;
  assert.strictEqual(p.sb.timestampOffset, 7, "the page sees its own value");
  assert.strictEqual(p.sb._ts, 0, "not applied under a running update");
  p.ms.endOfStream();
  assert.deepStrictEqual(p.ms.calls, [], "endOfStream waits");
  env.settle();
  assert.strictEqual(p.sb._ts, 7, "applied after the own ops");
  assert.deepStrictEqual(p.ms.calls, ["endOfStream"]);

  env.videoEl._w = 16; env.videoEl._h = 16;
  assert.strictEqual(env.videoEl.videoWidth, 854);
  assert.strictEqual(env.videoEl.videoHeight, 480);
}

// 3. An abort during own ops: the queue goes, the page gets no events it did not ask for, and a
//    later put-back covers every kept segment.
{
  const env = runEnv();
  const p = page(env);
  p.append(init); env.tick();
  for (let i = 0; i < 4; i++) { p.append(seg(i)); env.tick(); }
  env.hw(true);
  p.sb.abort();
  env.settle();
  assert.deepStrictEqual(p.seen.slice(5), [], "no abort/updateend for an own op");
  assert.strictEqual(p.sb.updating, false);
  const before = p.sb.log.length;
  env.hw(false);
  env.settle();
  const appended = p.sb.log.slice(before).filter((l) => l.op === "append").length;
  assert.ok(appended >= 4, "put back init + segments: " + appended);
}

// 4. The socket closing puts the real video back.
{
  const env = runEnv();
  const p = page(env);
  p.append(init); env.tick();
  for (let i = 0; i < 3; i++) { p.append(seg(i)); env.tick(); }
  env.hw(true);
  env.settle();
  p.append(seg(3)); env.tick();
  assert.ok(isStub(p.sb.log[p.sb.log.length - 1].bytes), "stand-in while on");
  const n = p.sb.log.length;
  env.closeSocket();
  env.settle();
  const back = p.sb.log.slice(n).map((l) => l.bytes);
  assert.ok(back[0].equals(init), "real init first");
  assert.ok(back.some((b) => b.equals(seg(3))), "segment 3 back");
  p.append(seg(4)); env.tick();
  assert.ok(p.sb.log[p.sb.log.length - 1].bytes.equals(seg(4)), "real again");
}

// 5. A quality change inside an append while stubbing: everything after it reaches Chromium real,
//    after the put-back (whose last op is a real init), and the half segment left over follows whole.
{
  const env = runEnv();
  const p = page(env);
  p.append(init); env.tick();
  for (let i = 0; i < 3; i++) { p.append(seg(i)); env.tick(); }
  env.videoEl.currentTime = 1;
  env.hw(true);
  env.settle();
  const init2 = makeInit({ width: 1280, height: 720 });
  const s3 = seg(3), s4 = seg(4);
  const half = Math.floor(s4.length / 2);
  const n = p.sb.log.length;
  p.append(Buffer.concat([init2, s3, s4.subarray(0, half)]));
  env.settle();
  p.append(s4.subarray(half)); env.tick();
  const after = p.sb.log.slice(n).map((l) => l.bytes);
  const all = Buffer.concat(after);
  assert.ok(all.indexOf(Buffer.concat([init2, s3, s4])) >= 0, "init2 + seg3 + seg4 reach Chromium real and whole");
  for (const b of after) assert.ok(!isStub(b), "no stand-in after the change");
  assert.ok(!after.some((b) => b.length === 752), "no stand-in init after the change");
  assert.strictEqual(p.seen.length, 4 + 1 + 1, "one updateend per page append");
}

// 6. A segment that can not be kept while stubbing: stand-ins end, real init then the segment.
{
  const env = runEnv();
  const p = page(env);
  p.append(init); env.tick();
  for (let i = 0; i < 3; i++) { p.append(seg(i)); env.tick(); }
  env.hw(true);
  env.settle();
  p.append(seg(3)); env.tick();
  assert.ok(isStub(p.sb.log[p.sb.log.length - 1].bytes));
  const odd = seg(4, { noTfdt: true });
  p.append(odd); env.tick();
  assert.ok(p.sb.log[p.sb.log.length - 1].bytes.equals(Buffer.concat([init, odd])), "real init + segment");
  p.append(seg(5)); env.tick();
  assert.ok(p.sb.log[p.sb.log.length - 1].bytes.equals(seg(5)), "real from then on");
  // The stand-in for segment 3 is still put back when the picture returns.
  env.hw(false);
  env.settle();
  assert.ok(p.sb.log.some((l) => l.bytes.equals(seg(3))), "segment 3 back");
}

// 7. An abort while the page's own append runs, stand-ins on: the page gets its abort and
//    updateend, the put-back waits for them, and nothing is left stuck.
{
  const env = runEnv();
  const p = page(env);
  p.append(init); env.tick();
  for (let i = 0; i < 3; i++) { p.append(seg(i)); env.tick(); }
  env.hw(true);
  env.settle();
  const seen0 = p.seen.length;
  p.append(seg(3)); // running natively
  p.sb.abort();
  env.timers();
  assert.deepStrictEqual(p.seen.slice(seen0), ["abort", "updateend"], "the page's abort events reach it");
  env.settle();
  assert.strictEqual(p.sb.updating, false);
  p.append(seg(4)); env.tick();
  assert.ok(p.sb.log[p.sb.log.length - 1].bytes.equals(seg(4)), "real after the reset");
  assert.strictEqual(p.seen[p.seen.length - 1], "updateend");
}

// 8. A page append queued behind an own op, then abort(): the page gets abort + updateend once
//    (made up for it: they pass the own ops' filter), the put-back completes, appends work after.
{
  const env = runEnv();
  const p = page(env);
  p.append(init); env.tick();
  for (let i = 0; i < 4; i++) { p.append(seg(i)); env.tick(); }
  env.hw(true);
  assert.ok(p.sb._upd, "own op running");
  const seen0 = p.seen.length;
  p.sb.appendBuffer(new Uint8Array(seg(4))); // the page thinks the buffer is free: queued
  assert.strictEqual(p.sb.updating, true);
  p.sb.abort();
  env.settle();
  assert.deepStrictEqual(p.seen.slice(seen0), ["abort", "updateend"], "abort + updateend once for the page");
  assert.strictEqual(p.sb.updating, false);
  p.append(seg(5)); env.settle();
  assert.ok(p.sb.log[p.sb.log.length - 1].bytes.equals(seg(5)), "real after the reset, after the put-back");
  assert.strictEqual(p.seen[p.seen.length - 1], "updateend");
}

// 9. A kept segment then one that can not be kept, in one append while stubbing: the real init
//    goes first, then both real.
{
  const env = runEnv();
  const p = page(env);
  p.append(init); env.tick();
  for (let i = 0; i < 3; i++) { p.append(seg(i)); env.tick(); }
  env.hw(true);
  env.settle();
  const odd = seg(4, { noTfdt: true });
  p.append(Buffer.concat([seg(3), odd])); env.tick();
  assert.ok(p.sb.log[p.sb.log.length - 1].bytes.equals(Buffer.concat([init, seg(3), odd])), "init, seg3, odd all real");
}

// 10. An own op refused (the stand-in init): stand-ins stop, Chromium gets the real init, and a
//     page append queued as stand-ins gets the stand-in init before it, then real after.
{
  const env = runEnv();
  const p = page(env);
  p.append(init); env.tick();
  for (let i = 0; i < 3; i++) { p.append(seg(i)); env.tick(); }
  env.videoEl.currentTime = 1;
  // Refuse the stand-in segment (the second own op), after the stand-in init went in.
  let ownSeen = 0;
  p.sb.refuse = (b) => isStub(b) && ++ownSeen === 1;
  env.hw(true);
  // The stand-in init is running; the page appends (queued, made as a stand-in).
  p.sb.appendBuffer(new Uint8Array(seg(3)));
  env.settle();
  const log = p.sb.log.slice(4).map((l) => l.bytes);
  // Every stand-in segment must follow a stand-in init with no real init between, and vice versa.
  let cur = "real";
  for (const b of log) {
    if (b.length === 752) cur = "stub";
    else if (b.indexOf(Buffer.from("ftypiso5")) === 4) cur = "real";
    else if (isStub(b)) assert.strictEqual(cur, "stub", "stand-in on the real init");
    else if (b.length > 0) assert.strictEqual(cur, "real", "real segment on the stand-in init");
  }
  assert.strictEqual(cur, "real", "ends on the real init");
  assert.ok(env.logs.some((m) => m.indexOf("stand-ins off after a refused op") >= 0), "recovery ran: " + env.logs.join(" | "));
  p.append(seg(4)); env.settle();
  assert.ok(p.sb.log[p.sb.log.length - 1].bytes.equals(seg(4)), "real afterwards");
}

// 11. Put-back order: the segment at the playhead and the next go back first, then the rest in
// time order, so the newest is still the last append.
{
  const env = runEnv();
  const p = page(env);
  p.append(init); env.tick();
  for (let i = 0; i < 6; i++) { p.append(seg(i)); env.tick(); }
  env.videoEl.currentTime = 1;
  env.hw(true);
  env.settle();
  env.videoEl.currentTime = 11; // inside segment 2 (10.07 to 15.07)
  const n = p.sb.log.length;
  env.hw(false);
  env.settle();
  const back = p.sb.log.slice(n).map((l) => l.bytes);
  const want = [init, seg(2), seg(3), seg(1), seg(4), seg(5)];
  assert.strictEqual(back.length, want.length, "init + 5 segments");
  want.forEach((w, i) => assert.ok(back[i].equals(w), "put-back op " + i));
}

// 11b. No reorder when the segment after the playhead pair does not start with a keyframe.
{
  const env = runEnv();
  const p = page(env);
  p.append(init); env.tick();
  for (let i = 0; i < 6; i++) { p.append(seg(i, i === 4 ? { key: false } : {})); env.tick(); }
  env.videoEl.currentTime = 1;
  env.hw(true);
  env.settle();
  env.videoEl.currentTime = 11;
  const n = p.sb.log.length;
  env.hw(false);
  env.settle();
  const back = p.sb.log.slice(n).map((l) => l.bytes);
  const want = [init, seg(1), seg(2), seg(3), seg(4, { key: false }), seg(5)];
  assert.strictEqual(back.length, want.length);
  want.forEach((w, i) => assert.ok(back[i].equals(w), "time-order put-back op " + i));
}

// 12. Stand-in durations split evenly: they differ by at most one tick and add up exactly.
{
  const env = runEnv();
  const p = page(env);
  p.append(init); env.tick();
  p.append(seg(0)); env.tick();
  env.videoEl.currentTime = 0;
  env.hw(true);
  env.settle();
  p.append(seg(1, { n: 1, dur: 450001 })); env.tick();
  const f = stubFields(p.sb.log[p.sb.log.length - 1].bytes);
  assert.strictEqual(f.count, 21);
  assert.strictEqual(f.dur, 450001, "durations add up");
  assert.ok(Math.max(...f.durs) - Math.min(...f.durs) <= 1, "even split");
}

// 13. TECHO5's controls: play, pause and seek act on the video.
{
  const env = runEnv();
  const p = page(env);
  p.append(init); env.tick();
  for (let i = 0; i < 4; i++) { p.append(seg(i)); env.tick(); }
  env.videoEl.currentTime = 1;
  env.hw(true);
  env.settle();
  const v = env.videoEl;
  let plays = 0, pauses = 0, seeks = 0;
  v.paused = false;
  v.play = () => { plays++; v.paused = false; return Promise.resolve(); };
  v.pause = () => { pauses++; v.paused = true; };
  let at = 1;
  Object.defineProperty(v, "currentTime", { configurable: true, get() { return at; }, set(x) { at = x; seeks++; } });
  env.send([0x13]);
  assert.strictEqual(pauses, 1, "pause");
  env.send([0x12]);
  assert.strictEqual(plays, 1, "play");
  const sk = Buffer.alloc(9); sk[0] = 0x14; sk.writeDoubleBE(12500, 1);
  env.send([...sk]);
  assert.strictEqual(at, 12.5, "seek to 12.5 s");
}

// A seek drops what Chromium holds from the new place on (kept stretches the seek went past and the
// rest of the one it landed in), so YouTube appends it again through the tap; nothing ahead, nothing goes.
{
  const env = runEnv();
  const p = page(env);
  p.append(init); env.tick();
  for (let i = 0; i < 4; i++) { p.append(seg(i)); env.tick(); }
  p.sb._buf = [[0, 20], [30, 40.5]];
  env.videoEl.currentTime = 7;
  const before = p.sb.log.length;
  env.docFire("seeking");
  env.settle();
  const ops = p.sb.log.slice(before);
  assert.strictEqual(ops.length, 1, "one remove");
  assert.deepStrictEqual([ops[0].op, ops[0].s, ops[0].e], ["remove", 7, Infinity], "from the new place to the end");
  p.ms.duration = 600;
  p.sb._buf = [[0, 20]];
  const nd = p.sb.log.length;
  env.docFire("seeking");
  env.settle();
  assert.deepStrictEqual([p.sb.log[nd].op, p.sb.log[nd].s, p.sb.log[nd].e], ["remove", 7, Infinity], "again to the end");
  delete p.ms.duration;
  assert.ok(env.logs.some((l) => l.includes("seek: refetch from 7.00 (held to 40.50)")), "logged");
  assert.strictEqual(p.seen.length, 5, "the own remove's events stay off the page");

  p.sb._buf = [[0, 7]];
  env.videoEl.currentTime = 7;
  const n = p.sb.log.length;
  env.docFire("seeking");
  env.settle();
  assert.strictEqual(p.sb.log.length, n, "nothing held ahead: no remove");

  // An ended MediaSource: no refetch, nothing dropped or logged.
  p.ms.readyState = "ended";
  p.sb._buf = [[0, 20]];
  const logsBefore = env.logs.length;
  env.docFire("seeking");
  env.settle();
  assert.strictEqual(p.sb.log.length, n, "ended: no remove");
  assert.ok(!env.logs.slice(logsBefore).some((l) => l.includes("refetch")), "ended: not logged");
}

// A seek while the page's own append runs: the remove waits for it, then runs, and the page's
// next append completes.
{
  const env = runEnv();
  const p = page(env);
  p.append(init); env.tick();
  p.append(seg(0)); env.tick();
  p.sb._buf = [[0, 10]];
  env.videoEl.currentTime = 2;
  p.append(seg(1)); // in flight
  env.docFire("seeking");
  env.tick(); // the page's append ends
  env.settle();
  const ops = p.sb.log.map((l) => l.op);
  assert.strictEqual(ops[ops.length - 1], "remove", "the remove ran after the page's append: " + ops.join());
  assert.ok(env.logs.some((l) => l.includes("seek: refetch from 2.00 (held to 10.00)")), "logged");
  p.append(seg(2));
  env.settle();
  assert.strictEqual(p.sb.updating, false, "the page's next append completed");
  assert.strictEqual(p.sb.log[p.sb.log.length - 1].op, "append");
}

// Nothing held ahead yet, but the page's append is running: it may land past the new place, so the
// remove still goes, after it.
{
  const env = runEnv();
  const p = page(env);
  p.append(init); env.tick();
  p.sb._buf = [[0, 1]];
  env.videoEl.currentTime = 2;
  p.append(seg(0)); // in flight
  env.docFire("seeking");
  env.tick();
  env.settle();
  const last = p.sb.log[p.sb.log.length - 1];
  assert.deepStrictEqual([last.op, last.s, last.e], ["remove", 2, Infinity], "removed after the pending append");
  assert.ok(env.logs.some((l) => l.includes("(an append pending)")), "logged");
}

// The hand-back to the browser changes a faint corner dot every frame for a second, then stops.
{
  const env = runEnv();
  const p = page(env);
  p.append(init); env.tick();
  env.hw(true);
  env.settle();
  const body = env.sandbox.document.body;
  assert.strictEqual(body.children.length, 0, "no dot while the hardware shows");
  env.hw(false);
  env.settle();
  env.frame();
  assert.strictEqual(body.children.length, 1, "the dot");
  const dot = body.children[0];
  env.frame();
  const c1 = dot.style.backgroundColor;
  env.frame();
  const c2 = dot.style.backgroundColor;
  assert.ok(c1 && c2 && c1 !== c2, "changes every frame: " + c1 + " " + c2);
  const realNow = Date.now;
  env.sandbox.Date.now = () => realNow() + 2000;
  try {
    env.frame(); env.frame();
    const c3 = dot.style.backgroundColor;
    env.frame();
    assert.strictEqual(dot.style.backgroundColor, c3, "stopped after a second");
  } finally { env.sandbox.Date.now = realNow; }
  env.hw(false);
  env.settle();
  assert.strictEqual(body.children.length, 1, "one dot, reused");
}

// Nothing held ahead, but the real video goes back (own appends) after the hardware picture: the
// remove still goes, after them.
{
  const env = runEnv();
  const p = page(env);
  p.append(init); env.tick();
  for (let i = 0; i < 3; i++) { p.append(seg(i)); env.tick(); }
  env.videoEl.currentTime = 1;
  env.hw(true);
  env.settle();
  p.sb._buf = [[0, 1]];
  env.videoEl.currentTime = 2;
  env.hw(false);
  env.timers(); // the put-back starts: own appends
  assert.ok(p.sb._upd, "an own append runs (hidden from the page)");
  env.docFire("seeking");
  env.settle();
  const last = p.sb.log[p.sb.log.length - 1];
  assert.deepStrictEqual([last.op, last.s, last.e], ["remove", 2, Infinity], "removed after the put-back");
}

// The page's abort while the own remove runs (Chromium refuses it then): the page gets no throw, and
// the abort reaches Chromium once the remove ends, before the page's next append; with and without
// a page append queued behind the remove.
for (const queued of [false, true]) {
  const env = runEnv();
  const p = page(env);
  p.append(init); env.tick();
  p.append(seg(0)); env.tick();
  p.sb._buf = [[0, 10]];
  env.videoEl.currentTime = 2;
  env.docFire("seeking");
  assert.strictEqual(p.sb.log[p.sb.log.length - 1].op, "remove", "the remove runs");
  if (queued) p.sb.appendBuffer(new Uint8Array(seg(1)));
  const seenBefore = p.seen.length;
  const abortsBefore = p.sb.aborts || 0;
  p.sb.abort(); // no throw
  assert.strictEqual(p.sb.aborts || 0, abortsBefore, "not passed on during the remove");
  env.settle();
  assert.strictEqual(p.sb.aborts, abortsBefore + 1, "passed on once the remove ended");
  if (queued) assert.deepStrictEqual(p.seen.slice(seenBefore), ["abort", "updateend"], "the queued append's abort and updateend");
  p.append(seg(2));
  env.settle();
  assert.strictEqual(p.sb.updating, false, "the page appends again");
}

console.log("OK");
`
	cmd := exec.Command(node, "-e", harness)
	cmd.Stdin = strings.NewReader(script)
	cmd.Env = append(os.Environ(), "STUB_DUMP="+os.Getenv("STUB_DUMP"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node stand-in test failed: %v\n%s", err, out)
	}
	if strings.TrimSpace(string(out)) != "OK" {
		t.Fatalf("unexpected node output: %q", string(out))
	}
}

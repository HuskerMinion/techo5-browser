package session

import (
	"os/exec"
	"strings"
	"testing"
)

// TestPagePinVideoJS runs the page script's video pin (PinVideo) against a mock video whose box is
// its inline width and height when set, else what the page's own layout gives it.
func TestPagePinVideoJS(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	c := drmCfg()
	c.PinVideo = true
	script := PageScript(c)

	harness := `
const vm = require("vm");
const assert = require("assert");
const fs = require("fs");
const pageScript = fs.readFileSync(0, "utf8");

class Style {
  constructor() { this.d = new Map(); this.onchange = null; }
  setProperty(p, v, prio) { this.d.set(p, [String(v), prio || ""]); if (this.onchange) this.onchange("style"); }
  removeProperty(p) { this.d.delete(p); if (this.onchange) this.onchange("style"); }
  getPropertyValue(p) { const e = this.d.get(p); return e ? e[0] : ""; }
  getPropertyPriority(p) { const e = this.d.get(p); return e ? e[1] : ""; }
  get cssText() { return [...this.d].map(([p, [v, i]]) => p + ": " + v + (i ? " !" + i : "") + ";").join(" "); }
  get left() { return this.getPropertyValue("left"); }
  get top() { return this.getPropertyValue("top"); }
}
const observers = [];
class MO {
  constructor(cb) { this.cb = cb; this.recs = []; observers.push(this); }
  observe(el) { this.el = el; el._mo = this; }
}
const flush = () => {
  for (let n = 0; n < 50; n++) {
    const busy = observers.filter((o) => o.recs.length);
    if (!busy.length) return;
    for (const o of busy) { const r = o.recs; o.recs = []; o.cb(r); }
  }
  throw new Error("mutation loop");
};
class HVE {}
const listeners = {};
const docListeners = {};
const v = Object.create(HVE.prototype);
v.style = new Style();
v.style.onchange = (a) => { if (v._mo) v._mo.recs.push({ attributeName: a }); };
Object.assign(v, {
  videoWidth: 854, videoHeight: 480, isConnected: true, natural: { w: 853, h: 480 },
  addEventListener(ev, fn) { (listeners[ev] = listeners[ev] || []).push(fn); },
  getBoundingClientRect() {
    const w = parseFloat(this.style.getPropertyValue("width")) || this.natural.w;
    const h = parseFloat(this.style.getPropertyValue("height")) || this.natural.h;
    return { width: w, height: h, left: 0, top: 0 };
  },
  setClass() { this.natural = { w: 1280, h: 720 }; if (this._mo) this._mo.recs.push({ attributeName: "class" }); },
});
const sandbox = {
  navigator: {}, location: { hostname: "example.org", pathname: "/" },
  document: {
    addEventListener(ev, fn) { (docListeners[ev] = docListeners[ev] || []).push(fn); },
    querySelectorAll(sel) { return sel === "video" ? [v] : []; },
    querySelector() { return null; },
  },
  addEventListener() {}, HTMLVideoElement: HVE, MutationObserver: MO,
  console: { error() {}, warn() {}, log() {} },
  Math, Number, String, Array, Object, RegExp, WeakMap, WeakSet, Map, Set, Promise, isNaN, parseFloat, parseInt,
  setTimeout: () => 1, clearTimeout: () => {}, setInterval: () => 1, clearInterval: () => {},
};
sandbox.window = sandbox;
sandbox.top = sandbox;
vm.runInNewContext(pageScript, sandbox);
const fire = (ev) => { for (const fn of docListeners[ev] || []) fn({ target: v }); flush(); };

// 853 px drawn for an 854 px video: pinned to 854 x 480.
fire("loadedmetadata");
assert.strictEqual(v.getBoundingClientRect().width, 854, "pinned to its own width");
assert.strictEqual(v.style.getPropertyPriority("width"), "important");

// The page's layout makes it 1280 wide (a class): the pin comes off and stays off.
v.setClass(); flush();
assert.strictEqual(v.style.getPropertyValue("width"), "", "pin removed");
assert.strictEqual(v.getBoundingClientRect().width, 1280, "the page's own size");

// Back near the video's size with the page's own inline width: pinned again, and unpinning gives
// the page's value back.
v.natural = { w: 853, h: 480 };
v.style.setProperty("width", "853px"); flush();
assert.strictEqual(v.style.getPropertyValue("width"), "854px", "pinned again");
v.natural = { w: 1280, h: 720 };
for (const fn of docListeners["fullscreenchange"] || []) fn({});
flush();
assert.strictEqual(v.style.getPropertyValue("width"), "853px", "the page's own inline width is back");
assert.strictEqual(v.style.getPropertyPriority("width"), "");
// The page writes the pinned value itself (no !important): unpinning keeps the page's write.
v.natural = { w: 853, h: 480 };
v.style.setProperty("width", "853px"); flush();
assert.strictEqual(v.style.getPropertyPriority("width"), "important", "pinned");
v.style.setProperty("width", "854px"); flush();
assert.strictEqual(v.style.getPropertyValue("width"), "854px");
v.natural = { w: 1280, h: 720 };
for (const fn of docListeners["fullscreenchange"] || []) fn({});
flush();
assert.strictEqual(v.style.getPropertyValue("width"), "854px", "the page's own 854px stays");
assert.strictEqual(v.style.getPropertyPriority("width"), "", "as the page wrote it");
console.log("OK");
`
	cmd := exec.Command(node, "-e", harness)
	cmd.Stdin = strings.NewReader(script)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node pin test failed: %v\n%s", err, out)
	}
	if strings.TrimSpace(string(out)) != "OK" {
		t.Fatalf("unexpected node output: %q", string(out))
	}
}

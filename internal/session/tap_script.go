package session

// pageTapScript is appended inside PageScript's IIFE. When tapURL is non-empty on a YouTube host,
// it wraps MediaSource/ManagedMediaSource addSourceBuffer and SourceBuffer appendBuffer/abort/
// remove/timestampOffset for video/mp4 avc1 buffers, frames complete top-level ISO-BMFF boxes
// (ftyp+moov init, then complete moof+mdat pairs), drops overlapping re-appends, signals resets on
// seek/abort/backward jump/avcC change/backpressure, and streams binary frames to the add-on over
// a loopback WebSocket.
//
// Wire format (binary WebSocket frames, page -> add-on):
//   - 0x01 + uint16BE(width) + uint16BE(height) + uint32BE(timescale) + raw ftyp+moov bytes
//   - 0x02 + raw moof+mdat bytes
//   - 0x03 + ASCII reason bytes (stream reset)
//   - 0x04 (video paused; cancels any pending re-show)
const pageTapScript = `
  const isYouTubeHost = (host) => {
    const h = String(host || "").toLowerCase();
    return h === "youtube.com" || h.endsWith(".youtube.com") || h === "youtu.be" || h.endsWith(".youtu.be");
  };
  let isTopFrame = false;
  try { isTopFrame = window === window.top; } catch (_) { isTopFrame = false; }
  if (tapURL && isTopFrame && typeof location !== "undefined" && isYouTubeHost(location.hostname) && window.SourceBuffer) {
    const TAG_INIT = 1;
    const TAG_SEG = 2;
    const TAG_RESET = 3;
    const TAG_PAUSE = 4;
    const TAG_PLAY = 5;
    const TAG_CLOCK = 6;
    const MAX_BOX_BYTES = 16 * 1024 * 1024;
    const MAX_BUFFERED = 2 * 1024 * 1024;
    const RESUME_BUFFERED = 512 * 1024;
    const MAX_PREOPEN_BYTES = 4 * 1024 * 1024;
    const BACKWARD_JUMP_SEC = 10;
    const EMPTY = new Uint8Array(0);

    const logQueue = [];
    let flushTimer = null;
    const flushLogs = () => {
      if (typeof window.__techo5TapLog !== "function") return;
      while (logQueue.length > 0) {
        try { window.__techo5TapLog(logQueue.shift()); } catch (_) { break; }
      }
      if (flushTimer) { clearInterval(flushTimer); flushTimer = null; }
    };
    const reportLog = (msg) => {
      const s = String(msg);
      try { console.error("[techo5-tap] " + s); } catch (_) {}
      if (typeof window.__techo5TapLog === "function") {
        flushLogs();
        try { window.__techo5TapLog(s); } catch (_) {}
      } else if (logQueue.length < 16) {
        logQueue.push(s);
        if (!flushTimer && typeof setInterval === "function") {
          let tries = 0;
          flushTimer = setInterval(() => {
            flushLogs();
            if (++tries >= 20 && flushTimer) { clearInterval(flushTimer); flushTimer = null; }
          }, 500);
        }
      }
    };

    const readU16 = (u, o) => (u[o] << 8) | u[o + 1];
    const readU32 = (u, o) => ((u[o] << 24) | (u[o + 1] << 16) | (u[o + 2] << 8) | u[o + 3]) >>> 0;
    const readU64 = (u, o) => readU32(u, o) * 4294967296 + readU32(u, o + 4);
    const readType = (u, o) => String.fromCharCode(u[o], u[o + 1], u[o + 2], u[o + 3]);

    const concat2 = (a, b) => {
      if (!a || a.byteLength === 0) return b;
      if (!b || b.byteLength === 0) return a;
      const out = new Uint8Array(a.byteLength + b.byteLength);
      out.set(a, 0);
      out.set(b, a.byteLength);
      return out;
    };

    const bytesEqual = (a, b) => {
      if (!a && !b) return true;
      if (!a || !b || a.byteLength !== b.byteLength) return false;
      for (let i = 0; i < a.byteLength; i++) {
        if (a[i] !== b[i]) return false;
      }
      return true;
    };

    const iterBoxes = (u, start, end, fn) => {
      let pos = start;
      while (pos + 8 <= end) {
        let size = readU32(u, pos);
        const type = readType(u, pos + 4);
        let hdr = 8;
        if (size === 1) {
          if (pos + 16 > end) break;
          size = readU64(u, pos + 8);
          hdr = 16;
        } else if (size === 0) {
          size = end - pos;
        }
        if (size < hdr || pos + size > end) break;
        fn(type, pos, pos + hdr, pos + size);
        pos += size;
      }
    };

    // Parse timescale (mdhd), coded dimensions (avc1/avc3 or tkhd), and avcC bytes from moov.
    const parseMoov = (moov) => {
      let fallback = null;
      let chosen = null;
      iterBoxes(moov, 8, moov.byteLength, (type, _s, body, end) => {
        if (type !== "trak" || chosen) return;
        let timescale = 0, tkhdW = 0, tkhdH = 0, avcW = 0, avcH = 0, avcC = null, isAvc = false, trackId = 0;
        iterBoxes(moov, body, end, (t2, _s2, b2, e2) => {
          if (t2 === "tkhd" && b2 + 4 <= e2) {
            const ver = moov[b2];
            const idOff = ver === 1 ? b2 + 20 : b2 + 12;
            if (idOff + 4 <= e2) trackId = readU32(moov, idOff);
            const wOff = ver === 1 ? b2 + 88 : b2 + 76;
            if (wOff + 8 <= e2) {
              tkhdW = readU16(moov, wOff);
              tkhdH = readU16(moov, wOff + 4);
            }
          } else if (t2 === "mdia") {
            iterBoxes(moov, b2, e2, (t3, _s3, b3, e3) => {
              if (t3 === "mdhd" && b3 + 4 <= e3) {
                const ver = moov[b3];
                const tsOff = ver === 1 ? b3 + 20 : b3 + 12;
                if (tsOff + 4 <= e3) timescale = readU32(moov, tsOff);
              } else if (t3 === "minf") {
                iterBoxes(moov, b3, e3, (t4, _s4, b4, e4) => {
                  if (t4 !== "stbl") return;
                  iterBoxes(moov, b4, e4, (t5, _s5, b5, e5) => {
                    if (t5 !== "stsd" || b5 + 8 > e5) return;
                    iterBoxes(moov, b5 + 8, e5, (et, eStart, _eb, eEnd) => {
                      if (et !== "avc1" && et !== "avc3") return;
                      isAvc = true;
                      if (eStart + 36 <= eEnd) {
                        avcW = readU16(moov, eStart + 32);
                        avcH = readU16(moov, eStart + 34);
                      }
                      if (eStart + 86 < eEnd) {
                        iterBoxes(moov, eStart + 86, eEnd, (ct, _cs, cb, ce) => {
                          if (ct === "avcC") avcC = moov.slice(cb, ce);
                        });
                      }
                    });
                  });
                });
              }
            });
          }
        });
        const info = { timescale, width: avcW || tkhdW, height: avcH || tkhdH, avcC, trackId, trexDur: 0 };
        if (isAvc || avcC) chosen = info;
        else if (!fallback) fallback = info;
      });
      const out = chosen || fallback || { timescale: 0, width: 0, height: 0, avcC: null, trackId: 0, trexDur: 0 };
      // The track's default sample duration (mvex/trex), for fragments that give none of their own.
      iterBoxes(moov, 8, moov.byteLength, (type, _s, body, end) => {
        if (type !== "mvex") return;
        iterBoxes(moov, body, end, (t2, _s2, b2, e2) => {
          if (t2 === "trex" && b2 + 16 <= e2 && readU32(moov, b2 + 4) === out.trackId) {
            out.trexDur = readU32(moov, b2 + 12);
          }
        });
      });
      return out;
    };

    // Parse tfdt (baseMediaDecodeTime), the first sample's keyframe flag and composition offset,
    // and the fragment's duration (every sample's, from trun, tfhd or the track's trex default)
    // from moof. duration is 0 when it can not be known.
    const parseMoof = (moof, trexDur) => {
      let hasTfdt = false, tfdt = 0;
      let hasFirstFlags = false, firstFlags = 0;
      let hasDefaultFlags = false, defaultFlags = 0;
      let duration = 0, durOK = true, firstCto = 0, samples = 0;
      iterBoxes(moof, 8, moof.byteLength, (type, _s, body, end) => {
        if (type !== "traf") return;
        let defDur = trexDur || 0;
        iterBoxes(moof, body, end, (t2, _s2, b2, e2) => {
          if (t2 === "tfhd" && b2 + 8 <= e2) {
            const flags = (moof[b2 + 1] << 16) | (moof[b2 + 2] << 8) | moof[b2 + 3];
            let p = b2 + 8;
            if (flags & 0x000001) p += 8;
            if (flags & 0x000002) p += 4;
            if (flags & 0x000008) {
              if (p + 4 <= e2) defDur = readU32(moof, p);
              p += 4;
            }
            if (flags & 0x000010) p += 4;
            if (!hasDefaultFlags && (flags & 0x000020) && p + 4 <= e2) {
              defaultFlags = readU32(moof, p);
              hasDefaultFlags = true;
            }
          } else if (t2 === "tfdt" && b2 + 4 <= e2) {
            const ver = moof[b2];
            if (ver === 1 && b2 + 12 <= e2) {
              tfdt = readU64(moof, b2 + 4);
              hasTfdt = true;
            } else if (ver === 0 && b2 + 8 <= e2) {
              tfdt = readU32(moof, b2 + 4);
              hasTfdt = true;
            }
          } else if (t2 === "trun" && b2 + 8 <= e2) {
            const ver = moof[b2];
            const flags = (moof[b2 + 1] << 16) | (moof[b2 + 2] << 8) | moof[b2 + 3];
            const count = readU32(moof, b2 + 4);
            let p = b2 + 8;
            if (flags & 0x000001) p += 4;
            let first = null;
            if (flags & 0x000004) {
              if (p + 4 <= e2) first = readU32(moof, p);
              p += 4;
            }
            const per = ((flags & 0x000100) ? 4 : 0) + ((flags & 0x000200) ? 4 : 0) +
              ((flags & 0x000400) ? 4 : 0) + ((flags & 0x000800) ? 4 : 0);
            if (count > 100000 || p + per * count > e2) {
              durOK = false;
              if (samples === 0 && !hasFirstFlags && first !== null) { firstFlags = first; hasFirstFlags = true; }
              samples += count;
              return;
            }
            if (!(flags & 0x000100) && !defDur && count > 0) durOK = false;
            for (let i = 0; i < count; i++) {
              let q = p + per * i;
              let d = defDur;
              if (flags & 0x000100) { d = readU32(moof, q); q += 4; }
              if (flags & 0x000200) q += 4;
              let sf = null;
              if (flags & 0x000400) { sf = readU32(moof, q); q += 4; }
              if (samples === 0 && i === 0) {
                if (flags & 0x000800) {
                  let c = readU32(moof, q);
                  if (ver === 1 && c > 0x7fffffff) c -= 4294967296;
                  firstCto = c;
                }
                if (!hasFirstFlags) {
                  if (first !== null) { firstFlags = first; hasFirstFlags = true; }
                  else if (sf !== null) { firstFlags = sf; hasFirstFlags = true; }
                }
              }
              duration += d;
            }
            if (count === 0 && samples === 0 && !hasFirstFlags && first !== null) { firstFlags = first; hasFirstFlags = true; }
            samples += count;
          }
        });
      });
      const isKeyframe = hasFirstFlags
        ? (firstFlags & 0x00010000) === 0
        : hasDefaultFlags
          ? (defaultFlags & 0x00010000) === 0
          : true;
      return { hasTfdt, tfdt, isKeyframe, duration: durOK ? duration : 0, firstCto, samples };
    };

    const encodeInit = (bytes, width, height, timescale) => {
      const out = new Uint8Array(9 + bytes.byteLength);
      const dv = new DataView(out.buffer);
      out[0] = TAG_INIT;
      dv.setUint16(1, (width || 0) & 0xffff, false);
      dv.setUint16(3, (height || 0) & 0xffff, false);
      dv.setUint32(5, (timescale || 0) >>> 0, false);
      out.set(bytes, 9);
      return out;
    };

    const encodeSeg = (bytes) => {
      const out = new Uint8Array(1 + bytes.byteLength);
      out[0] = TAG_SEG;
      out.set(bytes, 1);
      return out;
    };

    const encodeReset = (reason) => {
      const s = String(reason || "");
      const out = new Uint8Array(1 + s.length);
      out[0] = TAG_RESET;
      for (let i = 0; i < s.length; i++) out[1 + i] = s.charCodeAt(i) & 0x7f;
      return out;
    };

    let ws = null;
    let wsEverOpened = false;
    let cspBlocked = false;
    let overflowed = false;
    let nextConnectAt = 0;
    let preopenQueue = [];
    let preopenBytes = 0;
    let activeState = null;

    if (typeof document !== "undefined" && typeof document.addEventListener === "function") {
      document.addEventListener("securitypolicyviolation", (e) => {
        const uri = String((e && e.blockedURI) || "");
        const dir = String((e && e.violatedDirective) || "");
        // Only the tap's own socket, and only before it has ever opened: another blocked connection of the
        // page's must not turn the tap off.
        if (!wsEverOpened && e.disposition !== "report" && (uri.indexOf("127.0.0.1") !== -1 || uri.indexOf("ws:") === 0)) {
          cspBlocked = true;
          reportLog("CSP blocked loopback WebSocket: directive=" + dir + " blockedURI=" + uri.split("?")[0]);
        }
      });
    }

    const ensureWS = () => {
      if (cspBlocked) return false;
      if (ws && (ws.readyState === 0 || ws.readyState === 1)) return true;
      if (Date.now() < nextConnectAt) return false;
      let sock;
      try {
        sock = new WebSocket(tapURL);
      } catch (err) {
        if (err && err.name === "SecurityError") cspBlocked = true;
        reportLog("WebSocket constructor failed (possible CSP): " + (err && err.name ? err.name + ": " + err.message : err));
        nextConnectAt = Date.now() + 5000;
        return false;
      }
      sock.binaryType = "arraybuffer";
      let opened = false;
      ws = sock;
      // A socket Chromium holds unopened (a permission check, a stuck listener) would otherwise
      // block every later attempt: give it up after 5 seconds so the next append retries.
      // Its handlers are detached and its cleanup done here, so a late onclose can never touch
      // the state of the socket that replaces it.
      setTimeout(() => {
        if (ws === sock && !opened) {
          sock.onopen = null;
          sock.onerror = null;
          sock.onclose = null;
          sock.onmessage = null;
          try { sock.close(); } catch (_) {}
          ws = null;
          preopenQueue = [];
          preopenBytes = 0;
          overflowed = false;
          if (activeState) {
            activeState.initSent = false;
            activeState.lastTfdtSec = null;
            activeState.needKeyframe = true;
          }
          reportLog("WebSocket not open after 5 s, retrying");
          nextConnectAt = Date.now() + 2000;
        }
      }, 5000);
      sock.onopen = () => {
        if (ws !== sock) return;
        opened = true;
        wsEverOpened = true;
        overflowed = false;
        const q = preopenQueue;
        preopenQueue = [];
        preopenBytes = 0;
        for (let i = 0; i < q.length; i++) {
          try { sock.send(q[i]); } catch (_) { break; }
        }
      };
      sock.onerror = () => {
        if (!opened && !wsEverOpened) {
          reportLog("WebSocket error before open (possible CSP or listener error)");
        }
      };
      sock.onmessage = (ev) => {
        if (ws !== sock) return;
        const d = ev && ev.data;
        if (!(d instanceof ArrayBuffer) || d.byteLength < 1) return;
        const tag = new Uint8Array(d)[0];
        if (d.byteLength === 1 && tag === TAG_HW_ON) setHW(true);
        else if (d.byteLength === 1 && tag === TAG_HW_OFF) setHW(false);
        else if (tag >= TAG_CMD_PLAY && tag <= TAG_CMD_SEEK) playerCommand(tag, d);
      };
      sock.onclose = (ev) => {
        if (ws === sock) {
          ws = null;
          setHW(false); // no add-on to say when the picture comes back: real video now
        }
        preopenQueue = [];
        preopenBytes = 0;
        overflowed = false;
        if (!opened && !wsEverOpened && !cspBlocked) {
          reportLog("WebSocket closed before open (code=" + (ev && ev.code) + ", possible CSP or listener error)");
        }
        nextConnectAt = Date.now() + 2000;
        if (activeState) {
          activeState.initSent = false;
          activeState.lastTfdtSec = null;
          activeState.needKeyframe = true;
        }
      };
      return true;
    };

    const sendFrame = (frame, isReset) => {
      if (!ensureWS() || !ws) return false;
      if (ws.readyState === 0) {
        if (isReset) {
          preopenQueue = [frame];
          preopenBytes = frame.byteLength;
          return true;
        }
        if (preopenBytes + frame.byteLength > MAX_PREOPEN_BYTES) {
          preopenQueue = [];
          preopenBytes = 0;
          return false;
        }
        preopenQueue.push(frame);
        preopenBytes += frame.byteLength;
        return true;
      }
      if (ws.readyState !== 1) return false;
      if (!isReset) {
        const queued = ws.bufferedAmount || 0;
        if (overflowed) {
          if (queued > RESUME_BUFFERED) return false;
          overflowed = false;
        }
        if (queued > MAX_BUFFERED) {
          overflowed = true;
          try { ws.send(encodeReset("backpressure")); } catch (_) {}
          return false;
        }
      }
      try {
        ws.send(frame);
        return true;
      } catch (_) {
        return false;
      }
    };

    const currentVideo = () => {
      if (typeof document === "undefined" || typeof document.querySelector !== "function") return null;
      return document.querySelector("video");
    };

    const isWatchLocation = () => {
      const p = String((location && location.pathname) || "");
      const h = String((location && location.hash) || "");
      if (p === "/watch" || p.indexOf("/watch/") === 0 || p.indexOf("/shorts/") === 0 || p.indexOf("/live/") === 0) return true;
      if (p === "/tv" || p.indexOf("/tv/") === 0) return /^#\/?watch(?:\b|[/?])/i.test(h);
      return false;
    };

    // ---- Stand-ins for Chromium while the hardware shows the picture (addon/tap_stub.go) ----
    // While echod shows the stream (the add-on says TAG_HW_ON), each video segment YouTube appends
    // reaches Chromium as a 16x16 black frame repeated four times a second over the segment's time, so
    // Chromium decodes next to nothing; sound, buffered ranges, readyState and currentTime stay Chromium's own. The real
    // segments are kept here, and when the browser shows the video again (TAG_HW_OFF, the socket
    // gone, or one of the page's own resets) they go back in from the playhead on, with no seek: the
    // sound never stops, and Chromium's picture comes back at YouTube's next keyframe. The appends
    // and removes this script makes itself run out of the page's sight: their events are stopped,
    // and the page's own calls made meanwhile wait behind them.
    const TAG_HW_ON = 0x10;
    const TAG_HW_OFF = 0x11;
    // hwShown is the add-on saying echod shows the stream (TAG_HW_ON): also one the add-on opened from
    // what it kept after a seek into YouTube's buffer, which this page never sent an init for, so
    // its resets (a seek, leaving the video) go out for it too (hwTapped).
    let hwShown = false;
    const hwTapped = (st) => st.initSent || (hwShown && st === activeState);
    // TECHO5's controls over the hardware picture (addon/tap_controls.go): play, pause, and seek
    // (+ float64BE stream ms).
    const TAG_CMD_PLAY = 0x12;
    const TAG_CMD_PAUSE = 0x13;
    const TAG_CMD_SEEK = 0x14;
    const STUB_STEP_SEC = 0.25;           // a stand-in frame every quarter second (see makeStubSeg)
    const STUB_MAX_FRAMES = 256;          // at most this many frames in one stand-in
    const STUB_LEAD_SEC = 1;              // stand in only from this far past the playhead (Chromium reads a little ahead)
    const KEEP_BEHIND_SEC = 30;           // real segments kept behind the playhead, for a step back
    const CACHE_MAX = 32 * 1024 * 1024;   // real segments kept; past it new segments reach Chromium real
    const TIME_EPS = 0.001;
    const hexBytes = (h) => {
      const u = new Uint8Array(h.length / 2);
      for (let i = 0; i < u.length; i++) u[i] = parseInt(h.substr(i * 2, 2), 16);
      return u;
    };
    // ftyp+moov of a 16x16 constrained-baseline H.264 track (x264, SEI removed), and its one
    // keyframe as a length-prefixed NAL unit. The timescale and track ID are set to the real track's.
    const STUB_INIT = hexBytes("0000001c6674797069736f350000020069736f3569736f366d703431000002d46d6f6f760000006c6d766864000000000000000000000000000003e8000000000001000001000000000000000000000000010000000000000000000000000000000100000000000000000000000000004000000000000000000000000000000000000000000000000000000000000002000001fb7472616b0000005c746b6864000000030000000000000000000000010000000000000000000000000000000000000000000000000001000000000000000000000000000000010000000000000000000000000000400000000010000000100000000001976d646961000000206d64686400000000000000000000000000003c000000000055c400000000002d68646c72000000000000000076696465000000000000000000000000566964656f48616e646c657200000001426d696e6600000014766d68640000000100000000000000000000002464696e660000001c6472656600000000000000010000000c75726c2000000001000001027374626c000000b6737473640000000000000001000000a66176633100000000000000010000000000000000000000000000000000100010004800000048000000000000000100000000000000000000000000000000000000000000000000000000000000000018ffff0000002c617663430142c00affe100146742c00addec0440000003004000000f03c489e001000568ce0f132000000010706173700000000100000001000000146274727400000000000011d0000011d00000001073747473000000000000000000000010737473630000000000000000000000147374737a000000000000000000000000000000107374636f0000000000000000000000286d76657800000020747265780000000000000001000000010000000000000000000000000000003d75647461000000356d657461000000000000002168646c7200000000000000006d6469726170706c00000000000000000000000008696c7374");
    const STUB_INIT_TS_AT = 272;
    const STUB_INIT_TKHD_ID_AT = 172;
    const STUB_INIT_TREX_ID_AT = 671;
    const STUB_FRAME = hexBytes("0000000f65888405739fffff0f45000142df80");
    const writeU32 = (u, o, v) => {
      u[o] = (v >>> 24) & 255;
      u[o + 1] = (v >>> 16) & 255;
      u[o + 2] = (v >>> 8) & 255;
      u[o + 3] = v & 255;
    };
    const writeType = (u, o, t) => {
      for (let i = 0; i < 4; i++) u[o + i] = t.charCodeAt(i);
    };
    const makeStubInit = (timescale, trackId) => {
      const u = new Uint8Array(STUB_INIT);
      writeU32(u, STUB_INIT_TS_AT, timescale);
      writeU32(u, STUB_INIT_TKHD_ID_AT, trackId);
      writeU32(u, STUB_INIT_TREX_ID_AT, trackId);
      return u;
    };
    let stubSeq = 0;
    // Stand-in moof+mdat: the stand-in frame at the real fragment's decode time, repeated every
    // STUB_STEP_SEC over its whole duration, each presented at the first sample's composition
    // offset. Chromium reads a few frames ahead of the playhead; with one frame per segment that
    // was many seconds of black still to show when the real segments went back after a tap.
    const makeStubSeg = (trackId, tfdt, dur, cto, timescale) => {
      const step = Math.max(1, Math.round(timescale * STUB_STEP_SEC));
      const n = Math.max(1, Math.min(STUB_MAX_FRAMES, Math.ceil(dur / step)));
      const fs = STUB_FRAME.byteLength;
      const moofLen = 88 + 16 * n;
      const u = new Uint8Array(moofLen + 8 + fs * n);
      writeU32(u, 0, moofLen); writeType(u, 4, "moof");
      writeU32(u, 8, 16); writeType(u, 12, "mfhd"); writeU32(u, 16, 0); writeU32(u, 20, (++stubSeq) >>> 0);
      writeU32(u, 24, moofLen - 24); writeType(u, 28, "traf");
      writeU32(u, 32, 16); writeType(u, 36, "tfhd"); writeU32(u, 40, 0x020000); writeU32(u, 44, trackId);
      writeU32(u, 48, 20); writeType(u, 52, "tfdt"); writeU32(u, 56, 0x01000000);
      writeU32(u, 60, Math.floor(tfdt / 4294967296)); writeU32(u, 64, tfdt >>> 0);
      writeU32(u, 68, 20 + 16 * n); writeType(u, 72, "trun"); writeU32(u, 76, (cto < 0 ? 0x01000000 : 0) | 0x000f01); writeU32(u, 80, n);
      writeU32(u, 84, moofLen + 8);
      for (let i = 0; i < n; i++) {
        const o = 88 + 16 * i;
        // Cumulative split: durations differ by at most one tick and add up to dur exactly.
        writeU32(u, o, Math.floor((i + 1) * dur / n) - Math.floor(i * dur / n));
        writeU32(u, o + 4, fs); writeU32(u, o + 8, 0x02000000); writeU32(u, o + 12, cto >>> 0);
      }
      writeU32(u, moofLen, 8 + fs * n); writeType(u, moofLen + 4, "mdat");
      for (let i = 0; i < n; i++) u.set(STUB_FRAME, moofLen + 8 + fs * i);
      return u;
    };
    const concatAll = (list) => {
      if (list.length === 0) return new Uint8Array(0);
      if (list.length === 1) return list[0];
      let n = 0;
      for (const b of list) n += b.byteLength;
      const out = new Uint8Array(n);
      let o = 0;
      for (const b of list) { out.set(b, o); o += b.byteLength; }
      return out;
    };
    const fireToPage = (sb, type) => {
      if (typeof Event !== "function" || !sb || typeof sb.dispatchEvent !== "function") return;
      try { sb.dispatchEvent(new Event(type)); } catch (_) {}
    };

    const sbProto = SourceBuffer.prototype;
    const origAppend = sbProto.appendBuffer;
    const origAbort = sbProto.abort;
    const origRemove = sbProto.remove;
    const tsDesc = Object.getOwnPropertyDescriptor(sbProto, "timestampOffset");
    const updDesc = Object.getOwnPropertyDescriptor(sbProto, "updating");
    const nativeUpdating = (sb) => {
      try { return updDesc && updDesc.get ? !!updDesc.get.call(sb) : !!sb.updating; } catch (_) { return false; }
    };
    const nativeTs = (sb) => {
      try { return Number(tsDesc && tsDesc.get ? tsDesc.get.call(sb) : sb.timestampOffset) || 0; } catch (_) { return 0; }
    };
    const setNativeTs = (sb, v) => {
      if (!tsDesc || typeof tsDesc.set !== "function" || typeof v !== "number" || !isFinite(v)) return;
      try { if (nativeTs(sb) !== v) tsDesc.set.call(sb, v); } catch (_) {}
    };
    // MediaSource calls the page makes while this script's own appends run wait for them.
    const msStates = new WeakMap();
    let msWaiting = [];
    const msBusy = (ms) => (msStates.get(ms) || []).some((s) => s.busy());
    const runMsWaiting = () => {
      if (msWaiting.length === 0) return;
      const still = [];
      for (const w of msWaiting) {
        if (msBusy(w.ms)) { still.push(w); continue; }
        try { w.fn(); } catch (err) { reportLog("deferred MediaSource call failed: " + (err && err.name)); }
      }
      msWaiting = still;
    };

    const createBufferState = () => {
      const st = {
        buf: EMPTY,
        lastFtyp: null,
        initBytes: null,
        initAvcC: null,
        timescale: 0,
        width: 0,
        height: 0,
        initSent: false,
        needKeyframe: true,
        lastTfdtSec: null,
        pendingMoof: null,
        timestampOffset: 0, // the page's view (the native one differs while own appends run)
        // Stand-ins:
        sb: null,
        ms: null,
        canStub: false,
        init: null,         // current init: {real, timescale, trackId, trexDur, stub}
        segs: [],           // kept segments by start: {start, end, real, init, off, tfdt, dur, cto, isKey, stubbed}
        cacheBytes: 0,
        stubMin: Infinity,  // earliest stand-in Chromium may hold that is no longer kept here
        wantStub: false,
        stubbing: false,    // the page's appends reach Chromium as stand-ins
        out: null,          // bytes for Chromium, collected while stubbing
        outReal: null,      // the same in real form, for stand-ins ending mid-append
        unsent: null,       // bytes the framer holds that Chromium has not had
        ops: [],            // own {own, bytes|remove, off} and the page's {kind, bytes|start,end, ts}
        own: null,          // own op in flight ({aborted} until an abort's updateend)
        inPage: null,       // the page's op in flight
        pageUpdating: false,
        synthAbort: false,
        abortAfterOwn: false, // the page's abort waits for the own remove running to end
      };
      st.busy = () => st.ops.length > 0 || st.own !== null || st.inPage !== null;

      const sbModeOK = () => {
        try { return !st.sb || st.sb.mode !== "sequence"; } catch (_) { return true; }
      };
      const stubInitFor = (init) => init.stub || (init.stub = makeStubInit(init.timescale, init.trackId || 1));
      const stubSegFor = (r) => makeStubSeg(r.init.trackId || 1, r.tfdt, r.dur, r.cto, r.init.timescale);
      const dropRange = (s, e) => {
        if (st.segs.length === 0) return;
        st.segs = st.segs.filter((r) => {
          if (r.start < e - TIME_EPS && r.end > s + TIME_EPS) {
            st.cacheBytes -= r.real.byteLength;
            return false;
          }
          return true;
        });
      };
      const evictBehind = (v) => {
        if (!v || st.segs.length === 0) return;
        const ct = Number(v.currentTime);
        if (!isFinite(ct)) return;
        st.segs = st.segs.filter((r) => {
          if (r.end < ct - KEEP_BEHIND_SEC) {
            st.cacheBytes -= r.real.byteLength;
            if (r.stubbed) st.stubMin = Math.min(st.stubMin, r.start);
            return false;
          }
          return true;
        });
      };
      // recordSeg keeps a whole moof+mdat YouTube appended (null when it can not be kept); Chromium
      // gets its stand-in only while stubbing, and only for a segment kept here to put back.
      const recordSeg = (pm, seg, v) => {
        const init = st.init;
        const info = pm.info;
        const ts = init ? init.timescale : 0;
        if (!(ts > 0 && info.hasTfdt && info.duration > 0)) return null;
        const start = (info.tfdt + info.firstCto) / ts + st.timestampOffset;
        const end = start + info.duration / ts;
        dropRange(start, end); // Chromium replaces what it held there
        if (!st.canStub || !isWatchLocation() || (v && v.mediaKeys) || !sbModeOK()) return null;
        evictBehind(v);
        if (st.cacheBytes + seg.byteLength > CACHE_MAX || info.duration > 0xffffffff) return null;
        const r = {
          start, end, real: seg, init, off: st.timestampOffset,
          tfdt: info.tfdt, dur: info.duration, cto: info.firstCto, isKey: info.isKeyframe, stubbed: st.stubbing,
        };
        let i = st.segs.length;
        while (i > 0 && st.segs[i - 1].start > start) i--;
        st.segs.splice(i, 0, r);
        st.cacheBytes += seg.byteLength;
        return r;
      };

      // ---- own ops ----
      const queueOwn = (op) => { op.own = true; st.ops.push(op); };
      const startOps = () => {
        // The page's own append still running natively counts as its op in flight.
        if (st.own === null && st.inPage === null && st.sb && nativeUpdating(st.sb)) {
          st.inPage = { kind: "native" };
          st.pageUpdating = true;
        }
      };
      // recoverAfterFail: an own op was refused, so what Chromium holds is not known. Stand-ins
      // stop, every kept segment counts as a stand-in, and the queue is rebuilt: each page append
      // waiting gets the init it was made for (stand-ins or real) in front of it, then the real
      // init and the put-back follow. Ops queued here are not recovered again if refused.
      const recoverAfterFail = () => {
        if (st.stubbing && st.out === null) {
          // What the framer holds has not reached Chromium: the page's next append carries it.
          const held = st.pendingMoof ? concat2(st.pendingMoof.bytes, st.buf) : st.buf;
          st.unsent = held && held.byteLength > 0 ? held : null;
        }
        st.stubbing = false;
        st.wantStub = false;
        for (const r of st.segs) r.stubbed = true;
        if (!st.init) return;
        if (st.out !== null) {
          // Inside the page's append: what it collected goes in real, behind the rebuilt queue.
          st.out = [st.init.real].concat(st.outReal);
          st.outReal = st.out.slice();
        }
        const pageOps = st.ops.filter((o) => !o.own);
        const ops = [];
        let cur = "real";
        ops.push({ own: true, recovery: true, bytes: st.init.real, off: st.timestampOffset });
        for (const o of pageOps) {
          const want = o.stubMode ? "stub" : "real";
          if (o.kind === "append" && want !== cur) {
            ops.push({ own: true, recovery: true, bytes: want === "stub" ? stubInitFor(st.init) : st.init.real, off: o.ts });
            cur = want;
          }
          ops.push(o);
        }
        let last = cur === "stub" ? null : st.init;
        for (const r of st.segs) {
          if (r.init !== last) { ops.push({ own: true, recovery: true, bytes: r.init.real, off: r.off }); last = r.init; }
          ops.push({ own: true, recovery: true, bytes: r.real, off: r.off });
          r.stubbed = false;
        }
        if (last !== st.init) ops.push({ own: true, recovery: true, bytes: st.init.real, off: st.timestampOffset });
        st.ops = ops;
        reportLog("stand-ins off after a refused op: " + st.segs.length + " segments put back");
      };
      const run = () => {
        const sb = st.sb;
        if (!sb) return;
        while (st.ops.length > 0 && st.own === null && st.inPage === null && !nativeUpdating(sb)) {
          const op = st.ops.shift();
          if (op.own) {
            // An append to an ended MediaSource would open it again (sourceopen for the page).
            let open = true;
            try { open = !st.ms || st.ms.readyState === undefined || st.ms.readyState === "open"; } catch (_) {}
            if (!open) continue;
            try {
              setNativeTs(sb, op.off);
              st.own = op;
              if (op.remove) {
                origRemove.call(sb, op.remove[0], op.remove[1]);
                if (op.drop) dropRange(op.remove[0], op.remove[1]);
              }
              else origAppend.call(sb, op.bytes);
            } catch (err) {
              st.own = null;
              st.ops = st.ops.filter((o) => !o.own);
              reportLog("stand-in op refused: " + (err && err.name ? err.name : err));
              if (!op.recovery) recoverAfterFail();
            }
            continue;
          }
          try {
            setNativeTs(sb, op.ts);
            st.inPage = op;
            if (op.kind === "append") origAppend.call(sb, op.bytes);
            else origRemove.call(sb, op.start, op.end);
          } catch (err) {
            st.inPage = null;
            const v = currentVideo();
            const upTo = v ? (Number(v.currentTime) || 0) - 10 : 0;
            if (err && err.name === "QuotaExceededError" && op.kind === "append" && !op.retried && upTo > 0) {
              // The page could not get this throw any more (its call returned): make room behind
              // the playhead, as it would have, and try once more.
              op.retried = true;
              st.ops.unshift(op);
              st.ops.unshift({ own: true, remove: [0, upTo], off: st.timestampOffset });
              continue;
            }
            reportLog("page op refused after stand-in ops: " + (err && err.name ? err.name : err));
            fireToPage(sb, "error");
            fireToPage(sb, "updateend");
          }
        }
        st.pageUpdating = (st.inPage !== null && !st.inPage.aborted) || st.ops.some((o) => !o.own);
        if (!st.busy()) {
          setNativeTs(sb, st.timestampOffset);
          runMsWaiting();
        }
      };
      st.run = run;
      // onEvent is the buffer's first listener for each update event: those of own ops stop here.
      st.onEvent = (e) => {
        // Events this script makes up for the page (dispatchEvent: not trusted) are the page's.
        if (e && e.isTrusted === false) return;
        if (st.own !== null) {
          if (e && typeof e.stopImmediatePropagation === "function") e.stopImmediatePropagation();
          if (e.type === "error") reportLog("Chromium refused a stand-in op");
          if (e.type === "updateend") {
            const aborted = !!st.own.aborted;
            st.own = null;
            if (st.abortAfterOwn) {
              // The page's abort came while an own remove ran (Chromium refuses an abort then): it
              // resets the buffer's parser now, before anything else is appended.
              st.abortAfterOwn = false;
              try { origAbort.call(st.sb); } catch (_) {}
            }
            if (aborted && st.synthAbort) {
              st.synthAbort = false;
              fireToPage(st.sb, "abort");
              fireToPage(st.sb, "updateend");
            }
            run();
          }
          return;
        }
        if (e.type === "updateend" && st.inPage !== null) {
          st.inPage = null;
          st.pageUpdating = st.ops.some((o) => !o.own);
          // The page's handlers run next and may append again; the rest runs after them.
          if (st.ops.length > 0) setTimeout(run, 0);
          else runMsWaiting();
        }
      };

      // tryStub starts the stand-ins when asked and between whole boxes (Chromium has no part of a
      // box the page gave it); segments already in Chromium past the lead are swapped too.
      st.tryStub = () => {
        if (!st.wantStub || st.stubbing || !st.canStub || !st.init) return;
        if (st.buf.byteLength > 0 || st.pendingMoof || st.unsent) return;
        if (!isWatchLocation() || !sbModeOK()) return;
        try { if (st.ms && st.ms.readyState !== undefined && st.ms.readyState !== "open") return; } catch (_) {}
        const v = currentVideo();
        if (v && v.mediaKeys) return;
        st.stubbing = true;
        const ct = v ? Number(v.currentTime) || 0 : 0;
        startOps();
        let last = null, n = 0;
        for (const r of st.segs) {
          if (r.stubbed || r.start < ct + STUB_LEAD_SEC) continue;
          if (r.init !== last) { queueOwn({ bytes: stubInitFor(r.init), off: r.off }); last = r.init; }
          queueOwn({ bytes: stubSegFor(r), off: r.off });
          r.stubbed = true;
          n++;
        }
        if (last !== st.init) queueOwn({ bytes: stubInitFor(st.init), off: st.timestampOffset });
        reportLog("stand-ins on: " + n + " segments ahead swapped");
        run();
      };

      // unstub puts the real segments back: the one at the playhead and the next first (the picture
      // returns at the next keyframe), then the rest in time order; stand-ins older than what is kept
      // are removed, so a step back there makes YouTube fetch it again.
      st.unstub = () => {
        st.wantStub = false;
        const wasStubbing = st.stubbing;
        st.stubbing = false;
        if (wasStubbing && st.out === null) {
          const held = st.pendingMoof ? concat2(st.pendingMoof.bytes, st.buf) : st.buf;
          st.unsent = held && held.byteLength > 0 ? held : null;
        } else if (wasStubbing) {
          // Ending inside the page's append (a new init, leaving the video): what it collected so
          // far goes to Chromium real, after the put-back; push adds the bytes it holds at its end.
          st.out = st.outReal.slice();
        }
        if (!st.sb || (!wasStubbing && !st.segs.some((r) => r.stubbed) && st.stubMin === Infinity)) return;
        const v = currentVideo();
        const ct = v ? Number(v.currentTime) || 0 : 0;
        startOps();
        let last = null, n = 0;
        const back = (r) => {
          if (r.init !== last) { queueOwn({ bytes: r.init.real, off: r.off }); last = r.init; }
          queueOwn({ bytes: r.real, off: r.off });
          r.stubbed = false;
          n++;
        };
        // The segment at the playhead and the next one go back first: Chromium reads on from about
        // the playhead while the rest go in, and its picture returns at the first real keyframe it
        // reads. Then the rest oldest first, so the last append is still the newest and the page's
        // next one follows on from it. With nothing after those two, plain time order already ends
        // with them. Only where it is safe: both segments that now follow a jump start with a
        // keyframe (Chromium drops frames up to one after a jump), and the one behind ends before
        // the playhead's starts (overlapping it would remove that segment's first frames).
        const stubbed = st.segs.filter((r) => r.stubbed);
        const at = stubbed.findIndex((r) => r.end > ct + TIME_EPS);
        const jumpOK = at >= 0 && at + 2 < stubbed.length && stubbed[at].isKey && stubbed[at + 2].isKey &&
          (at === 0 || stubbed[at - 1].end <= stubbed[at].start + 1e-6); // float noise only (Chromium counts microseconds)
        const order = jumpOK
          ? stubbed.slice(at, at + 2).concat(stubbed.slice(0, at), stubbed.slice(at + 2))
          : stubbed;
        for (const r of order) back(r);
        const keptFrom = st.segs.length > 0 ? st.segs[0].start : ct;
        if (st.stubMin < keptFrom - TIME_EPS) {
          queueOwn({ remove: [Math.max(0, st.stubMin), keptFrom], off: st.timestampOffset });
        }
        st.stubMin = Infinity;
        if (st.init && last !== st.init) queueOwn({ bytes: st.init.real, off: st.timestampOffset });
        if (wasStubbing || n > 0) reportLog("real video back: " + n + " segments");
        run();
      };

      const signalReset = (reason, clearBuf) => {
        // The page's own resets (seek, abort, leaving the video...) end the hardware picture too.
        try { st.unstub(); } catch (_) {}
        if (clearBuf) { st.buf = EMPTY; st.unsent = null; }
        st.pendingMoof = null;
        if (hwTapped(st)) {
          sendFrame(encodeReset(reason), true);
        }
        hwShown = hwShown && st !== activeState;
        st.initSent = false;
        st.lastTfdtSec = null;
        st.needKeyframe = true;
      };

      const emit = (b, real) => { st.out.push(b); st.outReal.push(real); };
      const handleBox = (type, box) => {
        if (type === "ftyp") {
          st.lastFtyp = box;
          return;
        }
        if (type === "moov") {
          const info = parseMoov(box);
          const init = st.lastFtyp ? concat2(st.lastFtyp, box) : box;
          if (!st.init || !bytesEqual(st.init.real, init)) {
            st.init = { real: init, timescale: info.timescale, trackId: info.trackId, trexDur: info.trexDur, stub: null };
          }
          st.pendingMoof = null;
          const emitInit = () => { if (st.out) emit(st.stubbing ? stubInitFor(st.init) : st.init.real, st.init.real); };
          if (st.initSent) {
            const changed = !info.avcC || !st.initAvcC ||
              !bytesEqual(st.initAvcC, info.avcC) ||
              st.timescale !== info.timescale ||
              st.width !== info.width ||
              st.height !== info.height;
            if (changed) {
              signalReset("init_change", false);
              st.initBytes = init;
              st.initAvcC = info.avcC;
              st.timescale = info.timescale;
              st.width = info.width;
              st.height = info.height;
            }
            emitInit();
            return;
          }
          st.initBytes = init;
          st.initAvcC = info.avcC;
          st.timescale = info.timescale;
          st.width = info.width;
          st.height = info.height;
          st.needKeyframe = true;
          emitInit();
          return;
        }
        if (type === "moof") {
          st.pendingMoof = { bytes: box, info: parseMoof(box, st.init ? st.init.trexDur : 0) };
          return;
        }
        if (type === "mdat") {
          const pm = st.pendingMoof;
          st.pendingMoof = null;
          const v = currentVideo();
          if (pm) {
            const seg = concat2(pm.bytes, box);
            const r = recordSeg(pm, seg, v);
            if (st.out) {
              if (!st.stubbing || (r && r.stubbed)) {
                emit(st.stubbing ? stubSegFor(r) : seg, seg);
              } else {
                // A segment that can not be kept (cache full, no duration...) can not be put back
                // later: stand-ins end here, the real init first so Chromium decodes it right.
                // Chromium is on the stand-in init: the real init goes before what this append
                // collected (now in its real form), then the segment.
                st.stubbing = false;
                st.wantStub = false;
                const head = st.init ? [st.init.real] : [];
                st.out = head.concat(st.outReal);
                st.outReal = head.concat(st.outReal);
                emit(seg, seg);
                reportLog("stand-ins off: a segment could not be kept");
              }
            }
          }
          if (!isWatchLocation()) {
            if (hwTapped(st)) signalReset("leave_watch", false);
            return;
          }
          if (!pm || !st.initBytes) return;
          if (v && v.mediaKeys) return;
          const ptsSec = pm.info.hasTfdt && st.timescale > 0
            ? pm.info.tfdt / st.timescale + st.timestampOffset
            : null;
          if (st.initSent && st.lastTfdtSec !== null && ptsSec !== null && ptsSec <= st.lastTfdtSec) {
            if (st.lastTfdtSec - ptsSec > BACKWARD_JUMP_SEC) {
              signalReset("backward_jump", false);
            } else {
              return;
            }
          }
          if (st.needKeyframe) {
            if (!pm.info.isKeyframe) return;
            st.needKeyframe = false;
          }
          // Enforce a single active tapped buffer at a time so concurrent avc1 SourceBuffers
          // (for example an ad or next-video preload) can never interleave into one fMP4 pipe.
          if (activeState && activeState !== st) {
            if (activeState.initSent) activeState.reset("switch_buffer", false);
            try { activeState.unstub(); } catch (_) {}
          }
          activeState = st;
          const seg = concat2(pm.bytes, box);
          if (!st.initSent) {
            const w = st.width || (v && v.videoWidth) || 0;
            const h = st.height || (v && v.videoHeight) || 0;
            if (!sendFrame(encodeInit(st.initBytes, w, h, st.timescale), false)) {
              st.needKeyframe = true;
              return;
            }
            st.initSent = true;
            wasWatch = true;
          }
          if (!sendFrame(encodeSeg(seg), false)) {
            st.initSent = false;
            st.lastTfdtSec = null;
            st.needKeyframe = true;
            return;
          }
          if (ptsSec !== null) st.lastTfdtSec = ptsSec;
          return;
        }
        // sidx, emsg, free...: nothing Chromium needs from a stand-in stream.
      };

      st.push = (chunk) => {
        if (!chunk || chunk.byteLength === 0) return;
        const data = st.buf.byteLength > 0 ? concat2(st.buf, chunk) : chunk;
        let off = 0;
        while (off + 8 <= data.byteLength) {
          let size = readU32(data, off);
          const type = readType(data, off + 4);
          let hdr = 8;
          if (size === 1) {
            if (off + 16 > data.byteLength) break;
            size = readU64(data, off + 8);
            hdr = 16;
          }
          if (size < hdr || size > MAX_BOX_BYTES) {
            signalReset("bad_box", true);
            return;
          }
          if (off + size > data.byteLength) break;
          const box = data.slice(off, off + size);
          off += size;
          handleBox(type, box);
        }
        st.buf = off < data.byteLength ? data.slice(off) : EMPTY;
        if (st.out !== null && !st.stubbing) {
          // Stand-ins ended in this append: Chromium takes what the framer holds as it is now.
          if (st.pendingMoof) emit(st.pendingMoof.bytes, st.pendingMoof.bytes);
          if (st.buf.byteLength > 0) emit(st.buf, st.buf);
        }
      };
      st.afterAppend = () => {
        try { evictBehind(currentVideo()); } catch (_) {}
        try { st.tryStub(); } catch (_) {}
      };
      // refetchFrom: at a seek, what Chromium holds from the new place on goes, so YouTube appends
      // it again and the tap sees every segment the picture needs. Video kept from before (other
      // stretches seeked past, or the one the seek landed in) is never appended again, so the
      // hardware picture froze there while the sound played on.
      st.refetchFrom = () => {
        const sb = st.sb;
        const v = currentVideo();
        if (!sb || !v || !isWatchLocation()) return;
        // An ended MediaSource (all of a video appended) would open again for a remove, which the
        // page did not ask for: no refetch then.
        try { if (st.ms && st.ms.readyState !== undefined && st.ms.readyState !== "open") return; } catch (_) { return; }
        const ct = Number(v.currentTime);
        if (!isFinite(ct) || ct < 0) return;
        let last = -1;
        try {
          const b = sb.buffered;
          for (let i = 0; i < b.length; i++) {
            if (b.end(i) > ct + TIME_EPS) last = Math.max(last, b.end(i));
          }
        } catch (_) { return; }
        // An append running or queued may land past the new place after this look at what Chromium
        // holds: the remove goes then too, and always to the end.
        // Appends running or queued, the page's or own ones (stand-ins, the real video put back);
        // an own remove running is not one.
        const isAppend = (o) => (o.own ? !!o.bytes : o.kind === "append");
        const pending = (nativeUpdating(sb) && !(st.own !== null && st.own.remove)) || st.ops.some(isAppend);
        if (last < 0 && !pending) return;
        const end = Infinity;
        startOps(); // the page's own append still running counts as its op in flight
        // The kept segments go when the remove runs (an abort before then keeps both).
        queueOwn({ remove: [ct, end], off: st.timestampOffset, drop: true });
        reportLog("seek: refetch from " + ct.toFixed(2) + (last >= 0 ? " (held to " + last.toFixed(2) + ")" : " (an append pending)"));
        run();
      };
      st.reset = signalReset;
      return st;
    };

    const toUint8 = (data) => {
      if (data instanceof ArrayBuffer) return new Uint8Array(data);
      if (ArrayBuffer.isView(data)) return new Uint8Array(data.buffer, data.byteOffset, data.byteLength);
      return null;
    };

    const isAvcVideoMime = (mime) => {
      const s = String(mime || "");
      return /video\/mp4/i.test(s) && /avc1/i.test(s);
    };

    const tapped = new WeakMap();
    const wrapMS = (MS) => {
      if (!MS || !MS.prototype || typeof MS.prototype.addSourceBuffer !== "function") return;
      const origAdd = MS.prototype.addSourceBuffer;
      MS.prototype.addSourceBuffer = function (mime) {
        const sb = origAdd.apply(this, arguments);
        try {
          if (isAvcVideoMime(mime)) {
            const st = createBufferState();
            tapped.set(sb, st);
            st.sb = sb;
            st.ms = this;
            st.timestampOffset = nativeTs(sb);
            // The first listener of each update event, ahead of the page's (it has not seen the
            // buffer yet): own ops' events stop there.
            if (typeof sb.addEventListener === "function") {
              for (const ev of ["updatestart", "update", "updateend", "error", "abort"]) {
                sb.addEventListener(ev, st.onEvent);
              }
              st.canStub = true;
              const list = msStates.get(this) || [];
              list.push(st);
              msStates.set(this, list);
            }
            if (isWatchLocation()) {
              ensureWS();
            } else if (activeState && hwTapped(activeState)) {
              activeState.reset("leave_watch", false);
            }
          }
        } catch (_) {}
        return sb;
      };
      const proto = MS.prototype;
      if (typeof proto.endOfStream === "function") {
        const origEnd = proto.endOfStream;
        proto.endOfStream = function () {
          if (msBusy(this)) {
            const ms = this, args = arguments;
            msWaiting.push({ ms, fn: () => origEnd.apply(ms, args) });
            return undefined;
          }
          return origEnd.apply(this, arguments);
        };
      }
      const durDesc = Object.getOwnPropertyDescriptor(proto, "duration");
      if (durDesc && typeof durDesc.set === "function") {
        Object.defineProperty(proto, "duration", {
          configurable: true,
          enumerable: durDesc.enumerable,
          get: durDesc.get,
          set(v) {
            if (msBusy(this)) {
              const ms = this;
              msWaiting.push({ ms, fn: () => durDesc.set.call(ms, v) });
              return;
            }
            durDesc.set.call(this, v);
          },
        });
      }
    };
    wrapMS(window.MediaSource);
    wrapMS(window.ManagedMediaSource);

    // The hardware picture on or off, from the add-on.
    const setHW = (on) => {
      hwShown = on;
      if (!on) kickFrames();
      if (!activeState) return;
      try {
        if (on) {
          activeState.wantStub = true;
          activeState.tryStub();
        } else {
          activeState.unstub();
        }
      } catch (err) {
        reportLog("stand-in switch failed: " + (err && err.name ? err.name : err));
      }
    };

    // playerCommand carries out one of TECHO5's controls on the page's player.
    const playerCommand = (tag, d) => {
      const v = currentVideo();
      if (!v) return;
      try {
        if (tag === TAG_CMD_PLAY && d.byteLength === 1) {
          const p = v.play();
          if (p && typeof p.catch === "function") p.catch(() => {});
        } else if (tag === TAG_CMD_PAUSE && d.byteLength === 1) {
          v.pause();
        } else if (tag === TAG_CMD_SEEK && d.byteLength === 9) {
          const ms = new DataView(d).getFloat64(1);
          const off = clockSB ? clockOff : 0;
          if (isFinite(ms) && ms >= 0) v.currentTime = ms / 1000 + off;
        }
      } catch (err) {
        reportLog("player command failed: " + (err && err.name ? err.name : err));
      }
    };

    // The page sees the real picture's size while Chromium holds a stand-in, and no resize for it.
    const HVE = window.HTMLVideoElement;
    if (HVE && HVE.prototype) {
      const dw = Object.getOwnPropertyDescriptor(HVE.prototype, "videoWidth");
      const dh = Object.getOwnPropertyDescriptor(HVE.prototype, "videoHeight");
      if (dw && dw.get && dh && dh.get) {
        const stood = (el) => dw.get.call(el) === 16 && dh.get.call(el) === 16 &&
          activeState && activeState.width > 0 && activeState.height > 0;
        Object.defineProperty(HVE.prototype, "videoWidth", {
          configurable: true, enumerable: dw.enumerable,
          get() { return stood(this) ? activeState.width : dw.get.call(this); },
        });
        Object.defineProperty(HVE.prototype, "videoHeight", {
          configurable: true, enumerable: dh.enumerable,
          get() { return stood(this) ? activeState.height : dh.get.call(this); },
        });
        const seenSize = new WeakMap();
        if (typeof document !== "undefined" && typeof document.addEventListener === "function") {
          document.addEventListener("resize", (e) => {
            const t = e && e.target;
            if (!t || !t.tagName || String(t.tagName).toUpperCase() !== "VIDEO") return;
            const size = t.videoWidth + "x" + t.videoHeight;
            if (seenSize.get(t) === size) {
              e.stopImmediatePropagation();
              return;
            }
            seenSize.set(t, size);
          }, true);
        }
      }
    }

    // The player's clock for the hardware picture to follow (tap_sync.go): stream time presented
    // now (currentTime less the tapped buffer's timestampOffset, in ms), paused (also while
    // buffering or seeking, so echod does not run ahead of a stalled player), rate. Sent twice a
    // second and at once on play, pause, seek and buffering changes; it skips the video backpressure.
    let clockSB = null;
    let clockOff = 0; // clockSB's timestampOffset at its last tapped append
    const sendClock = () => {
      if (!ws || ws.readyState !== 1 || !isWatchLocation()) return;
      const v = currentVideo();
      if (!v) return;
      const off = clockSB ? clockOff : 0;
      const ms = (Number(v.currentTime) - off) * 1000;
      if (!isFinite(ms) || ms < 0) return;
      const paused = v.paused || v.seeking || v.readyState < 3;
      let rate = Number(v.playbackRate);
      if (!isFinite(rate) || rate <= 0) rate = 1;
      // How long the video runs on the same timeline (0 for a live stream or none known), for
      // TECHO5's bar to seek on.
      let dur = (Number(v.duration) - off) * 1000;
      if (!isFinite(dur) || dur <= 0) dur = 0;
      const f = new Uint8Array(22);
      const dv = new DataView(f.buffer);
      f[0] = TAG_CLOCK;
      dv.setFloat64(1, ms);
      f[9] = paused ? 1 : 0;
      dv.setFloat32(10, rate);
      dv.setFloat64(14, dur);
      sendFrame(f, true);
    };
    if (typeof setInterval === "function") setInterval(sendClock, 500);
    if (typeof document !== "undefined" && typeof document.addEventListener === "function") {
      for (const ev of ["play", "playing", "pause", "waiting", "seeking", "seeked", "ratechange", "stalled", "canplay"]) {
        document.addEventListener(ev, (e) => {
          const t = e && e.target;
          if (t && t.tagName && String(t.tagName).toUpperCase() !== "VIDEO") return;
          sendClock();
        }, true);
      }
    }

    if (typeof origAppend === "function") {
      sbProto.appendBuffer = function (data) {
        const st = tapped.get(this);
        if (!st) return origAppend.apply(this, arguments);
        // The tapped buffer's timestampOffset maps currentTime to stream time. It applies to what
        // is appended from now on, so a change (an ad, a discontinuity) starts a fresh stream rather
        // than putting the picture on a different timeline than the sound.
        const off = st.timestampOffset;
        if (clockSB === this && off !== clockOff) {
          try { st.reset("offset", false); } catch (_) {}
        }
        clockSB = this;
        clockOff = off;
        const u = toUint8(data);
        if (!st.stubbing && !st.busy()) {
          // Call native MSE first so Chromium gets its append unaltered and QuotaExceededError
          // never corrupts framer state. Per W3C MSE, appendBuffer copies data synchronously.
          let res;
          if (st.unsent) {
            res = origAppend.call(this, concat2(st.unsent, u || EMPTY));
            st.unsent = null;
          } else {
            res = origAppend.apply(this, arguments);
          }
          try { if (u) st.push(u); } catch (_) {}
          st.afterAppend();
          return res;
        }
        // Stand-ins, or own ops running: frame first, then Chromium gets whole boxes (stand-ins
        // while stubbing) or the raw bytes, at once or after the own ops. An append of only part
        // of a box gives Chromium nothing, and it still runs the append's events for the page.
        let bytes;
        if (st.stubbing) {
          st.out = [];
          st.outReal = [];
          try { if (u) st.push(u); } catch (_) {}
          bytes = concatAll(st.out);
          st.out = null;
          st.outReal = null;
        } else {
          const raw = u ? new Uint8Array(u) : EMPTY;
          bytes = st.unsent ? concat2(st.unsent, raw) : raw;
          st.unsent = null;
          try { if (u) st.push(u); } catch (_) {}
        }
        if (st.busy()) {
          st.ops.push({ kind: "append", bytes, ts: st.timestampOffset, stubMode: st.stubbing });
          st.pageUpdating = true;
          st.afterAppend();
          return undefined;
        }
        const res = origAppend.call(this, bytes);
        st.afterAppend();
        return res;
      };
    }

    if (typeof origAbort === "function") {
      sbProto.abort = function () {
        const st = tapped.get(this);
        if (st && st.busy()) {
          // Everything queued goes; Chromium then holds some mix of stand-ins and real segments,
          // so every kept segment counts as a stand-in and a later put-back covers them all.
          const pageWaiting = st.pageUpdating;
          const pageInFlight = st.inPage !== null && !st.inPage.aborted;
          const ownInFlight = st.own !== null && !st.own.aborted;
          const ownRemove = ownInFlight && !!st.own.remove;
          st.ops = [];
          st.pageUpdating = false;
          // A page op in flight gets its abort and updateend, as the page asked; until they come,
          // nothing else starts (they would be taken for the next op's).
          if (pageInFlight) st.inPage = { aborted: true };
          if (ownInFlight) {
            st.own = { aborted: true }; // its abort and updateend stop at onEvent
            st.synthAbort = pageWaiting && !pageInFlight;
          }
          for (const r of st.segs) r.stubbed = true;
          let res;
          if (ownRemove) st.abortAfterOwn = true; // Chromium refuses an abort during a remove
          else try { res = origAbort.apply(this, arguments); } catch (_) {}
          if (!ownInFlight && pageWaiting && !pageInFlight) {
            const sb = this;
            setTimeout(() => { fireToPage(sb, "abort"); fireToPage(sb, "updateend"); }, 0);
          }
          if (!st.busy()) setNativeTs(this, st.timestampOffset);
          try { st.reset("abort", true); } catch (_) {}
          return res;
        }
        const wasUpdating = st ? nativeUpdating(this) : false;
        const res = origAbort.apply(this, arguments);
        if (st) {
          if (wasUpdating && st.canStub) st.inPage = { aborted: true }; // its abort/updateend are the page's
          try { st.reset("abort", true); } catch (_) {}
        }
        return res;
      };
    }

    if (typeof origRemove === "function") {
      sbProto.remove = function (start, end) {
        const st = tapped.get(this);
        let res;
        if (st && st.busy()) {
          st.ops.push({ kind: "remove", start, end, ts: st.timestampOffset });
          st.pageUpdating = true;
        } else {
          res = origRemove.apply(this, arguments);
        }
        if (st) {
          try {
            const s = Number(start), e = Number(end);
            if (st.segs.length > 0 && isFinite(s)) {
              const e2 = isFinite(e) ? e : Infinity;
              st.segs = st.segs.filter((r) => {
                if (r.start < e2 - TIME_EPS && r.end > s + TIME_EPS) {
                  st.cacheBytes -= r.real.byteLength;
                  return false;
                }
                return true;
              });
            }
            const v = currentVideo();
            const spansPlayhead = v && !isNaN(v.currentTime) && s <= v.currentTime && e >= v.currentTime;
            const spansSent = st.lastTfdtSec !== null && s <= st.lastTfdtSec && e >= st.lastTfdtSec;
            if (spansPlayhead || spansSent) st.reset("remove", false);
          } catch (_) {}
        }
        return res;
      };
    }

    if (tsDesc && typeof tsDesc.set === "function") {
      Object.defineProperty(sbProto, "timestampOffset", {
        configurable: true,
        enumerable: tsDesc.enumerable,
        get() {
          const st = tapped.get(this);
          if (st && st.busy()) return st.timestampOffset;
          return tsDesc.get.call(this);
        },
        set(v) {
          const st = tapped.get(this);
          if (st && st.busy()) {
            // Applied before the page's next op, after the own ops (the page saw no update running).
            const n = Number(v);
            if (isFinite(n)) st.timestampOffset = n;
            return;
          }
          const res = tsDesc.set.call(this, v);
          if (st) {
            try {
              const n = Number(v);
              if (isFinite(n)) st.timestampOffset = n;
            } catch (_) {}
          }
          return res;
        },
      });
    }

    if (updDesc && typeof updDesc.get === "function") {
      Object.defineProperty(sbProto, "updating", {
        configurable: true,
        enumerable: updDesc.enumerable,
        get() {
          const st = tapped.get(this);
          if (st && st.busy()) return st.pageUpdating;
          return updDesc.get.call(this);
        },
      });
    }

    // Chromium keeps drawing the page every frame: when the hardware picture hands the screen back
    // (after a seek), cage shows the page's next frame, and a page with nothing changing sent none,
    // which left the screen black (trial 21 had this loop for its reports and never went black).
    const keepFrames = () => { try { requestAnimationFrame(keepFrames); } catch (_) {} };
    try { requestAnimationFrame(keepFrames); } catch (_) {}
    // kickFrames: for a second after the hardware picture hands the screen back, a 1-pixel spot in
    // a corner changes every frame (too faint to see), so Chromium surely paints and cage gets a
    // fresh picture of the page; a page with nothing changing sends none.
    let kickUntil = 0;
    let kickDot = null;
    const kickFrames = () => {
      try {
        const start = kickUntil === 0;
        kickUntil = Date.now() + 1000;
        if (!start) return;
        let odd = false;
        const step = () => {
          try {
            if (Date.now() > kickUntil) { kickUntil = 0; return; }
            if (!kickDot && document.body) {
              kickDot = document.createElement("div");
              kickDot.style.cssText = "position:fixed;right:0;bottom:0;width:1px;height:1px;pointer-events:none;z-index:2147483647";
              document.body.appendChild(kickDot);
            }
            odd = !odd;
            if (kickDot) kickDot.style.backgroundColor = odd ? "rgba(0,0,0,0.02)" : "rgba(0,0,0,0.03)";
            requestAnimationFrame(step);
          } catch (_) { kickUntil = 0; }
        };
        requestAnimationFrame(step);
      } catch (_) { kickUntil = 0; }
    };

    let wasWatch = isWatchLocation();
    const checkLeaveWatch = () => {
      const now = isWatchLocation();
      if (wasWatch && !now && activeState) {
        try { activeState.reset("leave_watch", false); } catch (_) {}
      }
      wasWatch = now;
    };
    if (typeof document !== "undefined" && typeof document.addEventListener === "function") {
      document.addEventListener("seeking", (e) => {
        // Only the video that plays, as for "ended" below: a preview's or a sound's seek is not its.
        const t = e && e.target;
        if (t && t.tagName && String(t.tagName).toUpperCase() !== "VIDEO") return;
        const v = currentVideo();
        if (t && v && t !== v) return;
        if (activeState) {
          try { activeState.reset("seeking", false); } catch (_) {}
          try { activeState.refetchFrom(); } catch (_) {}
        }
      }, true);
      // At the video's end the browser shows YouTube's end screen (up next, replay): the hardware
      // picture would otherwise stay on the last frame over it.
      document.addEventListener("ended", (e) => {
        const t = e && e.target;
        if (t && t.tagName && String(t.tagName).toUpperCase() !== "VIDEO") return;
        // Only the video on the page that plays (a preview or another element ending is not it).
        const v = currentVideo();
        if (t && v && t !== v) return;
        if (activeState) {
          try { activeState.reset("ended", false); } catch (_) {}
        }
      }, true);
      document.addEventListener("pause", (e) => {
        if (!isWatchLocation()) return;
        const t = e && e.target;
        if (t && t.tagName && String(t.tagName).toUpperCase() !== "VIDEO") return;
        if (ws && ws.readyState === 1) {
          sendFrame(new Uint8Array([TAG_PAUSE]), true);
        }
      }, true);
      document.addEventListener("play", (e) => {
        if (!isWatchLocation()) return;
        const t = e && e.target;
        if (t && t.tagName && String(t.tagName).toUpperCase() !== "VIDEO") return;
        if (ws && ws.readyState === 1) {
          sendFrame(new Uint8Array([TAG_PLAY]), true);
        }
      }, true);
    }
    if (typeof window.addEventListener === "function") {
      window.addEventListener("hashchange", checkLeaveWatch);
      window.addEventListener("popstate", checkLeaveWatch);
      window.addEventListener("pagehide", () => {
        if (activeState) {
          try { activeState.reset("pagehide", true); } catch (_) {}
        }
      });
    }
  }
`

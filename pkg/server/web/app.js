(() => {
  "use strict";

  const PROTO_VERSION = 1;
  const HEADER_SIZE = 12;
  const Frame = {
    VideoConfig: 0x01,
    VideoKeyframe: 0x02,
    VideoPFrame: 0x03,
    ScreenMeta: 0x04,
    ClipboardEvent: 0x05,
    Pong: 0x06,
    VideoJPEG: 0x07,
    AudioConfig: 0x08,
    AudioPacket: 0x09,
    TouchEvent: 0x10,
    ScrollEvent: 0x11,
    KeyEvent: 0x12,
    TextInject: 0x13,
    SetClipboard: 0x14,
    SetQuality: 0x15,
    Ping: 0x16,
    DeviceCommand: 0x17,
  };
  const TouchAction = { Down: 0, Up: 1, Move: 2, Cancel: 3 };
  const DeviceCmd = { Rotate: 1, ScreenPowerOff: 2, ScreenPowerOn: 3, VolumeUp: 5, VolumeDown: 6 };

  const $ = (id) => document.getElementById(id);
  const canvas = $("screen");
  const ctx2d = canvas.getContext("2d");
  const canvasWrap = $("canvas-wrap");
  const emptyStage = $("empty-stage");
  const highlightBox = $("highlight-box");

  const state = {
    devices: [],
    activeSerial: new URLSearchParams(location.search).get("serial") || "",
    ws: null,
    pingTimer: null,
    statsTimer: null,
    codedW: 0,
    codedH: 0,
    physW: 0,
    physH: 0,
    decoder: null,
    spsPps: null,
    decoderEngine: "Idle",
    frameCountWindow: 0,
    lastFpsTick: performance.now(),
    rttMs: null,
    snapshot: null,
    activePointerId: null,
    lastTouchPoint: null,
    audio: null,
    recorder: null,
    recordChunks: [],
    gridWallOpen: false,
    wallStreams: [],
  };

  function encodeFrame(type, flags, tsUs, payload) {
    const body = payload ? new Uint8Array(payload) : new Uint8Array(0);
    const buf = new ArrayBuffer(HEADER_SIZE + body.byteLength);
    const view = new DataView(buf);
    view.setUint8(0, PROTO_VERSION);
    view.setUint8(1, type);
    view.setUint16(2, flags & 0xffff, false);
    const bigTs = BigInt(Math.max(0, Math.floor(tsUs)));
    view.setBigUint64(4, bigTs, false);
    new Uint8Array(buf, HEADER_SIZE).set(body);
    return buf;
  }

  function encodeTouch(action, pointerId, x, y, screenW, screenH) {
    const pl = new ArrayBuffer(14);
    const v = new DataView(pl);
    v.setUint32(0, pointerId >>> 0, false);
    v.setUint16(4, Math.max(0, Math.min(screenW - 1, Math.round(x))), false);
    v.setUint16(6, Math.max(0, Math.min(screenH - 1, Math.round(y))), false);
    v.setUint16(8, screenW, false);
    v.setUint16(10, screenH, false);
    v.setUint16(12, action === TouchAction.Up ? 0 : 65535, false);
    return encodeFrame(Frame.TouchEvent, action, Date.now() * 1000, pl);
  }

  function encodeScroll(x, y, screenW, screenH, hScroll, vScroll) {
    const pl = new ArrayBuffer(16);
    const v = new DataView(pl);
    v.setUint16(0, Math.max(0, Math.min(screenW - 1, Math.round(x))), false);
    v.setUint16(2, Math.max(0, Math.min(screenH - 1, Math.round(y))), false);
    v.setUint16(4, screenW, false);
    v.setUint16(6, screenH, false);
    v.setInt32(8, Math.round(hScroll), false);
    v.setInt32(12, Math.round(vScroll), false);
    return encodeFrame(Frame.ScrollEvent, 0, Date.now() * 1000, pl);
  }

  function encodeSetQuality(preset) {
    const map = {
      fluent: { maxSize: 544, bitRate: 1500000, maxFps: 30 },
      hd: { maxSize: 720, bitRate: 3000000, maxFps: 60 },
      original: { maxSize: 1088, bitRate: 6000000, maxFps: 60 },
    };
    const cfg = map[preset] || map.original;
    const pl = new ArrayBuffer(6);
    const v = new DataView(pl);
    v.setUint16(0, cfg.maxSize, false);
    v.setUint32(2, cfg.bitRate, false);
    return encodeFrame(Frame.SetQuality, cfg.maxFps, Date.now() * 1000, pl);
  }

  function extractAvcCodec(annexB) {
    const fallback = "avc1.42e01f";
    if (!annexB || annexB.length < 7) return fallback;
    const findStart = (offset) => {
      for (let i = offset; i <= annexB.length - 3; i++) {
        if (annexB[i] === 0 && annexB[i + 1] === 0) {
          if (annexB[i + 2] === 1) return { s: i, n: i + 3 };
          if (i + 3 < annexB.length && annexB[i + 2] === 0 && annexB[i + 3] === 1) return { s: i, n: i + 4 };
        }
      }
      return null;
    };
    let cursor = 0;
    while (cursor < annexB.length) {
      const sc = findStart(cursor);
      if (!sc || sc.n >= annexB.length) break;
      const next = findStart(sc.n + 1);
      const end = next ? next.s : annexB.length;
      const hdr = annexB[sc.n];
      if ((hdr & 0x80) === 0 && (hdr & 0x1f) === 7) {
        const rbsp = [];
        let zeros = 0;
        for (let i = sc.n + 1; i < end && rbsp.length < 3; i++) {
          const b = annexB[i];
          if (zeros === 2 && b === 0x03) { zeros = 0; continue; }
          rbsp.push(b);
          zeros = b === 0 ? zeros + 1 : 0;
        }
        if (rbsp.length === 3) {
          const hex = (n) => (n & 0xff).toString(16).padStart(2, "0");
          return `avc1.${hex(rbsp[0])}${hex(rbsp[1])}${hex(rbsp[2])}`;
        }
        return fallback;
      }
      cursor = end;
    }
    return fallback;
  }

  class WebAudioPlayer {
    constructor() {
      this.ctx = null;
      this.gain = null;
      this.cfg = null;
      this.nextTime = 0;
      this.muted = false;
    }
    configure(sampleRate, channels, codec) {
      this.cfg = { sampleRate: sampleRate || 48000, channels: channels || 2, codec };
      this.nextTime = 0;
      $("hud-audio").textContent = this.muted ? "Audio: muted" : `Audio: ${this.cfg.sampleRate / 1000}kHz ${this.cfg.channels}ch`;
    }
    unlock() {
      if (!this.cfg) return;
      const Ctor = window.AudioContext || window.webkitAudioContext;
      if (!Ctor) return;
      if (!this.ctx) {
        try { this.ctx = new Ctor({ sampleRate: this.cfg.sampleRate, latencyHint: "interactive" }); }
        catch { this.ctx = new Ctor(); }
        this.gain = this.ctx.createGain();
        this.gain.gain.value = this.muted ? 0 : 1;
        this.gain.connect(this.ctx.destination);
      }
      if (this.ctx.state === "suspended") {
        this.ctx.resume().catch(() => {});
      }
    }
    toggleMute() {
      this.muted = !this.muted;
      if (this.gain) this.gain.gain.value = this.muted ? 0 : 1;
      if (!this.muted) this.unlock();
      $("hud-audio").textContent = !this.cfg ? "Audio: off" : (this.muted ? "Audio: muted" : `Audio: ${this.cfg.sampleRate / 1000}kHz ${this.cfg.channels}ch`);
    }
    feed(bytes) {
      if (this.muted || !this.cfg || this.cfg.codec !== 1 || bytes.byteLength < 2) return;
      this.unlock();
      if (!this.ctx || this.ctx.state !== "running") return;
      const { sampleRate, channels } = this.cfg;
      const frameCount = Math.floor(bytes.byteLength / (channels * 2));
      if (frameCount <= 0) return;
      const buf = this.ctx.createBuffer(channels, frameCount, sampleRate);
      const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
      for (let ch = 0; ch < channels; ch++) {
        const out = buf.getChannelData(ch);
        for (let i = 0; i < frameCount; i++) {
          out[i] = view.getInt16((i * channels + ch) * 2, true) / 32768;
        }
      }
      const now = this.ctx.currentTime;
      if (this.nextTime < now || this.nextTime - now > 0.18) {
        this.nextTime = now + 0.02;
      }
      const src = this.ctx.createBufferSource();
      src.buffer = buf;
      src.connect(this.gain);
      src.start(this.nextTime);
      this.nextTime += buf.duration;
    }
    destroy() {
      if (this.ctx) {
        this.ctx.close().catch(() => {});
        this.ctx = null;
        this.gain = null;
      }
      this.cfg = null;
      $("hud-audio").textContent = "Audio: off";
    }
  }

  state.audio = new WebAudioPlayer();

  function resetDecoder() {
    if (state.decoder) {
      try { state.decoder.close(); } catch {}
      state.decoder = null;
    }
    state.spsPps = null;
  }

  function ensureWebCodecs(spsPps) {
    state.spsPps = new Uint8Array(spsPps);
    if (typeof window.VideoDecoder !== "function" || typeof window.EncodedVideoChunk !== "function") {
      state.decoderEngine = "WebCodecs unavailable (HTTPS/localhost required)";
      $("hud-decoder").textContent = state.decoderEngine;
      return;
    }
    resetDecoder();
    state.spsPps = new Uint8Array(spsPps);
    state.needsKeyframe = true;
    const codec = extractAvcCodec(state.spsPps);
    state.decoder = new window.VideoDecoder({
      output: (frame) => {
        if (canvas.width !== frame.displayWidth || canvas.height !== frame.displayHeight) {
          canvas.width = frame.displayWidth;
          canvas.height = frame.displayHeight;
        }
        ctx2d.drawImage(frame, 0, 0, canvas.width, canvas.height);
        frame.close();
        recordRenderedFrame();
      },
      error: (err) => {
        console.warn("[aero-ios] WebCodecs error:", err);
        const cached = state.spsPps;
        resetDecoder();
        if (cached && cached.byteLength > 0) {
          try { ensureWebCodecs(cached); } catch {}
        }
      },
    });
    state.decoder.configure({ codec, optimizeForLatency: true, hardwareAcceleration: "prefer-hardware" });
    state.decoderEngine = `WebCodecs GPU (${codec})`;
    $("hud-decoder").textContent = state.decoderEngine;
  }

  function feedH264(isKey, tsUs, nalu) {
    if (!state.decoder || state.decoder.state !== "configured") return;
    if (state.needsKeyframe && !isKey) return;
    if (!isKey && state.decoder.decodeQueueSize > 8) {
      state.needsKeyframe = true;
      return;
    }
    let chunkData = nalu;
    if (isKey) {
      state.needsKeyframe = false;
      if (state.spsPps && state.spsPps.byteLength > 0) {
        const merged = new Uint8Array(state.spsPps.byteLength + nalu.byteLength);
        merged.set(state.spsPps, 0);
        merged.set(nalu, state.spsPps.byteLength);
        chunkData = merged;
      }
    }
    try {
      state.decoder.decode(new window.EncodedVideoChunk({
        type: isKey ? "key" : "delta",
        timestamp: Number(tsUs),
        data: chunkData,
      }));
    } catch {
      state.needsKeyframe = true;
    }
  }

  let jpegBusy = false;
  let pendingJPEG = null;
  function feedJPEG(jpegBytes) {
    if (state.decoder) resetDecoder();
    if (jpegBusy) {
      pendingJPEG = new Uint8Array(jpegBytes);
      return;
    }
    jpegBusy = true;
    state.decoderEngine = "MJPEG Canvas";
    $("hud-decoder").textContent = state.decoderEngine;
    const blob = new Blob([jpegBytes], { type: "image/jpeg" });
    createImageBitmap(blob).then((bmp) => {
      if (canvas.width !== bmp.width || canvas.height !== bmp.height) {
        canvas.width = bmp.width;
        canvas.height = bmp.height;
      }
      ctx2d.drawImage(bmp, 0, 0);
      bmp.close();
      recordRenderedFrame();
    }).catch(() => {}).finally(() => {
      jpegBusy = false;
      if (pendingJPEG) {
        const next = pendingJPEG;
        pendingJPEG = null;
        feedJPEG(next);
      }
    });
  }

  function recordRenderedFrame() {
    state.frameCountWindow++;
    const now = performance.now();
    if (now - state.lastFpsTick >= 1000) {
      const fps = Math.round((state.frameCountWindow * 1000) / (now - state.lastFpsTick));
      $("hud-fps").textContent = `${fps} fps`;
      state.frameCountWindow = 0;
      state.lastFpsTick = now;
    }
  }

  function handleBinaryFrame(ab) {
    if (ab.byteLength < HEADER_SIZE) return;
    const view = new DataView(ab);
    if (view.getUint8(0) !== PROTO_VERSION) return;
    const type = view.getUint8(1);
    const tsUs = view.getBigUint64(4, false);
    const payload = new Uint8Array(ab, HEADER_SIZE);

    switch (type) {
      case Frame.ScreenMeta:
        if (payload.byteLength >= 8) {
          const pv = new DataView(ab, HEADER_SIZE, 8);
          state.codedW = pv.getUint16(0, false);
          state.codedH = pv.getUint16(2, false);
          state.physW = pv.getUint16(4, false) || state.codedW;
          state.physH = pv.getUint16(6, false) || state.codedH;
        }
        break;
      case Frame.VideoConfig:
        ensureWebCodecs(payload);
        break;
      case Frame.VideoKeyframe:
        feedH264(true, tsUs, payload);
        break;
      case Frame.VideoPFrame:
        feedH264(false, tsUs, payload);
        break;
      case Frame.VideoJPEG:
        feedJPEG(payload);
        break;
      case Frame.AudioConfig:
        if (payload.byteLength >= 8) {
          const av = new DataView(ab, HEADER_SIZE, 8);
          state.audio.configure(av.getUint32(0, false), av.getUint16(4, false), av.getUint16(6, false));
        }
        break;
      case Frame.AudioPacket:
        state.audio.feed(payload);
        break;
      case Frame.ClipboardEvent: {
        const text = new TextDecoder().decode(payload);
        if (text && navigator.clipboard && navigator.clipboard.writeText) {
          navigator.clipboard.writeText(text).catch(() => {});
        }
        $("text-input").placeholder = `Device clipboard: ${text.slice(0, 60)}`;
        break;
      }
      case Frame.Pong: {
        const sentMs = Number(tsUs) / 1000;
        const rtt = Math.max(0, Math.round(Date.now() - sentMs));
        state.rttMs = rtt;
        $("hud-rtt").textContent = `${rtt} ms`;
        break;
      }
    }
  }

  function sendWS(buf) {
    if (state.ws && state.ws.readyState === WebSocket.OPEN) {
      state.ws.send(buf);
    }
  }

  function stopActiveRecording() {
    if (state.recorder && state.recorder.state === "recording") {
      try { state.recorder.stop(); } catch {}
    }
    if (state.recordStream) {
      try { state.recordStream.getTracks().forEach((t) => t.stop()); } catch {}
      state.recordStream = null;
    }
    const btn = $("btn-record");
    if (btn) { btn.classList.remove("recording"); btn.textContent = "Record"; }
  }

  function disconnectStream() {
    stopActiveRecording();
    if (state.pingTimer) { clearInterval(state.pingTimer); state.pingTimer = null; }
    if (state.statsTimer) { clearInterval(state.statsTimer); state.statsTimer = null; }
    if (state.ws) {
      try { state.ws.close(); } catch {}
      state.ws = null;
    }
    state.activePointerId = null;
    state.lastTouchPoint = null;
    pendingJPEG = null;
    resetDecoder();
    state.audio.destroy();
    $("stream-dot").className = "status-dot";
    $("hud-decoder").textContent = "Disconnected";
    $("hud-fps").textContent = "0 fps";
    $("hud-rtt").textContent = "-- ms";
  }

  function connectDevice(serial) {
    if (state.gridWallOpen) closeGridWall();
    disconnectStream();
    if (state.activeSerial !== serial) {
      state.snapshot = null;
      highlightBox.style.display = "none";
      $("snapshot-meta").textContent = "No snapshot";
      $("tree-list").innerHTML = "";
    }
    state.activeSerial = serial;
    renderDeviceList();
    emptyStage.style.display = "none";
    canvasWrap.style.display = "inline-flex";
    highlightBox.style.display = "none";

    const url = new URL(location.href);
    url.searchParams.set("serial", serial);
    history.replaceState(null, "", url.toString());

    const wsProto = location.protocol === "https:" ? "wss:" : "ws:";
    const ws = new WebSocket(`${wsProto}//${location.host}/api/v1/devices/${encodeURIComponent(serial)}/stream`);
    ws.binaryType = "arraybuffer";
    state.ws = ws;
    $("stream-dot").className = "status-dot warn";
    $("hud-decoder").textContent = "Connecting...";

    ws.onopen = () => {
      $("stream-dot").className = "status-dot live";
      state.pingTimer = setInterval(() => sendWS(encodeFrame(Frame.Ping, 0, Date.now() * 1000)), 2500);
      pollPoolStats();
      state.statsTimer = setInterval(pollPoolStats, 3000);
    };
    ws.onmessage = (ev) => {
      if (ev.data instanceof ArrayBuffer) handleBinaryFrame(ev.data);
    };
    ws.onclose = () => {
      if (state.ws === ws) {
        if (state.pingTimer) { clearInterval(state.pingTimer); state.pingTimer = null; }
        if (state.statsTimer) { clearInterval(state.statsTimer); state.statsTimer = null; }
        state.activePointerId = null;
        state.lastTouchPoint = null;
        state.ws = null;
        $("stream-dot").className = "status-dot";
        $("hud-decoder").textContent = "Stream Closed";
      }
    };
  }

  function mapPoint(ev) {
    const rect = canvas.getBoundingClientRect();
    const w = state.codedW || canvas.width || 360;
    const h = state.codedH || canvas.height || 780;
    const rx = Math.max(0, Math.min(1, (ev.clientX - rect.left) / Math.max(1, rect.width)));
    const ry = Math.max(0, Math.min(1, (ev.clientY - rect.top) / Math.max(1, rect.height)));
    return { x: Math.floor(rx * (w - 1)), y: Math.floor(ry * (h - 1)), w, h };
  }

  // Boundary-overshoot hardened touch mapper (window listeners + pointercancel -> Up promotion)
  canvas.addEventListener("pointerdown", (ev) => {
    if (!state.ws || ev.button !== 0) return;
    state.audio.unlock();
    ev.preventDefault();
    state.activePointerId = ev.pointerId;
    const pt = mapPoint(ev);
    state.lastTouchPoint = pt;
    try { canvas.setPointerCapture(ev.pointerId); } catch {}
    sendWS(encodeTouch(TouchAction.Down, ev.pointerId, pt.x, pt.y, pt.w, pt.h));
  });

  window.addEventListener("pointermove", (ev) => {
    if (state.activePointerId !== ev.pointerId) return;
    const pt = mapPoint(ev);
    if (state.lastTouchPoint && state.lastTouchPoint.x === pt.x && state.lastTouchPoint.y === pt.y) return;
    state.lastTouchPoint = pt;
    sendWS(encodeTouch(TouchAction.Move, ev.pointerId, pt.x, pt.y, pt.w, pt.h));
  });

  function finishPointer(ev) {
    if (state.activePointerId !== ev.pointerId) return;
    const pt = mapPoint(ev);
    state.activePointerId = null;
    state.lastTouchPoint = null;
    sendWS(encodeTouch(TouchAction.Up, ev.pointerId, pt.x, pt.y, pt.w, pt.h));
  }
  window.addEventListener("pointerup", finishPointer);
  window.addEventListener("pointercancel", finishPointer);

  canvas.addEventListener("wheel", (ev) => {
    if (!state.ws) return;
    ev.preventDefault();
    const pt = mapPoint(ev);
    const mult = ev.deltaMode === 1 ? 32 : 1;
    sendWS(encodeScroll(pt.x, pt.y, pt.w, pt.h, -ev.deltaX * mult, -ev.deltaY * mult));
  }, { passive: false });

  function toggleRecord() {
    const btn = $("btn-record");
    if (state.recorder && state.recorder.state === "recording") {
      stopActiveRecording();
      return;
    }
    if (!state.activeSerial || !state.ws) return;
    if (typeof canvas.captureStream !== "function" || typeof window.MediaRecorder !== "function") {
      $("hud-decoder").textContent = "MediaRecorder unavailable";
      return;
    }
    const candidates = ["video/webm;codecs=vp9", "video/webm;codecs=vp8", "video/webm", "video/mp4"];
    const mime = typeof MediaRecorder.isTypeSupported === "function" ? (candidates.find((m) => MediaRecorder.isTypeSupported(m)) || "") : "";
    try {
      state.recordChunks = [];
      const stream = canvas.captureStream(60);
      state.recordStream = stream;
      const rec = mime ? new MediaRecorder(stream, { mimeType: mime }) : new MediaRecorder(stream);
      const ext = (mime || "").includes("mp4") ? "mp4" : "webm";
      rec.ondataavailable = (ev) => { if (ev.data && ev.data.size > 0) state.recordChunks.push(ev.data); };
      rec.onstop = () => {
        if (state.recordStream) {
          try { state.recordStream.getTracks().forEach((t) => t.stop()); } catch {}
          state.recordStream = null;
        }
        if (state.recordChunks.length === 0) return;
        const blob = new Blob(state.recordChunks, { type: mime || "video/webm" });
        const a = document.createElement("a");
        a.href = URL.createObjectURL(blob);
        a.download = `aero-ios-${state.activeSerial || "recording"}-${Date.now()}.${ext}`;
        a.click();
        setTimeout(() => URL.revokeObjectURL(a.href), 5000);
      };
      rec.start(250);
      state.recorder = rec;
      btn.classList.add("recording");
    } catch (err) {
      $("hud-decoder").textContent = `Record unsupported: ${err.message || err}`;
    }
  }
    btn.textContent = "Stop Rec";
  }

  function closeGridWall() {
    for (const item of state.wallStreams) {
      try { item.ws.close(); } catch {}
      try { if (item.decoder) item.decoder.close(); } catch {}
    }
    state.wallStreams = [];
    state.gridWallOpen = false;
    $("grid-wall").style.display = "none";
    $("grid-wall").innerHTML = "";
    $("btn-grid-wall").classList.remove("primary");
    if (state.activeSerial) {
      canvasWrap.style.display = "inline-flex";
    } else {
      emptyStage.style.display = "block";
    }
  }

  function openGridWall() {
    state.gridWallOpen = true;
    $("btn-grid-wall").classList.add("primary");
    canvasWrap.style.display = "none";
    emptyStage.style.display = "none";
    const wall = $("grid-wall");
    wall.innerHTML = "";
    wall.style.display = "grid";

    for (const d of state.devices) {
      const tile = document.createElement("div");
      tile.className = "wall-tile";
      tile.innerHTML = `<div class="wall-tile-head"><span>${escapeHtml(d.model || d.serial)}</span><span class="pill ok">${escapeHtml(d.osVersion || "iOS")}</span></div><canvas width="360" height="720"></canvas>`;
      const tc = tile.querySelector("canvas");
      const tctx = tc.getContext("2d");
      tile.onclick = () => { closeGridWall(); connectDevice(d.serial); };
      wall.appendChild(tile);

      const wsProto = location.protocol === "https:" ? "wss:" : "ws:";
      const ws = new WebSocket(`${wsProto}//${location.host}/api/v1/devices/${encodeURIComponent(d.serial)}/stream?readonly=1`);
      ws.binaryType = "arraybuffer";
      const entry = { ws, decoder: null, sps: null, needsKey: true, jpegBusy: false };
      state.wallStreams.push(entry);

      ws.onmessage = (ev) => {
        if (!(ev.data instanceof ArrayBuffer) || ev.data.byteLength < HEADER_SIZE) return;
        const view = new DataView(ev.data);
        const type = view.getUint8(1);
        const tsUs = view.getBigUint64(4, false);
        const pl = new Uint8Array(ev.data, HEADER_SIZE);
        if (type === Frame.VideoConfig && typeof window.VideoDecoder === "function") {
          entry.sps = new Uint8Array(pl);
          entry.needsKey = true;
          try { if (entry.decoder) entry.decoder.close(); } catch {}
          entry.decoder = new window.VideoDecoder({
            output: (f) => {
              if (tc.width !== f.displayWidth || tc.height !== f.displayHeight) { tc.width = f.displayWidth; tc.height = f.displayHeight; }
              tctx.drawImage(f, 0, 0, tc.width, tc.height);
              f.close();
            },
            error: () => { entry.needsKey = true; },
          });
          entry.decoder.configure({ codec: extractAvcCodec(entry.sps), optimizeForLatency: true });
        } else if ((type === Frame.VideoKeyframe || type === Frame.VideoPFrame) && entry.decoder && entry.decoder.state === "configured") {
          const isKey = type === Frame.VideoKeyframe;
          if (entry.needsKey && !isKey) return;
          if (isKey) entry.needsKey = false;
          let data = pl;
          if (isKey && entry.sps) {
            const m = new Uint8Array(entry.sps.byteLength + pl.byteLength);
            m.set(entry.sps, 0); m.set(pl, entry.sps.byteLength); data = m;
          }
          try { entry.decoder.decode(new window.EncodedVideoChunk({ type: isKey ? "key" : "delta", timestamp: Number(tsUs), data })); } catch { entry.needsKey = true; }
        } else if (type === Frame.VideoJPEG && !entry.jpegBusy) {
          entry.jpegBusy = true;
          createImageBitmap(new Blob([pl], { type: "image/jpeg" })).then((b) => {
            if (tc.width !== b.width || tc.height !== b.height) { tc.width = b.width; tc.height = b.height; }
            tctx.drawImage(b, 0, 0, tc.width, tc.height); b.close();
          }).catch(() => {}).finally(() => { entry.jpegBusy = false; });
        }
      };
    }
  }

  async function refreshDevices() {
    const res = await fetch("/api/v1/devices");
    const data = await res.json();
    state.devices = Array.isArray(data.devices) ? data.devices : [];
    $("device-count").textContent = String(state.devices.length);
    renderDeviceList();
    if (!state.activeSerial && state.devices.length === 1) {
      connectDevice(state.devices[0].serial);
    } else if (state.activeSerial && !state.ws && state.devices.some((d) => d.serial === state.activeSerial)) {
      connectDevice(state.activeSerial);
    }
  }

  function renderDeviceList() {
    const root = $("device-list");
    root.innerHTML = "";
    if (state.devices.length === 0) {
      root.innerHTML = `<div class="device-meta" style="padding:12px;">No iOS device or booted simulator detected.<br/>Plug in an iPhone via USB or boot an Xcode Simulator.</div>`;
      return;
    }
    for (const d of state.devices) {
      const card = document.createElement("div");
      card.className = "device-card" + (d.serial === state.activeSerial ? " active" : "");
      card.innerHTML = `
        <div class="device-title">
          <span>${escapeHtml(d.model || d.alias || "iOS Device")}</span>
          <span class="pill ok">${escapeHtml(d.osVersion || d.androidVersion || "iOS")}</span>
        </div>
        <div class="device-meta">${escapeHtml(d.serial)}</div>
        <div class="pill-row">
          <span class="pill">${escapeHtml(d.connectionType || "usb")}</span>
          ${d.width && d.height ? `<span class="pill">${d.width}x${d.height}</span>` : ""}
          ${d.iosControlEngine ? `<span class="pill ok">${escapeHtml(d.iosControlEngine)}</span>` : ""}
        </div>`;
      card.onclick = () => connectDevice(d.serial);
      root.appendChild(card);
    }
  }

  async function pollPoolStats() {
    if (!state.activeSerial) return;
    try {
      const res = await fetch("/api/v1/streams");
      const data = await res.json();
      const found = (data.streams || []).find((s) => s.serial === state.activeSerial);
      if (found) {
        $("hud-viewers").textContent = `${found.viewers} tab${found.viewers === 1 ? "" : "s"}`;
      }
    } catch {}
  }

  async function dumpUI() {
    if (!state.activeSerial) return;
    $("btn-dump-ui").disabled = true;
    $("snapshot-meta").textContent = "Dumping UI tree...";
    try {
      const res = await fetch(`/api/v1/devices/${encodeURIComponent(state.activeSerial)}/ui-tree`);
      const data = await res.json();
      if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
      state.snapshot = data;
      $("snapshot-meta").textContent = `${data.snapshotId || "-"} · ${data.dumpSource || "ios"} · ${(data.compactElements || []).length} els`;
      renderTree();
    } catch (err) {
      $("snapshot-meta").textContent = `Dump failed: ${err.message}`;
    } finally {
      $("btn-dump-ui").disabled = false;
    }
  }

  function renderTree() {
    const list = $("tree-list");
    list.innerHTML = "";
    const els = (state.snapshot && state.snapshot.compactElements) || [];
    const q = ($("tree-filter").value || "").trim().toLowerCase();
    for (const el of els) {
      const hay = `${el.ref} ${el.text || ""} ${el.contentDesc || ""} ${el.resourceId || ""} ${el.className || ""}`.toLowerCase();
      if (q && !hay.includes(q)) continue;
      const row = document.createElement("div");
      row.className = "el-row";
      row.innerHTML = `
        <div class="el-head">
          <span class="el-ref">${escapeHtml(el.ref)}</span>
          <span class="el-text">${escapeHtml(el.text || el.contentDesc || el.resourceId || el.className || "(unnamed)")}</span>
          <button data-tap="${escapeHtml(el.ref)}" style="padding:2px 6px;font-size:11px;">Tap</button>
        </div>
        <div class="el-sub">${escapeHtml(el.className || "")} · (${el.centerX}, ${el.centerY})</div>`;
      row.onmouseenter = () => showHighlight(el);
      row.onmouseleave = () => { highlightBox.style.display = "none"; };
      row.querySelector("button").onclick = async (ev) => {
        ev.stopPropagation();
        await fetch(`/api/v1/devices/${encodeURIComponent(state.activeSerial)}/action`, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ action: "tap", x: el.centerX, y: el.centerY }),
        });
      };
      list.appendChild(row);
    }
  }

  function showHighlight(el) {
    if (!state.snapshot || !el || !el.bounds) return;
    const sw = state.snapshot.width || state.physW || state.codedW || 1;
    const sh = state.snapshot.height || state.physH || state.codedH || 1;
    const cw = canvas.clientWidth;
    const ch = canvas.clientHeight;
    if (!cw || !ch) return;
    highlightBox.style.left = `${(el.bounds.left / sw) * cw}px`;
    highlightBox.style.top = `${(el.bounds.top / sh) * ch}px`;
    highlightBox.style.width = `${Math.max(4, ((el.bounds.right - el.bounds.left) / sw) * cw)}px`;
    highlightBox.style.height = `${Math.max(4, ((el.bounds.bottom - el.bounds.top) / sh) * ch)}px`;
    highlightBox.style.display = "block";
  }

  function escapeHtml(s) {
    return String(s).replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));
  }

  $("btn-refresh-devices").onclick = refreshDevices;
  $("btn-theme").onclick = () => {
    const cur = document.documentElement.getAttribute("data-theme");
    document.documentElement.setAttribute("data-theme", cur === "dark" ? "light" : "dark");
  };
  $("btn-open-tab").onclick = () => {
    const target = state.activeSerial ? `/?serial=${encodeURIComponent(state.activeSerial)}` : "/";
    window.open(target, "_blank", "noopener");
  };
  $("btn-audio").onclick = () => state.audio.toggleMute();
  $("btn-record").onclick = toggleRecord;
  $("btn-grid-wall").onclick = () => {
    if (state.gridWallOpen) closeGridWall();
    else openGridWall();
  };
  $("quality-select").onchange = (ev) => sendWS(encodeSetQuality(ev.target.value));
  $("btn-clipboard").onclick = () => {
    const text = $("text-input").value;
    if (!text) return;
    sendWS(encodeFrame(Frame.SetClipboard, 1, Date.now() * 1000, new TextEncoder().encode(text)));
    $("text-input").value = "";
  };
  $("btn-home").onclick = () => {
    if (!state.activeSerial) return;
    fetch(`/api/v1/devices/${encodeURIComponent(state.activeSerial)}/action`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ action: "keyEvent", keyCode: 3 }),
    });
  };
  $("btn-lock").onclick = () => sendWS(encodeFrame(Frame.DeviceCommand, DeviceCmd.ScreenPowerOff, Date.now() * 1000));
  $("btn-vol-up").onclick = () => sendWS(encodeFrame(Frame.DeviceCommand, DeviceCmd.VolumeUp, Date.now() * 1000));
  $("btn-vol-down").onclick = () => sendWS(encodeFrame(Frame.DeviceCommand, DeviceCmd.VolumeDown, Date.now() * 1000));
  $("btn-shot").onclick = () => {
    if (!state.activeSerial) return;
    const a = document.createElement("a");
    a.href = `/api/v1/devices/${encodeURIComponent(state.activeSerial)}/screenshot`;
    a.download = `aero-ios-${state.activeSerial}.png`;
    a.click();
  };
  $("btn-send-text").onclick = () => {
    const text = $("text-input").value;
    if (!text) return;
    sendWS(encodeFrame(Frame.TextInject, 0, Date.now() * 1000, new TextEncoder().encode(text)));
    $("text-input").value = "";
  };
  $("text-input").addEventListener("keydown", (ev) => {
    if (ev.key === "Enter") $("btn-send-text").click();
  });
  $("btn-dump-ui").onclick = dumpUI;
  $("tree-filter").addEventListener("input", renderTree);

  refreshDevices();
})();

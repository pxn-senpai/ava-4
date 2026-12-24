// Custom tsopen UI: talks to the Go desktop backend over JSON + WebSocket.
// No framework, no build step - the browser is the renderer.

const $ = (id) => document.getElementById(id);
const state = { sessions: [], current: null, speaking: {}, ptt: true, muted: false };

// ---- layout: column widths survive restarts via localStorage -------------
const LAYOUT_KEY = "tsopen.layout";
function restoreLayout() {
  let saved = {};
  try { saved = JSON.parse(localStorage.getItem(LAYOUT_KEY) || "{}"); } catch { saved = {}; }
  for (const [id, px] of Object.entries(saved)) {
    const el = document.getElementById(id);
    if (el) el.style.flexBasis = px + "px";
  }
}
function saveLayout() {
  const out = {};
  for (const id of ["servers", "channels", "members"]) {
    const el = document.getElementById(id);
    if (el) out[id] = el.getBoundingClientRect().width | 0;
  }
  localStorage.setItem(LAYOUT_KEY, JSON.stringify(out));
}

// Drag or arrow-key resize on every [role=separator].
function wireSplitters() {
  document.querySelectorAll(".splitter").forEach((sp, i) => {
    const target = sp.previousElementSibling;
    const step = (dx) => {
      const w = Math.max(120, Math.min(600, target.getBoundingClientRect().width + dx));
      target.style.flexBasis = w + "px";
      saveLayout();
    };
    sp.addEventListener("keydown", (e) => {
      if (e.key === "ArrowLeft") { step(-16); e.preventDefault(); }
      if (e.key === "ArrowRight") { step(16); e.preventDefault(); }
    });
    let x0 = 0;
    sp.addEventListener("pointerdown", (e) => {
      x0 = e.clientX;
      sp.setPointerCapture(e.pointerId);
      const move = (ev) => { step(ev.clientX - x0); x0 = ev.clientX; };
      sp.addEventListener("pointermove", move);
      sp.addEventListener("pointerup", () => sp.removeEventListener("pointermove", move), { once: true });
    });
    sp.dataset.index = i;
  });
}

// ---- theme ---------------------------------------------------------------
const THEME_KEY = "tsopen.theme";
function applyTheme(t) {
  document.body.dataset.theme = t;
  localStorage.setItem(THEME_KEY, t);
}
applyTheme(localStorage.getItem(THEME_KEY) || "dark");
$("theme").addEventListener("click", () =>
  applyTheme(document.body.dataset.theme === "dark" ? "light" : "dark"));

// ---- backend API ---------------------------------------------------------
// Per-process token injected by the Go bridge; every API call must present it.
const API_TOKEN = document.querySelector('meta[name="tsopen-token"]')?.content || "";

async function api(path, body, method = body === undefined ? "GET" : "POST") {
  const r = await fetch(path, {
    method,
    headers: body === undefined
      ? { "X-TSOPEN-Token": API_TOKEN }
      : { "content-type": "application/json", "X-TSOPEN-Token": API_TOKEN },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (!r.ok) throw new Error((await r.text()).trim() || r.statusText);
  return r.status === 204 ? null : r.json();
}

$("connect").addEventListener("submit", async (e) => {
  e.preventDefault();
  const f = new FormData(e.target);
  try {
    const view = await api("/api/session", {
      url: f.get("url"), name: f.get("name"), password: f.get("password"),
      identity: f.get("identity") || "",
    });
    state.current = view.url;
    render();
  } catch (err) { $("status").textContent = err.message; }
});

$("send").addEventListener("submit", async (e) => {
  e.preventDefault();
  const text = $("chat-text").value.trim();
  if (!text || !state.current) return;
  try { await api("/api/chat", { url: state.current, text }); $("chat-text").value = ""; }
  catch (err) { $("status").textContent = err.message; }
});

// ---- push-to-talk --------------------------------------------------------
let pttHeld = false; // true while the PTT key is down; gates mic upload
function setPTT(on) {
  if (!state.current || state.muted) return;
  api("/api/speak", { url: state.current, on }).catch(() => {});
}
$("hotkey").addEventListener("keydown", (e) => {
  e.preventDefault();
  $("hotkey").value = e.code;
});
const hotkeyCode = () => $("hotkey").value || "Space";
window.addEventListener("keydown", (e) => {
  if (e.repeat || e.code !== hotkeyCode()) return;
  const t = e.target;
  if (t instanceof HTMLInputElement || t instanceof HTMLSelectElement) return;
  if (state.ptt) { pttHeld = true; setPTT(true); e.preventDefault(); }
});
window.addEventListener("keyup", (e) => {
  if (state.ptt && e.code === hotkeyCode()) { pttHeld = false; setPTT(false); }
});

$("ptt").addEventListener("change", (e) => { state.ptt = e.target.checked; });
$("mute").addEventListener("change", (e) => {
  state.muted = e.target.checked;
  if (state.current) api("/api/mute", { url: state.current }).catch(() => {});
});

// ---- mic test: real getUserMedia level meter -----------------------------
$("mic-test").addEventListener("click", async () => {
  const btn = $("mic-test");
  if (btn.dataset.on === "1") { btn.dataset.on = ""; btn.textContent = "Test mic"; return; }
  btn.dataset.on = "1";
  btn.textContent = "Stop test";
  try {
    const stream = await navigator.mediaDevices.getUserMedia({ audio: true });
    const ctx = new AudioContext();
    const analyser = ctx.createAnalyser();
    ctx.createMediaStreamSource(stream).connect(analyser);
    const buf = new Float32Array(analyser.fftSize);
    const tick = () => {
      if (btn.dataset.on !== "1") { stream.getTracks().forEach((t) => t.stop()); ctx.close(); $("level").value = 0; return; }
      analyser.getFloatTimeDomainData(buf);
      let peak = 0;
      for (const v of buf) peak = Math.max(peak, Math.abs(v));
      $("level").value = peak;
      requestAnimationFrame(tick);
    };
    tick();
    stream.getAudioTracks().forEach((t) => {
      $("input").add(new Option(t.label || t.id, t.id, true, true));
      t.onended = () => t.label && $("input").remove([...$("input").options].find((o) => o.value === t.id));
    });
  } catch (err) { $("status").textContent = "mic: " + err.message; }
});

// ---- live microphone -----------------------------------------------------
// Streams PCM16 to the session while enabled; remote audio arrives over the
// events socket and is scheduled through an AudioContext.
let micLive = null; // { stream, ctx, proc }
$("mic-live").addEventListener("click", async () => {
  const btn = $("mic-live");
  if (micLive) {
    micLive.proc.disconnect();
    micLive.stream.getTracks().forEach((t) => t.stop());
    micLive.ctx.close();
    micLive = null;
    btn.setAttribute("aria-pressed", "false");
    btn.textContent = "Send mic";
    return;
  }
  try {
    const stream = await navigator.mediaDevices.getUserMedia({ audio: true });
    const ctx = new AudioContext();
    const proc = ctx.createScriptProcessor(2048, 1, 1);
    proc.onaudioprocess = (e) => {
      if (!state.current || state.muted || (state.ptt && !pttHeld)) return;
      sendMic(e.inputBuffer.getChannelData(0), ctx.sampleRate);
    };
    ctx.createMediaStreamSource(stream).connect(proc);
    proc.connect(ctx.destination); // keeps the processor alive; outputs silence
    micLive = { stream, ctx, proc };
    btn.setAttribute("aria-pressed", "true");
    btn.textContent = "Stop mic";
  } catch (err) { $("status").textContent = "mic: " + err.message; }
});

function sendMic(f32, rate) {
  let s = f32;
  if (rate !== 48000) { // linear resample to the wire rate
    const ratio = rate / 48000, n = Math.floor(f32.length / ratio);
    s = new Float32Array(n);
    for (let i = 0; i < n; i++) {
      const x = i * ratio, j = Math.floor(x), t = x - j;
      s[i] = f32[j] * (1 - t) + (f32[j + 1] ?? f32[j]) * t;
    }
  }
  const bytes = new Uint8Array(s.length * 2);
  for (let i = 0; i < s.length; i++) {
    const v = Math.max(-1, Math.min(1, s[i]));
    const q = v < 0 ? v * 0x8000 : v * 0x7fff;
    bytes[2 * i] = q & 0xff;
    bytes[2 * i + 1] = (q >> 8) & 0xff;
  }
  let bin = "";
  for (const byte of bytes) bin += String.fromCharCode(byte);
  api("/api/mic", { url: state.current, pcm: btoa(bin) }).catch(() => {});
}

// ---- playback of remote audio -------------------------------------------
let playCtx = null, playAt = 0;
function playPCM(b64) {
  try {
    if (!playCtx) {
      try { playCtx = new AudioContext({ sampleRate: 48000 }); }
      catch { playCtx = new AudioContext(); }
    }
    if (playCtx.state === "suspended") playCtx.resume();
    const bin = atob(b64);
    const bytes = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
    const i16 = new Int16Array(bytes.buffer);
    const buf = playCtx.createBuffer(1, i16.length, 48000);
    const ch = buf.getChannelData(0);
    for (let i = 0; i < i16.length; i++) ch[i] = i16[i] / 32768;
    const src = playCtx.createBufferSource();
    src.buffer = buf;
    src.connect(playCtx.destination);
    const now = playCtx.currentTime;
    // Jitter buffer: stay 50 ms ahead, resync if lag grows past 500 ms.
    if (playAt < now + 0.05 || playAt > now + 0.5) playAt = now + 0.05;
    src.start(playAt);
    playAt += buf.duration;
  } catch (err) { $("status").textContent = "audio: " + err.message; }
}

// ---- screen share --------------------------------------------------------
// Capture the display, draw to a canvas, POST JPEG frames. The session drops
// frames unless the server accepted the share request, so failures surface
// as a status line and the button returns to off.
let shareStop = null;
$("share").addEventListener("click", async () => {
  const btn = $("share");
  if (shareStop) { shareStop(); return; }
  const url = state.current;
  if (!url) return;
  let stream;
  try {
    stream = await navigator.mediaDevices.getDisplayMedia({ video: true });
    await api("/api/share", { url, on: true });
  } catch (err) { $("status").textContent = "share: " + err.message; return; }
  btn.setAttribute("aria-pressed", "true");
  btn.textContent = "Stop sharing";
  const track = stream.getVideoTracks()[0];
  const cv = document.createElement("canvas");
  const cx = cv.getContext("2d");
  const vid = document.createElement("video");
  vid.srcObject = stream; vid.muted = true; await vid.play().catch(() => {});
  shareStop = () => {
    clearInterval(timer);
    track.onended = null;
    stream.getTracks().forEach((t) => t.stop());
    shareStop = null;
    btn.setAttribute("aria-pressed", "false");
    btn.textContent = "Share screen";
    api("/api/share", { url, on: false }).catch(() => {});
  };
  track.onended = () => shareStop && shareStop();
  const timer = setInterval(async () => {
    if (!shareStop) return;
    const s = track.getSettings();
    const w = Math.min(s.width || 1280, 1280);
    const h = Math.round((s.height || 720) * (w / (s.width || 1280)));
    if (cv.width !== w || cv.height !== h) { cv.width = w; cv.height = h; }
    if (!vid.videoWidth) return;
    cx.drawImage(vid, 0, 0, w, h);
    const blob = await new Promise((r) => cv.toBlob(r, "image/jpeg", 0.6));
    if (!blob || !shareStop) return;
    const jpeg = new Uint8Array(await blob.arrayBuffer());
    if (jpeg.length > 256 * 1024) return;
    let bin = "";
    for (let i = 0; i < jpeg.length; i += 0x8000) bin += String.fromCharCode.apply(null, jpeg.subarray(i, i + 0x8000));
    api("/api/video", { url, jpeg: btoa(bin) }).catch(() => {});
  }, 200);
});

// ---- channel administration ----------------------------------------------
// Server rejects these for anyone without the edit-channels permission, so
// the buttons stay visible and simply surface the server's error.
function chanEdit(url, action, id, fields) {
  api("/api/channel", Object.assign({ url, action, id }, fields))
    .catch((err) => { $("status").textContent = err.message; });
}
function ask(label, val) {
  const out = prompt(label, val || "");
  return out === null ? undefined : out;
}
// memberTools renders moderation buttons for another member. The server
// enforces rank and PermKick; the UI just hides buttons it knows are denied.
function memberTools(url, m) {
  const box = document.createElement("span");
  box.className = "chan-tools";
  const btn = (label, title, fn) => {
    const b = document.createElement("button");
    b.type = "button"; b.className = "ghost"; b.textContent = label;
    b.title = title; b.setAttribute("aria-label", title);
    b.addEventListener("click", (e) => { e.stopPropagation(); fn(); });
    return b;
  };
  box.append(
    btn(m.muted ? "🔇" : "🎙", m.muted ? "Unmute" : "Mute",
      () => api("/api/mod", { url, action: m.muted ? "unmute" : "mute", target: m.sessionId })
        .catch((err) => { $("status").textContent = err.message; })),
    btn("⏏", "Kick", () => {
      if (confirm(`Kick ${m.name}?`))
        api("/api/mod", { url, action: "kick", target: m.sessionId })
          .catch((err) => { $("status").textContent = err.message; });
    }),
    btn("🚫", "Ban", () => {
      const hours = ask("Ban duration in hours (0 = forever)", "1");
      if (hours === undefined) return;
      if (confirm(`Ban ${m.name} for ${Number(hours) ? hours + "h" : "ever"}?`))
        api("/api/mod", { url, action: "ban", target: m.sessionId, duration: Math.round(Number(hours) * 3600) })
          .catch((err) => { $("status").textContent = err.message; });
    }),
  );
  return box;
}

function chanTools(url, c) {
  const box = document.createElement("span");
  box.className = "chan-tools";
  const btn = (label, title, fn) => {
    const b = document.createElement("button");
    b.type = "button"; b.className = "ghost"; b.textContent = label;
    b.title = title; b.setAttribute("aria-label", title);
    b.addEventListener("click", (e) => { e.stopPropagation(); fn(); });
    return b;
  };
  box.append(
    btn("✎", "Rename channel", () => {
      const name = ask("New name", c.name);
      if (name) chanEdit(url, "edit", c.id, { name });
    }),
    btn("↕", "Reorder channel", () => {
      const order = ask("Position (0 = first)", String(c.order));
      if (order !== undefined) chanEdit(url, "move", c.id, { order: Number(order) });
    }),
    btn("🗑", "Delete channel", () => {
      if (confirm(`Delete ${c.name}?`)) chanEdit(url, "delete", c.id);
    }),
  );
  return box;
}
$("chan-add").addEventListener("click", () => {
  const name = ask("Channel name");
  if (name) chanEdit(state.current, "create", 0, { name });
});

// ---- roles ---------------------------------------------------------------
// The roles dialog lists every identity the server knows, config-pinned ones
// included, and lets an admin/moderator grant roles on identities the config
// does not pin. The server re-checks every action; this UI only hides buttons
// it can already tell are hopeless.
async function renderRoles() {
  const url = state.current;
  const $r = $("roles-status");
  let data;
  try {
    data = await api(`/api/roles?url=${encodeURIComponent(url)}`);
  } catch (err) {
    $r.textContent = err.message;
    $("role-rows").replaceChildren();
    return;
  }
  $r.textContent = "";
  const me = (state.sessions.find((x) => x.url === url) || {});
  const rows = (data.users || []).map((u) => {
    const tr = document.createElement("tr");
    const td = (txt, cls) => {
      const c = document.createElement("td");
      if (cls) c.className = cls;
      c.textContent = txt;
      return c;
    };
    tr.append(
      td(u.identity.slice(0, 12) + "…", "mono"),
      td(u.name || (u.online ? "online" : ""), ""),
      td(u.role + (u.source === "config" ? " (config)" : "") + (u.online ? " · online" : "")),
    );
    const act = document.createElement("td");
    if (u.source !== "config") {
      const sel = document.createElement("select");
      sel.setAttribute("aria-label", `Role for ${u.identity.slice(0, 12)}`);
      for (const r of data.roles || []) sel.append(new Option(r, r));
      sel.value = u.role;
      sel.addEventListener("change", () => {
        api("/api/grant", { url, identity: u.identity, role: sel.value })
          .then(() => { $r.textContent = `role set: ${sel.value}`; render(); })
          .catch((err) => { $r.textContent = err.message; sel.value = u.role; });
      });
      act.append(sel);
    }
    tr.append(act);
    return tr;
  });
  $("role-rows").replaceChildren(...rows);

  const pick = $("grant-role");
  pick.replaceChildren(...(data.roles || []).map((r) => new Option(r, r)));
  $("grant-apply").onclick = () => {
    const who = $("grant-who").value.trim();
    if (!who) return;
    api("/api/grant", { url, identity: who, role: pick.value })
      .then(async () => { $r.textContent = "granted"; $("grant-who").value = ""; await renderRoles(); render(); })
      .catch((err) => { $r.textContent = err.message; });
  };
}

$("roles-open").addEventListener("click", () => {
  if (!state.current) return;
  $("roles").showModal();
  renderRoles();
});

// ---- render --------------------------------------------------------------
function render() {
  const s = state.sessions.find((x) => x.url === state.current) || state.sessions[0];

  const list = $("server-list");
  list.replaceChildren(...state.sessions.map((x) => {
    const li = document.createElement("li");
    li.textContent = x.url;
    li.tabIndex = 0;
    li.setAttribute("role", "option");
    li.setAttribute("aria-selected", String(x.url === state.current));
    li.addEventListener("click", () => { state.current = x.url; render(); });
    const leave = document.createElement("button");
    leave.type = "button";
    leave.className = "ghost";
    leave.textContent = "⏻";
    leave.title = "Disconnect";
    leave.setAttribute("aria-label", `Disconnect ${x.url}`);
    leave.addEventListener("click", (e) => {
      e.stopPropagation();
      api(`/api/session?url=${encodeURIComponent(x.url)}`, undefined, "DELETE")
        .then(() => { if (state.current === x.url) state.current = null; })
        .catch((err) => { $("status").textContent = err.message; });
    });
    li.append(" ", leave);
    return li;
  }));

  if (!s) {
    state.current = null;
    $("channel-list").replaceChildren();
    $("member-list").replaceChildren();
    $("stage").hidden = true;
    $("stats").textContent = "";
    $("status").textContent = "no session";
    return;
  }
  state.current = s.url;

  const ch = $("channel-list");
  ch.replaceChildren(...(s.channels || []).map((c) => {
    const li = document.createElement("li");
    li.tabIndex = 0;
    li.setAttribute("role", "option");
    li.setAttribute("aria-selected", String(c.id === s.channel));
    li.textContent = `${c.id === s.channel ? "▸ " : ""}${c.name}${c.users ? " (" + c.users + ")" : ""}`;
    const enter = () => c.id !== s.channel &&
      api("/api/join", { url: s.url, channel: c.id }).catch((err) => { $("status").textContent = err.message; });
    li.addEventListener("click", enter);
    li.addEventListener("keydown", (e) => { if (e.key === "Enter") enter(); });
    if (c.id) li.append(" ", chanTools(s.url, c));
    return li;
  }));

  const mem = $("member-list");
  mem.replaceChildren(...(s.members || []).map((m) => {
    const li = document.createElement("li");
    const talking = (s.speaking || {})[m.sessionId];
    li.className = talking ? "talking" : "";
    li.textContent = `${talking ? "🔊 " : ""}${m.name}${m.muted ? " (muted)" : ""}${m.sharing ? " · sharing" : ""}`;
    if (m.sessionId !== s.selfId) li.append(" ", memberTools(s.url, m));
    return li;
  }));

  // Stage mirrors the server's share flags: gone the moment nobody shares.
  const stage = $("stage");
  const remoteSharing = (s.members || []).some((m) => m.sharing && m.sessionId !== s.selfId);
  if (!remoteSharing || stage.dataset.url !== s.url) {
    stage.hidden = true;
    stage.removeAttribute("src");
  }

  $("stats").textContent = `recv ${s.recv || 0} · lost ${s.lost || 0}`;
  $("status").textContent = s.members ? `connected to ${s.url}` : `connecting to ${s.url}`;
}

// ---- live events ---------------------------------------------------------
function connectEvents() {
  const proto = location.protocol === "https:" ? "wss:" : "ws:";
  const ws = new WebSocket(`${proto}//${location.host}/api/events?token=${encodeURIComponent(API_TOKEN)}`);
  ws.onmessage = (ev) => {
    const msg = JSON.parse(ev.data);
    if (msg.type === "state") { state.sessions = msg.sessions; render(); }
    else if (msg.type === "audio") {
      if (msg.url === state.current) playPCM(msg.pcm);
    }
    else if (msg.type === "chat") {
      const li = document.createElement("li");
      li.textContent = `${msg.from}: ${msg.text}`;
      $("chat-log").append(li);
    }
    else if (msg.type === "video") {
      // Bridge caches the newest frame per session; swap src to pull it.
      // Only one share is visible at a time - the selected session's.
      if (msg.url !== state.current) return;
      const img = $("stage");
      img.src = `/api/video?url=${encodeURIComponent(msg.url)}&t=${Date.now()}&token=${encodeURIComponent(API_TOKEN)}`;
      img.dataset.url = msg.url;
      img.hidden = false;
      img.alt = `screen share from ${msg.from}`;
    }
  };
  ws.onclose = () => setTimeout(connectEvents, 1000);
}

restoreLayout();
wireSplitters();
connectEvents();

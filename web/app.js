'use strict';
const $ = (id) => document.getElementById(id);
const CHUNK = 8 << 20;
const ua = navigator.userAgent;
// iPadOS Safari says it's a Mac; touch points give it away.
const kind = /iPhone|iPod/.test(ua) ? 'iphone'
  : /iPad/.test(ua) || (/Macintosh/.test(ua) && navigator.maxTouchPoints > 1) ? 'ipad'
  : /Android/.test(ua) ? 'phone' : 'computer';
const KIND_NAME = { iphone: 'iPhone', ipad: 'iPad', phone: 'Phone', computer: 'Computer' };
const isApple = kind === 'iphone' || kind === 'ipad';

let state = null, stream = null, online = true;
let held = null;                 // {files, text} waiting for a device to be chosen
let linkIndex = 0;               // which of the PC's addresses the QR code shows
const uploads = new Map();       // transfer id -> upload running in this page
const pace = new Map();          // transfer id -> recent progress, for speed
let known = null;                // incoming transfers already announced

// ---- small helpers ----
function el(tag, props = {}, ...kids) {
  const n = document.createElement(tag);
  for (const [k, v] of Object.entries(props)) {
    if (v == null || v === false) continue;
    if (k.startsWith('on')) n.addEventListener(k.slice(2), v);
    else if (k in n && k !== 'list') n[k] = v;
    else n.setAttribute(k, v);
  }
  n.append(...kids.filter((k) => k != null && k !== false));
  return n;
}
const NS = 'http://www.w3.org/2000/svg';
function svg(tag, attrs = {}, ...kids) {
  const n = document.createElementNS(NS, tag);
  for (const [k, v] of Object.entries(attrs)) n.setAttribute(k, v);
  n.append(...kids);
  return n;
}
function icon(k) {
  const shapes = {
    iphone: ['0 0 36 62', 'M8 2h20a6 6 0 0 1 6 6v46a6 6 0 0 1-6 6H8a6 6 0 0 1-6-6V8a6 6 0 0 1 6-6zM14 8h8'],
    phone: ['0 0 36 62', 'M7 2h22a5 5 0 0 1 5 5v48a5 5 0 0 1-5 5H7a5 5 0 0 1-5-5V7a5 5 0 0 1 5-5zM18 8v.1'],
    ipad: ['0 0 50 62', 'M7 2h36a5 5 0 0 1 5 5v48a5 5 0 0 1-5 5H7a5 5 0 0 1-5-5V7a5 5 0 0 1 5-5zM19 54h12'],
    pc: ['0 0 78 62', 'M6 4h66a4 4 0 0 1 4 4v36a4 4 0 0 1-4 4H6a4 4 0 0 1-4-4V8a4 4 0 0 1 4-4zM39 48v10M25 59h28'],
  };
  const [box, d] = shapes[k] || shapes.pc;
  return svg('svg', { viewBox: box, class: 'dev', 'aria-hidden': 'true' }, svg('path', { d }));
}
function size(n) {
  if (n < 1000) return n + ' B';
  const u = ['KB', 'MB', 'GB', 'TB'];
  let i = -1;
  do { n /= 1000; i++; } while (n >= 999.5 && i < 3);
  return (n < 10 ? n.toFixed(1) : Math.round(n)) + ' ' + u[i];
}
const count = (n, word) => n + ' ' + word + (n === 1 ? '' : 's');
const wait = (ms) => new Promise((r) => setTimeout(r, ms));
let toastTimer;
function toast(msg) {
  $('toast').textContent = msg;
  $('toast').classList.add('on');
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => $('toast').classList.remove('on'), 3500);
}
async function api(method, url, body) {
  let r;
  try {
    r = await fetch(url, { method, headers: { 'X-Toss': '1' }, body: body === undefined ? undefined : JSON.stringify(body) });
  } catch {
    throw new Error("Can't reach your PC. Check that Toss is running there.");
  }
  const data = await r.json().catch(() => ({}));
  if (!r.ok) throw Object.assign(new Error(data.error || 'Something went wrong. Try again.'), { status: r.status });
  return data;
}
const attempt = (p) => p.catch((e) => toast(e.message));
const device = (id) => state.devices.find((d) => d.id === id) || { name: 'Removed device', kind: 'pc' };
const isPC = () => state.me === 'pc';

// ---- start and pairing ----
async function start() {
  const hash = new URLSearchParams(location.hash.slice(1));
  if (location.hash) history.replaceState(null, '', location.pathname);
  try {
    if (hash.has('h')) await pair({ handoff: hash.get('h') });
    try {
      state = await api('GET', '/api/state');
    } catch (e) {
      if (e.status !== 401) throw e;
      if (!hash.has('p')) return showJoin('');
      await pair({ key: hash.get('p') });
      state = await api('GET', '/api/state');
    }
    showApp();
    if (hash.has('p')) moveToStableName();
  } catch (e) {
    showJoin(e.message);
    if (!e.status) { await wait(3000); if (!$('join').hidden) start(); }
  }
}
const pair = (how) => api('POST', '/api/pair', { ...how, name: KIND_NAME[kind], kind });

// The IP address in the QR code can change; the PC's .local name doesn't.
// Move there if this network supports it, so bookmarks keep working.
function moveToStableName() {
  if (!state.stable || !/^[\d.]+$/.test(location.hostname)) return;
  const probe = new Image();
  const timer = setTimeout(() => { probe.onload = null; }, 5000);
  probe.onload = async () => {
    clearTimeout(timer);
    if (uploads.size) return;
    try {
      const { code } = await api('POST', '/api/handoff');
      location.href = state.stable + '/#h=' + code;
    } catch { /* staying on the IP address is fine */ }
  };
  probe.src = state.stable + '/dot.gif?' + Date.now();
}
function showJoin(msg) {
  stream?.close();
  stream = null;
  for (const d of document.querySelectorAll('dialog[open]')) d.close();
  $('app').hidden = true;
  $('join').hidden = false;
  $('join-error').textContent = msg;
}
$('join-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const code = $('code').value.replace(/\D/g, '');
  if (code.length !== 6) { $('join-error').textContent = 'The code has six digits.'; return; }
  try {
    await pair({ code });
    $('code').value = '';
    state = await api('GET', '/api/state');
    showApp();
    moveToStableName();
  } catch (err) { $('join-error').textContent = err.message; }
});
function showApp() {
  $('join').hidden = true;
  $('app').hidden = false;
  render();
  connect();
}
function connect() {
  stream?.close();
  const es = stream = new EventSource('/api/events');
  es.onmessage = (e) => { setOnline(true); state = JSON.parse(e.data); render(); };
  es.onerror = async () => {
    if (es !== stream) return;
    es.close();
    try {
      await api('GET', '/api/state');
    } catch (err) {
      if (es !== stream) return;
      if (err.status === 401) return showJoin('This device was removed. Pair it again to keep using Toss.');
      setOnline(false);
    }
    await wait(1500);
    if (es === stream) connect();
  };
}
function setOnline(v) {
  online = v;
  $('offline').hidden = v;
}
// iOS freezes background tabs, so catch up the moment we're visible again.
document.addEventListener('visibilitychange', () => {
  if (document.hidden || !stream) return;
  connect();
  for (const u of uploads.values()) u.wake?.();
});

// ---- choosing what to send ----
let pickTarget = null;
$('picker').addEventListener('change', () => {
  const files = [...$('picker').files];
  $('picker').value = '';
  if (files.length && pickTarget) send(pickTarget, { files });
});
function choose(id) {
  if (held) {
    const what = held;
    setHeld(null);
    send(id, what);
    return;
  }
  pickTarget = id;
  $('picker').click();
}
function setHeld(what) {
  held = what;
  $('held').hidden = !what;
  if (what) {
    const label = what.files?.length ? count(what.files.length, 'file') + ' ready' : 'Text ready';
    $('held').replaceChildren(el('span', {}, label + '. Pick a device to send to.'), el('button', { onclick: () => setHeld(null) }, 'Cancel'));
  }
  renderPeers();
}
function offer(what) {
  const peers = state.devices.filter((d) => d.id !== state.me);
  if (!peers.length) return toast('Add a device first.');
  if (peers.length === 1) send(peers[0].id, what);
  else setHeld(what);
}
let textTarget = null;
function askText(id) {
  textTarget = id;
  $('text-title').textContent = 'Send text to ' + device(id).name;
  $('text-dialog').returnValue = '';
  $('text-dialog').showModal();
  $('text').focus();
}
$('text-dialog').addEventListener('close', () => {
  const text = $('text').value;
  if ($('text-dialog').returnValue === 'yes' && text.trim()) send(textTarget, { text });
});

async function filesFrom(data) {
  // Entries must be read before the first await; the browser empties the list after.
  const entries = [...(data.items || [])].filter((i) => i.kind === 'file').map((i) => i.webkitGetAsEntry?.());
  const plain = [...data.files];
  if (!entries.some((e) => e?.isDirectory)) return plain;
  const out = [];
  const walk = async (entry) => {
    if (entry.isFile) return out.push(await new Promise((ok, no) => entry.file(ok, no)));
    const reader = entry.createReader();
    for (;;) {
      const batch = await new Promise((ok, no) => reader.readEntries(ok, no));
      if (!batch.length) return;
      for (const e of batch) await walk(e);
    }
  };
  for (const e of entries) if (e) await walk(e);
  return out;
}
async function take(data, id) {
  const text = data.getData('text/plain');
  try {
    const files = await filesFrom(data);
    const what = files.length ? { files } : text.trim() ? { text } : null;
    if (!what) return;
    if (id) send(id, what); else offer(what);
  } catch { toast("Those files couldn't be read."); }
}
addEventListener('dragover', (e) => {
  e.preventDefault();
  const over = e.target.closest?.('.peer');
  for (const p of document.querySelectorAll('.peer')) p.classList.toggle('over', p === over);
});
const clearOver = () => document.querySelectorAll('.over').forEach((p) => p.classList.remove('over'));
addEventListener('dragleave', (e) => { if (!e.relatedTarget) clearOver(); });
addEventListener('drop', (e) => {
  e.preventDefault();
  clearOver();
  if (state && !$('app').hidden) take(e.dataTransfer, e.target.closest?.('.peer')?.dataset.id);
});
addEventListener('paste', (e) => {
  if (!state || $('app').hidden || e.target.closest?.('input,textarea')) return;
  e.preventDefault();
  take(e.clipboardData);
});

// ---- sending ----
async function send(to, { files = [], text = '' }) {
  let made;
  try {
    made = await api('POST', '/api/transfers', { to, text, files: files.map((f) => ({ name: f.name, size: f.size })) });
  } catch (e) {
    if (text) setHeld({ text });
    else if (!e.status) setHeld({ files });
    return toast(e.message);
  }
  if (text) $('text').value = '';
  if (!files.length) return toast('Sent to ' + device(to).name + '.');
  const job = { cancelled: false, error: '' };
  uploads.set(made.id, job);
  try {
    for (let i = 0; i < files.length; i++) await sendFile(files[i], made.files[i], job);
  } catch (e) {
    job.error = e.message;
    if (!job.cancelled) { toast(e.message); renderTransfers(); return; } // keep the entry so the reason stays visible
  }
  uploads.delete(made.id);
}
async function sendFile(file, id, job) {
  let offset = 0, tries = 0;
  for (;;) {
    if (job.cancelled) throw new Error('Cancelled.');
    const stop = job.stop = new AbortController();
    const timer = setTimeout(() => stop.abort(), 120000);
    let r;
    try {
      // Reading first separates "file is gone" from "network is gone".
      const part = await file.slice(offset, offset + CHUNK).arrayBuffer().catch(() => {
        throw Object.assign(new Error(file.name + " can't be read any more. Send it again."), { fatal: true });
      });
      r = await fetch('/api/files/' + id + '?offset=' + offset, { method: 'PUT', headers: { 'X-Toss': '1' }, body: part, signal: stop.signal });
      const data = await r.json();
      if (r.ok || r.status === 409) {
        offset = data.received;
        tries = 0;
        if (data.done) return;
        continue;
      }
      throw Object.assign(new Error(data.error || 'Sending failed.'), { fatal: r.status < 500 || r.status === 507 });
    } catch (e) {
      if (e.fatal) throw e;
      // Wi-Fi drop or locked phone: keep trying from where it stopped.
      if (++tries > 200) throw new Error('Lost the connection to your PC. Send it again.');
      await Promise.race([wait(Math.min(500 * tries, 5000)), new Promise((ok) => { job.wake = ok; })]);
    } finally { clearTimeout(timer); }
  }
}
function removeTransfer(t) {
  const job = uploads.get(t.id);
  if (job) { job.cancelled = true; job.stop?.abort(); job.wake?.(); uploads.delete(t.id); }
  attempt(api('DELETE', '/api/transfers/' + t.id));
}
addEventListener('beforeunload', (e) => {
  if ([...uploads.values()].some((u) => !u.error)) e.preventDefault();
});

// ---- drawing ----
function render() {
  announce();
  renderPeers();
  renderTransfers();
  if ($('devices-dialog').open) renderDevices();
}
function announce() {
  const arrived = state.transfers.filter((t) => !t.out && t.complete);
  if (known) {
    for (const t of arrived) {
      if (known.has(t.id)) continue;
      const msg = title(t) + ' from ' + device(t.peer).name;
      toast(msg);
      if (document.hidden) document.title = '● Toss';
      if (document.hidden && 'Notification' in window && Notification.permission === 'granted') {
        const n = new Notification('Toss', { body: msg, icon: 'icon-180.png' });
        n.onclick = () => { focus(); n.close(); };
      }
    }
  }
  known = new Set(arrived.map((t) => t.id));
}
document.addEventListener('visibilitychange', () => { if (!document.hidden) document.title = 'Toss'; });

const totals = (t) => t.files.reduce((a, f) => [a[0] + f.received, a[1] + f.size], [0, 0]);
const fraction = (t) => { const [a, b] = totals(t); return b ? a / b : t.complete ? 1 : 0; };

// Rebuilds a keyed list only where something really changed, so buttons don't
// vanish under a finger while progress updates stream in.
function keyed(box, items, key, sig, build) {
  const old = new Map([...box.children].map((n) => [n.dataset.id, n]));
  let at = box.firstElementChild;
  for (const it of items) {
    let n = old.get(key(it));
    const s = sig(it);
    if (!n || n.sig !== s) {
      const fresh = build(it);
      fresh.dataset.id = key(it);
      fresh.sig = s;
      if (n) { if (at === n) at = fresh; n.replaceWith(fresh); }
      n = fresh;
    }
    old.delete(key(it));
    if (n === at) at = at.nextElementSibling;
    else box.insertBefore(n, at);
  }
  for (const n of old.values()) n.remove();
}

function renderPeers() {
  const peers = state.devices.filter((d) => d.id !== state.me);
  const me = device(state.me);
  $('me').replaceChildren(icon(me.kind), me.name);
  const first = isPC() && !peers.length;
  $('first').hidden = !first;
  $('peers').hidden = first;
  if (first) {
    const s = JSON.stringify([state.pair, linkIndex]);
    if ($('first').sig !== s) { $('first').sig = s; $('first').replaceChildren(pairCard()); }
  }
  keyed($('peers'), peers, (d) => d.id, (d) => JSON.stringify([d, !!held]), (d) => el('div', { className: 'peer' + (d.online ? '' : ' away') + (held ? ' aim' : '') },
    el('button', { className: 'toss', onclick: () => choose(d.id) }, icon(d.kind), el('strong', {}, d.name),
      held ? el('span', { className: 'go' }, 'Send here') : el('span', {}, d.online ? 'Send files' : 'Away, gets it later')),
    el('button', { className: 'quiet', onclick: () => askText(d.id), 'aria-label': 'Send text to ' + d.name }, 'Send text')));
  drawArcs();
}
function drawArcs() {
  const box = $('court').getBoundingClientRect();
  const from = $('me').getBoundingClientRect();
  const sx = from.left + from.width / 2 - box.left, sy = from.top - box.top - 6;
  const parts = [];
  for (const p of $('peers').children) {
    const r = p.getBoundingClientRect();
    if (!r.width) continue;
    const ex = r.left + r.width / 2 - box.left, ey = r.bottom - box.top + 12;
    if (ey > sy - 20) continue;
    const bend = ex < sx - 10 ? -1 : 1;
    const path = svg('path', { d: `M${sx} ${sy}Q${ex + bend * 26} ${sy - (sy - ey) * .35} ${ex} ${ey}` });
    parts.push(path);
    const len = path.getTotalLength();
    for (const t of state.transfers) {
      if (t.peer !== p.dataset.id || t.complete) continue;
      const f = fraction(t), at = path.getPointAtLength(len * (t.out ? f : 1 - f));
      parts.push(svg('circle', { cx: at.x, cy: at.y, r: 11 }));
    }
  }
  $('arcs').replaceChildren(...parts);
}
new ResizeObserver(() => { if (state && !$('app').hidden) drawArcs(); }).observe($('court'));

function title(t) {
  if (!t.files.length) return /^https?:\/\/\S+$/i.test(t.text.trim()) ? 'Link' : 'Text';
  if (t.files.length === 1) return t.files[0].name;
  const kinds = new Set(t.files.map((f) => f.view));
  return count(t.files.length, kinds.size === 1 && kinds.has('image') ? 'photo' : kinds.size === 1 && kinds.has('video') ? 'video' : 'file');
}
function status(t) {
  const who = (t.out ? 'To ' : 'From ') + device(t.peer).name;
  if (!t.files.length) return who + (t.out && !t.seen && t.peer !== 'pc' ? ' · Not opened yet' : '');
  const [got, all] = totals(t);
  if (!t.complete) {
    const job = uploads.get(t.id);
    if (job?.error) return who + ' · ' + job.error;
    const p = pace.get(t.id);
    const idle = p && Date.now() - p.moved > 6000;
    let s = `${who} · ${size(got)} of ${size(all)}`;
    if (idle) return s + (t.out && !job ? ' · Stopped. Send it again.' : ' · Paused, will continue');
    if (p?.speed > 0) {
      const left = (all - got) / p.speed;
      s += ` · ${size(p.speed)}/s` + (left > 3 ? ' · ' + (left < 90 ? Math.ceil(left) + ' s' : Math.ceil(left / 60) + ' min') + ' left' : '');
    }
    return s;
  }
  if (t.out) return `${who} · ${size(all)} · ` + (t.delivered ? 'Delivered' : 'Waiting for pickup');
  return `${who} · ${size(all)}` + (isPC() ? ' · Saved in Downloads' : '');
}
function measure(t) {
  const [got] = totals(t), now = Date.now();
  let p = pace.get(t.id);
  if (!p) pace.set(t.id, p = { got, at: now, moved: now, speed: 0 });
  if (got > p.got) p.moved = now;
  if (now - p.at >= 700 && got > p.got) {
    const s = (got - p.got) * 1000 / (now - p.at);
    p.speed = p.speed ? p.speed * .6 + s * .4 : s;
    p.got = got; p.at = now;
  }
}
function renderTransfers() {
  keyed($('transfers'), state.transfers, (t) => t.id,
    (t) => JSON.stringify([t.complete, t.delivered, t.seen, device(t.peer).name]), buildTransfer);
  for (const t of state.transfers) if (!t.complete) measure(t);
  tick();
  $('empty').textContent = state.transfers.length ? '' : isPC()
    ? 'Nothing yet. Drop files on a device, or paste with Ctrl+V. What you receive is saved in Downloads, in the Toss folder.'
    : 'Nothing yet. Tap a device to send photos or files.';
  // Text counts as read once it has been on screen.
  if (!document.hidden) for (const t of state.transfers) if (!t.out && !t.files.length && !t.seen) { t.seen = true; api('POST', `/api/transfers/${t.id}/seen`).catch(() => {}); }
}
function tick() {
  if (!state) return;
  for (const n of $('transfers').children) {
    const t = state.transfers.find((x) => x.id === n.dataset.id);
    if (!t) continue;
    const s = status(t), sub = n.querySelector('.sub'), bar = n.querySelector('.track i');
    if (sub.textContent !== s) sub.textContent = s;
    if (bar) bar.style.transform = `scaleX(${fraction(t)})`;
  }
}
setInterval(tick, 2000);

const fileURL = (f) => '/f/' + f.id;
const saveLink = (f, text, cls = 'btn main') => el('a', { className: cls, href: fileURL(f), download: f.name }, text);

function buildTransfer(t) {
  const li = el('li', {}, el('div', { className: 'top' },
    el('div', {}, el('p', { className: 'name' }, title(t)), el('p', { className: 'sub' })),
    el('button', { className: 'x', onclick: () => removeTransfer(t) }, !t.complete || (t.out && !t.delivered) ? 'Cancel' : !t.out && !isPC() && t.files.length ? 'Delete' : 'Clear')));
  if (!t.complete) {
    li.append(el('div', { className: 'track' }, el('i')));
    return li;
  }
  if (t.text) {
    li.append(el('p', { className: 'said' }, t.text));
    if (!t.out) {
      const link = t.text.match(/https?:\/\/[^\s<>"]+/i)?.[0];
      li.append(el('div', { className: 'acts' },
        el('button', { className: link ? '' : 'main', onclick: () => copy(t.text) }, 'Copy'),
        link && el('a', { className: 'btn main', href: link, target: '_blank', rel: 'noopener noreferrer' }, 'Open link')));
    }
  }
  if (t.out || !t.files.length) return li;
  const media = t.files.filter((f) => f.view);
  if (media.length) {
    li.append(el('div', { className: 'thumbs' }, ...media.slice(0, 12).map((f, i) => {
      const b = el('button', { 'aria-label': 'View ' + f.name, onclick: () => view(media, i) });
      if (f.view === 'video') b.append('▶ Video');
      else b.append(el('img', { loading: 'lazy', alt: '', src: fileURL(f) + '?view', onerror: (e) => e.target.replaceWith(f.name.split('.').pop().toUpperCase()) }));
      return b;
    })));
  }
  if (isPC()) {
    li.append(el('div', { className: 'acts' }, el('button', { onclick: openFolder }, 'Open folder')));
    return li;
  }
  const one = t.files.length === 1;
  const photos = isApple ? media.filter((f) => f.view === 'image') : [];
  li.append(el('div', { className: 'acts' },
    photos.length > 0 && el('button', { className: 'main', onclick: () => view(photos, 0) }, 'Save to Photos'),
    one ? saveLink(t.files[0], isApple ? 'Save to Files' : 'Save', photos.length ? 'btn' : 'btn main')
      : el('a', { className: photos.length ? 'btn' : 'btn main', href: '/z/' + t.id, download: '' }, 'Save all as zip')));
  if (!one) {
    li.append(el('details', { className: 'each' }, el('summary', {}, 'Save one by one'),
      ...t.files.map((f) => el('a', { href: fileURL(f), download: f.name }, el('span', {}, f.name + ' · ' + size(f.size)), el('b', {}, 'Save')))));
  }
  return li;
}
const openFolder = () => attempt(api('POST', '/api/pc/folder'));

function copy(text) {
  // The async clipboard needs HTTPS, which a home network page doesn't have.
  const old = () => {
    const box = el('textarea', { value: text, readOnly: true });
    box.style.cssText = 'position:fixed;top:0;opacity:0';
    document.body.append(box);
    box.select();
    box.setSelectionRange(0, text.length);
    const ok = document.execCommand('copy');
    box.remove();
    toast(ok ? 'Copied.' : "Couldn't copy. Select the text and copy it yourself.");
  };
  if (navigator.clipboard?.writeText) navigator.clipboard.writeText(text).then(() => toast('Copied.'), old);
  else old();
}

function view(media, i) {
  $('viewer-tip').textContent = isApple
    ? (media[i].view === 'video' ? 'For videos, use Save to Files, then Share and Save Video.' : 'Touch and hold the photo, then tap Save to Photos.')
    : media[i].name;
  $('slides').replaceChildren(...media.map((f) => f.view === 'video'
    ? el('video', { src: fileURL(f) + '?view', controls: true, playsInline: true, preload: 'metadata' })
    : el('img', { src: fileURL(f) + '?view', alt: f.name, loading: 'lazy' })));
  $('viewer').media = media;
  $('viewer').showModal();
  $('slides').scrollLeft = $('slides').clientWidth * i;
}
$('slides').addEventListener('scroll', () => {
  const f = $('viewer').media?.[Math.round($('slides').scrollLeft / $('slides').clientWidth)];
  if (!f) return;
  $('viewer-tip').textContent = !isApple ? f.name
    : f.view === 'video' ? 'For videos, use Save to Files, then Share and Save Video.' : 'Touch and hold the photo, then tap Save to Photos.';
});
$('viewer').addEventListener('close', () => $('slides').replaceChildren());
$('viewer').querySelector('[data-close]').addEventListener('click', () => $('viewer').close());

// ---- devices and settings ----
function pairCard() {
  const links = state.pair.links;
  const link = links[linkIndex % (links.length || 1)];
  if (!link) return el('div', { className: 'pair' }, el('div', {}, el('h2', {}, 'No network'), el('p', {}, 'Connect this PC to your Wi-Fi. The pairing code appears here.')));
  const code = state.pair.code;
  return el('div', { className: 'pair' },
    svg('svg', { class: 'qr', viewBox: `0 0 ${link.size} ${link.size}`, 'shape-rendering': 'crispEdges', role: 'img', 'aria-label': 'Pairing QR code' }, svg('path', { d: link.path, fill: '#14251f' })),
    el('div', {},
      el('h2', {}, 'Scan with your iPhone or iPad'),
      el('p', {}, 'Open the Camera, point it here and tap the link. Use the same Wi-Fi as this PC.'),
      el('p', { className: 'addr' }, 'Or open ', el('code', {}, link.address), ' in Safari and type'),
      el('span', { className: 'code' }, code.slice(0, 3) + ' ' + code.slice(3)),
      el('details', { className: 'help' }, el('summary', {}, "The page won't load"),
        state.pc.windows && el('p', {}, 'Windows Firewall may be blocking it. Windows will ask you to confirm.'),
        state.pc.windows && el('button', { onclick: () => attempt(api('POST', '/api/pc/firewall').then(() => toast('Try your phone again now.'))) }, 'Allow through firewall'),
        links.length > 1 && el('p', {}, 'This PC has more than one network. Try the next address.'),
        links.length > 1 && el('button', { onclick: () => { linkIndex = (linkIndex + 1) % links.length; $('first').sig = ''; $('devices-body').sig = ''; render(); } }, 'Use another address'),
        el('p', {}, 'Guest Wi-Fi often keeps devices apart. Turn off any VPN while pairing.'))));
}
function renderDevices() {
  const body = $('devices-body');
  const notify = 'Notification' in window ? Notification.permission : 'denied';
  const sig = JSON.stringify([state.devices, state.pair, state.pc, linkIndex, notify]);
  if (body.sig === sig || body.contains(document.activeElement) && document.activeElement.matches('input')) return;
  body.sig = sig;
  const save = (d) => (e) => {
    const name = e.target.value.trim();
    if (!name) e.target.value = d.name;
    else if (name !== d.name) attempt(api('PATCH', '/api/devices/' + d.id, { name }));
  };
  const mine = isPC() ? state.devices : state.devices.filter((d) => d.id === state.me);
  const parts = [];
  if (isPC()) parts.push(el('h2', {}, 'Add a device'), pairCard());
  parts.push(el('h2', { className: isPC() ? 'sep' : '' }, isPC() ? 'Your devices' : 'This device'),
    el('ul', { className: 'dlist' }, ...mine.map((d) => el('li', {},
      el('input', { value: d.name, maxLength: 40, 'aria-label': 'Name of ' + d.name, onchange: save(d), onkeydown: (e) => { if (e.key === 'Enter') e.target.blur(); } }),
      d.id !== 'pc' && el('button', { className: 'bad', onclick: () => {
        if (confirm(`Remove ${d.name}? Anything still waiting for it is deleted.`)) attempt(api('DELETE', '/api/devices/' + d.id));
      } }, 'Remove')))));
  const setting = (name, note, button) => el('div', { className: 'set' }, el('div', {}, name, el('small', {}, note)), button);
  if (isPC()) {
    if (state.pc.windows) parts.push(setting('Start with Windows', 'Toss is ready in the background after you sign in.',
      el('button', { onclick: () => attempt(api('POST', '/api/pc/autostart-' + (state.pc.autostart ? 'off' : 'on'))) }, state.pc.autostart ? 'Turn off' : 'Turn on')));
    if (notify === 'default') parts.push(setting('Notifications', 'Tells you when something arrives while this window is open.',
      el('button', { onclick: () => Notification.requestPermission().then(renderDevices) }, 'Turn on')));
    parts.push(setting('Received files', state.pc.folder, el('button', { onclick: openFolder }, 'Open folder')),
      setting('Quit Toss', 'Closing this window keeps Toss running.', el('button', { className: 'bad', onclick: quit }, 'Quit')));
  }
  parts.push(el('div', { className: 'row' }, el('button', { onclick: () => $('devices-dialog').close() }, 'Done')));
  body.replaceChildren(...parts);
}
$('open-devices').addEventListener('click', () => { $('devices-body').sig = ''; renderDevices(); $('devices-dialog').showModal(); });
$('devices-dialog').addEventListener('click', (e) => { if (e.target === e.currentTarget) e.currentTarget.close(); });
async function quit() {
  if (!confirm("Quit Toss? Your iPhone and iPad can't send until you open it again.")) return;
  await attempt(api('POST', '/api/pc/quit'));
  stream?.close();
  stream = null;
  $('devices-dialog').close();
  setOnline(false);
  $('offline').textContent = 'Toss has quit. Open the app again to use it. You can close this window.';
  setTimeout(() => close(), 600);
}

start();

// One client instance: a virtual browser page with its own clock, task queue, timers, seeded randomness and window.
// The host runs a realm until nothing is left to do at the current instant. After `drop` no code of it can run:
// every way back into the client's closures goes through this object.

import { createHash } from "node:crypto";
import * as events from "./events.mjs";
import * as dom from "./dom.mjs";
import { IDBCursor, IDBDatabase, IDBFactory, IDBIndex, IDBKeyRange, IDBObjectStore, IDBRequest, IDBTransaction } from "./idb.mjs";
import { broadcast, createStorage } from "./profile.mjs";
import { Random } from "./random.mjs";
import * as values from "./values.mjs";

const { Event, EventTarget } = events;
const { Blob, decodePicture, imageSize } = values;

const FRAME_MS = 16;
const FRAMES_PER_OP = 3;
const EMPTY = Object.freeze([]);

// Binary heap of timers by due time, then creation order.
class Timers {
  constructor() {
    this.heap = [];
    this.byId = new Map();
    this.seq = 0;
  }
  add(due, run, every, nesting) {
    const t = { id: ++this.seq, order: this.seq, due, run, every, nesting };
    this.byId.set(t.id, t);
    this._push(t);
    return t.id;
  }
  again(t, due) {
    t.due = due;
    t.order = ++this.seq;
    this._push(t);
  }
  _push(t) {
    const h = this.heap;
    let i = h.length;
    h.push(t);
    while (i > 0) {
      const p = (i - 1) >> 1;
      if (before(h[p], t)) break;
      h[i] = h[p];
      i = p;
    }
    h[i] = t;
  }
  remove(id) {
    this.byId.delete(id);
  }
  peek() {
    const h = this.heap;
    while (h.length > 0 && this.byId.get(h[0].id) !== h[0]) this._pop();
    return h.length > 0 ? h[0] : null;
  }
  _pop() {
    const h = this.heap;
    const top = h[0];
    const last = h.pop();
    if (h.length > 0) {
      let i = 0;
      for (;;) {
        let c = 2 * i + 1;
        if (c >= h.length) break;
        if (c + 1 < h.length && before(h[c + 1], h[c])) c++;
        if (before(last, h[c])) break;
        h[i] = h[c];
        i = c;
      }
      h[i] = last;
    }
    return top;
  }
  take() {
    const t = this.peek();
    if (t !== null) this._pop();
    return t;
  }
}
function before(a, b) {
  return a.due < b.due || (a.due === b.due && a.order < b.order);
}

export class Realm {
  constructor(world, { id, boot, profile, now, seed }) {
    this.world = world;
    this.id = id;
    this.boot = boot;
    this.profile = profile;
    this.now = now;
    this.bootAt = now;
    this.random = new Random(`${seed}/${id}/${boot}`);
    this.dead = false;
    this.frozen = false;
    this.focused = true;
    this.tasks = [];
    this.taskHead = 0;
    this.timers = new Timers();
    this.nesting = 0;
    this.frames = new Map();
    this.frameSeq = 0;
    this.framesRun = 0;
    this.idle = [];
    this.waiters = [];
    this.action = null;
    this.sockets = new Map();
    this.requests = new Map();
    // The method of every hub request still without an answer, by `<conn> <id>`, kept only while a survey waits.
    this.asked = null;
    // When the hub last turned a request down because there were too many at once; the client asks again after a pause.
    this.crowded = -Infinity;
    // What the pointer is over.
    this.pointed = null;
    this.serial = 0;
    this.resizeObservers = new Set();
    this.observedVersion = -1;
    this.scrollTargets = new Set();
    this.objectURLs = new Map();
    // What became of each picture asked for, by address: the picture, null when it did not load, and while it is on its
    // way those who wait for it.
    this.waitingPictures = new Map();
    this.pictures = new Map();
    this.window = null;
    this.liveTransactions = [];
    this.commits = 0;
    this.errors = 0;
    this.steps = 0;
    this.stepLimit = Infinity;
    this.halted = false;
    this.timersHeld = false;
  }
  elapsed() {
    return this.now - this.bootAt;
  }
  effect(e) {
    if (this.halted) return;
    this.world.effect(this, e);
    this.step();
  }
  // One thing the outside world or a disk now knows. A process that dies here still runs to the end of its task in
  // this host, but nothing it does from here on leaves it.
  step() {
    if (++this.steps >= this.stepLimit) this.halted = true;
  }
  task(fn) {
    if (!this.dead) this.tasks.push(fn);
  }
  watchErrors(fn) {
    const before = this.errors;
    fn();
    return this.errors > before;
  }
  // The end of a task: its microtasks are drained, so its IndexedDB transactions stop accepting requests.
  afterTask() {
    const live = this.liveTransactions;
    if (live.length === 0) return;
    this.liveTransactions = [];
    for (const tx of live) tx._deactivate();
  }
  reportError(error) {
    if (this.dead || this.halted) return;
    this.errors++;
    const text = error instanceof Error || typeof error?.stack === "string" ? `${error.name}: ${error.message}` : String(error);
    this.world.uncaught(this, text, error);
    const win = this.window;
    if (win === null || this.reporting) return;
    this.reporting = true;
    try {
      win.dispatchEvent(new events.ErrorEvent("error", { message: text, error, cancelable: true }));
    } finally {
      this.reporting = false;
    }
  }
  // The next piece of work at the current instant, or null when the client is settled.
  next() {
    if (this.dead || this.frozen) return null;
    if (this.taskHead < this.tasks.length) {
      const fn = this.tasks[this.taskHead];
      this.tasks[this.taskHead++] = undefined;
      if (this.taskHead === this.tasks.length) {
        this.tasks.length = 0;
        this.taskHead = 0;
      }
      return fn;
    }
    const t = this.timers.peek();
    if (t !== null && t.due <= this.now && !this.timersHeld) return this.runTimer;
    const visible = this.window === null || !this.window.document.hidden;
    if (visible) {
      if (this.scrollTargets.size > 0) return this.runScrolls;
      if (this.frames.size > 0 && this.framesRun < FRAMES_PER_OP) return this.runFrame;
      if (this.resizeObservers.size > 0 && this.observedVersion !== this.window.document._version) return this.runResize;
    }
    if (this.idle.length > 0) return this.idle.shift();
    for (let i = 0; i < this.waiters.length; i++) {
      const { ready, proceed } = this.waiters[i];
      if (!ready()) continue;
      this.waiters.splice(i, 1);
      return proceed;
    }
    return null;
  }
  // Resolves true once the client is settled and `ready()` holds, or false after `limitMs`.
  until(ready, limitMs) {
    return new Promise((resolve) => {
      const waiter = { ready, proceed: () => resolve(true) };
      this.waiters.push(waiter);
      if (limitMs === undefined) return;
      this.setTimeout(
        () => {
          const i = this.waiters.indexOf(waiter);
          if (i < 0) return;
          this.waiters.splice(i, 1);
          resolve(false);
        },
        limitMs,
        EMPTY,
        false,
      );
    });
  }
  runTimer = () => {
    const t = this.timers.take();
    if (t.every === null) this.timers.remove(t.id);
    this.nesting = t.nesting + 1;
    try {
      t.run();
    } finally {
      this.nesting = 0;
      if (t.every !== null && this.timers.byId.has(t.id)) this.timers.again(t, this.now + Math.max(t.every, 4));
    }
  };
  runFrame = () => {
    this.framesRun++;
    const batch = [...this.frames.values()];
    this.frames.clear();
    const at = this.elapsed();
    for (const fn of batch) {
      try {
        fn(at);
      } catch (error) {
        this.reportError(error);
      }
    }
  };
  runScrolls = () => {
    const targets = [...this.scrollTargets];
    this.scrollTargets.clear();
    for (const el of targets) if (el.isConnected) el.dispatchEvent(new Event("scroll", { bubbles: false }));
  };
  runResize = () => {
    this.observedVersion = this.window.document._version;
    for (const observer of [...this.resizeObservers]) observer._check();
  };
  scrolled(el) {
    this.scrollTargets.add(el);
  }
  selectionChanged(doc) {
    if (this.selectionQueued) return;
    this.selectionQueued = true;
    this.task(() => {
      this.selectionQueued = false;
      doc.dispatchEvent(new Event("selectionchange"));
    });
  }
  // The end of one host operation: frames wanted past the per-instant budget wait for the next frame time.
  settle() {
    if (this.dead) return;
    this.framesRun = 0;
    if (this.frames.size > 0 && !this.frameTimer && !this.window?.document.hidden) {
      this.frameTimer = true;
      this.timers.add(
        this.now + FRAME_MS,
        () => {
          this.frameTimer = false;
          this.framesRun = 0;
        },
        null,
        0,
      );
    }
  }
  nextDue() {
    if (this.dead || this.frozen) return null;
    if (this.taskHead < this.tasks.length) return this.now;
    const t = this.timersHeld ? null : this.timers.peek();
    return t === null ? null : Math.max(t.due, this.now);
  }
  setTimeout(fn, ms, args, every) {
    if (this.dead) return 0;
    if (typeof fn !== "function") throw new TypeError("headless page: setTimeout needs a function");
    let delay = Number(ms);
    if (!(delay > 0)) delay = 0;
    if (delay > 2147483647) delay = 1;
    if (this.nesting >= 5 && delay < 4) delay = 4;
    return this.timers.add(this.now + Math.floor(delay), args.length > 0 ? () => fn(...args) : fn, every ? delay : null, this.nesting);
  }
  drop() {
    this.dead = true;
    this.tasks = [];
    this.taskHead = 0;
    this.timers = new Timers();
    this.frames.clear();
    this.idle = [];
    this.waiters = [];
    this.sockets.clear();
    this.requests.clear();
    this.resizeObservers.clear();
    this.scrollTargets.clear();
    this.objectURLs.clear();
    this.waitingPictures.clear();
    this.pictures.clear();
    this.profile.clients.delete(this);
    for (const channel of [...this.profile.channels]) if (channel._realm === this) this.profile.channels.delete(channel);
    this.profile.locks.drop(this);
    this.profile.indexedDB.crash(this);
    this.liveTransactions = [];
    this.window = null;
  }

  // ---- pictures, canvas, links ----
  absolute(url) {
    if (/^(data|blob|file):/.test(url)) return url;
    try {
      return new URL(url, this.window.location.href).href;
    } catch {
      return url;
    }
  }
  // Loads the picture at `url` for one view and ends with `done`, given the picture or null. All views of one page
  // load share one request, and one that failed is asked for again by the next view. What the server lets a device
  // keep stays on it beyond the page load.
  loadPicture(url, headers, done) {
    const waiting = this.waitingPictures.get(url);
    if (waiting !== undefined) return void waiting.push(done);
    let picture = this.pictures.get(url) ?? this.localPicture(url);
    if (picture === undefined) {
      const kept = this.profile.pictures.get(url);
      if (kept !== undefined && kept.until > this.now) picture = kept.picture;
    }
    if (picture !== undefined) {
      this.pictures.set(url, picture);
      return this.task(() => done(picture));
    }
    this.pictures.delete(url);
    const views = [done];
    this.waitingPictures.set(url, views);
    const end = (loaded) => {
      this.waitingPictures.delete(url);
      this.pictures.set(url, loaded);
      for (const view of views) view(loaded);
    };
    this.request({
      url,
      method: "GET",
      headers,
      resolve: (response) => {
        const loaded = decodePicture(response._bytes);
        const seconds = /\bmax-age=(\d+)/.exec(response.headers.get("cache-control") ?? "")?.[1];
        if (loaded !== null && response.ok && seconds !== undefined) this.profile.pictures.set(url, { picture: loaded, until: this.now + 1000 * seconds });
        end(loaded);
      },
      reject: () => end(null),
    });
  }
  // The picture behind an address no server is asked for.
  localPicture(url) {
    if (/^https?:/.test(url)) return undefined;
    if (url.startsWith("blob:")) {
      const blob = this.objectURLs.get(url);
      return blob === undefined ? null : decodePicture(blob._bytes);
    }
    const inline = /^data:([^,]*),(.*)$/s.exec(url);
    if (inline === null) return null;
    // Drawings are not decoded.
    if (/^image\/svg/.test(inline[1])) return { bytes: null, width: 64, height: 64 };
    return decodePicture(/;base64$/.test(inline[1]) ? new Uint8Array(Buffer.from(inline[2], "base64")) : Buffer.from(decodeURIComponent(inline[2])));
  }
  loadImage(img, src) {
    img._complete = false;
    this.loadPicture(this.absolute(src), {}, (picture) => {
      if (img.getAttribute("src") !== src) return;
      img._complete = true;
      img._picture = picture;
      img.naturalWidth = picture?.width ?? 0;
      img.naturalHeight = picture?.height ?? 0;
      img.dispatchEvent(new Event(picture === null ? "error" : "load"));
    });
  }
  canvasContext(canvas) {
    canvas._draws ??= [];
    return new Proxy(
      { canvas },
      {
        get: (target, key) =>
          key === "drawImage"
            ? (source) => canvas._draws.push(source._picture?.bytes ?? source._source ?? null)
            : key === "measureText"
              ? (text) => ({ width: text.length * 7, actualBoundingBoxAscent: 10, actualBoundingBoxDescent: 3 })
              : key in target
                ? target[key]
                : () => undefined,
        set(target, key, value) {
          target[key] = value;
          return true;
        },
      },
    );
  }
  // Re-encoding is the identity on bytes: the pixels are not modelled, only which image went where.
  canvasBlob(canvas, type) {
    const source = canvas._draws?.findLast((s) => s !== null);
    if (source === undefined) return null;
    return new Blob([source], { type });
  }
  followLink(a) {
    if (a.target === "_blank" || a.hasAttribute("download")) this.effect({ t: "open", url: a.href });
    else if (a.href.split("#")[0] === this.window.location.href.split("#")[0]) this.window.location.hash = a.hash;
    else this.effect({ t: "navigate", url: a.href });
  }
}

const SAFE_ORIGIN = /^(https:|http:\/\/(localhost|127\.0\.0\.1|\[::1\])(:|\/|$))/;

export function installBrowser(realm, { url, token, options, html, isPort }) {
  const viewport = { width: options.width ?? 1280, height: options.height ?? 900 };
  const mobile = viewport.width < 900;
  const layout = {
    ...viewport,
    portHeight: Math.max(200, viewport.height - (mobile ? 220 : 260)),
    charsPerLine: Math.max(20, Math.floor(viewport.width / (mobile ? 8 : 12))),
    isPort,
  };
  const document = dom.createDocument(realm, layout, html);
  const window = new EventTarget();
  Object.defineProperty(window, "_realm", { value: realm });
  realm.window = window;
  document.defaultView = window;
  const secure = options.secure ?? SAFE_ORIGIN.test(url);
  const random = realm.random;

  class RealmDate {
    constructor(...args) {
      return args.length === 0 ? new Date(realm.now) : Reflect.construct(Date, args);
    }
    static now() {
      return realm.now;
    }
  }
  const DateShim = function Date_(...args) {
    if (new.target === undefined) return new Date(realm.now).toString();
    return args.length === 0 ? new Date(realm.now) : new Date(...args);
  };
  DateShim.prototype = Date.prototype;
  DateShim.now = RealmDate.now;
  DateShim.parse = Date.parse;
  DateShim.UTC = Date.UTC;

  const MathShim = Object.create(Math, { random: { value: () => random.float() } });

  const subtle = {
    digest(algorithm, data) {
      const name = (typeof algorithm === "string" ? algorithm : algorithm.name).toLowerCase().replace("-", "");
      const bytes = ArrayBuffer.isView(data) ? new Uint8Array(data.buffer, data.byteOffset, data.byteLength) : new Uint8Array(data);
      const out = createHash(name).update(bytes).digest();
      return Promise.resolve(out.buffer.slice(out.byteOffset, out.byteOffset + out.byteLength));
    },
  };
  const crypto = { getRandomValues: (view) => random.fill(view) };
  if (secure) Object.assign(crypto, { subtle, randomUUID: () => random.uuid() });

  // ---- timers and frames ----
  const setTimeout = (fn, ms, ...args) => realm.setTimeout(fn, ms, args, false);
  const setInterval = (fn, ms, ...args) => realm.setTimeout(fn, ms, args, true);
  const clearTimeout = (id) => {
    if (id !== undefined && id !== null) realm.timers.remove(id);
  };
  const requestAnimationFrame = (fn) => {
    const id = ++realm.frameSeq;
    if (!realm.dead) realm.frames.set(id, fn);
    return id;
  };
  const cancelAnimationFrame = (id) => void realm.frames.delete(id);
  const requestIdleCallback = (fn) => {
    const run = () => fn({ didTimeout: false, timeRemaining: () => 50 });
    run.id = ++realm.frameSeq;
    if (!realm.dead) realm.idle.push(run);
    return run.id;
  };
  const cancelIdleCallback = (id) => {
    realm.idle = realm.idle.filter((run) => run.id !== id);
  };
  // A resolved promise's reaction is a microtask in the same queue, without the async-context bookkeeping that
  // Node's own queueMicrotask adds.
  const resolved = Promise.resolve();
  const queueMicrotask = (fn) =>
    void resolved.then(() => {
      if (realm.dead) return;
      try {
        fn();
      } catch (error) {
        realm.reportError(error);
      }
    });

  // ---- messaging ----
  class MessagePort extends EventTarget {
    _realm = realm;
    onmessage = null;
    _peer = null;
    _closed = false;
    postMessage(data) {
      const peer = this._peer;
      const copy = data === null || typeof data !== "object" ? data : values.structuredClone(data);
      realm.task(() => {
        if (!peer._closed) peer.dispatchEvent(new events.MessageEvent("message", { data: copy }));
      });
    }
    start() {}
    close() {
      this._closed = true;
    }
  }
  class MessageChannel {
    constructor() {
      this.port1 = new MessagePort();
      this.port2 = new MessagePort();
      this.port1._peer = this.port2;
      this.port2._peer = this.port1;
    }
  }
  class BroadcastChannel extends EventTarget {
    constructor(name) {
      super();
      Object.defineProperty(this, "_realm", { value: realm });
      this.name = String(name);
      this.onmessage = null;
      this.onmessageerror = null;
      realm.profile.channels.add(this);
    }
    postMessage(data) {
      if (!realm.profile.channels.has(this)) throw new DOMException("Channel is closed", "InvalidStateError");
      broadcast(realm.profile, this, this.name, data);
    }
    _deliver(data) {
      realm.task(() => {
        if (realm.profile.channels.has(this)) this.dispatchEvent(new events.MessageEvent("message", { data: values.structuredClone(data) }));
      });
    }
    close() {
      realm.profile.channels.delete(this);
    }
  }

  // ---- network ----
  class WebSocket extends EventTarget {
    // Only a phone's socket takes headers; its bearer token is what a page's cookie or address carries.
    constructor(target, protocols, headers) {
      super();
      Object.defineProperty(this, "_realm", { value: realm });
      this.url = new URL(target, window.location.href).href;
      this.readyState = 0;
      this.protocol = "";
      this.extensions = "";
      this.bufferedAmount = 0;
      this.binaryType = "blob";
      this.onopen = this.onmessage = this.onclose = this.onerror = null;
      this._conn = `${realm.id}/${realm.boot}/${++realm.serial}`;
      realm.sockets.set(this._conn, this);
      const list = protocols === undefined ? [] : Array.isArray(protocols) ? protocols : [protocols];
      const bearer = /^Bearer (.+)$/.exec(headers?.Authorization ?? "")?.[1] ?? token;
      realm.effect({ t: "ws.connect", conn: this._conn, url: this.url, protocols: list, ...(bearer ? { token: bearer } : {}) });
    }
    send(data) {
      if (this.readyState === 0) throw new DOMException("Still in CONNECTING state.", "InvalidStateError");
      if (this.readyState !== 1) return;
      if (typeof data !== "string") throw new TypeError("headless page: only text frames are supported");
      if (realm.asked !== null) {
        const { id, method } = JSON.parse(data);
        if (id !== undefined) realm.asked.set(`${this._conn} ${id}`, method);
      }
      realm.effect({ t: "ws.send", conn: this._conn, data });
    }
    close(code = 1000, reason = "") {
      if (this.readyState >= 2) return;
      this.readyState = 2;
      realm.effect({ t: "ws.close", conn: this._conn, code, reason });
    }
    _event(kind, message) {
      switch (kind) {
        case "open":
          if (this.readyState !== 0) return;
          this.readyState = 1;
          this.protocol = message.protocol ?? "";
          this.dispatchEvent(new Event("open"));
          return;
        case "message":
          if (realm.asked !== null) {
            const { id, error } = JSON.parse(message.data);
            realm.asked.delete(`${this._conn} ${id}`);
            if (error?.data?.evenerErrorInfo === "connectionBackpressure") realm.crowded = realm.now;
          }
          if (this.readyState === 1 || this.readyState === 2)
            this.dispatchEvent(new events.MessageEvent("message", { data: message.data, origin: new URL(this.url).origin }));
          return;
        case "error":
          this.dispatchEvent(new Event("error"));
          return;
        case "close": {
          if (this.readyState === 3) return;
          this.readyState = 3;
          realm.sockets.delete(this._conn);
          realm.asked?.clear();
          const code = message.code ?? 1006;
          this.dispatchEvent(new events.CloseEvent("close", { code, reason: message.reason ?? "", wasClean: code !== 1006 }));
          return;
        }
        default:
          throw new Error(`unknown ws event ${kind}`);
      }
    }
  }
  for (const [k, v] of Object.entries({ CONNECTING: 0, OPEN: 1, CLOSING: 2, CLOSED: 3 })) WebSocket[k] = WebSocket.prototype[k] = v;

  class Request {
    constructor(input, init = {}) {
      const from = input instanceof Request ? input : null;
      this.url = from?.url ?? new URL(String(input), window.location.href).href;
      this.method = (init.method ?? from?.method ?? "GET").toUpperCase();
      this.headers = new Headers(init.headers ?? from?.headers);
      this.signal = init.signal ?? from?.signal ?? null;
      this._body = init.body ?? from?._body ?? null;
    }
  }
  const fetch = (input, init) => {
    let request;
    try {
      request = new Request(input, init);
    } catch (error) {
      return Promise.reject(error);
    }
    const { signal } = request;
    if (signal?.aborted) return Promise.reject(signal.reason);
    return new Promise((resolve, reject) => {
      const { method, url } = request;
      const body = request._body === null || request._body instanceof values.FormData ? new Blob() : new Blob([request._body]);
      const headers = Object.fromEntries([...request.headers].sort(([a], [b]) => (a < b ? -1 : 1)));
      const req = realm.request({ url, method, headers, body: body._bytes, resolve, reject });
      signal?.addEventListener("abort", () => {
        if (!realm.requests.delete(req)) return;
        realm.effect({ t: "http.abort", req });
        reject(signal.reason);
      });
    });
  };
  realm.request = ({ url, method, headers, body = new Uint8Array(0), resolve, reject }) => {
    const req = `${realm.id}/${realm.boot}/${++realm.serial}`;
    realm.requests.set(req, { resolve, reject, url });
    realm.effect({ t: "http", req, method, url, headers, body: Buffer.from(body).toString("base64"), ...(token ? { token } : {}) });
    return req;
  };

  // ---- observers ----
  class ResizeObserver {
    constructor(callback) {
      this._callback = callback;
      this._sizes = new Map();
    }
    observe(el) {
      this._sizes.set(el, null);
      if (!realm.dead) realm.resizeObservers.add(this);
      realm.observedVersion = -1;
    }
    unobserve(el) {
      this._sizes.delete(el);
      if (this._sizes.size === 0) realm.resizeObservers.delete(this);
    }
    disconnect() {
      this._sizes.clear();
      realm.resizeObservers.delete(this);
    }
    _check() {
      let entries = null;
      for (const [el, old] of this._sizes) {
        const width = el.offsetWidth;
        const height = el.offsetHeight;
        // The first observation always reports, a later one only a change.
        if (old !== null && old.width === width && old.height === height) continue;
        this._sizes.set(el, { width, height });
        const box = [{ inlineSize: width, blockSize: height }];
        entries ??= [];
        entries.push({ target: el, contentRect: new dom.DOMRect(0, 0, width, height), borderBoxSize: box, contentBoxSize: box, devicePixelContentBoxSize: box });
      }
      if (entries !== null) this._callback(entries, this);
    }
  }
  class IntersectionObserver {
    constructor(callback, init = {}) {
      this._callback = callback;
      this.root = init.root ?? null;
      this.rootMargin = init.rootMargin ?? "0px";
      this.thresholds = [].concat(init.threshold ?? 0);
      this._targets = new Set();
    }
    observe(el) {
      this._targets.add(el);
      realm.task(() => {
        if (!this._targets.has(el)) return;
        const rect = el.getBoundingClientRect();
        const isIntersecting = el.isConnected;
        this._callback([{ target: el, isIntersecting, intersectionRatio: isIntersecting ? 1 : 0, boundingClientRect: rect, intersectionRect: rect, rootBounds: null, time: realm.elapsed() }], this);
      });
    }
    unobserve(el) {
      this._targets.delete(el);
    }
    disconnect() {
      this._targets.clear();
    }
    takeRecords() {
      return [];
    }
  }
  // The product reads structure on demand; nothing in it relies on mutation records for what it sends or shows.
  class MutationObserver {
    observe() {}
    disconnect() {}
    takeRecords() {
      return [];
    }
  }

  // ---- location and history ----
  let current = new URL(url);
  const entries = [{ state: null, href: current.href }];
  let index = 0;
  const location = {
    assign: (to) => navigate(to),
    replace: (to) => navigate(to),
    reload: () => realm.effect({ t: "reload" }),
    toString: () => current.href,
  };
  const navigate = (to) => {
    const next = new URL(to, current);
    if (next.href.split("#")[0] === current.href.split("#")[0]) location.hash = next.hash;
    else realm.effect({ t: "navigate", url: next.href });
  };
  for (const part of ["host", "hostname", "origin", "pathname", "port", "protocol", "search"]) Object.defineProperty(location, part, { get: () => current[part], enumerable: true });
  Object.defineProperty(location, "href", { get: () => current.href, set: navigate, enumerable: true });
  Object.defineProperty(location, "hash", {
    get: () => current.hash,
    set(v) {
      const next = new URL(current);
      next.hash = v;
      if (next.href === current.href) return;
      history.pushState(null, "", next.href);
      realm.task(() => window.dispatchEvent(new events.HashChangeEvent("hashchange")));
    },
    enumerable: true,
  });
  const go = (delta) => {
    const at = index + delta;
    if (delta === 0 || at < 0 || at >= entries.length) return;
    realm.task(() => {
      index = at;
      current = new URL(entries[index].href);
      window.dispatchEvent(new events.PopStateEvent("popstate", { state: entries[index].state }));
    });
  };
  const history = {
    scrollRestoration: "auto",
    get length() {
      return entries.length;
    },
    get state() {
      return entries[index].state;
    },
    pushState(state, _title, to) {
      if (to !== undefined && to !== null) current = new URL(to, current);
      entries.length = index + 1;
      entries.push({ state: values.structuredClone(state), href: current.href });
      index++;
    },
    replaceState(state, _title, to) {
      if (to !== undefined && to !== null) current = new URL(to, current);
      entries[index] = { state: values.structuredClone(state), href: current.href };
    },
    go,
    back: () => go(-1),
    forward: () => go(1),
  };

  const media = {
    width: viewport.width,
    height: viewport.height,
    pointer: options.pointer ?? (mobile ? "coarse" : "fine"),
    scheme: options.colorScheme ?? "light",
  };
  class MediaQueryList extends EventTarget {
    constructor(query) {
      super();
      Object.defineProperty(this, "_realm", { value: realm });
      this.media = query;
      this.onchange = null;
    }
    get matches() {
      return matchMedia(this.media, media);
    }
    addListener(fn) {
      this.addEventListener("change", fn);
    }
    removeListener(fn) {
      this.removeEventListener("change", fn);
    }
  }

  const navigator = {
    userAgent: mobile
      ? "Mozilla/5.0 (Linux; Android 15) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Mobile Safari/537.36"
      : "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36",
    platform: "Linux x86_64",
    vendor: "Google Inc.",
    language: "en-US",
    languages: ["en-US", "en"],
    onLine: true,
    maxTouchPoints: mobile ? 5 : 0,
    hardwareConcurrency: 4,
    plugins: [],
    cookieEnabled: true,
    storage: { persist: () => Promise.resolve(true), persisted: () => Promise.resolve(true), estimate: () => Promise.resolve({ usage: 0, quota: 1e9 }) },
    sendBeacon(target) {
      realm.effect({ t: "beacon", url: new URL(target, current).href });
      return true;
    },
    vibrate: () => false,
  };
  if (secure) {
    navigator.locks = {
      request: (name, opts, cb) => realm.profile.locks.request(realm, name, opts, cb),
      query: () => realm.profile.locks.query(),
    };
    let clipboard = "";
    navigator.clipboard = {
      writeText(text) {
        clipboard = String(text);
        return Promise.resolve();
      },
      readText: () => Promise.resolve(clipboard),
    };
  }

  const NodeURL = globalThis.URL;
  class URLShim extends NodeURL {
    static createObjectURL(blob) {
      const id = `blob:${current.origin}/${++realm.serial}`;
      realm.objectURLs.set(id, blob);
      return id;
    }
    static revokeObjectURL(id) {
      realm.task(() => realm.objectURLs.delete(id));
    }
  }
  class AbortSignalShim {
    static [Symbol.hasInstance](v) {
      return v instanceof AbortSignal;
    }
    static abort = (reason) => AbortSignal.abort(reason);
    static any = (signals) => AbortSignal.any(signals);
    static timeout(ms) {
      const c = new AbortController();
      realm.setTimeout(() => c.abort(new DOMException("The operation timed out.", "TimeoutError")), ms, EMPTY, false);
      return c.signal;
    }
  }
  const consoleShim = {};
  for (const level of ["log", "info", "warn", "error", "debug", "trace", "group", "groupCollapsed", "groupEnd", "table", "time", "timeEnd", "assert", "dir"])
    consoleShim[level] = (...args) => realm.world.log(realm, level, args);

  const performance = {
    now: () => realm.elapsed(),
    timeOrigin: realm.bootAt,
    mark: () => undefined,
    measure: () => undefined,
    clearMarks() {},
    clearMeasures() {},
    getEntriesByType: () => [],
    getEntriesByName: () => [],
    getEntries: () => [],
  };
  const visualViewport = new EventTarget();
  Object.assign(visualViewport, { width: viewport.width, height: viewport.height, offsetTop: 0, offsetLeft: 0, pageTop: 0, pageLeft: 0, scale: 1 });

  const shims = {
    ...events,
    ...domGlobals,
    Date: DateShim,
    Math: MathShim,
    performance,
    crypto,
    setTimeout,
    setInterval,
    clearTimeout,
    clearInterval: clearTimeout,
    requestAnimationFrame,
    cancelAnimationFrame,
    requestIdleCallback,
    cancelIdleCallback,
    queueMicrotask,
    MessageChannel,
    MessagePort,
    BroadcastChannel,
    WebSocket,
    Request,
    Response: values.Response,
    Headers,
    fetch,
    Blob,
    File: values.File,
    FormData: values.FormData,
    FileReader: createFileReader(realm),
    ResizeObserver,
    IntersectionObserver,
    MutationObserver,
    URL: URLShim,
    AbortSignal: AbortSignalShim,
    WeakRef: StrongRef,
    FinalizationRegistry: InertRegistry,
    structuredClone: values.structuredClone,
    Image: function Image(width, height) {
      const img = document.createElement("img");
      if (width !== undefined) img.setAttribute("width", width);
      if (height !== undefined) img.setAttribute("height", height);
      return img;
    },
    createImageBitmap(blob) {
      const size = blob instanceof Blob ? imageSize(blob._bytes) : null;
      if (size === null) return Promise.reject(new DOMException("The source image could not be decoded.", "InvalidStateError"));
      return Promise.resolve({ ...size, _source: blob._bytes, close() {} });
    },
    document,
    location,
    history,
    navigator,
    console: consoleShim,
    localStorage: createStorage(realm, realm.profile.local, true),
    sessionStorage: createStorage(realm, realm.profile.session(realm.id), false),
    indexedDB: new IDBFactory(realm, realm.profile.indexedDB),
    IDBKeyRange,
    IDBFactory,
    IDBDatabase,
    IDBTransaction,
    IDBObjectStore,
    IDBIndex,
    IDBCursor,
    IDBRequest,
    isSecureContext: secure,
    origin: current.origin,
    matchMedia: (query) => new MediaQueryList(query),
    getComputedStyle: (el) => computedStyle(el),
    getSelection: () => document.getSelection(),
    innerWidth: viewport.width,
    innerHeight: viewport.height,
    outerWidth: viewport.width,
    outerHeight: viewport.height,
    devicePixelRatio: 2,
    scrollX: 0,
    scrollY: 0,
    pageXOffset: 0,
    pageYOffset: 0,
    screen: { width: viewport.width, height: viewport.height, availWidth: viewport.width, availHeight: viewport.height, orientation: { type: viewport.width > viewport.height ? "landscape-primary" : "portrait-primary", addEventListener() {}, removeEventListener() {} } },
    visualViewport,
    CSS: { escape: (s) => String(s).replace(/[^\w-]/g, (c) => `\\${c}`), supports: () => true },
    name: "",
    opener: null,
    frameElement: null,
    length: 0,
    closed: false,
    scrollTo() {},
    scrollBy() {},
    focus() {},
    blur() {},
    print() {},
    alert() {},
    confirm: () => true,
    prompt: () => null,
    stop() {},
    open(target) {
      if (target) realm.effect({ t: "open", url: new URL(target, current).href });
      return null;
    },
    close: () => realm.effect({ t: "close" }),
    postMessage(data) {
      realm.task(() => window.dispatchEvent(new events.MessageEvent("message", { data, origin: current.origin, source: window })));
    },
    onerror: null,
    onunhandledrejection: null,
  };
  Object.assign(window, shims);
  for (const alias of ["window", "self", "globalThis", "top", "parent", "frames"]) window[alias] = window;
  window.event = undefined;
  const { hits } = realm.world;
  window.dstHit = (place) => {
    hits[place] = (hits[place] ?? 0) + 1;
  };
  return window;
}

const domGlobals = {};
for (const [name, value] of Object.entries(dom)) if (typeof value === "function" && /^[A-Z]/.test(name)) domGlobals[name] = value;
domGlobals.HTMLHtmlElement = domGlobals.HTMLElement;
domGlobals.HTMLDocument = dom.Document;
domGlobals.NodeFilter = { SHOW_ALL: 0xffffffff, SHOW_ELEMENT: 1, SHOW_TEXT: 4, SHOW_COMMENT: 128, FILTER_ACCEPT: 1, FILTER_REJECT: 2, FILTER_SKIP: 3 };
domGlobals.DOMParser = class {
  parseFromString() {
    throw new Error("headless DOM: DOMParser is not supported");
  }
};

class StrongRef {
  constructor(value) {
    this._value = value;
  }
  deref() {
    return this._value;
  }
}
class InertRegistry {
  register() {}
  unregister() {}
}

function createFileReader(realm) {
  return class FileReader extends EventTarget {
    _realm = realm;
    result = null;
    error = null;
    readyState = 0;
    onload = null;
    onerror = null;
    onloadend = null;
    _finish(result) {
      realm.task(() => {
        this.result = result;
        this.readyState = 2;
        this.dispatchEvent(new events.ProgressEvent("load"));
        this.dispatchEvent(new events.ProgressEvent("loadend"));
      });
    }
    readAsArrayBuffer(blob) {
      this._finish(blob._bytes.buffer.slice(blob._bytes.byteOffset, blob._bytes.byteOffset + blob._bytes.byteLength));
    }
    readAsText(blob) {
      this._finish(new TextDecoder().decode(blob._bytes));
    }
    readAsDataURL(blob) {
      this._finish(`data:${blob.type || "application/octet-stream"};base64,${Buffer.from(blob._bytes).toString("base64")}`);
    }
    abort() {}
  };
}

function computedStyle(el) {
  const port = el.nodeType === 1 && el._isPort();
  const base = {
    display: el.nodeType === 1 && el._layoutHeight() === 0 ? "none" : "block",
    visibility: "visible",
    overflowY: port ? "auto" : "visible",
    overflowX: "visible",
    overflow: port ? "auto" : "visible",
    position: "static",
    direction: "ltr",
    lineHeight: "20px",
    fontSize: "14px",
    opacity: "1",
    transform: "none",
    paddingTop: "0px",
    paddingBottom: "0px",
    paddingLeft: "0px",
    paddingRight: "0px",
    marginTop: "0px",
    marginBottom: "0px",
    borderTopWidth: "0px",
    borderBottomWidth: "0px",
    rowGap: "0px",
    columnGap: "0px",
    height: `${el.nodeType === 1 ? el._layoutHeight() : 0}px`,
    width: `${el.nodeType === 1 ? el._width() : 0}px`,
    whiteSpace: "normal",
    animationName: "none",
    transitionDuration: "0s",
  };
  return {
    ...base,
    getPropertyValue: (name) => el._style?.getPropertyValue(name) || (base[name.replace(/-([a-z])/g, (_, c) => c.toUpperCase())] ?? ""),
  };
}

const queryCache = new Map();
function matchMedia(query, media) {
  let test = queryCache.get(query);
  if (test === undefined) {
    test = compileMedia(query);
    queryCache.set(query, test);
  }
  return test(media);
}
function compileMedia(query) {
  const alternatives = query.split(",").map((part) => {
    const negate = /^\s*not\s/.test(part);
    const tests = [];
    for (const m of part.matchAll(/\(([^()]*)\)/g)) {
      const [name, value = ""] = m[1].split(":").map((s) => s.trim());
      const px = Number.parseFloat(value) * (/r?em$/.test(value) ? 16 : 1);
      if (name === "min-width") tests.push((v) => v.width >= px);
      else if (name === "max-width") tests.push((v) => v.width <= px);
      else if (name === "min-height") tests.push((v) => v.height >= px);
      else if (name === "max-height") tests.push((v) => v.height <= px);
      else if (name === "pointer" || name === "any-pointer") tests.push((v) => v.pointer === value);
      else if (name === "hover" || name === "any-hover") tests.push((v) => (v.pointer === "fine" ? "hover" : "none") === value);
      else if (name === "orientation") tests.push((v) => (v.width > v.height ? "landscape" : "portrait") === value);
      else if (name === "prefers-color-scheme") tests.push((v) => v.scheme === value);
      else if (name === "prefers-reduced-motion") tests.push(() => value === "reduce" || value === "");
      else tests.push(() => false);
    }
    return (v) => tests.every((t) => t(v)) !== negate;
  });
  return (v) => alternatives.some((a) => a(v));
}

// Host-side value types whose native versions resolve through Node's real event loop (Blob, Response) or that a
// structured clone has to carry (Blob, File). Everything here settles in microtasks.

const encoder = new TextEncoder();
const decoder = new TextDecoder();

function bytesOf(part) {
  if (part instanceof Blob) return part._bytes;
  if (part instanceof ArrayBuffer) return new Uint8Array(part.slice(0));
  if (ArrayBuffer.isView(part)) return new Uint8Array(part.buffer.slice(part.byteOffset, part.byteOffset + part.byteLength));
  return encoder.encode(String(part));
}

export class Blob {
  constructor(parts = [], options) {
    const chunks = Array.from(parts, bytesOf);
    if (chunks.length === 1) this._bytes = chunks[0];
    else {
      this._bytes = new Uint8Array(chunks.reduce((n, c) => n + c.length, 0));
      let at = 0;
      for (const c of chunks) {
        this._bytes.set(c, at);
        at += c.length;
      }
    }
    this.type = String(options?.type ?? "").toLowerCase();
  }
  get size() {
    return this._bytes.length;
  }
  arrayBuffer() {
    const { buffer, byteOffset, byteLength } = this._bytes;
    return Promise.resolve(buffer.slice(byteOffset, byteOffset + byteLength));
  }
  bytes() {
    return Promise.resolve(this._bytes.slice());
  }
  text() {
    return Promise.resolve(decoder.decode(this._bytes));
  }
  slice(start = 0, end = this.size, type = "") {
    const out = new Blob([], { type });
    out._bytes = this._bytes.slice(start, end);
    return out;
  }
  stream() {
    return streamOf(this._bytes);
  }
  get [Symbol.toStringTag]() {
    return "Blob";
  }
}

export class File extends Blob {
  constructor(parts, name, options) {
    super(parts, options);
    this.name = String(name);
    this.lastModified = options?.lastModified ?? 0;
    this.webkitRelativePath = "";
  }
  get [Symbol.toStringTag]() {
    return "File";
  }
}

function streamOf(bytes) {
  let done = bytes.length === 0;
  const reader = {
    read() {
      if (done) return Promise.resolve({ done: true, value: undefined });
      done = true;
      return Promise.resolve({ done: false, value: bytes.slice() });
    },
    cancel() {
      done = true;
      return Promise.resolve();
    },
    releaseLock() {},
    closed: Promise.resolve(),
  };
  return { getReader: () => reader, cancel: () => reader.cancel(), locked: false };
}

export class Response {
  constructor(body = null, init = {}) {
    this._bytes = body === null || body === undefined ? new Uint8Array(0) : bytesOf(body);
    this.status = init.status ?? 200;
    this.statusText = init.statusText ?? "";
    this.headers = new Headers(init.headers);
    this.url = init.url ?? "";
    this.redirected = false;
    this.type = "basic";
    this.bodyUsed = false;
    this.body = streamOf(this._bytes);
  }
  get ok() {
    return this.status >= 200 && this.status < 300;
  }
  _take() {
    if (this.bodyUsed) return Promise.reject(new TypeError("Body is unusable: Body has already been read"));
    this.bodyUsed = true;
    return Promise.resolve(this._bytes);
  }
  text() {
    return this._take().then((b) => decoder.decode(b));
  }
  json() {
    return this.text().then(JSON.parse);
  }
  arrayBuffer() {
    return this._take().then((b) => b.buffer.slice(b.byteOffset, b.byteOffset + b.byteLength));
  }
  blob() {
    return this._take().then((b) => new Blob([b], { type: this.headers.get("content-type") ?? "" }));
  }
  clone() {
    return new Response(this._bytes, { status: this.status, statusText: this.statusText, headers: this.headers, url: this.url });
  }
  static error() {
    return Object.assign(new Response(), { type: "error", status: 0 });
  }
}

export class FormData {
  constructor() {
    this._entries = [];
  }
  append(name, value, filename) {
    this._entries.push([name, value, filename]);
  }
  set(name, value, filename) {
    this.delete(name);
    this.append(name, value, filename);
  }
  delete(name) {
    this._entries = this._entries.filter((e) => e[0] !== name);
  }
  get(name) {
    return this._entries.find((e) => e[0] === name)?.[1] ?? null;
  }
  getAll(name) {
    return this._entries.filter((e) => e[0] === name).map((e) => e[1]);
  }
  has(name) {
    return this._entries.some((e) => e[0] === name);
  }
  *entries() {
    for (const [k, v] of this._entries) yield [k, v];
  }
  [Symbol.iterator]() {
    return this.entries();
  }
}

// The structured clone algorithm for the values pages store: plain data, dates, binary data, maps, sets, errors and
// (shared, because immutable) blobs. Throws DataCloneError for functions and symbols, like the platform.
export function structuredClone(value) {
  return cloneWith(value, null);
}

function cloneWith(value, seen) {
  if (typeof value !== "object" || value === null) {
    if (typeof value === "function" || typeof value === "symbol") throw new DOMException(`${String(value).slice(0, 80)} could not be cloned.`, "DataCloneError");
    return value;
  }
  const proto = Object.getPrototypeOf(value);
  if (proto === Object.prototype || proto === null) {
    seen ??= new Map();
    const known = seen.get(value);
    if (known !== undefined) return known;
    const out = {};
    seen.set(value, out);
    const keys = Object.keys(value);
    for (let i = 0; i < keys.length; i++) {
      const v = value[keys[i]];
      out[keys[i]] = typeof v === "object" || typeof v === "function" || typeof v === "symbol" ? cloneWith(v, seen) : v;
    }
    return out;
  }
  if (Array.isArray(value)) {
    seen ??= new Map();
    const known = seen.get(value);
    if (known !== undefined) return known;
    const out = new Array(value.length);
    seen.set(value, out);
    for (let i = 0; i < value.length; i++) {
      const v = value[i];
      out[i] = typeof v === "object" || typeof v === "function" || typeof v === "symbol" ? cloneWith(v, seen) : v;
    }
    return out;
  }
  if (value instanceof Blob) return value;
  if (value instanceof Date) return new Date(value.getTime());
  if (value instanceof ArrayBuffer) return value.slice(0);
  if (ArrayBuffer.isView(value)) {
    const buffer = value.buffer.slice(value.byteOffset, value.byteOffset + value.byteLength);
    return value instanceof DataView ? new DataView(buffer) : new value.constructor(buffer);
  }
  seen ??= new Map();
  const known = seen.get(value);
  if (known !== undefined) return known;
  if (value instanceof Map) {
    const out = new Map();
    seen.set(value, out);
    for (const [k, v] of value) out.set(cloneWith(k, seen), cloneWith(v, seen));
    return out;
  }
  if (value instanceof Set) {
    const out = new Set();
    seen.set(value, out);
    for (const v of value) out.add(cloneWith(v, seen));
    return out;
  }
  if (value instanceof RegExp) return new RegExp(value.source, value.flags);
  if (value instanceof Error) {
    const out = new Error(value.message);
    out.name = value.name;
    out.stack = value.stack;
    return out;
  }
  if (value._listeners !== undefined) throw new DOMException("The object could not be cloned.", "DataCloneError");
  // Class instances keep their own enumerable data and lose their prototype.
  const out = {};
  seen.set(value, out);
  for (const k of Object.keys(value)) out[k] = cloneWith(value[k], seen);
  return out;
}

// The pixel size of the image formats the product accepts, or null for bytes no browser would decode.
// A picture as a device decodes it, or null when the bytes are none.
export function decodePicture(bytes) {
  const size = imageSize(bytes);
  return size === null ? null : { bytes, ...size };
}
export function imageSize(bytes) {
  const b = bytes;
  if (b.length >= 24 && b[0] === 0x89 && b[1] === 0x50 && b[2] === 0x4e && b[3] === 0x47)
    return { width: ((b[16] << 24) | (b[17] << 16) | (b[18] << 8) | b[19]) >>> 0, height: ((b[20] << 24) | (b[21] << 16) | (b[22] << 8) | b[23]) >>> 0 };
  if (b.length >= 10 && b[0] === 0x47 && b[1] === 0x49 && b[2] === 0x46) return { width: b[6] | (b[7] << 8), height: b[8] | (b[9] << 8) };
  if (b.length >= 4 && b[0] === 0xff && b[1] === 0xd8) {
    let i = 2;
    while (i + 9 < b.length) {
      if (b[i] !== 0xff) return null;
      const marker = b[i + 1];
      if (marker >= 0xc0 && marker <= 0xcf && marker !== 0xc4 && marker !== 0xc8 && marker !== 0xcc)
        return { height: (b[i + 5] << 8) | b[i + 6], width: (b[i + 7] << 8) | b[i + 8] };
      i += 2 + ((b[i + 2] << 8) | b[i + 3]);
    }
  }
  return null;
}

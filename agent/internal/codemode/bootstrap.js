(function () {
  "use strict";

  const PASSTHRU_KINDS = {
    cancelled: true,
    budget: true,
    policy: true,
    approval: true,
    limit: true,
  };

  function __evenerErrorKind__(name, code) {
    const c = String(code || "").toLowerCase();
    if (c === "canceled" || c === "cancelled") return "cancelled";
    if (c === "budget" || c === "budget_exceeded") return "budget";
    if (c === "policy" || c === "policy_denied" || c === "sandbox_denied" || c === "forbidden") return "policy";
    if (c === "approval" || c === "approval_denied") return "approval";
    if (c === "timeout" || c === "run_timeout") return "timeout";
    if (name === "LimitError") return "limit";
    return "tool";
  }

  class ToolError extends Error {
    constructor(message, opts) {
      super(message || "tool call failed");
      this.name = "ToolError";
      const o = opts || {};
      this.tool = o.tool || "";
      this.code = o.code || "tool_error";
      this.kind = o.kind || __evenerErrorKind__(this.name, this.code);
      this.passThrough = Boolean(PASSTHRU_KINDS[this.kind]);
      if (o.structuredContent !== undefined) {
        this.structuredContent = o.structuredContent;
      }
      if (o.artifactRef !== undefined && o.artifactRef !== "") {
        this.artifactRef = o.artifactRef;
      }
    }
  }

  class LimitError extends Error {
    constructor(message, opts) {
      super(message || "limit exceeded");
      this.name = "LimitError";
      const o = opts || {};
      this.code = o.code || "limit_exceeded";
      this.kind = o.kind || __evenerErrorKind__(this.name, this.code);
      this.passThrough = true;
      if (o.structuredContent !== undefined) {
        this.structuredContent = o.structuredContent;
      }
    }
  }

  function isPassThroughError(err) {
    if (!err || typeof err !== "object") return false;
    if (err.passThrough === true) return true;
    if (err instanceof LimitError) return true;
    if (typeof err.kind === "string" && PASSTHRU_KINDS[err.kind]) return true;
    return false;
  }

  globalThis.ToolError = ToolError;
  globalThis.LimitError = LimitError;
  globalThis.isPassThroughError = isPassThroughError;

  globalThis.__evenerMakeHostError__ = function __evenerMakeHostError__(name, code, message, structuredJSON) {
    let parsed;
    if (structuredJSON) {
      try {
        parsed = JSON.parse(structuredJSON);
      } catch (_) {}
    }
    let err;
    if (name === "ToolError") {
      let tool = "";
      let artifactRef = "";
      let structuredContent = parsed;
      if (parsed && typeof parsed === "object" && parsed.__evener_tool_error__ === true) {
        tool = parsed.tool || "";
        artifactRef = parsed.artifactRef || "";
        structuredContent = parsed.structuredContent;
      }
      err = new ToolError(message, {
        tool,
        code: code || "tool_error",
        structuredContent,
        artifactRef,
      });
    } else if (name === "LimitError") {
      err = new LimitError(message, {
        code: code || "limit_exceeded",
        structuredContent: parsed,
      });
    } else {
      err = new Error(message || "host call failed");
      err.name = name || "HostError";
      if (code) err.code = code;
      if (parsed !== undefined) err.structuredContent = parsed;
    }
    err.stack = "";
    return err;
  };

  // ---- Confined Node module surface: fs, path, Buffer, process, require ----
  // These are pre-bound globals; require() resolves the same built-ins for
  // pasted Node code. Every fs operation is one synchronous host call routed
  // through the session's confined execution environment (sandbox ceilings
  // and read-before-edit tracking); the worker never touches the filesystem
  // itself. PR 1 exposes the read-only ops; mutating methods arrive with the
  // write slice.

  function __evenerHostCallSync(method, args) {
    const raw = globalThis.__hostCallSync(method, JSON.stringify(args === undefined ? {} : args));
    let env;
    try {
      env = JSON.parse(raw);
    } catch (_) {
      throw new Error("host call " + method + " returned an unreadable envelope: " + String(raw).slice(0, 200));
    }
    if (!env.ok) {
      const e = env.error || {};
      throw globalThis.__evenerMakeHostError__(
        e.name || "Error",
        e.code || "",
        e.message || "host call failed",
        e.structured_content === undefined ? "" : JSON.stringify(e.structured_content)
      );
    }
    return env.result;
  }

  function __evenerUtf8Encode(str) {
    const out = new Uint8Array(str.length * 3);
    let oi = 0;
    for (let i = 0; i < str.length; i++) {
      let c = str.codePointAt(i);
      if (c > 0xffff) i++;
      if (c < 0x80) {
        out[oi++] = c;
      } else if (c < 0x800) {
        out[oi++] = 0xc0 | (c >> 6);
        out[oi++] = 0x80 | (c & 63);
      } else if (c < 0x10000) {
        out[oi++] = 0xe0 | (c >> 12);
        out[oi++] = 0x80 | ((c >> 6) & 63);
        out[oi++] = 0x80 | (c & 63);
      } else {
        out[oi++] = 0xf0 | (c >> 18);
        out[oi++] = 0x80 | ((c >> 12) & 63);
        out[oi++] = 0x80 | ((c >> 6) & 63);
        out[oi++] = 0x80 | (c & 63);
      }
    }
    return out.subarray(0, oi);
  }

  function __evenerUtf8Decode(bytes) {
    let s = "";
    const n = bytes.length;
    let i = 0;
    while (i < n) {
      const b = bytes[i];
      let cp;
      let size;
      if (b < 0x80) {
        cp = b;
        size = 1;
      } else if (b >= 0xc2 && b < 0xe0) {
        cp = b & 0x1f;
        size = 2;
      } else if (b >= 0xe0 && b < 0xf0) {
        cp = b & 0x0f;
        size = 3;
      } else if (b >= 0xf0 && b < 0xf5) {
        cp = b & 0x07;
        size = 4;
      } else {
        s += String.fromCharCode(0xfffd);
        i++;
        continue;
      }
      let bad = i + size > n;
      if (!bad) {
        for (let k = 1; k < size; k++) {
          const cb = bytes[i + k];
          if ((cb & 0xc0) !== 0x80) {
            bad = true;
            break;
          }
          cp = (cp << 6) | (cb & 0x3f);
        }
      }
      const minCp = size === 1 ? 0 : size === 2 ? 0x80 : size === 3 ? 0x800 : 0x10000;
      if (bad || cp > 0x10ffff || (cp >= 0xd800 && cp <= 0xdfff) || cp < minCp) {
        s += String.fromCharCode(0xfffd);
        i++;
        continue;
      }
      s += String.fromCodePoint(cp);
      i += size;
    }
    return s;
  }

  // The Buffer and fs bindings share this codec so base64 has exactly one
  // implementation inside a code-mode worker, and it stays private to the
  // bootstrap so the bare worker runtime never leaks base64 globals.
  const B64_CHARS = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
  const B64_LOOKUP = new Uint8Array(128);
  B64_LOOKUP.fill(255);
  for (let i = 0; i < B64_CHARS.length; i++) {
    B64_LOOKUP[B64_CHARS.charCodeAt(i)] = i;
  }

  function u8ToBase64(bytes) {
    const len = bytes.length;
    if (len === 0) return "";
    const parts = [];
    const chunk = 768; // multiple of 3, keeps intermediate JS strings small
    for (let offset = 0; offset < len; offset += chunk) {
      const end = Math.min(offset + chunk, len);
      let out = "";
      let i = offset;
      for (; i + 2 < end; i += 3) {
        const n = (bytes[i] << 16) | (bytes[i + 1] << 8) | bytes[i + 2];
        out += B64_CHARS[(n >> 18) & 63] +
               B64_CHARS[(n >> 12) & 63] +
               B64_CHARS[(n >> 6) & 63] +
               B64_CHARS[n & 63];
      }
      if (i < end) {
        const a = bytes[i];
        const b = i + 1 < end ? bytes[i + 1] : 0;
        const n = (a << 16) | (b << 8);
        out += B64_CHARS[(n >> 18) & 63] + B64_CHARS[(n >> 12) & 63];
        out += i + 1 < end ? B64_CHARS[(n >> 6) & 63] : "=";
        out += "=";
      }
      parts.push(out);
    }
    return parts.join("");
  }

  function base64ToU8(b64) {
    const len = b64.length;
    if (len === 0) return new Uint8Array(0);
    let pad = 0;
    if (b64.charCodeAt(len - 1) === 61) pad++;
    if (len >= 2 && b64.charCodeAt(len - 2) === 61) pad++;
    const outLen = ((len * 3) >> 2) - pad;
    const out = new Uint8Array(outLen);
    let oi = 0;
    for (let i = 0; i < len; i += 4) {
      const c0 = B64_LOOKUP[b64.charCodeAt(i)];
      const c1 = B64_LOOKUP[b64.charCodeAt(i + 1)];
      const c2 = i + 2 < len && b64.charCodeAt(i + 2) !== 61 ? B64_LOOKUP[b64.charCodeAt(i + 2)] : 0;
      const c3 = i + 3 < len && b64.charCodeAt(i + 3) !== 61 ? B64_LOOKUP[b64.charCodeAt(i + 3)] : 0;
      const n = (c0 << 18) | (c1 << 12) | (c2 << 6) | c3;
      if (oi < outLen) out[oi++] = (n >> 16) & 255;
      if (oi < outLen) out[oi++] = (n >> 8) & 255;
      if (oi < outLen) out[oi++] = n & 255;
    }
    return out;
  }

  globalThis.__evenerU8ToBase64__ = u8ToBase64;
  globalThis.__evenerBase64ToU8__ = base64ToU8;

  function __evenerEncodeString(str, encoding) {
    const enc = encoding === undefined || encoding === null ? "utf8" : String(encoding).toLowerCase();
    if (enc === "utf8" || enc === "utf-8") return __evenerUtf8Encode(str);
    if (enc === "base64") return globalThis.__evenerBase64ToU8__(str);
    if (enc === "hex") {
      if (str.length % 2 !== 0) throw new TypeError("hex input must have an even number of characters");
      const out = new Uint8Array(str.length / 2);
      for (let i = 0; i < out.length; i++) {
        const hi = parseInt(str.slice(i * 2, i * 2 + 1), 16);
        const lo = parseInt(str.slice(i * 2 + 1, i * 2 + 2), 16);
        if (Number.isNaN(hi) || Number.isNaN(lo)) throw new TypeError("invalid hex input");
        out[i] = (hi << 4) | lo;
      }
      return out;
    }
    if (enc === "latin1" || enc === "binary" || enc === "ascii") {
      const out = new Uint8Array(str.length);
      for (let i = 0; i < str.length; i++) out[i] = str.charCodeAt(i) & 0xff;
      return out;
    }
    throw new TypeError("unsupported encoding '" + encoding + "' (use utf8, base64, hex, latin1, or binary)");
  }

  function __evenerBytesToHex(bytes) {
    const HEX = "0123456789abcdef";
    let s = "";
    for (let i = 0; i < bytes.length; i++) {
      s += HEX[bytes[i] >> 4] + HEX[bytes[i] & 15];
    }
    return s;
  }

  const Buffer = class Buffer extends Uint8Array {
    constructor(arg, encodingOrOffset, length) {
      if (arg instanceof ArrayBuffer) {
        // Species protocol from inherited subarray(): a view of the same
        // buffer at the given byte offset and element length.
        super(arg, encodingOrOffset, length);
      } else if (typeof arg === "number") {
        super(arg > 0 ? arg : 0);
      } else if (arg instanceof Uint8Array) {
        super(arg.length);
        this.set(arg);
      } else if (typeof arg === "string") {
        const bytes = __evenerEncodeString(arg, encodingOrOffset);
        super(bytes.length);
        this.set(bytes);
      } else if (Array.isArray(arg)) {
        super(arg.length);
        for (let i = 0; i < arg.length; i++) this[i] = arg[i] & 0xff;
      } else {
        super(0);
      }
    }

    toString(encoding, start, end) {
      const enc = (encoding === undefined || encoding === null ? "utf8" : String(encoding)).toLowerCase();
      const view = this.subarray(start === undefined ? 0 : start, end === undefined ? this.length : end);
      if (enc === "utf8" || enc === "utf-8") return __evenerUtf8Decode(view);
      if (enc === "base64") return globalThis.__evenerU8ToBase64__(view);
      if (enc === "hex") return __evenerBytesToHex(view);
      if (enc === "latin1" || enc === "binary" || enc === "ascii") {
        let s = "";
        for (let i = 0; i < view.length; i++) s += String.fromCharCode(view[i]);
        return s;
      }
      throw new TypeError("Buffer.toString: unsupported encoding '" + encoding + "' (use utf8, base64, hex, latin1, or binary)");
    }

    fill(value, encoding) {
      if (typeof value === "string" && value !== "") {
        const bytes = __evenerEncodeString(value, encoding);
        for (let i = 0; i < this.length; i++) this[i] = bytes[i % bytes.length];
      } else {
        const b = Number(value) & 0xff;
        for (let i = 0; i < this.length; i++) this[i] = b;
      }
      return this;
    }
  };
  Buffer.from = function (arg, encoding) {
    return new Buffer(arg, encoding);
  };
  Buffer.alloc = function (size, fill, encoding) {
    const b = new Buffer(size);
    if (fill !== undefined && fill !== null) b.fill(fill, encoding);
    return b;
  };
  Buffer.isBuffer = function (v) {
    return v instanceof Buffer;
  };
  Buffer.byteLength = function (str, encoding) {
    return __evenerEncodeString(String(str), encoding).length;
  };
  Buffer.concat = function (list) {
    const parts = Array.from(list || []);
    let total = 0;
    for (const p of parts) {
      if (!(p instanceof Uint8Array)) throw new TypeError("Buffer.concat: items must be Uint8Arrays");
      total += p.length;
    }
    const out = new Buffer(total);
    let off = 0;
    for (const p of parts) {
      out.set(p, off);
      off += p.length;
    }
    return out;
  };

  const path = (function () {
    function normalize(p) {
      const s = String(p);
      if (s === "") return ".";
      const isAbs = s.charCodeAt(0) === 47;
      const endsSlash = s.charCodeAt(s.length - 1) === 47;
      const out = [];
      for (const seg of s.split("/")) {
        if (seg === "" || seg === ".") continue;
        if (seg === "..") {
          if (out.length > 0 && out[out.length - 1] !== "..") {
            out.pop();
            continue;
          }
          if (isAbs) continue;
          out.push("..");
          continue;
        }
        out.push(seg);
      }
      let res = out.join("/");
      if (isAbs) res = "/" + res;
      if (res === "") return isAbs ? "/" : endsSlash ? "./" : ".";
      if (endsSlash && res.charCodeAt(res.length - 1) !== 47) res += "/";
      return res;
    }
    function join(...parts) {
      let joined = "";
      for (const part of parts) {
        if (typeof part !== "string") throw new TypeError("path.join: arguments must be strings");
        if (part !== "") joined = joined === "" ? part : joined + "/" + part;
      }
      return joined === "" ? "." : normalize(joined);
    }
    function isAbsolute(p) {
      return typeof p === "string" && p.charCodeAt(0) === 47;
    }
    function resolve(...parts) {
      let abs = "";
      for (const part of parts) {
        if (typeof part !== "string") throw new TypeError("path.resolve: arguments must be strings");
        if (part !== "") abs = isAbsolute(part) ? part : abs === "" ? part : abs + "/" + part;
      }
      if (!isAbsolute(abs)) abs = (globalThis.process.cwd() || "/") + "/" + abs;
      return normalize(abs);
    }
    function relative(from, to) {
      const absFrom = resolve(from);
      const absTo = resolve(to);
      if (absFrom === absTo) return "";
      const fromSegs = absFrom.split("/").filter((s) => s !== "");
      const toSegs = absTo.split("/").filter((s) => s !== "");
      let i = 0;
      while (i < fromSegs.length && i < toSegs.length && fromSegs[i] === toSegs[i]) i++;
      let rel = "";
      for (let u = i; u < fromSegs.length; u++) rel += "../";
      rel += toSegs.slice(i).join("/");
      return rel === "" ? "." : rel;
    }
    function basename(p, ext) {
      let s = String(p);
      while (s.length > 1 && s.charCodeAt(s.length - 1) === 47) s = s.slice(0, -1);
      const at = s.lastIndexOf("/");
      let name = at >= 0 ? s.slice(at + 1) : s;
      if (
        typeof ext === "string" &&
        ext !== "" &&
        name.length > ext.length &&
        name.slice(name.length - ext.length) === ext
      ) {
        name = name.slice(0, name.length - ext.length);
      }
      return name;
    }
    function dirname(p) {
      const s = String(p);
      const at = s.lastIndexOf("/");
      if (at < 0) return ".";
      if (at === 0) return "/";
      let d = s.slice(0, at);
      while (d.length > 1 && d.charCodeAt(d.length - 1) === 47) d = d.slice(0, -1);
      return d === "" ? "/" : d;
    }
    function extname(p) {
      const s = String(p);
      const base = s.slice(s.lastIndexOf("/") + 1);
      const at = base.lastIndexOf(".");
      if (at <= 0) return "";
      return base.slice(at);
    }
    const path = {
      join,
      resolve,
      normalize,
      relative,
      basename,
      dirname,
      extname,
      isAbsolute,
      sep: "/",
      delimiter: ":",
    };
    path.posix = path;
    return path;
  })();

  function __evenerNormalizeFsEncoding(encoding) {
    if (encoding === undefined || encoding === null) return null;
    if (typeof encoding === "object") {
      if (encoding.encoding === undefined || encoding.encoding === null) return null;
      return __evenerNormalizeFsEncoding(encoding.encoding);
    }
    const enc = String(encoding).toLowerCase();
    if (enc === "" || enc === "buffer") return null;
    return enc;
  }

  const fsTarget = {
    readFileSync(filePath, encoding) {
      const enc = __evenerNormalizeFsEncoding(encoding);
      const res = __evenerHostCallSync("fs", { op: "readFile", path: String(filePath), encoding: enc });
      if (enc === null) {
        const bytes = globalThis.__evenerBase64ToU8__(String((res && res.dataB64) || ""));
        return new Buffer(bytes);
      }
      if (!res || typeof res.data !== "string") {
        throw new Error("fs read of " + filePath + " returned no text payload");
      }
      return res.data;
    },
    readdirSync(dirPath, opts) {
      const withTypes =
        !!(opts && typeof opts === "object" && (opts.withFileTypes === true || opts.withTypes === true));
      const res = __evenerHostCallSync("fs", { op: "readdir", path: String(dirPath) });
      const entries = (res && res.entries) || [];
      if (!withTypes) return entries.map((e) => e.name);
      return entries.map((e) => ({
        name: e.name,
        isDirectory() {
          return e.isDir === true;
        },
        isFile() {
          return e.isRegular === true;
        },
        isSymbolicLink() {
          return e.isSymlink === true;
        },
      }));
    },
    statSync(filePath) {
      const res = __evenerHostCallSync("fs", { op: "stat", path: String(filePath) });
      return __evenerMakeStats(res || {});
    },
    lstatSync(filePath) {
      const res = __evenerHostCallSync("fs", { op: "lstat", path: String(filePath) });
      return __evenerMakeStats(res || {});
    },
    existsSync(filePath) {
      try {
        const res = __evenerHostCallSync("fs", { op: "exists", path: String(filePath) });
        return !!(res && res.exists);
      } catch (_) {
        // existsSync answers false for any failure, matching Node.
        return false;
      }
    },
    realpathSync(filePath) {
      const res = __evenerHostCallSync("fs", { op: "realpath", path: String(filePath) });
      return String((res && res.path) || "");
    },
  };
  const fs = __evenerMakeNamespaceProxy__(
    "fs",
    fsTarget,
    "readFileSync(path, encoding?), readdirSync(path, {withFileTypes?}), statSync/lstatSync/existsSync/realpathSync, promises.*",
    {
      readFile: "fs.readFileSync",
      readdir: "fs.readdirSync",
      stat: "fs.statSync",
      lstat: "fs.lstatSync",
      exists: "fs.existsSync",
      realpath: "fs.realpathSync",
      writeFileSync: "write ops arrive with the fs write slice; read via fs.readFileSync for now",
      appendFileSync: "write ops arrive with the fs write slice; read via fs.readFileSync for now",
      mkdirSync: "write ops arrive with the fs write slice; read via fs.readdirSync for now",
      rmSync: "write ops arrive with the fs write slice",
      unlinkSync: "write ops arrive with the fs write slice",
      renameSync: "write ops arrive with the fs write slice",
    }
  );

  function __evenerMakeStats(s) {
    return {
      size: s.size || 0,
      mode: s.mode || 0,
      mtimeMs: s.mtimeMs || 0,
      atimeMs: s.atimeMs || 0,
      ctimeMs: s.ctimeMs || 0,
      isFile() {
        return s.isRegular === true;
      },
      isDirectory() {
        return s.isDir === true;
      },
      isSymbolicLink() {
        return s.isSymlink === true;
      },
    };
  }

  function __evenerPromisifiedFs(name) {
    return function (...args) {
      return Promise.resolve().then(() => fs[name](...args));
    };
  }
  const fsPromises = {};
  for (const name of [
    "readFileSync",
    "readdirSync",
    "statSync",
    "lstatSync",
    "realpathSync",
  ]) {
    fsPromises[name.replace(/Sync$/, "")] = __evenerPromisifiedFs(name);
  }
  fs.promises = fsPromises;

  let __evenerPlatformCache = "";
  const process = {
    env: {},
    get platform() {
      if (__evenerPlatformCache === "") {
        const res = __evenerHostCallSync("fs", { op: "cwd" });
        __evenerPlatformCache = String((res && res.platform) || "");
      }
      return __evenerPlatformCache;
    },
    cwd() {
      const res = __evenerHostCallSync("fs", { op: "cwd" });
      return String((res && res.path) || "");
    },
  };

  const __evenerBuiltinModules = {
    fs: fs,
    "node:fs": fs,
    "fs/promises": fsPromises,
    "node:fs/promises": fsPromises,
    path: path,
    "node:path": path,
    buffer: { Buffer: Buffer },
    "node:buffer": { Buffer: Buffer },
    process: process,
    "node:process": process,
  };
  const require = function require(module) {
    const key = String(module);
    if (Object.prototype.hasOwnProperty.call(__evenerBuiltinModules, key)) {
      return __evenerBuiltinModules[key];
    }
    const err = new Error(
      "Cannot find module '" +
        key +
        "'. Built-in modules available inside run_code: fs, node:fs, fs/promises, node:fs/promises, path, node:path, buffer, node:buffer, process, node:process"
    );
    err.code = "MODULE_NOT_FOUND";
    throw err;
  };

  globalThis.Buffer = Buffer;
  globalThis.path = path;
  globalThis.process = process;
  globalThis.fs = fs;
  globalThis.require = require;
  // The workspace codec tags these module singletons so a checkpoint
  // round-trip rebinds the live objects instead of stranding valueless copies.
  globalThis.__evenerBuiltinModules__ = __evenerBuiltinModules;

  let __activePhase = "";
  let __timerGen = 0;
  let __nextTimerID = 0;
  let __activeTimers = Object.create(null);

  globalThis.__evenerResetCellPhase__ = function () {
    __activePhase = "";
    __timerGen++;
    __activeTimers = Object.create(null);
  };

  globalThis.sleep = function sleep(ms) {
    const raw = ms === undefined ? 0 : Number(ms);
    if (!Number.isFinite(raw) || raw < 0) {
      throw new RangeError("sleep(ms) requires a non-negative finite number of milliseconds");
    }
    return globalThis.__hostCall("sleep", JSON.stringify({ ms: Math.floor(raw) }));
  };

  globalThis.setTimeout = function setTimeout(fn, ms, ...args) {
    if (typeof fn !== "function") {
      throw new TypeError("setTimeout callback must be a function");
    }
    const raw = ms === undefined ? 0 : Number(ms);
    const delay = Number.isFinite(raw) && raw > 0 ? Math.floor(raw) : 0;
    const id = ++__nextTimerID;
    const gen = __timerGen;
    __activeTimers[id] = gen;
    globalThis.sleep(delay).then(
      () => {
        if (__activeTimers[id] === gen && __timerGen === gen) {
          delete __activeTimers[id];
          try {
            fn(...args);
          } catch (err) {
            globalThis.log(
              "setTimeout callback error: " + (err && err.message ? err.message : String(err))
            );
          }
        }
      },
      () => {
        if (__activeTimers[id] === gen) {
          delete __activeTimers[id];
        }
      }
    );
    return id;
  };

  globalThis.clearTimeout = function clearTimeout(id) {
    delete __activeTimers[id];
  };

  globalThis.communicate = function communicate() {
    throw new ToolError(
      "communicate() is an outer tool, not callable inside run_code; return your summary from run_code and call the outer communicate tool directly.",
      { tool: "communicate", code: "outer_tool_only", kind: "tool" }
    );
  };

  function formatLogMessage(val) {
    if (typeof val === "string") return val;
    try {
      const s = JSON.stringify(val);
      return s === undefined ? String(val) : s;
    } catch (_) {
      return String(val);
    }
  }

  globalThis.phase = function (title) {
    const p = title === undefined || title === null ? "" : String(title);
    __activePhase = p;
    return globalThis.__hostCall("phase", JSON.stringify({ phase: p }));
  };

  globalThis.log = function (message) {
    const msg = formatLogMessage(message);
    if (typeof globalThis.__cellEmitOutput__ === "function") {
      globalThis.__cellEmitOutput__("log", msg);
    }
    return globalThis.__hostCall("log", JSON.stringify({ message: msg, phase: __activePhase }));
  };

  function __evenerSuggestMethod__(namespace, name, target, aliases) {
    if (aliases && Object.prototype.hasOwnProperty.call(aliases, name)) {
      return aliases[name];
    }
    const lower = name.toLowerCase();
    if (aliases && Object.prototype.hasOwnProperty.call(aliases, lower)) {
      return aliases[lower];
    }
    const keys = Object.keys(target);
    for (let i = 0; i < keys.length; i++) {
      const k = keys[i];
      const kl = k.toLowerCase();
      if (lower === kl || (lower.length >= 2 && (lower.indexOf(kl) >= 0 || kl.indexOf(lower) >= 0))) {
        return namespace + "." + k;
      }
    }
    return "";
  }

  function __evenerMakeNamespaceProxy__(namespace, target, signatures, aliases) {
    return new Proxy(target, {
      get(t, prop, receiver) {
        if (typeof prop === "symbol" || prop === "then" || prop === "toJSON" || prop in t) {
          return Reflect.get(t, prop, receiver);
        }
        const badName = String(prop);
        const suggestion = __evenerSuggestMethod__(namespace, badName, t, aliases);
        return function __evenerUnknownApiMethod__() {
          const hint = suggestion ? " Did you mean " + suggestion + "?" : "";
          throw new TypeError(
            namespace + "." + badName + " is not a function." + hint + " Available on " + namespace + ": " + signatures + "."
          );
        };
      },
    });
  }

  if (globalThis.workspace && typeof globalThis.workspace === "object") {
    globalThis.workspace = __evenerMakeNamespaceProxy__(
      "workspace",
      globalThis.workspace,
      "keys(), reset() (top-level store(key, val), load(key))",
      {
        get: "top-level load(key)",
        read: "top-level load(key)",
        load: "top-level load(key)",
        set: "top-level store(key, val)",
        put: "top-level store(key, val)",
        save: "top-level store(key, val)",
        store: "top-level store(key, val)",
        clear: "workspace.reset()",
        delete: "workspace.reset()",
        list: "workspace.keys()",
      }
    );
  }

  globalThis.lines = function (str) {
    const s = str === undefined || str === null ? "" : String(str);
    if (s.length === 0) return [];
    const normalized = s.replace(/\r?\n$/, "");
    if (normalized.length === 0) return [""];
    return normalized.split(/\r?\n/);
  };

  globalThis.grepLines = function (str, pattern) {
    const re = pattern instanceof RegExp ? pattern : new RegExp(String(pattern));
    const all = globalThis.lines(str);
    const matches = [];
    for (let i = 0; i < all.length; i++) {
      re.lastIndex = 0;
      if (re.test(all[i])) {
        matches.push({ line: i + 1, text: all[i] });
      }
    }
    return matches;
  };

  if (typeof globalThis.store === "function" && typeof globalThis.load === "function") {
    globalThis.store.append = function (key, item) {
      const cur = globalThis.load(key);
      const next = Array.isArray(cur) ? cur.slice() : [];
      next.push(item);
      globalThis.store(key, next);
      return next;
    };
    globalThis.store.addSet = function (key, item, keyFn) {
      const cur = globalThis.load(key);
      const next = Array.isArray(cur) ? cur.slice() : [];
      const idOf = typeof keyFn === "function"
        ? keyFn
        : (v) => {
            try {
              return JSON.stringify(v);
            } catch (_) {
              return String(v);
            }
          };
      const targetKey = idOf(item);
      for (let i = 0; i < next.length; i++) {
        if (idOf(next[i]) === targetKey) {
          return next;
        }
      }
      next.push(item);
      globalThis.store(key, next);
      return next;
    };
    globalThis.store.merge = function (key, delta, joinFn) {
      const cur = globalThis.load(key);
      let next;
      if (typeof joinFn === "function") {
        next = joinFn(cur, delta);
      } else if (cur && typeof cur === "object" && !Array.isArray(cur) && delta && typeof delta === "object" && !Array.isArray(delta)) {
        next = Object.assign({}, cur, delta);
      } else {
        next = delta;
      }
      globalThis.store(key, next);
      return next;
    };
  }
})();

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
  // itself. The surface carries the read-only ops; every mutating method
  // reads as undefined.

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
      else if (c >= 0xd800 && c <= 0xdfff) c = 0xfffd; // lone surrogate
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
    // Decoding follows the WHATWG UTF-8 algorithm: each invalid sequence is
    // replaced by ONE U+FFFD covering its maximal valid prefix, and output is
    // assembled in chunks so a multi-megabyte Buffer decodes in linear time.
    const units = [];
    const n = bytes.length;
    let i = 0;
    while (i < n) {
      const b = bytes[i];
      let cp, size, lo = 0x80, hi = 0xbf;
      if (b < 0x80) {
        cp = b;
        size = 1;
      } else if (b < 0xc2) {
        units.push(0xfffd);
        i++;
        continue;
      } else if (b < 0xe0) {
        cp = b & 0x1f;
        size = 2;
      } else if (b >= 0xe0 && b < 0xf0) {
        cp = b & 0x0f;
        size = 3;
        if (b === 0xe0) lo = 0xa0;
        else if (b === 0xed) hi = 0x9f;
      } else if (b >= 0xf0 && b < 0xf5) {
        cp = b & 0x07;
        size = 4;
        if (b === 0xf0) lo = 0x90;
        else if (b === 0xf4) hi = 0x8f;
      } else {
        units.push(0xfffd);
        i++;
        continue;
      }
      let k = 1;
      let bad = false;
      for (; k < size; k++) {
        if (i + k >= n) {
          bad = true;
          break;
        }
        const cb = bytes[i + k];
        const clo = k === 1 ? lo : 0x80;
        const chi = k === 1 ? hi : 0xbf;
        if (cb < clo || cb > chi) {
          bad = true;
          break;
        }
        cp = (cp << 6) | (cb & 0x3f);
      }
      if (bad) {
        units.push(0xfffd);
        i += k; // consume the maximal valid prefix with one replacement
        continue;
      }
      if (cp > 0xffff) {
        cp -= 0x10000;
        units.push(0xd800 + (cp >> 10), 0xdc00 + (cp & 0x3ff));
      } else {
        units.push(cp);
      }
      i += size;
    }
    const CHUNK = 8192;
    const parts = [];
    for (let off = 0; off < units.length; off += CHUNK) {
      parts.push(String.fromCharCode.apply(null, units.slice(off, Math.min(off + CHUNK, units.length))));
    }
    return parts.join("");
  }

  // Claim the worker runtime's base64 and UTF-8 byte-length codecs via its
  // one-shot handoff so one implementation serves both clone/spill and Buffer/fs.
  const __evenerCodecs =
    typeof globalThis.__evenerTakeBootstrapCodecs__ === "function"
      ? globalThis.__evenerTakeBootstrapCodecs__()
      : null;
  if (!__evenerCodecs) {
    throw new Error("code worker runtime did not provide bootstrap codecs");
  }
  const { u8ToBase64, base64ToU8, utf8ByteLength } = __evenerCodecs;

  function __evenerEncodeString(str, encoding) {
    const enc = encoding === undefined || encoding === null ? "utf8" : String(encoding).toLowerCase();
    if (enc === "utf8" || enc === "utf-8") return __evenerUtf8Encode(str);
    if (enc === "base64" || enc === "base64url") return base64ToU8(str);
    if (enc === "hex") {
      // Node's hex decoder stops at the first incomplete or invalid pair.
      const s = String(str);
      const out = [];
      for (let i = 0; i + 1 < s.length; i += 2) {
        const hi = hexVal(s.charCodeAt(i));
        const lo = hexVal(s.charCodeAt(i + 1));
        if (hi < 0 || lo < 0) break;
        out.push((hi << 4) | lo);
      }
      const bytes = new Uint8Array(out.length);
      for (let i = 0; i < out.length; i++) bytes[i] = out[i];
      return bytes;
    }
    if (enc === "latin1" || enc === "binary" || enc === "ascii") {
      const out = new Uint8Array(str.length);
      for (let i = 0; i < str.length; i++) out[i] = str.charCodeAt(i) & 0xff;
      return out;
    }
    throw new TypeError("unsupported encoding '" + encoding + "' (use utf8, base64, base64url, hex, latin1, binary, or ascii)");
  }

  function hexVal(c) {
    if (c >= 48 && c <= 57) return c - 48;
    if (c >= 97 && c <= 102) return c - 87;
    if (c >= 65 && c <= 70) return c - 55;
    return -1;
  }

  function __evenerBytesToHex(bytes) {
    const HEX = "0123456789abcdef";
    const parts = [];
    const CHUNK = 8192;
    for (let off = 0; off < bytes.length; off += CHUNK) {
      let out = "";
      const end = Math.min(off + CHUNK, bytes.length);
      for (let i = off; i < end; i++) {
        out += HEX[bytes[i] >> 4] + HEX[bytes[i] & 15];
      }
      parts.push(out);
    }
    return parts.join("");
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

    slice(start, end) {
      return this.subarray(start, end);
    }

    toString(encoding, start, end) {
      const enc = (encoding === undefined || encoding === null ? "utf8" : String(encoding)).toLowerCase();
      const view = this.subarray(start === undefined ? 0 : start, end === undefined ? this.length : end);
      if (enc === "utf8" || enc === "utf-8") return __evenerUtf8Decode(view);
      if (enc === "base64") return u8ToBase64(view);
      if (enc === "base64url") return u8ToBase64(view).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
      if (enc === "hex") return __evenerBytesToHex(view);
      if (enc === "latin1" || enc === "binary" || enc === "ascii") {
        // Chunked assembly keeps a multi-megabyte decode linear-time; ascii
        // masks each byte to its seven low bits like Node's 7-bit decode.
        const mask = enc === "ascii" ? 0x7f : 0xff;
        const parts = [];
        const CHUNK = 8192;
        for (let off = 0; off < view.length; off += CHUNK) {
          const chunk = [];
          const end = Math.min(off + CHUNK, view.length);
          for (let i = off; i < end; i++) chunk.push(view[i] & mask);
          parts.push(String.fromCharCode.apply(null, chunk));
        }
        return parts.join("");
      }
      throw new TypeError("Buffer.toString: unsupported encoding '" + encoding + "' (use utf8, base64, base64url, hex, latin1, binary, or ascii)");
    }

    fill(value, offset, end, encoding) {
      if (typeof offset === "string") {
        encoding = offset;
        offset = 0;
        end = this.length;
      } else if (typeof end === "string") {
        encoding = end;
        end = this.length;
      }
      const start = offset === undefined || offset === null ? 0 : Math.trunc(Number(offset)) || 0;
      const stop = end === undefined || end === null ? this.length : Math.trunc(Number(end)) || 0;
      if (start < 0 || start >= this.length || start >= stop) return this;
      let pattern;
      if (typeof value === "string" && value !== "") {
        pattern = __evenerEncodeString(value, encoding);
      } else if (value instanceof Uint8Array) {
        pattern = value;
      } else {
        pattern = [Number(value) & 0xff];
      }
      if (pattern.length === 0) return this;
      const limit = Math.min(stop, this.length);
      // The pattern repeats from the fill's start, not the buffer's.
      for (let i = start; i < limit; i++) {
        this[i] = pattern[(i - start) % pattern.length];
      }
      return this;
    }
  };
  Buffer.from = function (arg, encodingOrOffset, length) {
    return new Buffer(arg, encodingOrOffset, length);
  };
  Buffer.alloc = function (size, fill, encoding) {
    const b = new Buffer(size);
    if (fill !== undefined && fill !== null) {
      if (encoding !== undefined) b.fill(fill, 0, b.length, encoding); else b.fill(fill);
    }
    return b;
  };
  Buffer.allocUnsafe = function (size) {
    return new Buffer(size);
  };
  Buffer.isBuffer = function (v) {
    return v instanceof Buffer;
  };
  Buffer.isEncoding = function (encoding) {
    if (typeof encoding !== "string") return false;
    switch (encoding.toLowerCase()) {
      case "utf8":
      case "utf-8":
      case "base64":
      case "base64url":
      case "hex":
      case "latin1":
      case "binary":
      case "ascii":
        return true;
      default:
        return false;
    }
  };
  Buffer.byteLength = function (str, encoding) {
    if (str instanceof ArrayBuffer) return str.byteLength;
    if (typeof str === "object" && str !== null && typeof str.byteLength === "number") return str.byteLength;
    const enc = encoding === undefined || encoding === null ? "utf8" : String(encoding).toLowerCase();
    if (enc === "utf8" || enc === "utf-8") return utf8ByteLength(String(str));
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
      const r = normalize(abs);
      // resolve never answers a trailing separator.
      return r.length > 1 && r.charCodeAt(r.length - 1) === 47 ? r.slice(0, -1) : r;
    }
    function relative(from, to) {
      const absFrom = resolve(from);
      const absTo = resolve(to);
      if (absFrom === absTo) return "";
      const fromSegs = absFrom.split("/").filter((s) => s !== "");
      const toSegs = absTo.split("/").filter((s) => s !== "");
      let i = 0;
      while (i < fromSegs.length && i < toSegs.length && fromSegs[i] === toSegs[i]) i++;
      const up = [];
      for (let u = i; u < fromSegs.length; u++) up.push("..");
      const down = toSegs.slice(i).join("/");
      const rel = up.length ? up.join("/") + (down ? "/" + down : "") : down;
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
      if (s === "") return ".";
      // Trailing separators belong to the basename, not the directory: the
      // split happens at the last separator BEFORE them, and the result keeps
      // interior separators (and a leading double slash) as spelled.
      let end = s.length;
      while (end > 0 && s.charCodeAt(end - 1) === 47) end--;
      if (end === 0) return "/";
      let at = -1;
      for (let i = end - 1; i >= 0; i--) {
        if (s.charCodeAt(i) === 47) {
          at = i;
          break;
        }
      }
      if (at < 0) return ".";
      if (at === 0) return "/";
      if (at === 1 && s.charCodeAt(0) === 47) return "//";
      return s.slice(0, at);
    }
    function extname(p) {
      const s = String(p);
      // The basename is the last non-separator run; a dot starts the
      // extension unless it is the basename's leading dotfile marker (or the
      // whole basename is exactly "..").
      let end = s.length;
      while (end > 1 && s.charCodeAt(end - 1) === 47) end--;
      let start = -1;
      for (let i = end - 1; i >= 0; i--) {
        if (s.charCodeAt(i) === 47) {
          start = i + 1;
          break;
        }
      }
      if (start < 0) start = 0;
      const base = s.slice(start, end);
      if (base === "" || base === "..") return "";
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

  function __evenerDecodeReadFile(filePath, enc, res) {
    if (res && typeof res.data === "string") {
      return res.data;
    }
    if (res && typeof res.dataB64 === "string") {
      // The decoded bytes are a fresh exactly-sized ArrayBuffer: building
      // the Buffer over it directly shares the storage with no copy.
      const buf = new Buffer(base64ToU8(res.dataB64).buffer);
      return enc === null ? buf : buf.toString(enc);
    }
    throw new Error("fs read of " + filePath + " returned no payload");
  }

  const __evenerKindSym = Symbol("kind");
  const __evenerFsEntryProto = {
    isFile() { return this[__evenerKindSym] === "file"; },
    isDirectory() { return this[__evenerKindSym] === "dir"; },
    isSymbolicLink() { return this[__evenerKindSym] === "symlink"; },
    isBlockDevice() { return this[__evenerKindSym] === "blockdev"; },
    isCharacterDevice() { return this[__evenerKindSym] === "chardev"; },
    isFIFO() { return this[__evenerKindSym] === "fifo"; },
    isSocket() { return this[__evenerKindSym] === "socket"; },
  };

  function __evenerEntryKind(e) {
    return e && typeof e.kind === "string" && e.kind !== "" ? e.kind : "other";
  }

  function __evenerMakeDirent(nameVal, e) {
    const d = Object.create(__evenerFsEntryProto);
    d[__evenerKindSym] = __evenerEntryKind(e);
    d.name = nameVal;
    return d;
  }

  function __evenerReaddirRequest(dirPath, opts) {
    const o = opts && typeof opts === "object" ? opts : {};
    if (o.recursive) {
      const err = new Error("EINVAL: fs.readdir recursive option is not supported in run_code; use tools.list_dir or walk subdirectories");
      err.code = "EINVAL";
      throw err;
    }
    const withTypes = !!(o.withFileTypes === true || o.withTypes === true);
    const encStr = typeof opts === "string" ? opts : o.encoding == null ? "" : String(o.encoding);
    const asBuffer = encStr.toLowerCase() === "buffer";
    const payload = { op: "readdir", path: String(dirPath) };
    if (encStr !== "") payload.encoding = asBuffer ? "buffer" : encStr;
    return { payload, withTypes, asBuffer };
  }

  function __evenerDecodeReaddir(res, withTypes, asBuffer) {
    const entries = (res && res.entries) || [];
    const name = (e) => (asBuffer ? new Buffer(base64ToU8(String((e && e.name) || "")).buffer) : e.name);
    if (!withTypes) return entries.map(name);
    return entries.map((e) => __evenerMakeDirent(name(e), e));
  }

  function __evenerDecodeRealpath(res) {
    return String((res && res.path) || "");
  }

  const fs = {
    readFileSync(filePath, encoding) {
      const enc = __evenerNormalizeFsEncoding(encoding);
      const res = __evenerHostCallSync("fs", { op: "readFile", path: String(filePath), encoding: enc });
      return __evenerDecodeReadFile(filePath, enc, res);
    },
    readdirSync(dirPath, opts) {
      const req = __evenerReaddirRequest(dirPath, opts);
      const res = __evenerHostCallSync("fs", req.payload);
      return __evenerDecodeReaddir(res, req.withTypes, req.asBuffer);
    },
    statSync(filePath, opts) {
      return __evenerStatCall("stat", filePath, opts);
    },
    lstatSync(filePath, opts) {
      return __evenerStatCall("lstat", filePath, opts);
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
      return __evenerDecodeRealpath(res);
    },
  };
  function __evenerStatCall(op, filePath, opts) {
    const noEntryOk = !!(opts && typeof opts === "object" && opts.throwIfNoEntry === false);
    let res;
    try {
      res = __evenerHostCallSync("fs", { op: op, path: String(filePath) });
    } catch (e) {
      if (noEntryOk && e && e.code === "ENOENT") return undefined;
      throw e;
    }
    return __evenerMakeStats(res || {});
  }

  function __evenerMakeStats(s) {
    const st = Object.create(__evenerFsEntryProto);
    st[__evenerKindSym] = __evenerEntryKind(s);
    st.size = s.size || 0;
    st.mode = s.mode || 0;
    st.mtimeMs = s.mtimeMs || 0;
    st.mtime = new Date(s.mtimeMs || 0);
    return st;
  }

  function __evenerQueuedFS(buildPayload, decode) {
    let payloadStr;
    try {
      payloadStr = JSON.stringify(buildPayload());
    } catch (err) {
      return Promise.reject(err);
    }
    return __evenerQueuedHostCall__("fs", payloadStr, decode);
  }

  function __evenerFsPromiseStat(op, filePath, opts) {
    let noEntryOk = false;
    const p = __evenerQueuedFS(
      () => {
        noEntryOk = !!(opts && typeof opts === "object" && opts.throwIfNoEntry === false);
        return { op: op, path: String(filePath) };
      },
      (res) => __evenerMakeStats(res || {})
    );
    if (!noEntryOk) return p;
    return p.catch((e) => {
      if (e && e.code === "ENOENT") return undefined;
      throw e;
    });
  }

  const fsPromises = {
    readFile(filePath, encoding) {
      let enc;
      return __evenerQueuedFS(
        () => {
          enc = __evenerNormalizeFsEncoding(encoding);
          return { op: "readFile", path: String(filePath), encoding: enc };
        },
        (res) => __evenerDecodeReadFile(filePath, enc, res)
      );
    },
    readdir(dirPath, opts) {
      let req;
      return __evenerQueuedFS(
        () => {
          req = __evenerReaddirRequest(dirPath, opts);
          return req.payload;
        },
        (res) => __evenerDecodeReaddir(res, req.withTypes, req.asBuffer)
      );
    },
    stat(filePath, opts) {
      return __evenerFsPromiseStat("stat", filePath, opts);
    },
    lstat(filePath, opts) {
      return __evenerFsPromiseStat("lstat", filePath, opts);
    },
    realpath(filePath) {
      return __evenerQueuedFS(() => ({ op: "realpath", path: String(filePath) }), __evenerDecodeRealpath);
    },
  };
  fs.promises = fsPromises;

  let __evenerProcessPlatform = null;
  function __evenerFetchProcessCwd() {
    const res = __evenerHostCallSync("fs", { op: "cwd" });
    if (__evenerProcessPlatform === null) {
      __evenerProcessPlatform = String((res && res.platform) || "");
    }
    return String((res && res.path) || "");
  }
  const process = {
    env: {},
    get argv() {
      return ["evener"];
    },
    version: "v22.0.0",
    get platform() {
      if (__evenerProcessPlatform === null) __evenerFetchProcessCwd();
      return __evenerProcessPlatform;
    },
    cwd() {
      return __evenerFetchProcessCwd();
    },
  };

  // require() and dynamic import() hand out ONE shared module singleton per
  // built-in (buffer and node:buffer are the same module), each carrying a
  // non-enumerable .default self-reference so both default and named imports
  // resolve to the same live singleton across cold-worker snapshot restores.
  const bufferMod = { Buffer: Buffer };
  for (const mod of [fs, fsPromises, path, bufferMod, process]) {
    Object.defineProperty(mod, "default", {
      value: mod,
      writable: true,
      enumerable: false,
      configurable: true,
    });
  }
  const __evenerBuiltinModules = {
    fs: fs,
    "node:fs": fs,
    "fs/promises": fsPromises,
    "node:fs/promises": fsPromises,
    path: path,
    "node:path": path,
    buffer: bufferMod,
    "node:buffer": bufferMod,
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
  globalThis.__evener_imp__ = function (spec) {
    if (arguments.length === 0) {
      return Promise.reject(new TypeError("import() requires a specifier"));
    }
    return Promise.resolve().then(() => require(`${spec}`));
  };
  // The workspace codec tags these module singletons so a checkpoint
  // round-trip rebinds the live objects instead of stranding valueless copies.
  globalThis.__evenerBuiltinModules__ = __evenerBuiltinModules;

  let __activePhase = "";
  let __timerGen = 0;
  let __nextTimerID = 0;
  let __activeTimers = Object.create(null);

  globalThis.__evenerResetCellPhase__ = function () {
    __activePhase = "";
    __evenerProcessPlatform = null; // process.platform re-fetches per cell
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

  globalThis.image = function (mediaRef) {
    let ref = mediaRef;
    if (ref && typeof ref === "object" && typeof ref.mediaRef === "string") {
      ref = ref.mediaRef;
    }
    return globalThis.__hostCall(
      "image",
      JSON.stringify({ mediaRef: ref === undefined || ref === null ? "" : String(ref) })
    );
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

  function __evenerValidateArtifactOpts__(op, opts, allowed, hints, sig) {
    if (opts === undefined || opts === null) return;
    if (typeof opts !== "object" || Array.isArray(opts)) {
      throw new ToolError("artifacts." + op + ": options must be a plain object. Signature: " + sig, {
        tool: "read_transcript",
        code: "validation",
      });
    }
    const keys = Object.keys(opts);
    const bad = [];
    for (let i = 0; i < keys.length; i++) {
      const k = keys[i];
      if (!Object.prototype.hasOwnProperty.call(allowed, k)) {
        const mapped = hints && Object.prototype.hasOwnProperty.call(hints, k) ? hints[k] : "";
        bad.push(mapped ? '"' + k + '" (use camelCase "' + mapped + '")' : '"' + k + '"');
      }
    }
    if (bad.length > 0) {
      throw new ToolError(
        "artifacts." + op + ": unknown option(s) " + bad.join(", ") + ". Signature: " + sig,
        { tool: "read_transcript", code: "validation" }
      );
    }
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

  // Client-side concurrency queue shared by tools.*, catalog queries, and
  // artifacts.* so Promise.all fan-out over 40+ calls stays bounded at 16
  // in-flight without tripping the worker's 32-pending host-call limit.
  const __evenerToolMaxConc = 16;
  let __evenerToolActive = 0;
  const __evenerToolQueue = [];
  function __evenerQueuedHostCall__(method, payloadStr, decorate) {
    return new Promise((resolve, reject) => {
      const release = () => {
        __evenerToolActive--;
        if (__evenerToolQueue.length > 0) __evenerToolQueue.shift()();
      };
      const start = () => {
        __evenerToolActive++;
        let p;
        try {
          p = Promise.resolve(globalThis.__hostCall(method, payloadStr));
        } catch (err) {
          release();
          reject(err);
          return;
        }
        p.then(
            (res) => {
              release();
              try {
                resolve(decorate ? decorate(res) : res);
              } catch (err) {
                reject(err);
              }
            },
            (err) => {
              release();
              reject(err);
            }
          );
      };
      if (__evenerToolActive < __evenerToolMaxConc) {
        start();
      } else {
        __evenerToolQueue.push(start);
      }
    });
  }

  const toolsTarget = {
    list() {
      return __evenerQueuedHostCall__("tools_list", "{}");
    },
    search(queryOrObj, opts) {
      const base = queryOrObj && typeof queryOrObj === "object" ? queryOrObj : { query: queryOrObj };
      const payload = Object.assign(
        { query: "" },
        base,
        opts && typeof opts === "object" ? opts : null
      );
      payload.query = payload.query === undefined || payload.query === null ? "" : String(payload.query);
      return __evenerQueuedHostCall__("tools_search", JSON.stringify(payload));
    },
    describe(nameOrObj) {
      let name = "";
      if (nameOrObj !== undefined && nameOrObj !== null) {
        if (typeof nameOrObj === "object") {
          if (nameOrObj.name !== undefined && nameOrObj.name !== null) {
            name = String(nameOrObj.name);
          } else if (nameOrObj.tool !== undefined && nameOrObj.tool !== null) {
            name = String(nameOrObj.tool);
          }
        } else {
          name = String(nameOrObj);
        }
      }
      return __evenerQueuedHostCall__("tools_describe", JSON.stringify({ name }));
    },
  };

  function __evenerStripLineNumbers__(val) {
    const content = val && typeof val.content === "string" ? val.content : "";
    if (content.length === 0) return "";
    if (val.numbered === false) {
      if (typeof val.shown_lines === "number" && val.shown_lines > 0) {
        const headerLines = typeof val.header_lines === "number" && val.header_lines >= 0 ? val.header_lines : 0;
        const lines = content.split("\n");
        if (headerLines < lines.length) {
          return lines.slice(headerLines, headerLines + val.shown_lines).join("\n");
        }
      }
      return content;
    }
    const startLine = typeof val.start_line === "number" && val.start_line > 0 ? val.start_line : 0;
    const endLine = typeof val.end_line === "number" && val.end_line >= startLine ? val.end_line : 0;
    if (startLine > 0 && endLine >= startLine) {
      const lines = content.split("\n");
      const out = [];
      let expected = startLine;
      let sep = null;
      for (let i = 0; i < lines.length && expected <= endLine; i++) {
        const line = lines[i];
        const prefix = String(expected);
        if (line.startsWith(prefix)) {
          const ch = line.charAt(prefix.length);
          if (sep === null && (ch === "\t" || ch === ":")) {
            sep = ch;
          }
          if (sep !== null && ch === sep) {
            out.push(line.slice(prefix.length + 1));
            expected++;
          }
        }
      }
      if (out.length > 0) {
        return out.join("\n");
      }
      return lines.join("\n");
    }
    return content.replace(/^\d+[\t:]/gm, "");
  }
  function __evenerIsShellTool__(name) {
    return name === "shell" || name === "run_shell_command" || name === "exec_command" || name === "exec";
  }
  function __evenerDecorateToolResult__(toolName, val) {
    if (!val || typeof val !== "object" || Array.isArray(val) || !Object.isExtensible(val)) return val;
    if (__evenerIsShellTool__(toolName)) {
      if (!Object.prototype.hasOwnProperty.call(val, "stdout") && typeof val.output === "string") {
        Object.defineProperty(val, "stdout", {
          value: val.output,
          writable: true,
          enumerable: false,
          configurable: true,
        });
      }
      if (!Object.prototype.hasOwnProperty.call(val, "text")) {
        if (typeof val.output === "string") {
          Object.defineProperty(val, "text", {
            get() { return this.output; },
            enumerable: false,
            configurable: true,
          });
        } else if (typeof val.stdout === "string") {
          Object.defineProperty(val, "text", {
            get() { return this.stdout; },
            enumerable: false,
            configurable: true,
          });
        }
      }
      if (!Object.prototype.hasOwnProperty.call(val, "data")) {
        Object.defineProperty(val, "data", {
          get() { return this; },
          set(v) {
            Object.defineProperty(this, "data", { value: v, writable: true, enumerable: true, configurable: true });
          },
          enumerable: false,
          configurable: true,
        });
      }
    } else if (toolName === "read_file" && typeof val.content === "string" && !Object.prototype.hasOwnProperty.call(val, "raw")) {
      let cachedRaw;
      Object.defineProperty(val, "raw", {
        get() {
          if (cachedRaw === undefined) cachedRaw = __evenerStripLineNumbers__(this);
          return cachedRaw;
        },
        enumerable: false,
        configurable: true,
      });
    }
    return val;
  }
  function __evenerQueuedToolCall__(toolName, payloadStr) {
    return __evenerQueuedHostCall__("tool", payloadStr, (res) => __evenerDecorateToolResult__(toolName, res));
  }

  globalThis.tools = new Proxy(toolsTarget, {
    get(target, prop, receiver) {
      if (typeof prop === "symbol" || prop === "then" || prop in target) {
        return Reflect.get(target, prop, receiver);
      }
      const toolName = String(prop);
      return function __evenerHostCall__(args) {
        const callArgs = args === undefined ? {} : args;
        return __evenerQueuedToolCall__(
          toolName,
          JSON.stringify({ name: toolName, args: callArgs, phase: __activePhase })
        );
      };
    },
  });

  // Expose non-enumerable .stdout on artifacts.last results: shell-family text aliases .data, else "".
  function __evenerDecorateLastResult(val) {
    if (!val || typeof val !== "object" || Array.isArray(val) || !Object.isExtensible(val)) return val;
    if (Object.prototype.hasOwnProperty.call(val, "stdout")) return val;
    const tool = typeof val.tool === "string" ? val.tool : "";
    const stdout =
      __evenerIsShellTool__(tool) && val.encoding !== "base64" && typeof val.data === "string"
        ? val.data
        : "";
    Object.defineProperty(val, "stdout", {
      value: stdout,
      writable: true,
      enumerable: false,
      configurable: true,
    });
    return val;
  }

  const artifactsTarget = {
    stat(ref, opts) {
      __evenerValidateArtifactOpts__(
        "stat",
        opts,
        {},
        null,
        "artifacts.stat(ref) -> { ref, bytes, lines }"
      );
      return __evenerQueuedHostCall__(
        "artifact",
        JSON.stringify({ op: "stat", ref: String(ref), phase: __activePhase })
      );
    },
    read(ref, opts) {
      __evenerValidateArtifactOpts__(
        "read",
        opts,
        { offsetBytes: true, maxBytes: true },
        { offset_bytes: "offsetBytes", max_bytes: "maxBytes", offset: "offsetBytes", limit: "maxBytes" },
        "artifacts.read(ref, { offsetBytes?, maxBytes? }) -> { data, encoding, offsetBytes, bytesRead, totalBytes, eof }"
      );
      const payload = Object.assign(
        { op: "read", ref: String(ref), phase: __activePhase },
        opts && typeof opts === "object" ? opts : null
      );
      return __evenerQueuedHostCall__("artifact", JSON.stringify(payload));
    },
    lines(ref, opts) {
      __evenerValidateArtifactOpts__(
        "lines",
        opts,
        { startLine: true, count: true },
        { start_line: "startLine", offset: "startLine", max_lines: "count", limit: "count" },
        "artifacts.lines(ref, { startLine?, count? }) -> { lines, startLine, totalLines, eof }"
      );
      const payload = Object.assign(
        { op: "lines", ref: String(ref), phase: __activePhase },
        opts && typeof opts === "object" ? opts : null
      );
      return __evenerQueuedHostCall__("artifact", JSON.stringify(payload));
    },
    search(ref, pattern, opts) {
      __evenerValidateArtifactOpts__(
        "search",
        opts,
        { offsetBytes: true, limit: true, ignoreCase: true, contextLines: true },
        { offset_bytes: "offsetBytes", offset: "offsetBytes", ignore_case: "ignoreCase", case_insensitive: "ignoreCase", context_lines: "contextLines", max_results: "limit" },
        "artifacts.search(ref, pattern, { offsetBytes?, limit?, ignoreCase?, contextLines? }) -> { matches, truncated, continuation?, skippedOversized? }"
      );
      const payload = Object.assign(
        {
          op: "search",
          ref: String(ref),
          pattern: pattern === undefined || pattern === null ? "" : String(pattern),
          phase: __activePhase,
        },
        opts && typeof opts === "object" ? opts : null
      );
      return __evenerQueuedHostCall__("artifact", JSON.stringify(payload));
    },
    list(opts) {
      __evenerValidateArtifactOpts__(
        "list",
        opts,
        { limit: true },
        { max_results: "limit" },
        "artifacts.list({ limit? }) -> { entries: [{ ref, tool, bytes, isError, handle? }], truncated }"
      );
      return __evenerQueuedHostCall__(
        "artifact",
        JSON.stringify(Object.assign({ op: "list", ref: "", phase: __activePhase }, opts && typeof opts === "object" ? opts : null))
      );
    },
    last(toolOrOpts) {
      let filter = typeof toolOrOpts === "string" ? toolOrOpts : "";
      if (!filter && toolOrOpts && typeof toolOrOpts === "object") {
        const v = toolOrOpts.tool ?? toolOrOpts.name;
        if (v !== undefined && v !== null) filter = String(v);
      }
      return __evenerQueuedHostCall__("artifact", JSON.stringify({ op: "last", ref: filter, phase: __activePhase }), __evenerDecorateLastResult);
    },
  };

  globalThis.artifacts = __evenerMakeNamespaceProxy__(
    "artifacts",
    artifactsTarget,
    "stat(ref), read(ref, { offsetBytes?, maxBytes? }), lines(ref, { startLine?, count? }), search(ref, pattern, { limit?, ignoreCase?, contextLines? }), list({ limit? }), last(tool?) — ref may be artifact:<id>, job:<job_id>, call:<tool_call_id>, or \"last\"/\"last:<tool>\"",
    {
      info: "artifacts.stat",
      meta: "artifacts.stat",
      size: "artifacts.stat",
      get: "artifacts.read",
      fetch: "artifacts.read",
      open: "artifacts.read",
      cat: "artifacts.read",
      readLines: "artifacts.lines",
      read_lines: "artifacts.lines",
      getLines: "artifacts.lines",
      slice: "artifacts.lines",
      grep: "artifacts.search",
      find: "artifacts.search",
      match: "artifacts.search",
    }
  );

  globalThis.chunks = function (str, maxChars, overlap) {
    const s = str === undefined || str === null ? "" : String(str);
    const size = Number(maxChars);
    const ov = overlap === undefined ? 0 : Number(overlap);
    const chunkLen = Math.floor(size);
    const ovLen = Math.floor(ov);
    if (!Number.isFinite(size) || chunkLen < 1) {
      throw new RangeError("chunks: maxChars must be >= 1");
    }
    if (!Number.isFinite(ov) || ov < 0 || ovLen >= chunkLen) {
      throw new RangeError("chunks: overlap must satisfy 0 <= Math.floor(overlap) < Math.floor(maxChars)");
    }
    if (s.length === 0) return [];
    const step = chunkLen - ovLen;
    const offsets = [];
    for (let i = 0; i < s.length; ) {
      offsets.push(i);
      const cp = s.codePointAt(i);
      i += cp > 0xffff ? 2 : 1;
    }
    const total = offsets.length;
    const out = [];
    for (let i = 0; i < total; i += step) {
      const start = offsets[i];
      const end = i + chunkLen < total ? offsets[i + chunkLen] : s.length;
      out.push(s.slice(start, end));
      if (i + chunkLen >= total) break;
    }
    return out;
  };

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

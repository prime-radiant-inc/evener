(function () {
  "use strict";

  const PASSTHRU_KINDS = {
    cancelled: true,
    policy: true,
    approval: true,
    limit: true,
  };

  function __evenerErrorKind__(name, code, tool) {
    const c = String(code || "").toLowerCase();
    if (c === "canceled" || c === "cancelled") return "cancelled";
    if (c === "policy" || c === "policy_denied" || c === "sandbox_denied" || c === "forbidden") return "policy";
    if (c === "approval" || c === "approval_denied") return "approval";
    if (c === "timeout" || c === "run_timeout") return "timeout";
    if (name === "LimitError") return "limit";
    if (name === "SchemaValidationError") return "schema";
    if (name === "DAGError") return "dag";
    if (tool === "llm.query" || c === "llm_error") return "llm";
    return "tool";
  }

  class ToolError extends Error {
    constructor(message, opts) {
      super(message || "tool call failed");
      this.name = "ToolError";
      const o = opts || {};
      this.tool = o.tool || "";
      this.code = o.code || "tool_error";
      this.kind = o.kind || __evenerErrorKind__(this.name, this.code, this.tool);
      this.passThrough = Boolean(PASSTHRU_KINDS[this.kind]);
      if (o.structuredContent !== undefined) {
        this.structuredContent = o.structuredContent;
      }
      if (o.artifactRef !== undefined && o.artifactRef !== "") {
        this.artifactRef = o.artifactRef;
      }
    }
  }

  class SchemaValidationError extends Error {
    constructor(message, opts) {
      super(message || "schema validation failed");
      this.name = "SchemaValidationError";
      const o = opts || {};
      this.code = o.code || "schema_error";
      this.kind = "schema";
      this.passThrough = false;
      if (o.structuredContent !== undefined) {
        this.structuredContent = o.structuredContent;
      }
    }
  }

  class LimitError extends Error {
    constructor(message, opts) {
      super(message || "limit exceeded");
      this.name = "LimitError";
      const o = opts || {};
      this.code = o.code || "limit_exceeded";
      this.kind = o.kind || __evenerErrorKind__(this.name, this.code, "");
      this.passThrough = true;
      if (o.structuredContent !== undefined) {
        this.structuredContent = o.structuredContent;
      }
    }
  }

  class DAGError extends Error {
    constructor(message, opts) {
      super(message || "invalid dependency graph");
      this.name = "DAGError";
      const o = opts || {};
      this.code = "dag";
      this.kind = "dag";
      this.passThrough = false;
      if (o.cycle !== undefined) this.cycle = o.cycle;
      if (o.missing !== undefined) this.missing = o.missing;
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
  globalThis.SchemaValidationError = SchemaValidationError;
  globalThis.LimitError = LimitError;
  globalThis.DAGError = DAGError;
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
    } else if (name === "SchemaValidationError") {
      err = new SchemaValidationError(message, {
        code: code || "schema_error",
        structuredContent: parsed,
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
  // itself.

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

  const FS_WRITE_FLAGS = ["w", "w+", "wx", "wx+", "a", "a+", "ax", "ax+"];

  function __evenerFsEinval(msg) { const e = new TypeError(msg); e.code = "EINVAL"; throw e; }

  function __evenerParseFsMode(m) {
    if (m === undefined || m === null) return undefined;
    let val = m;
    if (typeof val === "string") {
      if (!/^[0-7]+$/.test(val)) __evenerFsEinval("fs mode '" + m + "' must be an octal integer in 0..0o7777");
      val = parseInt(val, 8);
    }
    if (typeof val !== "number" || !Number.isInteger(val) || val < 0 || val > 0o7777) __evenerFsEinval("fs mode must be an integer in 0..0o7777");
    return val;
  }

  function __evenerWriteFilePayload(defaultFlag, filePath, data, options) {
    const payload = { op: defaultFlag === "a" ? "appendFile" : "writeFile", path: String(filePath) };
    if (typeof data === "string") {
      payload.data_base64 = u8ToBase64(__evenerEncodeString(data, __evenerNormalizeFsEncoding(options) || "utf8"));
    } else if (ArrayBuffer.isView(data)) {
      payload.data_base64 = u8ToBase64(new Uint8Array(data.buffer, data.byteOffset, data.byteLength));
    } else {
      throw new TypeError("fs data must be a string or ArrayBufferView");
    }
    if (options && typeof options === "object") {
      if (options.flag !== undefined && options.flag !== null) {
        const flag = String(options.flag);
        if (FS_WRITE_FLAGS.indexOf(flag) < 0) __evenerFsEinval("unsupported fs flag '" + flag + "'");
        payload.flag = flag;
      }
      const mode = __evenerParseFsMode(options.mode);
      if (mode !== undefined) payload.mode = mode;
    }
    return payload;
  }

  function __evenerMkdirPayload(dirPath, options) {
    const payload = { op: "mkdir", path: String(dirPath) };
    if (typeof options === "number" || typeof options === "string") payload.mode = __evenerParseFsMode(options);
    else if (options && typeof options === "object") {
      if (options.recursive === true) payload.recursive = true;
      const mode = __evenerParseFsMode(options.mode);
      if (mode !== undefined) payload.mode = mode;
    }
    return payload;
  }

  function __evenerRmPayload(targetPath, options) {
    const o = options && typeof options === "object" ? options : {};
    return { op: "rm", path: String(targetPath), recursive: o.recursive === true, force: o.force === true };
  }

  function __evenerFsWriteSync(defaultFlag, filePath, data, options) {
    __evenerSurfaceFsWriteWarning(__evenerHostCallSync("fs", __evenerWriteFilePayload(defaultFlag, filePath, data, options)));
  }
  function __evenerSurfaceFsWriteWarning(res) {
    if (res && typeof res.warning === "string" && res.warning) globalThis.__cellEmitOutput__("stderr", res.warning);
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
    writeFileSync(filePath, data, options) { __evenerFsWriteSync("w", filePath, data, options); },
    appendFileSync(filePath, data, options) { __evenerFsWriteSync("a", filePath, data, options); },
    mkdirSync(dirPath, options) {
      __evenerHostCallSync("fs", __evenerMkdirPayload(dirPath, options));
    },
    rmSync(targetPath, options) {
      __evenerHostCallSync("fs", __evenerRmPayload(targetPath, options));
    },
    unlinkSync(targetPath) { __evenerHostCallSync("fs", { op: "unlink", path: String(targetPath) }); },
    renameSync(oldPath, newPath) { __evenerSurfaceFsWriteWarning(__evenerHostCallSync("fs", { op: "rename", path: String(oldPath), new_path: String(newPath) })); },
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
    writeFile(filePath, data, options) {
      return __evenerQueuedFS(() => __evenerWriteFilePayload("w", filePath, data, options), __evenerSurfaceFsWriteWarning);
    },
    appendFile(filePath, data, options) {
      return __evenerQueuedFS(() => __evenerWriteFilePayload("a", filePath, data, options), __evenerSurfaceFsWriteWarning);
    },
    mkdir(dirPath, options) {
      return __evenerQueuedFS(() => __evenerMkdirPayload(dirPath, options), () => undefined);
    },
    rm(targetPath, options) {
      return __evenerQueuedFS(() => __evenerRmPayload(targetPath, options), () => undefined);
    },
    unlink(targetPath) {
      return __evenerQueuedFS(() => ({ op: "unlink", path: String(targetPath) }), () => undefined);
    },
    rename(oldPath, newPath) {
      return __evenerQueuedFS(() => ({ op: "rename", path: String(oldPath), new_path: String(newPath) }), __evenerSurfaceFsWriteWarning);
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

  const MAX_LLM_CONCURRENCY = 16;
  const LLM_QUERY_OPT_KEYS = [
    "system",
    "model",
    "schema",
    "reasoning_effort",
    "max_tokens",
    "repair",
    "intent",
    "phase",
  ];

  async function runBoundedPool(list, concurrency, onError, fn, formatCollectedErr) {
    const n = list.length;
    if (n === 0) return [];
    const results = new Array(n);
    let nextIdx = 0;
    let firstErr = null;
    let aborted = false;
    const isAborted = () => aborted;

    const workerCount = Math.min(concurrency, n);
    const workers = [];
    for (let w = 0; w < workerCount; w++) {
      workers.push(
        (async () => {
          while (!aborted) {
            const idx = nextIdx++;
            if (idx >= n) break;
            try {
              const val = await fn(list[idx], idx, isAborted);
              if (!aborted) {
                results[idx] = onError === "collect"
                  ? { ok: true, value: val, error: undefined }
                  : val;
              }
            } catch (err) {
              if (onError === "collect" && !isPassThroughError(err)) {
                results[idx] = formatCollectedErr
                  ? formatCollectedErr(err, idx)
                  : { ok: false, value: undefined, error: err };
              } else {
                if (!aborted) {
                  aborted = true;
                  firstErr = err;
                }
                break;
              }
            }
          }
        })()
      );
    }
    await Promise.all(workers);
    if (aborted) {
      throw firstErr;
    }
    return results;
  }

  // The guard is held only while llm.map runs buildPrompt synchronously, so a
  // direct llm.query fails before dispatch while awaiting the builder's return
  // keeps unrelated queries running.
  let __evenerMapBuilderSyncDepth = 0;
  function __evenerCallMapBuilder__(buildPrompt, item, idx) {
    __evenerMapBuilderSyncDepth++;
    try {
      return buildPrompt(item, idx);
    } finally {
      __evenerMapBuilderSyncDepth--;
    }
  }

  const llmTarget = {
    query(prompt, opts) {
      if (__evenerMapBuilderSyncDepth > 0) {
        throw new TypeError(
          "llm.query called inside an llm.map buildPrompt: return a prompt string or { prompt: ... } options from buildPrompt and let llm.map run the query"
        );
      }
      let promptStr;
      let o;
      if (prompt && typeof prompt === "object" && !Array.isArray(prompt)) {
        if (typeof prompt.prompt !== "string") {
          throw new TypeError(
            "llm.query(prompt, opts?): expected a prompt string or { prompt: string, model?, reasoning_effort?, schema?, system?, max_tokens?, intent? }"
          );
        }
        promptStr = prompt.prompt;
        o = Object.assign({}, prompt, opts && typeof opts === "object" ? opts : null);
      } else {
        promptStr = prompt === undefined || prompt === null ? "" : String(prompt);
        o = opts && typeof opts === "object" ? opts : {};
      }
      const payload = {
        prompt: promptStr,
        phase: o.phase !== undefined ? String(o.phase) : __activePhase,
      };
      if (o.system !== undefined) payload.system = String(o.system);
      if (o.model !== undefined) payload.model = String(o.model);
      if (o.reasoning_effort !== undefined) payload.reasoning_effort = String(o.reasoning_effort);
      if (o.schema !== undefined) payload.schema = o.schema;
      if (o.max_tokens !== undefined) payload.max_tokens = o.max_tokens;
      if (o.repair !== undefined) payload.repair = Boolean(o.repair);
      if (o.intent !== undefined) payload.intent = String(o.intent);
      return __evenerQueuedHostCall__("llm_query", JSON.stringify(payload));
    },
    async map(items, buildPrompt, opts) {
      if (typeof buildPrompt !== "function") {
        throw new TypeError(
          "llm.map(items, buildPrompt, opts?): second argument buildPrompt must be a function (item, index) => promptOrOpts"
        );
      }
      const list = Array.from(items || []);
      const o = opts && typeof opts === "object" ? opts : {};
      let concurrency = o.concurrency !== undefined ? Number(o.concurrency) : 8;
      if (!Number.isFinite(concurrency) || concurrency < 1) concurrency = 1;
      if (concurrency > MAX_LLM_CONCURRENCY) concurrency = MAX_LLM_CONCURRENCY;
      concurrency = Math.floor(concurrency);
      const onError = o.on_error === "collect" ? "collect" : "throw";

      const baseOpts = {};
      for (let i = 0; i < LLM_QUERY_OPT_KEYS.length; i++) {
        const k = LLM_QUERY_OPT_KEYS[i];
        if (o[k] !== undefined) baseOpts[k] = o[k];
      }

      return runBoundedPool(list, concurrency, onError, async (item, idx) => {
        const built = await __evenerCallMapBuilder__(buildPrompt, item, idx);
        if (built && typeof built === "object" && !Array.isArray(built)) {
          const merged = Object.assign({}, baseOpts, built);
          return globalThis.llm.query(merged);
        }
        return globalThis.llm.query(built, baseOpts);
      });
    },
  };

  globalThis.llm = __evenerMakeNamespaceProxy__(
    "llm",
    llmTarget,
    "query(prompt, opts?), map(items, buildPrompt, opts?)",
    {
      query_batched: "llm.map",
      queryBatched: "llm.map",
      batch: "llm.map",
      map_batched: "llm.map",
      parallel: "llm.map",
      complete: "llm.query",
      ask: "llm.query",
      call: "llm.query",
      chat: "llm.query",
      generate: "llm.query",
    }
  );

  function __evenerNormalizeAgentOpts__(method, opts) {
    if (opts !== undefined && opts !== null && (typeof opts !== "object" || Array.isArray(opts))) {
      throw new TypeError(
        "agents." + method + "(opts): expected an options object { prompt, agent_type?, model?, reasoning_effort?, delegation_allowance?, isolation?, tools?, sandbox?, schema?, timeout_ms?, intent?, phase? }"
      );
    }
    const o = Object.assign({}, opts);
    if (o.phase === undefined) o.phase = __activePhase;
    return o;
  }

  const agentsTarget = {
    run(opts) {
      return __evenerQueuedHostCall__("agent_run", JSON.stringify(__evenerNormalizeAgentOpts__("run", opts)));
    },
    async spawn(opts) {
      const info = await __evenerQueuedHostCall__("agent_spawn", JSON.stringify(__evenerNormalizeAgentOpts__("spawn", opts)));
      const id = info.id;
      let waitPromise = null;
      return {
        id,
        transcript_ref: info.transcript_ref || "",
        wait() {
          if (waitPromise === null) {
            waitPromise = __evenerQueuedHostCall__("agent_wait", JSON.stringify({ id }));
          }
          return waitPromise;
        },
        stop() {
          return __evenerQueuedHostCall__("agent_stop", JSON.stringify({ id }));
        },
      };
    },
    send(delegateId, message, opts) {
      if (typeof delegateId !== "string" || delegateId.trim() === "") {
        throw new TypeError(
          "agents.send(delegate_id, message, opts?): delegate_id must be a non-empty string"
        );
      }
      if (typeof message !== "string" || message.trim() === "") {
        throw new TypeError(
          "agents.send(delegate_id, message, opts?): message must be a non-empty string"
        );
      }
      if (opts !== undefined && opts !== null && (typeof opts !== "object" || Array.isArray(opts))) {
        throw new TypeError(
          "agents.send(delegate_id, message, opts?): opts must be an object { timeout_ms?, intent?, phase? }"
        );
      }
      const o = opts ?? {};
      const payload = {
        delegate_id: delegateId.trim(),
        message,
        phase: o.phase !== undefined ? String(o.phase) : __activePhase,
      };
      if (o.timeout_ms !== undefined) {
        if (typeof o.timeout_ms !== "number" || !Number.isFinite(o.timeout_ms) || o.timeout_ms <= 0 || Math.floor(o.timeout_ms) !== o.timeout_ms) {
          throw new TypeError("agents.send(delegate_id, message, opts?): opts.timeout_ms must be a positive integer");
        }
        payload.timeout_ms = o.timeout_ms;
      }
      if (o.intent !== undefined) payload.intent = String(o.intent);
      return __evenerQueuedHostCall__("agent_send", JSON.stringify(payload));
    },
  };

  globalThis.agents = __evenerMakeNamespaceProxy__(
    "agents",
    agentsTarget,
    "run(opts), spawn(opts), send(delegate_id, message, opts?)",
    {
      delegate: "agents.run",
      exec: "agents.run",
      call: "agents.run",
      start: "agents.spawn",
      launch: "agents.spawn",
      fork: "agents.spawn",
      resume: "agents.send",
      followup: "agents.send",
      follow_up: "agents.send",
      message: "agents.send",
      steer: "agents.send",
    }
  );

  const CKPT_PREFIX = "__ckpt:";
  const pendingCheckpoints = new Map();

  async function checkpoint(key, fn) {
    const k = key === undefined || key === null ? "" : String(key);
    if (k.trim() === "") {
      throw new TypeError("checkpoint(key, fn): key must be a non-empty string");
    }
    if (typeof fn !== "function") {
      throw new TypeError("checkpoint(key, fn): fn must be a function");
    }
    const ws = globalThis.__evener_ws__;
    const slot = CKPT_PREFIX + k;
    if (ws && Object.prototype.hasOwnProperty.call(ws, slot)) {
      return ws[slot];
    }
    const pending = pendingCheckpoints.get(slot);
    if (pending && pending.ws === ws) {
      return pending.promise;
    }
    const entry = { cleared: false, ws, promise: null };
    entry.promise = Promise.resolve().then(() => fn()).then(
      (val) => {
        if (pendingCheckpoints.get(slot) === entry) {
          pendingCheckpoints.delete(slot);
        }
        if (!entry.cleared && globalThis.__evener_ws__ === ws) {
          if (ws) {
            ws[slot] = val;
          } else {
            globalThis.store(slot, val);
          }
        }
        return val;
      },
      (err) => {
        if (pendingCheckpoints.get(slot) === entry) {
          pendingCheckpoints.delete(slot);
        }
        throw err;
      }
    );
    pendingCheckpoints.set(slot, entry);
    return entry.promise;
  }

  checkpoint.has = function (key) {
    const ws = globalThis.__evener_ws__;
    if (!ws || key === undefined || key === null) return false;
    return Object.prototype.hasOwnProperty.call(ws, CKPT_PREFIX + String(key));
  };

  checkpoint.keys = function () {
    const ws = globalThis.__evener_ws__;
    if (!ws) return [];
    const out = [];
    const ks = Object.keys(ws);
    for (let i = 0; i < ks.length; i++) {
      if (ks[i].startsWith(CKPT_PREFIX)) {
        out.push(ks[i].slice(CKPT_PREFIX.length));
      }
    }
    return out.sort();
  };

  checkpoint.clear = function (prefix) {
    const match = prefix === undefined || prefix === null ? CKPT_PREFIX : CKPT_PREFIX + String(prefix);
    const pendingSlots = Array.from(pendingCheckpoints.keys());
    for (let i = 0; i < pendingSlots.length; i++) {
      const slot = pendingSlots[i];
      if (slot.startsWith(match)) {
        pendingCheckpoints.get(slot).cleared = true;
        pendingCheckpoints.delete(slot);
      }
    }
    const ws = globalThis.__evener_ws__;
    if (!ws) return 0;
    const ks = Object.keys(ws);
    let removed = 0;
    for (let i = 0; i < ks.length; i++) {
      if (ks[i].startsWith(match)) {
        delete ws[ks[i]];
        removed++;
      }
    }
    return removed;
  };

  globalThis.checkpoint = checkpoint;

  globalThis.pipeline = async function (items, ...rest) {
    const list = Array.from(items || []);
    let opts = {};
    let stages = rest;
    if (stages.length > 0 && typeof stages[stages.length - 1] === "object" && stages[stages.length - 1] !== null && !Array.isArray(stages[stages.length - 1])) {
      opts = stages[stages.length - 1];
      stages = stages.slice(0, -1);
    }
    if (stages.length === 0) {
      throw new TypeError("pipeline(items, ...stages, opts?): at least one stage function is required");
    }
    for (let i = 0; i < stages.length; i++) {
      if (typeof stages[i] !== "function") {
        throw new TypeError("pipeline(items, ...stages, opts?): stage " + i + " must be a function");
      }
    }
    let concurrency = opts.concurrency !== undefined ? Number(opts.concurrency) : 8;
    if (!Number.isFinite(concurrency) || concurrency < 1) concurrency = 1;
    concurrency = Math.floor(concurrency);
    const onError = opts.on_error === "collect" ? "collect" : "throw";

    if (stages.length === 1) {
      const fn = stages[0];
      return runBoundedPool(list, concurrency, onError, (item, idx) => fn(item, idx));
    }

    const failedStage = new Array(list.length);
    return runBoundedPool(
      list,
      concurrency,
      onError,
      async (orig, idx, isAborted) => {
        let val = orig;
        for (let stageIdx = 0; stageIdx < stages.length; stageIdx++) {
          if (isAborted()) return undefined;
          failedStage[idx] = stageIdx;
          val = stageIdx === 0
            ? await stages[0](orig, idx)
            : await stages[stageIdx](val, orig, idx);
        }
        return val;
      },
      (err, idx) => ({ ok: false, stage: failedStage[idx], value: undefined, error: err })
    );
  };

  // A "__proto__" task id must stay an own data property instead of reaching
  // Object.prototype's setter, which would silently drop the entry.
  function setOwnDataProp(obj, key, value) {
    Object.defineProperty(obj, key, {
      value,
      enumerable: true,
      writable: true,
      configurable: true,
    });
  }

  globalThis.scheduleDAG = async function (tasks, opts) {
    const list = Array.from(tasks || []);
    if (!opts || typeof opts !== "object" || typeof opts.run !== "function") {
      throw new TypeError("scheduleDAG(tasks, opts): opts.run must be a function (task, depResults) => value");
    }
    const idFn = typeof opts.id === "function"
      ? opts.id
      : (t) => (typeof t === "string" ? t : t && typeof t === "object" ? t.id : undefined);
    const depFn = typeof opts.by === "function"
      ? opts.by
      : typeof opts.deps === "function"
        ? opts.deps
        : (t) => (t && typeof t === "object" && Array.isArray(t.deps) ? t.deps : []);
    let concurrency = opts.concurrency !== undefined ? Number(opts.concurrency) : 8;
    if (!Number.isFinite(concurrency) || concurrency < 1) concurrency = 1;
    concurrency = Math.floor(concurrency);
    const onError = opts.on_error === "collect" ? "collect" : "throw";

    if (list.length === 0) return {};

    // Build graph and validate IDs and edges before executing a single task.
    const nodes = new Map();
    const order = [];
    for (let i = 0; i < list.length; i++) {
      const task = list[i];
      const rawId = idFn(task, i);
      if (typeof rawId !== "string" || rawId.trim() === "") {
        throw new DAGError("scheduleDAG: task at index " + i + " must have a non-empty string id");
      }
      if (nodes.has(rawId)) {
        throw new DAGError('scheduleDAG: duplicate task id "' + rawId + '"');
      }
      const rawDeps = Array.from(depFn(task, i) || []);
      const seenDeps = new Set();
      const deps = [];
      for (let j = 0; j < rawDeps.length; j++) {
        const d = String(rawDeps[j]);
        if (!seenDeps.has(d)) {
          seenDeps.add(d);
          deps.push(d);
        }
      }
      nodes.set(rawId, { id: rawId, task, deps, dependents: [] });
      order.push(rawId);
    }

    const indegree = new Map();
    for (let i = 0; i < order.length; i++) {
      const id = order[i];
      const node = nodes.get(id);
      indegree.set(id, node.deps.length);
      for (let j = 0; j < node.deps.length; j++) {
        const depId = node.deps[j];
        const depNode = nodes.get(depId);
        if (!depNode) {
          throw new DAGError(
            'scheduleDAG: task "' + id + '" depends on unknown task "' + depId + '"',
            { missing: [depId] }
          );
        }
        depNode.dependents.push(id);
      }
    }

    // Kahn's topological sort detects cycles upfront before spending a token.
    const kahnIndeg = new Map(indegree);
    const kahnQ = [];
    for (let i = 0; i < order.length; i++) {
      if (kahnIndeg.get(order[i]) === 0) kahnQ.push(order[i]);
    }
    let visited = 0;
    for (let head = 0; head < kahnQ.length; head++) {
      visited++;
      const cur = nodes.get(kahnQ[head]);
      for (let j = 0; j < cur.dependents.length; j++) {
        const depId = cur.dependents[j];
        const nextIn = kahnIndeg.get(depId) - 1;
        kahnIndeg.set(depId, nextIn);
        if (nextIn === 0) kahnQ.push(depId);
      }
    }
    if (visited < order.length) {
      const cycle = [];
      for (let i = 0; i < order.length; i++) {
        if (kahnIndeg.get(order[i]) > 0) cycle.push(order[i]);
      }
      throw new DAGError(
        "scheduleDAG: dependency cycle involving " + cycle.join(", "),
        { cycle }
      );
    }

    const results = {};
    const values = new Map();
    const failedOrSkipped = new Set();
    const ready = [];
    for (let i = 0; i < order.length; i++) {
      if (indegree.get(order[i]) === 0) ready.push(order[i]);
    }

    let readyHead = 0;
    let running = 0;
    let settled = 0;
    let aborted = false;
    let firstErr = null;

    function releaseDependents(node, allowReady) {
      for (let j = 0; j < node.dependents.length; j++) {
        const childId = node.dependents[j];
        const rem = indegree.get(childId) - 1;
        indegree.set(childId, rem);
        if (rem === 0) {
          if (allowReady && !nodes.get(childId).deps.some((d) => failedOrSkipped.has(d))) {
            ready.push(childId);
          } else {
            markSkipped(childId);
          }
        }
      }
    }

    function markSkipped(id) {
      if (failedOrSkipped.has(id)) return;
      const node = nodes.get(id);
      const blockedBy = node.deps.filter((d) => failedOrSkipped.has(d));
      failedOrSkipped.add(id);
      setOwnDataProp(results, id, { ok: false, skipped: true, blockedBy, value: undefined, error: undefined });
      settled++;
      releaseDependents(node, false);
    }

    await new Promise((resolve) => {
      function pump() {
        while (!aborted && running < concurrency && readyHead < ready.length) {
          const id = ready[readyHead++];
          const node = nodes.get(id);
          const depResults = {};
          for (let j = 0; j < node.deps.length; j++) {
            const d = node.deps[j];
            setOwnDataProp(depResults, d, values.get(d));
          }
          running++;
          Promise.resolve()
            .then(() => opts.run(node.task, depResults))
            .then((val) => {
              running--;
              if (!aborted) {
                values.set(id, val);
                setOwnDataProp(results, id, onError === "collect" ? { ok: true, value: val, error: undefined } : val);
                settled++;
                releaseDependents(node, true);
              }
              pump();
            })
            .catch((err) => {
              running--;
              if (onError === "collect" && !isPassThroughError(err)) {
                failedOrSkipped.add(id);
                setOwnDataProp(results, id, { ok: false, value: undefined, error: err });
                settled++;
                releaseDependents(node, false);
              } else {
                if (!aborted) {
                  aborted = true;
                  firstErr = err;
                }
              }
              pump();
            });
        }
        if ((aborted || settled === order.length) && running === 0) {
          resolve();
        }
      }
      pump();
    });

    if (aborted) {
      throw firstErr;
    }
    return results;
  };

  globalThis.parallel = async function (tasks) {
    if (Array.isArray(tasks)) {
      return Promise.all(
        tasks.map((t) => (typeof t === "function" ? Promise.resolve().then(() => t()) : Promise.resolve(t)))
      );
    }
    if (tasks && typeof tasks === "object") {
      const keys = Object.keys(tasks);
      const values = await Promise.all(
        keys.map((k) => {
          const t = tasks[k];
          return typeof t === "function" ? Promise.resolve().then(() => t()) : Promise.resolve(t);
        })
      );
      const out = {};
      for (let i = 0; i < keys.length; i++) {
        setOwnDataProp(out, keys[i], values[i]);
      }
      return out;
    }
    throw new TypeError("parallel: tasks must be an array or plain object");
  };
})();

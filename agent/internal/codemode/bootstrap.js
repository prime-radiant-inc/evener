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
    // Node's base64 decoder: whitespace is skipped, the base64url alphabet
    // ('-'/('_') maps onto the standard one, '=' padding ends the input (the
    // partial quad collected before it still decodes) and everything after
    // it is ignored, and any other invalid character ends the input there.
    const s = String(b64);
    const parts = [];
    let quad = -1;
    let quadLen = 0;
    let done = false;
    for (let i = 0; i < s.length; i++) {
      const c = s.charCodeAt(i);
      if (c === 32 || (c >= 9 && c <= 13)) continue;
      if (c === 61) {
        done = true;
        continue;
      }
      if (done) continue;
      let v;
      if (c === 45) v = 62;
      else if (c === 95) v = 63;
      else if (c >= 43 && c < 128) v = B64_LOOKUP[c];
      else v = -1;
      if (v < 0) break;
      quad = quad < 0 ? v : (quad << 6) | v;
      quadLen++;
      if (quadLen === 4) {
        parts.push((quad >> 16) & 255, (quad >> 8) & 255, quad & 255);
        quad = -1;
        quadLen = 0;
      }
    }
    let out;
    if (quadLen === 2) {
      out = new Uint8Array(parts.length + 1);
      for (let i = 0; i < parts.length; i++) out[i] = parts[i];
      out[parts.length] = (quad >> 4) & 255;
    } else if (quadLen === 3) {
      out = new Uint8Array(parts.length + 2);
      for (let i = 0; i < parts.length; i++) out[i] = parts[i];
      out[parts.length] = (quad >> 10) & 255;
      out[parts.length + 1] = (quad >> 2) & 255;
    } else {
      out = new Uint8Array(parts.length);
      for (let i = 0; i < parts.length; i++) out[i] = parts[i];
    }
    return out;
  }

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
    if (enc === "utf8" || enc === "utf-8") return __evenerUtf8ByteLength(String(str));
    return __evenerEncodeString(String(str), encoding).length;
  };

  function __evenerUtf8ByteLength(str) {
    // Arithmetic byte count with no allocation; an unpaired surrogate counts
    // the three bytes its U+FFFD replacement encodes to.
    let bytes = 0;
    for (let i = 0; i < str.length; i++) {
      const code = str.charCodeAt(i);
      if (code <= 0x7f) bytes += 1;
      else if (code <= 0x7ff) bytes += 2;
      else if (code >= 0xd800 && code <= 0xdbff && i + 1 < str.length) {
        const next = str.charCodeAt(i + 1);
        if (next >= 0xdc00 && next <= 0xdfff) {
          bytes += 4;
          i++;
        } else {
          bytes += 3;
        }
      } else {
        bytes += 3;
      }
    }
    return bytes;
  }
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

  const fsTarget = {
    readFileSync(filePath, encoding) {
      const enc = __evenerNormalizeFsEncoding(encoding);
      const res = __evenerHostCallSync("fs", { op: "readFile", path: String(filePath), encoding: enc });
      if (enc === null) {
        const bytes = base64ToU8(String((res && res.dataB64) || ""));
        // The decoded bytes are a fresh exactly-sized ArrayBuffer: building
        // the Buffer over it directly shares the storage with no copy.
        return new Buffer(bytes.buffer);
      }
      if (!res || typeof res.data !== "string") {
        throw new Error("fs read of " + filePath + " returned no text payload");
      }
      return res.data;
    },
    readdirSync(dirPath, opts) {
      const o = opts && typeof opts === "object" ? opts : {};
      const withTypes = !!(o.withFileTypes === true || o.withTypes === true);
      const encStr =
        typeof opts === "string" ? opts : o.encoding === undefined || o.encoding === null ? "" : String(o.encoding);
      const asBuffer = encStr.toLowerCase() === "buffer";
      const res = __evenerHostCallSync("fs", { op: "readdir", path: String(dirPath) });
      const entries = (res && res.entries) || [];
      const name = (e) => (asBuffer ? Buffer.from(e.name, "utf8") : e.name);
      if (!withTypes) return entries.map(name);
      return entries.map((e) => {
        const kind = __evenerEntryKind(e);
        const direntry = {
          name: name(e),
          isDirectory() { return kind === "dir"; },
          isFile() { return kind === "file"; },
          isSymbolicLink() { return kind === "symlink"; },
          isBlockDevice() { return kind === "blockdev"; },
          isCharacterDevice() { return kind === "chardev"; },
          isFIFO() { return kind === "fifo"; },
          isSocket() { return kind === "socket"; },
        };
        return direntry;
      });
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
      return String((res && res.path) || "");
    },
  };
  function __evenerEntryKind(e) {
    return e && typeof e.kind === "string" && e.kind !== "" ? e.kind : "other";
  }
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
  // Missing fs methods read as undefined, like a Node build without them:
  // feature-detecting pasted code must not see a truthy stub, and
  // require('fs').default stays undefined because import() hands out the
  // separate cached ESM namespace.
  const fs = new Proxy(fsTarget, {
    get(t, prop, receiver) {
      if (typeof prop === "symbol" || prop === "then" || prop === "toJSON" || prop in t) {
        return Reflect.get(t, prop, receiver);
      }
      return undefined;
    },
  });

  function __evenerMakeStats(s) {
    const kind = __evenerEntryKind(s);
    return {
      size: s.size || 0,
      mode: s.mode || 0,
      mtimeMs: s.mtimeMs || 0,
      atimeMs: s.atimeMs || 0,
      ctimeMs: s.ctimeMs || 0,
      mtime: new Date(s.mtimeMs || 0),
      atime: new Date(s.atimeMs || 0),
      ctime: new Date(s.ctimeMs || 0),
      isFile() {
        return kind === "file";
      },
      isDirectory() {
        return kind === "dir";
      },
      isSymbolicLink() {
        return kind === "symlink";
      },
      isBlockDevice() {
        return kind === "blockdev";
      },
      isCharacterDevice() {
        return kind === "chardev";
      },
      isFIFO() {
        return kind === "fifo";
      },
      isSocket() {
        return kind === "socket";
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

  let __evenerProcessFacts = null;
  function __evenerLoadProcessFacts() {
    const res = __evenerHostCallSync("fs", { op: "cwd" });
    __evenerProcessFacts = {
      path: String((res && res.path) || ""),
      platform: String((res && res.platform) || ""),
    };
  }
  const process = {
    env: {},
    get platform() {
      if (__evenerProcessFacts === null) __evenerLoadProcessFacts();
      return __evenerProcessFacts.platform;
    },
    cwd() {
      if (__evenerProcessFacts === null) __evenerLoadProcessFacts();
      return __evenerProcessFacts.path;
    },
  };

  // require() hands out ONE shared module object per built-in (buffer and
  // node:buffer are the same module), and dynamic import() resolves a
  // separate cached ESM namespace per module: a null-prototype object
  // carrying the module's members plus default, registered in the same
  // registry the snapshot codec tags built-ins against so a bound namespace
  // survives a cold-worker restore without mutating the require() singletons.
  // The namespace copies each member's own property descriptor, never reading
  // a value: a getter member (process.platform) stays a lazy getter instead
  // of firing — a host call here, during bootstrap load, would deadlock the
  // init handshake waiting for a reader that only exists inside a cell.
  const bufferMod = { Buffer: Buffer };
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
  for (const key of Object.keys(__evenerBuiltinModules)) {
    const mod = __evenerBuiltinModules[key];
    __evenerBuiltinModules["esm:" + key] = __evenerEsmNamespace(mod);
  }

  function __evenerEsmNamespace(mod) {
    const ns = Object.defineProperties(Object.create(null), Object.getOwnPropertyDescriptors(mod));
    Object.defineProperty(ns, "default", { value: mod, enumerable: true, configurable: true, writable: true });
    return ns;
  }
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
    __evenerProcessFacts = null; // process.cwd()/platform re-fetch per cell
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

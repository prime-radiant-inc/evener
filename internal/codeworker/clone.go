package codeworker

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"

	"primeradiant.com/evener/agent/codemodewire"
)

// cloneBootstrapJS installs the workspace container, structured-clone codec
// (schema_version: 1), error formatter, and built-in workspace/output helpers.
const cloneBootstrapJS = `
(function() {
  const B64_CHARS = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
  const B64_LOOKUP = new Int8Array(128);
  B64_LOOKUP.fill(-1);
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
    // Node-compatible base64/base64url decoder: whitespace is skipped, '-'/'_'
    // map onto '+'/'/', '=' ends the input (keeping any partial quad collected
    // before it), and any other invalid character stops decoding there.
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

  function utf8ByteLength(str) {
    let bytes = 0;
    for (let i = 0; i < str.length; i++) {
      const code = str.charCodeAt(i);
      if (code <= 0x7f) {
        bytes += 1;
      } else if (code <= 0x7ff) {
        bytes += 2;
      } else if (code >= 0xd800 && code <= 0xdbff && i + 1 < str.length) {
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

  // One-shot handoff so BootstrapJS shares these codecs without duplicating
  // them or leaving helper globals visible to cells.
  let __bootstrapCodecs = Object.freeze({ u8ToBase64, base64ToU8, utf8ByteLength });
  globalThis.__evenerTakeBootstrapCodecs__ = function() {
    const c = __bootstrapCodecs;
    __bootstrapCodecs = null;
    delete globalThis.__evenerTakeBootstrapCodecs__;
    return c;
  };

  function isLiveOnly(v) {
    if (v === null || v === undefined) return false;
    const t = typeof v;
    if (t === "function" || t === "symbol") return true;
    if (t === "object") {
      if (v instanceof Promise || v instanceof WeakMap || v instanceof WeakSet) {
        return true;
      }
    }
    return false;
  }

  function describeManifestEntry(name, v) {
    if (v === null) return { name, type: "null", preview: "null" };
    if (v === undefined) return { name, type: "undefined", preview: "undefined" };
    const t = typeof v;
    if (t === "function") return { name, type: "function", live_only: true };
    if (t === "symbol") return { name, type: "symbol", live_only: true };
    if (t === "boolean" || t === "number" || t === "bigint") {
      const s = Object.is(v, -0) ? "-0" : String(v);
      return { name, type: t, preview: s.slice(0, 80) };
    }
    if (t === "string") {
      const prev = v.length > 60 ? v.slice(0, 60) + "...(" + v.length + ")" : v;
      return { name, type: "string", preview: prev };
    }
    if (v instanceof Promise) return { name, type: "promise", live_only: true };
    if (v instanceof WeakMap) return { name, type: "weakmap", live_only: true };
    if (v instanceof WeakSet) return { name, type: "weakset", live_only: true };
    if (v instanceof Date) return { name, type: "date", preview: Number.isNaN(v.getTime()) ? "Invalid Date" : v.toISOString() };
    if (v instanceof RegExp) return { name, type: "regexp", preview: String(v).slice(0, 80) };
    if (v instanceof Map) return { name, type: "map", preview: "Map(" + v.size + ")" };
    if (v instanceof Set) return { name, type: "set", preview: "Set(" + v.size + ")" };
    if (v instanceof ArrayBuffer) return { name, type: "arraybuffer", preview: "ArrayBuffer(" + v.byteLength + ")" };
    if (v instanceof Uint8Array) return { name, type: "uint8array", preview: "Uint8Array(" + v.byteLength + ")" };
    if (Array.isArray(v)) return { name, type: "array", preview: "Array(" + v.length + ")" };
    const keys = Object.keys(v);
    return { name, type: "object", preview: "{" + keys.slice(0, 5).join(", ") + (keys.length > 5 ? ", ..." : "") + "}" };
  }

  globalThis.__evener_ws__ = Object.create(null);
  globalThis.__cellSettled = true;
  globalThis.__evener_pending_spills__ = null;
  globalThis.__evener_restored_blobs__ = null;

  const EXIT_SYM = Symbol("evener.exit");

  globalThis.exit = function(val) {
    const marker = {};
    marker[EXIT_SYM] = true;
    marker.value = val;
    throw marker;
  };

  const CORE_RESERVED_WS_KEYS = {
    tools: true,
    artifacts: true,
    llm: true,
    agents: true,
    workspace: true,
    phase: true,
    communicate: true,
    console: true,
    store: true,
    load: true,
    exit: true,
    __cellSettled: true,
    __hostCall: true,
    __hostCallSync: true,
  };

  const OPTIONAL_NODE_WS_KEYS = {
    fs: true,
    path: true,
    Buffer: true,
    process: true,
    require: true,
  };

  function isCoreReservedWsKey(k) {
    return Object.prototype.hasOwnProperty.call(CORE_RESERVED_WS_KEYS, k) || k.startsWith("__evener");
  }

  function isOptionalNodeWsKey(k) {
    return Object.prototype.hasOwnProperty.call(OPTIONAL_NODE_WS_KEYS, k) && typeof globalThis[k] !== "undefined";
  }

  globalThis.store = function(key, val) {
    const k = String(key);
    if (
      isCoreReservedWsKey(k) ||
      (isOptionalNodeWsKey(k) && !Object.prototype.hasOwnProperty.call(globalThis.__evener_ws__, k))
    ) {
      throw new TypeError("cannot store reserved Code Mode global " + JSON.stringify(k) + "; choose a different key");
    }
    globalThis.__evener_ws__[k] = val;
  };

  globalThis.load = function(key) {
    return globalThis.__evener_ws__[String(key)];
  };

  globalThis.workspace = {
    keys() {
      return Object.keys(globalThis.__evener_ws__).sort();
    },
    reset() {
      const ws = globalThis.__evener_ws__;
      for (const k of Object.keys(ws)) {
        delete ws[k];
      }
    },
  };

  function formatPrintArgs(args) {
    const out = [];
    for (let i = 0; i < args.length; i++) {
      const a = args[i];
      if (typeof a === "string") {
        out.push(a);
      } else {
        try {
          const j = JSON.stringify(a);
          out.push(j === undefined ? String(a) : j);
        } catch (_) {
          out.push(String(a));
        }
      }
    }
    return out.join(" ");
  }

  globalThis.text = function(val) {
    const s = typeof val === "string" ? val : formatPrintArgs([val]);
    globalThis.__cellEmitOutput__("text", s);
  };

  globalThis.print = function(...args) {
    globalThis.__cellEmitOutput__("log", formatPrintArgs(args));
  };

  globalThis.console = {
    log(...args) { globalThis.__cellEmitOutput__("log", formatPrintArgs(args)); },
    info(...args) { globalThis.__cellEmitOutput__("log", formatPrintArgs(args)); },
    warn(...args) { globalThis.__cellEmitOutput__("stderr", formatPrintArgs(args)); },
    error(...args) { globalThis.__cellEmitOutput__("stderr", formatPrintArgs(args)); },
  };

  globalThis.__evenerFormatError__ = function(e) {
    if (e !== null && (typeof e === "object" || typeof e === "function") && e.stack !== undefined && e.stack !== null) {
      const st = String(e.stack).slice(0, 4096);
      return st ? String(e) + "\n" + st : String(e);
    }
    return String(e);
  };

  globalThis.__evenerClassifyError__ = function(e) {
    if (e !== null && typeof e === "object") {
      const name = String(e.name || "");
      const msg = String(e.message || "");
      if (name === "InternalError") {
        if (msg.indexOf("stack overflow") >= 0) return "stack_overflow";
        if (msg.indexOf("out of memory") >= 0) return "oom";
        if (msg.indexOf("interrupted") >= 0) return "interrupted";
      }
      if (name === "SyntaxError") return "syntax_error";
    }
    return "runtime_error";
  };

  globalThis.__evenerFinishResolve__ = function(val) {
    if (val === undefined) {
      globalThis.__evenerOnCellResolve__("", "undefined");
      return;
    }
    try {
      const j = JSON.stringify(val);
      if (typeof j === "string") {
        globalThis.__evenerOnCellResolve__(j, "");
        return;
      }
    } catch (_) {
      // fall through to text representation
    }
    let text;
    try {
      text = String(val);
    } catch (err) {
      globalThis.__evenerFinishReject__(err);
      return;
    }
    globalThis.__evenerOnCellResolve__("", text);
  };

  globalThis.__evenerFinishReject__ = function(err) {
    if (err !== null && typeof err === "object" && err[EXIT_SYM]) {
      globalThis.__evenerFinishResolve__(err.value);
      return;
    }
    try {
      const code = globalThis.__evenerClassifyError__(err);
      const formatted = globalThis.__evenerFormatError__(err);
      globalThis.__evenerOnCellReject__(code, formatted);
    } catch (_) {
      globalThis.__evenerOnCellReject__("oom", "InternalError: out of memory");
    }
  };

  globalThis.__evenerMakeHostError__ = function __evenerMakeHostError__(name, code, message, structuredJSON) {
    const err = new Error(message || "host call failed");
    err.name = name || "HostError";
    if (code) err.code = code;
    if (structuredJSON) {
      try {
        err.structuredContent = JSON.parse(structuredJSON);
      } catch (_) {}
    }
    err.stack = "";
    return err;
  };

  globalThis.__evenerParseJSON__ = function(s) {
    return JSON.parse(s);
  };

  globalThis.__evenerWsKeys__ = function() {
    return JSON.stringify(Object.keys(globalThis.__evener_ws__));
  };

  globalThis.__evenerDeleteWsKeys__ = function(keysJSON) {
    const keys = JSON.parse(keysJSON);
    const ws = globalThis.__evener_ws__;
    for (let i = 0; i < keys.length; i++) {
      delete ws[keys[i]];
    }
  };

  // Default no-op cell phase reset hook; overridden by bootstrap.js when
  // loaded so warm workers never leak phase() state into subsequent cells.
  globalThis.__evenerResetCellPhase__ = function() {};

  globalThis.__evenerManifest__ = function() {
    const ws = globalThis.__evener_ws__;
    const keys = Object.keys(ws).sort();
    const manifest = [];
    for (let i = 0; i < keys.length; i++) {
      const k = keys[i];
      manifest.push(describeManifestEntry(k, ws[k]));
    }
    return JSON.stringify(manifest);
  };

  globalThis.__evenerSerializeWorkspace__ = function(maxNodes, maxGraphBytes, spillThreshold, maxTotalBlobBytes, cellGen) {
    const ws = globalThis.__evener_ws__;
    const keys = Object.keys(ws).sort();
    const manifest = [];
    const seen = new Map();
    const spills = [];
    // One O(1) identity map over the built-in module registry so encode does
    // not walk the registry per object node; first registry key wins, matching
    // for...in order.
    const builtinByVal = new Map();
    const builtinReg = globalThis.__evenerBuiltinModules__;
    if (builtinReg) {
      for (const k in builtinReg) {
        if (Object.prototype.hasOwnProperty.call(builtinReg, k) && !builtinByVal.has(builtinReg[k])) {
          builtinByVal.set(builtinReg[k], k);
        }
      }
    }
    let totalSpillBytes = 0;
    let nextID = 1;
    let nodeCount = 0;

    function bumpNode() {
      nodeCount++;
      if (nodeCount > maxNodes) {
        const err = new Error("checkpoint node limit exceeded");
        err.__checkpointLimit = true;
        throw err;
      }
    }

    function recordSpill(entry) {
      totalSpillBytes += entry.bytes;
      if (totalSpillBytes > maxTotalBlobBytes) {
        const err = new Error("checkpoint blobs exceed max_total_blob_bytes");
        err.__checkpointLimit = true;
        throw err;
      }
      spills.push(entry);
    }

    function encode(v) {
      bumpNode();
      if (v === null) return null;
      if (v === undefined) return { $t: "undef" };
      const t = typeof v;
      if (t === "boolean") return v;
      if (t === "number") {
        if (Number.isNaN(v)) return { $t: "num", v: "NaN" };
        if (v === Infinity) return { $t: "num", v: "Infinity" };
        if (v === -Infinity) return { $t: "num", v: "-Infinity" };
        if (Object.is(v, -0)) return { $t: "num", v: "-0" };
        return v;
      }
      if (t === "bigint") {
        return { $t: "bigint", v: v.toString() };
      }
      if (t === "string") {
        const byteLen = v.length * 3 <= spillThreshold ? v.length : utf8ByteLength(v);
        if (byteLen > spillThreshold) {
          const blobID = "blob_" + cellGen + "_" + (spills.length + 1);
          recordSpill({ id: blobID, kind: "string", bytes: byteLen, value: v, cursor: 0 });
          return { $t: "blob", kind: "string", blob_id: blobID, bytes: byteLen };
        }
        return v;
      }
      if (isLiveOnly(v)) {
        return { $t: "live_only" };
      }
      if (seen.has(v)) {
        return { $t: "ref", id: seen.get(v) };
      }
      if (typeof v === "object" && v !== null) {
        const bmod = builtinByVal.get(v);
        if (bmod !== undefined) return { $t: "builtin", m: bmod };
      }
      const id = nextID++;
      seen.set(v, id);

      if (v instanceof Date) {
        const ms = v.getTime();
        return { $t: "date", id, v: Number.isNaN(ms) ? "NaN" : ms };
      }
      if (v instanceof RegExp) {
        return { $t: "regexp", id, s: v.source, f: v.flags };
      }
      if (v instanceof ArrayBuffer) {
        const fullView = new Uint8Array(v);
        if (v.byteLength > spillThreshold) {
          const blobID = "blob_" + cellGen + "_" + (spills.length + 1);
          recordSpill({ id: blobID, kind: "uint8array", bytes: v.byteLength, value: fullView });
          return { $t: "blob", id, kind: "uint8array", ab: true, blob_id: blobID, bytes: v.byteLength };
        }
        return { $t: "ab", id, b64: u8ToBase64(fullView) };
      }
      if (v instanceof Uint8Array) {
        const bufNode = encode(v.buffer);
        const u8vNode = { $t: "u8v", id, buf: bufNode, o: v.byteOffset, l: v.byteLength };
        // Only a runtime Buffer carries the brand the restore side rebrands.
        if (typeof Buffer !== "undefined" && typeof Buffer.isBuffer === "function" && Buffer.isBuffer(v)) u8vNode.ib = true;
        return u8vNode;
      }
      if (v instanceof Map) {
        const entries = [];
        for (const [mk, mv] of v.entries()) {
          if (isLiveOnly(mk) || isLiveOnly(mv)) continue;
          entries.push([encode(mk), encode(mv)]);
        }
        return { $t: "map", id, e: entries };
      }
      if (v instanceof Set) {
        const vals = [];
        for (const sv of v.values()) {
          if (isLiveOnly(sv)) continue;
          vals.push(encode(sv));
        }
        return { $t: "set", id, v: vals };
      }
      if (Array.isArray(v)) {
        const len = v.length;
        const ownKeys = Object.keys(v);
        let sparse = ownKeys.length !== len;
        if (!sparse && len > 0) {
          for (let i = 0; i < len; i++) {
            if (!Object.prototype.hasOwnProperty.call(v, i)) {
              sparse = true;
              break;
            }
          }
        }
        if (sparse) {
          const entries = [];
          for (let i = 0; i < ownKeys.length; i++) {
            const k = ownKeys[i];
            const ev = v[k];
            if (isLiveOnly(ev)) {
              continue;
            }
            const idx = Number(k);
            const key = (Number.isInteger(idx) && idx >= 0 && idx < len && String(idx) === k) ? idx : k;
            entries.push([key, encode(ev)]);
          }
          return { $t: "sarr", id, l: len, e: entries };
        }
        const arr = new Array(len);
        for (let i = 0; i < len; i++) {
          if (isLiveOnly(v[i])) {
            arr[i] = encode(undefined);
          } else {
            arr[i] = encode(v[i]);
          }
        }
        return { $t: "arr", id, v: arr };
      }
      const entries = [];
      const okeys = Object.keys(v);
      for (let i = 0; i < okeys.length; i++) {
        const ok = okeys[i];
        const ov = v[ok];
        if (isLiveOnly(ov)) continue;
        entries.push([ok, encode(ov)]);
      }
      return { $t: "obj", id, e: entries };
    }

    for (let i = 0; i < keys.length; i++) {
      manifest.push(describeManifestEntry(keys[i], ws[keys[i]]));
    }

    const bindings = [];
    try {
      for (let i = 0; i < keys.length; i++) {
        const k = keys[i];
        const v = ws[k];
        if (isLiveOnly(v)) continue;
        bindings.push([k, encode(v)]);
      }
    } catch (e) {
      globalThis.__evener_pending_spills__ = null;
      if (e && e.__checkpointLimit) {
        return JSON.stringify({ ok: false, error: e.message, manifest });
      }
      return JSON.stringify({ ok: false, error: String(e), manifest });
    }

    const blobMeta = spills.map((s) => ({ id: s.id, kind: s.kind, bytes: s.bytes }));
    const envelope = { schema_version: 1, bindings, blobs: blobMeta };
    const snapJSON = JSON.stringify(envelope);
    if (utf8ByteLength(snapJSON) > maxGraphBytes) {
      globalThis.__evener_pending_spills__ = null;
      return JSON.stringify({
        ok: false,
        error: "checkpoint graph exceeds max_checkpoint_graph_bytes",
        manifest,
      });
    }

    globalThis.__evener_pending_spills__ = spills;
    return JSON.stringify({
      ok: true,
      snapshot: snapJSON,
      blobs: blobMeta,
      manifest,
    });
  };

  globalThis.__evenerReadSpillStringChunk__ = function(idx, maxUnits) {
    const entry = globalThis.__evener_pending_spills__[idx];
    const s = entry.value;
    const offset = entry.cursor || 0;
    const len = s.length;
    if (offset >= len) {
      return "";
    }
    let end = Math.min(offset + maxUnits, len);
    // Never split a UTF-16 surrogate pair across chunk boundaries so UTF-8
    // encoding of each chunk stays lossless and valid.
    if (end < len) {
      const last = s.charCodeAt(end - 1);
      if (last >= 0xd800 && last <= 0xdbff) {
        const next = s.charCodeAt(end);
        if (next >= 0xdc00 && next <= 0xdfff) {
          if (end - 1 > offset) {
            end--;
          } else {
            end++;
          }
        }
      }
    }
    entry.cursor = end;
    return s.slice(offset, end);
  };

  globalThis.__evenerSpillStringDone__ = function(idx) {
    const entry = globalThis.__evener_pending_spills__[idx];
    return (entry.cursor || 0) >= entry.value.length;
  };

  globalThis.__evenerGetSpillU8Chunk__ = function(idx, offset, length) {
    const u8 = globalThis.__evener_pending_spills__[idx].value;
    const end = Math.min(offset + length, u8.byteLength);
    return u8ToBase64(u8.subarray(offset, end));
  };

  globalThis.__evenerClearSpills__ = function() {
    globalThis.__evener_pending_spills__ = null;
  };

  globalThis.__evenerBeginRestoreBlobs__ = function() {
    globalThis.__evener_restored_blobs__ = Object.create(null);
  };

  globalThis.__evenerPutRestoreString__ = function(id, val) {
    globalThis.__evener_restored_blobs__[id] = val;
  };

  globalThis.__evenerAllocRestoreU8__ = function(id, totalBytes) {
    globalThis.__evener_restored_blobs__[id] = new Uint8Array(totalBytes);
  };

  globalThis.__evenerWriteRestoreU8Chunk__ = function(id, offset, b64) {
    const dst = globalThis.__evener_restored_blobs__[id];
    const part = base64ToU8(b64);
    dst.set(part, offset);
  };

  globalThis.__evenerClearRestoreBlobs__ = function() {
    globalThis.__evener_restored_blobs__ = null;
  };

  globalThis.__evenerRestoreWorkspace__ = function(snapshotJSON, maxNodes) {
    const blobs = globalThis.__evener_restored_blobs__ || Object.create(null);
    const envelope = JSON.parse(snapshotJSON);
    if (!envelope || envelope.schema_version !== 1 || !Array.isArray(envelope.bindings)) {
      throw new Error("unsupported workspace snapshot schema_version");
    }
    const refs = new Map();
    const consumedU8 = new Set();
    let nodeCount = 0;

    function decode(node) {
      nodeCount++;
      if (nodeCount > maxNodes) {
        throw new Error("restore exceeded max_checkpoint_nodes");
      }
      if (node === null || typeof node !== "object") {
        return node;
      }
      const tag = node.$t;
      switch (tag) {
        case "undef":
        case "live_only":
          return undefined;
        case "num":
          if (node.v === "NaN") return NaN;
          if (node.v === "Infinity") return Infinity;
          if (node.v === "-Infinity") return -Infinity;
          if (node.v === "-0") return -0;
          return Number(node.v);
        case "bigint":
          return BigInt(node.v);
        case "ref":
          if (!refs.has(node.id)) {
            throw new Error("missing circular reference id " + node.id);
          }
          return refs.get(node.id);
        case "date": {
          const d = node.v === "NaN" ? new Date(NaN) : new Date(node.v);
          if (node.id !== undefined) refs.set(node.id, d);
          return d;
        }
        case "regexp": {
          const r = new RegExp(node.s, node.f);
          if (node.id !== undefined) refs.set(node.id, r);
          return r;
        }
        case "ab": {
          const ab = base64ToU8(node.b64 || "").buffer;
          if (node.id !== undefined) refs.set(node.id, ab);
          return ab;
        }
        case "u8": {
          const u = base64ToU8(node.b64 || "");
          if (node.id !== undefined) refs.set(node.id, u);
          return u;
        }
        case "u8v": {
          const base = decode(node.buf);
          const offset = Number(node.o) || 0;
          const length = Number(node.l) || 0;
          const view = base instanceof ArrayBuffer
            ? new Uint8Array(base, offset, length)
            : new Uint8Array(base.buffer, base.byteOffset + offset, length);
          // Rebrand the decoded view in place so a restored Buffer keeps
          // sharing backing storage with other views over the same buffer;
          // a Buffer.from copy would fork the storage and reset byteOffset.
          if (node.ib && typeof Buffer === "function" && Buffer.prototype) {
            Object.setPrototypeOf(view, Buffer.prototype);
          }
          if (node.id !== undefined) refs.set(node.id, view);
          return view;
        }
        case "builtin": {
          const reg = globalThis.__evenerBuiltinModules__;
          if (reg && Object.prototype.hasOwnProperty.call(reg, node.m)) {
            return reg[node.m];
          }
          throw new Error("unknown built-in module alias: " + String(node.m));
        }
        case "blob": {
          const typedKey = node.kind + ":" + node.blob_id;
          if (!(typedKey in blobs)) {
            throw new Error("missing spilled blob " + node.blob_id);
          }
          const raw = blobs[typedKey];
          if (node.kind === "uint8array") {
            let u8;
            if (consumedU8.has(typedKey)) {
              u8 = raw.slice();
            } else {
              consumedU8.add(typedKey);
              u8 = raw;
            }
            const out = node.ab ? u8.buffer : u8;
            if (node.id !== undefined) {
              refs.set(node.id, out);
            }
            return out;
          }
          return raw;
        }
        case "sarr": {
          const len = Number(node.l);
          if (!Number.isInteger(len) || len < 0 || len > 0xffffffff) {
            throw new Error("invalid sparse array length: " + String(node.l));
          }
          const a = new Array(len);
          refs.set(node.id, a);
          const entries = node.e || [];
          for (let i = 0; i < entries.length; i++) {
            const pair = entries[i];
            Object.defineProperty(a, pair[0], {
              value: decode(pair[1]),
              enumerable: true,
              writable: true,
              configurable: true,
            });
          }
          return a;
        }
        case "arr": {
          const a = [];
          refs.set(node.id, a);
          const items = node.v || [];
          for (let i = 0; i < items.length; i++) {
            a.push(decode(items[i]));
          }
          return a;
        }
        case "obj": {
          const o = {};
          refs.set(node.id, o);
          const entries = node.e || [];
          for (let i = 0; i < entries.length; i++) {
            Object.defineProperty(o, entries[i][0], {
              value: decode(entries[i][1]),
              enumerable: true,
              writable: true,
              configurable: true,
            });
          }
          return o;
        }
        case "map": {
          const m = new Map();
          refs.set(node.id, m);
          const entries = node.e || [];
          for (let i = 0; i < entries.length; i++) {
            m.set(decode(entries[i][0]), decode(entries[i][1]));
          }
          return m;
        }
        case "set": {
          const s = new Set();
          refs.set(node.id, s);
          const vals = node.v || [];
          for (let i = 0; i < vals.length; i++) {
            s.add(decode(vals[i]));
          }
          return s;
        }
        default:
          throw new Error("unknown structured-clone tag: " + String(tag));
      }
    }

    // Decode every entry first so circular reference ids defined under a
    // reserved name still populate the ref table, then suppress reserved
    // names only when publishing: skipping the decode used to fail the whole
    // restore with "missing circular reference id" for aliased objects.
    const nextWS = Object.create(null);
    for (let i = 0; i < envelope.bindings.length; i++) {
      const pair = envelope.bindings[i];
      const key = String(pair[0]);
      const val = decode(pair[1]);
      if (isCoreReservedWsKey(key)) {
        continue;
      }
      if (isOptionalNodeWsKey(key) && val === globalThis[key]) {
        continue;
      }
      nextWS[key] = val;
    }
    globalThis.__evener_ws__ = nextWS;
    return globalThis.__evenerManifest__();
  };
})();
`

type spillMeta struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"`
	Bytes int    `json:"bytes"`
}

type serializeEnvelope struct {
	OK       bool                         `json:"ok"`
	Snapshot string                       `json:"snapshot"`
	Blobs    []spillMeta                  `json:"blobs"`
	Manifest []codemodewire.ManifestEntry `json:"manifest"`
	Error    string                       `json:"error"`
}

type restoredBlob struct {
	kind string
	data []byte
}

func (w *worker) snapshotAndStreamBlobs(cellGen uint64, reqID string) (json.RawMessage, []string, []codemodewire.ManifestEntry, string, error) {
	rawAny, err := w.vm.Call(
		"__evenerSerializeWorkspace__",
		w.checkpointNodeLimit,
		w.checkpointGraphLimit,
		w.blobSpillThreshold,
		w.maxTotalBlobBytes,
		int(cellGen),
	)
	if err != nil {
		return nil, nil, nil, fmt.Sprintf("serialize workspace: %v", err), nil
	}
	defer func() {
		_, _ = w.vm.Call("__evenerClearSpills__")
	}()

	rawStr, ok := rawAny.(string)
	if !ok {
		return nil, nil, nil, "serialize workspace returned non-string", nil
	}
	var res serializeEnvelope
	if err := json.Unmarshal([]byte(rawStr), &res); err != nil {
		return nil, nil, nil, fmt.Sprintf("decode serialize envelope: %v", err), nil
	}
	if !res.OK {
		return nil, nil, res.Manifest, res.Error, nil
	}

	// Defense-in-depth cap check before emitting any blob_chunk frames.
	totalPlannedBytes := 0
	for _, bm := range res.Blobs {
		if bm.Bytes < 0 || bm.Bytes > w.maxTotalBlobBytes-totalPlannedBytes {
			return nil, nil, res.Manifest, "checkpoint blobs exceed max_total_blob_bytes", nil
		}
		totalPlannedBytes += bm.Bytes
	}

	var blobIDs []string
	emittedBytes := 0
	for idx, bm := range res.Blobs {
		if w.isShutdownPending() || w.isCancelled(cellGen) {
			return nil, nil, nil, "", nil
		}
		blobIDs = append(blobIDs, bm.ID)
		switch bm.Kind {
		case "string":
			if err := w.emitStringSpillChunks(cellGen, reqID, idx, bm, &emittedBytes); err != nil {
				return nil, nil, res.Manifest, "", err
			}
		case "uint8array":
			if err := w.emitU8SpillChunks(cellGen, reqID, idx, bm, &emittedBytes); err != nil {
				return nil, nil, res.Manifest, "", err
			}
		default:
			return nil, nil, res.Manifest, "", fmt.Errorf("unsupported spill kind %q", bm.Kind)
		}
	}

	return json.RawMessage(res.Snapshot), blobIDs, res.Manifest, "", nil
}

func (w *worker) emitStringSpillChunks(cellGen uint64, reqID string, idx int, bm spillMeta, emittedBytes *int) error {
	// Each UTF-16 code unit encodes to at most 3 UTF-8 bytes (a surrogate pair
	// uses 2 code units for 4 UTF-8 bytes), so MaxBlobChunkBytes/3 code units
	// always fits within MaxBlobChunkBytes UTF-8 bytes.
	const maxCodeUnits = codemodewire.MaxBlobChunkBytes / 3
	seq := 0
	for {
		if w.isShutdownPending() || w.isCancelled(cellGen) {
			return nil
		}
		chunkAny, err := w.vm.Call("__evenerReadSpillStringChunk__", idx, maxCodeUnits)
		if err != nil {
			return fmt.Errorf("read string spill %s chunk %d: %w", bm.ID, seq, err)
		}
		chunkStr, ok := chunkAny.(string)
		if !ok {
			return fmt.Errorf("string spill %s chunk %d returned non-string", bm.ID, seq)
		}
		doneAny, err := w.vm.Call("__evenerSpillStringDone__", idx)
		if err != nil {
			return fmt.Errorf("check string spill %s done: %w", bm.ID, err)
		}
		eof, _ := doneAny.(bool)
		chunkBytes := []byte(chunkStr)
		*emittedBytes += len(chunkBytes)
		if *emittedBytes > w.maxTotalBlobBytes {
			return fmt.Errorf("string spill %s exceeded max_total_blob_bytes (%d)", bm.ID, w.maxTotalBlobBytes)
		}
		if err := w.sendFrame(codemodewire.FrameBlobChunk, cellGen, reqID, codemodewire.BlobChunkPayload{
			BlobID:     bm.ID,
			Kind:       bm.Kind,
			Seq:        seq,
			DataBase64: base64.StdEncoding.EncodeToString(chunkBytes),
			TotalBytes: bm.Bytes,
			EOF:        eof,
		}); err != nil {
			return err
		}
		seq++
		if eof {
			break
		}
	}
	return nil
}

func (w *worker) emitU8SpillChunks(cellGen uint64, reqID string, idx int, bm spillMeta, emittedBytes *int) error {
	total := bm.Bytes
	offset := 0
	seq := 0
	for offset < total || seq == 0 {
		if w.isShutdownPending() || w.isCancelled(cellGen) {
			return nil
		}
		n := min(total-offset, codemodewire.MaxBlobChunkBytes)
		*emittedBytes += n
		if *emittedBytes > w.maxTotalBlobBytes {
			return fmt.Errorf("u8 spill %s exceeded max_total_blob_bytes (%d)", bm.ID, w.maxTotalBlobBytes)
		}
		b64Any, err := w.vm.Call("__evenerGetSpillU8Chunk__", idx, offset, n)
		if err != nil {
			return fmt.Errorf("read u8 spill %s chunk %d: %w", bm.ID, seq, err)
		}
		b64Str, ok := b64Any.(string)
		if !ok {
			return fmt.Errorf("u8 spill %s chunk %d returned non-string", bm.ID, seq)
		}
		offset += n
		if err := w.sendFrame(codemodewire.FrameBlobChunk, cellGen, reqID, codemodewire.BlobChunkPayload{
			BlobID:     bm.ID,
			Kind:       bm.Kind,
			Seq:        seq,
			DataBase64: b64Str,
			TotalBytes: total,
			EOF:        offset >= total,
		}); err != nil {
			return err
		}
		seq++
	}
	return nil
}

func collectNeededBlobKinds(snapshot json.RawMessage) map[string]map[string]bool {
	needed := make(map[string]map[string]bool)
	var env struct {
		Blobs []struct {
			ID   string `json:"id"`
			Kind string `json:"kind"`
		} `json:"blobs"`
	}
	if json.Unmarshal(snapshot, &env) != nil {
		return needed
	}
	for _, bm := range env.Blobs {
		if bm.ID == "" || bm.Kind == "" {
			continue
		}
		if needed[bm.ID] == nil {
			needed[bm.ID] = make(map[string]bool)
		}
		needed[bm.ID][bm.Kind] = true
	}
	return needed
}

func (w *worker) restoreWorkspace(snapshot json.RawMessage, blobs map[string]restoredBlob) ([]codemodewire.ManifestEntry, error) {
	if len(blobs) > 0 {
		if _, err := w.vm.Call("__evenerBeginRestoreBlobs__"); err != nil {
			return nil, fmt.Errorf("begin restore blobs: %w", err)
		}
		defer func() {
			_, _ = w.vm.Call("__evenerClearRestoreBlobs__")
		}()

		neededKinds := collectNeededBlobKinds(snapshot)
		for id, b := range blobs {
			for kind := range neededKinds[id] {
				typedKey := kind + ":" + id
				switch kind {
				case "string":
					if _, err := w.vm.Call("__evenerPutRestoreString__", typedKey, string(b.data)); err != nil {
						return nil, fmt.Errorf("put restore string %s: %w", id, err)
					}
				case "uint8array":
					if _, err := w.vm.Call("__evenerAllocRestoreU8__", typedKey, len(b.data)); err != nil {
						return nil, fmt.Errorf("alloc restore u8 %s: %w", id, err)
					}
					for offset := 0; offset < len(b.data); offset += codemodewire.MaxBlobChunkBytes {
						end := min(offset+codemodewire.MaxBlobChunkBytes, len(b.data))
						b64 := base64.StdEncoding.EncodeToString(b.data[offset:end])
						if _, err := w.vm.Call("__evenerWriteRestoreU8Chunk__", typedKey, offset, b64); err != nil {
							return nil, fmt.Errorf("write restore u8 %s: %w", id, err)
						}
					}
				default:
					return nil, fmt.Errorf("unknown restored blob kind %q", kind)
				}
			}
		}
	}

	rawAny, err := w.vm.Call("__evenerRestoreWorkspace__", string(snapshot), w.checkpointNodeLimit)
	if err != nil {
		return nil, err
	}
	rawStr, ok := rawAny.(string)
	if !ok {
		return nil, errors.New("restore workspace returned non-string")
	}
	var manifest []codemodewire.ManifestEntry
	if err := json.Unmarshal([]byte(rawStr), &manifest); err != nil {
		return nil, fmt.Errorf("decode restored manifest: %w", err)
	}
	return manifest, nil
}

func (w *worker) currentManifest() []codemodewire.ManifestEntry {
	rawAny, err := w.vm.Call("__evenerManifest__")
	if err != nil {
		return nil
	}
	rawStr, ok := rawAny.(string)
	if !ok {
		return nil
	}
	var manifest []codemodewire.ManifestEntry
	if err := json.Unmarshal([]byte(rawStr), &manifest); err != nil {
		return nil
	}
	return manifest
}

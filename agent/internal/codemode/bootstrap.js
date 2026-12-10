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
        Promise.resolve()
          .then(() => globalThis.__hostCall(method, payloadStr))
          .then(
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

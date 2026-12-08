(function () {
  "use strict";

  const PASSTHRU_KINDS = {
    cancelled: true,
    budget: true,
    policy: true,
    approval: true,
    limit: true,
  };

  function __evenerErrorKind__(name, code, tool) {
    const c = String(code || "").toLowerCase();
    if (c === "canceled" || c === "cancelled") return "cancelled";
    if (c === "budget" || c === "budget_exceeded") return "budget";
    if (c === "policy" || c === "policy_denied" || c === "sandbox_denied" || c === "forbidden") return "policy";
    if (c === "approval" || c === "approval_denied") return "approval";
    if (c === "timeout" || c === "run_timeout") return "timeout";
    if (name === "LimitError") return "limit";
    if (name === "SchemaValidationError") return "schema";
    if (name === "DAGError") return "dag";
    if (tool === "llm.query" || c === "llm_error") return "llm";
    if (typeof tool === "string" && tool.startsWith("agents.")) return "agent";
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
    globalThis.workspace.budget = function () {
      return globalThis.__hostCall("budget", "{}");
    };
    globalThis.workspace = __evenerMakeNamespaceProxy__(
      "workspace",
      globalThis.workspace,
      "keys(), reset(), budget() (top-level store(key, val), load(key))",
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

  const toolsTarget = {
    list() {
      return globalThis.__hostCall("tools_list", "{}");
    },
    search(queryOrObj, opts) {
      let payload;
      if (queryOrObj && typeof queryOrObj === "object") {
        payload = Object.assign(
          { query: "" },
          queryOrObj,
          opts && typeof opts === "object" ? opts : null
        );
        payload.query = payload.query === undefined || payload.query === null ? "" : String(payload.query);
      } else {
        payload = Object.assign(
          { query: queryOrObj === undefined || queryOrObj === null ? "" : String(queryOrObj) },
          opts && typeof opts === "object" ? opts : null
        );
      }
      return globalThis.__hostCall("tools_search", JSON.stringify(payload));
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
      return globalThis.__hostCall("tools_describe", JSON.stringify({ name }));
    },
  };

  // Client-side concurrency queue for tools.* calls so Promise.all fan-out
  // over 40+ files stays bounded at 16 in-flight without exceeding host limits.
  const __evenerToolMaxConc = 16;
  let __evenerToolActive = 0;
  const __evenerToolQueue = [];
  function __evenerStripLineNumbers__(val) {
    const content = val && typeof val.content === "string" ? val.content : "";
    if (content.length === 0) return "";
    if (val.numbered === false) return content;
    const startLine = typeof val.start_line === "number" && val.start_line > 0 ? val.start_line : 0;
    const endLine = typeof val.end_line === "number" && val.end_line >= startLine ? val.end_line : 0;
    if (startLine > 0 && endLine >= startLine) {
      const lines = content.split("\n");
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
            lines[i] = line.slice(prefix.length + 1);
            expected++;
          }
        }
      }
      return lines.join("\n");
    }
    return content.replace(/^\d+[\t:]/gm, "");
  }
  function __evenerDecorateToolResult__(toolName, val) {
    if (!val || typeof val !== "object" || Array.isArray(val)) return val;
    if ((toolName === "shell" || toolName === "run_shell_command") && !Object.prototype.hasOwnProperty.call(val, "text")) {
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
    return new Promise((resolve, reject) => {
      const start = () => {
        __evenerToolActive++;
        Promise.resolve()
          .then(() => globalThis.__hostCall("tool", payloadStr))
          .then(
            (res) => {
              __evenerToolActive--;
              if (__evenerToolQueue.length > 0) __evenerToolQueue.shift()();
              resolve(__evenerDecorateToolResult__(toolName, res));
            },
            (err) => {
              __evenerToolActive--;
              if (__evenerToolQueue.length > 0) __evenerToolQueue.shift()();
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

  const artifactsTarget = {
    stat(ref, opts) {
      __evenerValidateArtifactOpts__(
        "stat",
        opts,
        {},
        null,
        "artifacts.stat(ref) -> { ref, bytes, lines }"
      );
      return globalThis.__hostCall(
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
        "artifacts.read(ref, { offsetBytes?, maxBytes? }) -> { data, offsetBytes, bytesRead, totalBytes, eof }"
      );
      const payload = Object.assign(
        { op: "read", ref: String(ref), phase: __activePhase },
        opts && typeof opts === "object" ? opts : null
      );
      return globalThis.__hostCall("artifact", JSON.stringify(payload));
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
      return globalThis.__hostCall("artifact", JSON.stringify(payload));
    },
    search(ref, pattern, opts) {
      __evenerValidateArtifactOpts__(
        "search",
        opts,
        { limit: true, ignoreCase: true, contextLines: true },
        { ignore_case: "ignoreCase", case_insensitive: "ignoreCase", context_lines: "contextLines", max_results: "limit" },
        "artifacts.search(ref, pattern, { limit?, ignoreCase?, contextLines? }) -> { matches, truncated }"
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
      return globalThis.__hostCall("artifact", JSON.stringify(payload));
    },
  };

  globalThis.artifacts = __evenerMakeNamespaceProxy__(
    "artifacts",
    artifactsTarget,
    "stat(ref), read(ref, { offsetBytes?, maxBytes? }), lines(ref, { startLine?, count? }), search(ref, pattern, { limit?, ignoreCase?, contextLines? })",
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

  const MAX_LLM_CONCURRENCY = 16;

  async function runBoundedPool(list, concurrency, onError, fn) {
    const n = list.length;
    if (n === 0) return [];
    const results = new Array(n);
    let nextIdx = 0;
    let firstErr = null;
    let aborted = false;

    const workerCount = Math.min(concurrency, n);
    const workers = [];
    for (let w = 0; w < workerCount; w++) {
      workers.push(
        (async () => {
          while (!aborted) {
            const idx = nextIdx++;
            if (idx >= n) break;
            try {
              const val = await fn(list[idx], idx);
              if (onError === "collect") {
                results[idx] = { ok: true, value: val, error: undefined };
              } else {
                results[idx] = val;
              }
            } catch (err) {
              if (onError === "collect" && !isPassThroughError(err)) {
                results[idx] = { ok: false, value: undefined, error: err };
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

  const llmTarget = {
    query(prompt, opts) {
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
      if (o.cache !== undefined) payload.cache = Boolean(o.cache);
      if (o.repair !== undefined) payload.repair = Boolean(o.repair);
      if (o.intent !== undefined) payload.intent = String(o.intent);
      return globalThis.__hostCall("llm_query", JSON.stringify(payload));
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
      if (o.system !== undefined) baseOpts.system = o.system;
      if (o.model !== undefined) baseOpts.model = o.model;
      if (o.schema !== undefined) baseOpts.schema = o.schema;
      if (o.reasoning_effort !== undefined) baseOpts.reasoning_effort = o.reasoning_effort;
      if (o.max_tokens !== undefined) baseOpts.max_tokens = o.max_tokens;
      if (o.cache !== undefined) baseOpts.cache = o.cache;
      if (o.repair !== undefined) baseOpts.repair = o.repair;
      if (o.intent !== undefined) baseOpts.intent = o.intent;
      if (o.phase !== undefined) baseOpts.phase = o.phase;

      return runBoundedPool(list, concurrency, onError, async (item, idx) => {
        const built = await buildPrompt(item, idx);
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

  function __evenerValidateAgentOpts__(method, opts) {
    if (opts !== undefined && opts !== null && (typeof opts !== "object" || Array.isArray(opts))) {
      throw new TypeError(
        "agents." + method + "(opts): expected an options object { prompt, agent_type?, model?, reasoning_effort?, delegation_allowance?, isolation?, tools?, sandbox?, schema?, budget?, timeout_ms?, intent?, phase? }"
      );
    }
    if (opts && opts.budget !== undefined && opts.budget !== null) {
      const b = opts.budget;
      if (typeof b !== "object" || Array.isArray(b)) {
        throw new TypeError(
          "agents." + method + "(opts): opts.budget must be an object { max_tokens?, max_llm_queries?, max_agent_runs?, wallclock_ms? }"
        );
      }
      const allowedBudgetKeys = ["max_tokens", "max_llm_queries", "max_agent_runs", "wallclock_ms"];
      const ks = Object.keys(b);
      for (let i = 0; i < ks.length; i++) {
        const k = ks[i];
        if (allowedBudgetKeys.indexOf(k) < 0) {
          throw new TypeError(
            "agents." + method + "(opts): unknown opts.budget key \"" + k + "\" (allowed: " + allowedBudgetKeys.join(", ") + ")"
          );
        }
        const v = b[k];
        if (v !== undefined) {
          if (typeof v !== "number" || !Number.isFinite(v) || v <= 0 || Math.floor(v) !== v) {
            throw new TypeError("agents." + method + "(opts): opts.budget." + k + " must be a positive integer");
          }
        }
      }
    }
  }

  const agentsTarget = {
    run(opts) {
      __evenerValidateAgentOpts__("run", opts);
      const o = opts && typeof opts === "object" ? Object.assign({}, opts) : {};
      if (o.phase === undefined) o.phase = __activePhase;
      return globalThis.__hostCall("agent_run", JSON.stringify(o));
    },
    async spawn(opts) {
      __evenerValidateAgentOpts__("spawn", opts);
      const o = opts && typeof opts === "object" ? Object.assign({}, opts) : {};
      if (o.phase === undefined) o.phase = __activePhase;
      const info = await globalThis.__hostCall("agent_spawn", JSON.stringify(o));
      const id = info.id;
      return {
        id,
        transcript_ref: info.transcript_ref || "",
        wait() {
          return globalThis.__hostCall("agent_wait", JSON.stringify({ id }));
        },
        stop() {
          return globalThis.__hostCall("agent_stop", JSON.stringify({ id }));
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
      const o = opts && typeof opts === "object" ? opts : {};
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
      return globalThis.__hostCall("agent_send", JSON.stringify(payload));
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

  globalThis.chunks = function (str, maxChars, overlap) {
    const s = str === undefined || str === null ? "" : String(str);
    const size = Number(maxChars);
    const ov = overlap === undefined ? 0 : Number(overlap);
    if (!Number.isFinite(size) || size <= 0) {
      throw new RangeError("chunks: maxChars must be a positive number");
    }
    if (!Number.isFinite(ov) || ov < 0 || ov >= size) {
      throw new RangeError("chunks: overlap must satisfy 0 <= overlap < maxChars");
    }
    if (s.length === 0) return [];
    const step = Math.floor(size) - Math.floor(ov);
    const chunkLen = Math.floor(size);
    const out = [];
    for (let i = 0; i < s.length; i += step) {
      out.push(s.slice(i, i + chunkLen));
      if (i + chunkLen >= s.length) break;
    }
    return out;
  };

  globalThis.lines = function (str) {
    const s = str === undefined || str === null ? "" : String(str);
    if (s.length === 0) return [];
    const normalized = s.endsWith("\r\n")
      ? s.slice(0, -2)
      : s.endsWith("\n")
        ? s.slice(0, -1)
        : s;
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

  const CKPT_PREFIX = "__ckpt:";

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
    const val = await fn();
    if (ws) {
      ws[slot] = val;
    } else {
      globalThis.store(slot, val);
    }
    return val;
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
    const ws = globalThis.__evener_ws__;
    if (!ws) return 0;
    const match = prefix === undefined || prefix === null ? CKPT_PREFIX : CKPT_PREFIX + String(prefix);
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

    const n = list.length;
    if (n === 0) return [];
    const results = new Array(n);
    let nextIdx = 0;
    let firstErr = null;
    let aborted = false;

    const workerCount = Math.min(concurrency, n);
    const workers = [];
    for (let w = 0; w < workerCount; w++) {
      workers.push(
        (async () => {
          while (!aborted) {
            const idx = nextIdx++;
            if (idx >= n) break;
            const orig = list[idx];
            let val = orig;
            let stageIdx = 0;
            try {
              for (stageIdx = 0; stageIdx < stages.length; stageIdx++) {
                if (aborted) break;
                val = stageIdx === 0
                  ? await stages[0](orig, idx)
                  : await stages[stageIdx](val, orig, idx);
              }
              if (!aborted) {
                results[idx] = onError === "collect"
                  ? { ok: true, value: val, error: undefined }
                  : val;
              }
            } catch (err) {
              if (onError === "collect" && !isPassThroughError(err)) {
                results[idx] = { ok: false, stage: stageIdx, value: undefined, error: err };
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
  };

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

    let running = 0;
    let settled = 0;
    let aborted = false;
    let firstErr = null;

    function markSkipped(id) {
      if (failedOrSkipped.has(id)) return;
      const node = nodes.get(id);
      const blockedBy = node.deps.filter((d) => failedOrSkipped.has(d));
      failedOrSkipped.add(id);
      results[id] = { ok: false, skipped: true, blockedBy, value: undefined, error: undefined };
      settled++;
      for (let j = 0; j < node.dependents.length; j++) {
        const childId = node.dependents[j];
        const rem = indegree.get(childId) - 1;
        indegree.set(childId, rem);
        if (rem === 0) {
          markSkipped(childId);
        }
      }
    }

    await new Promise((resolve) => {
      function pump() {
        if (aborted && running === 0) {
          resolve();
          return;
        }
        if (settled === order.length && running === 0) {
          resolve();
          return;
        }
        while (!aborted && running < concurrency && ready.length > 0) {
          const id = ready.shift();
          const node = nodes.get(id);
          const depResults = {};
          for (let j = 0; j < node.deps.length; j++) {
            const d = node.deps[j];
            depResults[d] = values.get(d);
          }
          running++;
          Promise.resolve()
            .then(() => opts.run(node.task, depResults))
            .then((val) => {
              running--;
              if (!aborted) {
                values.set(id, val);
                results[id] = onError === "collect" ? { ok: true, value: val, error: undefined } : val;
                settled++;
                for (let j = 0; j < node.dependents.length; j++) {
                  const childId = node.dependents[j];
                  const rem = indegree.get(childId) - 1;
                  indegree.set(childId, rem);
                  if (rem === 0) {
                    if (nodes.get(childId).deps.some((d) => failedOrSkipped.has(d))) {
                      markSkipped(childId);
                    } else {
                      ready.push(childId);
                    }
                  }
                }
              }
              pump();
            })
            .catch((err) => {
              running--;
              if (onError === "collect" && !isPassThroughError(err)) {
                failedOrSkipped.add(id);
                results[id] = { ok: false, value: undefined, error: err };
                settled++;
                for (let j = 0; j < node.dependents.length; j++) {
                  const childId = node.dependents[j];
                  const rem = indegree.get(childId) - 1;
                  indegree.set(childId, rem);
                  if (rem === 0) {
                    markSkipped(childId);
                  }
                }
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
        out[keys[i]] = values[i];
      }
      return out;
    }
    throw new TypeError("parallel: tasks must be an array or plain object");
  };
})();

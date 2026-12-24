# `run_code` API Reference

The `run_code` runtime executes an async JavaScript function body inside a sandboxed QuickJS worker with no network access. Confined Node built-ins are available (`fs`/`fs.promises`, `path`, `Buffer`, `process`, and `require()`/`import()` for those modules); every filesystem operation is mediated by session policy and the selected sandbox floor. Every other external action flows through the host bridges below.

## Outer tool parameters

- `code` (string, required): Async JS body evaluated in the persistent session workspace.
- `timeout_ms` (integer, optional): Cell timeout in milliseconds (default `300000`, max `1800000`).
- `max_output_tokens` (integer, optional): Output projection cap in tokens (default `4000`, max `16000`).

## Output, progress, and workspace state

- `return value` — Resolves the cell with `JSON.stringify(value)` (or string fallback when non-JSON).
- `exit(value)` — Settles the cell immediately with `value`.
- `text(val)` — Emits primary text output into the cell result.
- `print(...args)` / `console.log(...args)` / `console.info(...args)` — Emits log lines; `console.warn` / `console.error` emit stderr lines.
- `phase(title)` — Tags subsequent nested calls and logs with the current stage label.
- `log(message)` — Emits a live progress log line tagged with the active phase and appends to cell logs.
- `image(mediaRef)` — Forwards one image or PDF returned by a nested tool (such as `tools.read_file`) to the outer model turn. Accepts a string `mediaRef` or an object carrying `.mediaRef`.
- Top-level `var`, `let`, `const` bindings persist across cells in the same session. Structured-cloneable values survive worker respawns and session restarts; functions, Promises, WeakMap, and WeakSet stay live within the warm worker only (`live_only` in the workspace manifest).
- `store(key, val)` / `load(key)` — Explicit persistent key-value helpers backed by the session workspace. Merge-safe helpers: `store.append(key, item)` (grow-only array append), `store.addSet(key, item, keyFn?)` (deduplicated set union), and `store.merge(key, delta, joinFn?)` (object spread or custom join).
- `workspace.keys()` — Sorted array of persisted workspace variable names.
- `workspace.reset()` — Clears all persisted workspace variables.

## `tools.*` — Session tool bridge

Every authorized tool in the session registry is callable except direct-only control tools (`run_code`, `communicate`, `ask_user`, `update_goal`, `use_skill`, `compact_context`), the session's active result tool, and any tool marked `CodeForbidden`.

- `await tools.list()` — Returns `[{ name, summary, readOnly }]` sorted deterministically, with compact one-sentence summaries (at most 120 runes).
- `await tools.search(query, opts?)` or `await tools.search({ query, limit?, namespace? })` — BM25 search over code-callable tools (including core aliases such as `exec`/`bash` -> `shell`, `cat` -> `read_file`, `rg` -> `grep`, `ls` -> `glob`). `opts`: `{ limit?: number (default 8, max 50), namespace?: string }`. Returns `[{ name, summary, readOnly, score }]`.
- `await tools.describe(name)` or `await tools.describe({ name })` / `await tools.describe({ tool })` — Returns a compact TypeScript `.d.ts` signature (capped at 16 KiB).
- `await tools.<name>(args)` — Invokes the named tool (pass `intent` inside `args` to surface clear activity lines). Returns structured data when the tool produces structured output, or `{ text, truncated, artifactRef? }` (plus `mediaRef?` for image/PDF reads).
  - `tools.shell({ command, cwd?, mode?, description?, timeout_ms?, intent })` -> `{ output, exit_code?, status, mode, truncated, job_id?, transcript_ref?, artifactRef?, timed_out }` (combined output returned inline up to 256 KiB with `.stdout` aliasing `.output`; buffered environments also populate `.stderr`; when job-backed, pass `r.transcript_ref` (`job:<id>`) to `artifacts.*` or `tools.read_transcript`; optional `timeout_ms` enforces a per-command deadline bounded by the cell timeout).
  - `tools.read_file({ file_path, offset?, limit?, pages?, vision_prompt?, intent })` -> `{ content, raw, truncated, artifactRef? }` for text files (line-numbered in `.content`; `.raw` strips the prefixes), or `{ text, mediaRef, ... }` for image/PDF files.
  - `tools.write_file({ file_path, content, intent })` / `tools.edit_file({ file_path, edits: [{ old_string, new_string, replace_all? }], intent })` -> `{ text, truncated }`.
  - `tools.apply_patch({ patch, intent })` -> `{ text, truncated }` when the profile exposes it.
  - `tools.grep({ pattern, path?, glob_filter?, case_insensitive?, output_mode?, context_lines?, max_results?, intent })` -> `{ matches: [{ path, line?, text?, count? }], truncated }`.
  - `tools.glob({ pattern, path?, include_ignored?, intent })` -> `{ paths: string[], truncated }`.
  - `tools.list_dir({ path?, depth?, limit?, offset?, intent })` -> `{ entries, truncated }`.
  - `tools.web_fetch({ url, question, intent })` -> `{ answer?, raw_file, markdown_file?, content_type, size_bytes, content_chars?, truncated?, fallback?, fallback_reason? }`. `answer` is a bounded summary; inspect `markdown_file`/`raw_file` through `fs` when exact formulas, constants, or full text matter. PDFs return `{ fallback: "raw", fallback_reason: "binary_content", raw_file, ... }` without a model summary; they are binary and in-cell `fs.readFileSync` caps at 2 MiB, so inspect PDFs and files over 2 MiB via `tools.read_file` (`pages`/`vision_prompt`) or `tools.shell` (e.g., `pdftotext`/Python), not text `fs` grep.

Read-only tool calls submitted concurrently run in parallel; mutating calls execute sequentially in arrival order; `manage_worktree` acts as a full barrier across tools and `agents.*`.

## `artifacts.*` — Retained output reader

Reads `artifact:<id>`, `job:<job_id>`, `call:<tool_call_id>`, or `"last"` references produced by truncated tool or shell outputs under the session's `read_transcript` policy and hooks.

- `await artifacts.stat(ref)` — Returns `{ ref, bytes, lines }`.
- `await artifacts.read(ref, opts?)` — Byte-paged read. `opts`: `{ offsetBytes?: number, maxBytes?: number (default 262144, max 524288) }`. Returns `{ data, encoding, offsetBytes, bytesRead, totalBytes, eof }`; when `encoding` is `"base64"` (pages with invalid UTF-8), decode `data` before treating it as text.
- `await artifacts.lines(ref, opts?)` — 1-based line slice. `opts`: `{ startLine?: number, count?: number (default 500, max 5000) }`. Returns `{ lines, startLine, totalLines, eof }`.
- `await artifacts.search(ref, pattern, opts?)` — RE2 regex search. `opts`: `{ offsetBytes?: number, limit?: number (default 100, max 100), ignoreCase?: boolean, contextLines?: number }`. Returns `{ matches, truncated }`.
- `await artifacts.list(opts?)` / `await artifacts.last(tool?)` — Look up retained outer tool calls (`opts`: `{ limit? }`).
- Unknown or snake_case option keys on `artifacts.*` reject immediately with a `validation` `ToolError` naming the exact camelCase key and return fields.

## `llm.*` — Single-shot zero-tool sub-LM calls

- `await llm.query(prompt, opts?)` (also accepts `await llm.query({ prompt, ... })`) — Runs one single-shot completion with zero tools.
  - `opts`: `{ system?, model?, reasoning_effort?, schema?, max_tokens?, repair?, intent?, phase? }`.
  - `model`: explicit `"session"` routes to `CodeLLMModel` or the session model; `"fast"` selects the fast/cheap model; `"provider/model"` or bare model name pins a route. Omit `model` to inherit `CodeLLMModel` or the session model, or pass `model: "fast"` explicitly for cheap classification/extraction calls.
  - `repair`: defaults to `true` when `schema` is set (applies narrow lossless formatting coercion and at most one zero-tool repair re-ask with path-qualified schema errors before throwing `SchemaValidationError`).
  - When `schema` (a JSON Schema object) is provided, returns the parsed validated value directly or throws `SchemaValidationError`. Without `schema`, returns a string.
- `await llm.map(items, buildPrompt, opts?)` — Bounded concurrent fan-out over `items`.
  - `buildPrompt(item, index)` returns a prompt string or `{ prompt, system?, model?, schema?, reasoning_effort?, max_tokens?, repair?, intent?, phase? }`.
  - `opts`: `{ concurrency?: number (default 8, max 16), on_error?: "throw" | "collect" (default "throw"), system?, model?, schema?, reasoning_effort?, max_tokens?, repair?, intent?, phase? }`.
  - With `on_error: "collect"`, ordinary item failures resolve to `{ ok: false, error }`, while pass-through control errors (`cancelled`, `policy`, `approval`, `LimitError`) abort and rethrow immediately.

## `agents.*` — Cell-owned inline delegates

- `await agents.run(opts)` — Runs an inline delegate to completion and returns `{ delegate_id, status, text, data?, structured_valid?, artifacts_dir?, transcript_ref?, worktree?, usage, warnings? }`. When `schema` is requested, always check `res.structured_valid` before consuming `res.data` (a child whose final structured output fails schema validation still returns its decoded `data` with `structured_valid: false` rather than throwing). The `run_code` cell timer pauses while the call awaits the delegate, so `opts.timeout_ms` is what bounds the wait.
- `const h = await agents.spawn(opts)` — Starts an inline delegate without blocking and returns `{ id, transcript_ref, wait(), stop() }`. Always `await h.wait()` inside the same cell: unfinished spawned delegates are automatically stopped when the cell exits (emitting a `[torn_down_agents]` notice), and calling `h.wait()` from a later cell throws an error. The cell timer pauses during `h.wait()`, so pass `timeout_ms` in the `agents.spawn(opts)` call to bound that wait. Use `agents.send(id, message)` to resume a settled delegate across turns.
- `await agents.send(delegate_id, message, opts?)` — Resumes a settled child delegate in place with a follow-up message and waits inline for its next reply, returning the same `{ delegate_id, status, text, data?, structured_valid?, artifacts_dir?, transcript_ref?, worktree?, usage, warnings? }` shape; counts against the per-cell `MaxAgentRuns` cap (64). `opts`: `{ timeout_ms?, intent?, phase? }`.
- `opts` for `run`/`spawn`: `{ prompt, agent_type? (default "default"; also "explorer", "subagent", "doctor", or plugin roles), model?, reasoning_effort?, delegation_allowance? (0 enforces a strict leaf that cannot spawn subagents), schema?, isolation? ("worktree"), tools? (string[] narrowing the parent ceiling), sandbox? (only when this session exposes an OS sandbox backend and a permitted mode; omit otherwise), timeout_ms?, intent?, phase? }`.
- **Read-only confinement:** narrow `tools` to omit write tools, preferring the shell-less `["read_file", "grep", "glob", "web_fetch", "run_code"]` for analytical audits. Never pass the author's rationale, retention rules, or expected formulas as acceptance criteria; scope the post-merge requirement audit to merged multi-shard work. The runtime derives the read-only sandbox floor when an OS backend is available and degrades to file-tool write blocking on hosts without one, so a shell-less list is not an enforced read-only sandbox there: include `shell` only when a confirmed enforcing read-only OS sandbox is active, and otherwise pass the merged `git diff <base>..HEAD` in the auditor prompt.

## Pure JS helpers

- `chunks(str, maxChars, overlap = 0)` — Splits `str` into overlapping character windows (`0 <= overlap < maxChars`).
- `lines(str)` — Splits `str` into lines, normalizing `\r\n` and a trailing newline.
- `grepLines(str, pattern)` — Matches a `RegExp` or regex string line by line; returns `[{ line, text }]` with 1-based line numbers.
- `await pipeline(items, ...stages, opts?)` — Barrier-free bounded async worker pool. Each item flows independently through all stage functions (`stage0(item, idx)`, then `stageK(prev, originalItem, idx)` with zero barrier between stages). `opts`: `{ concurrency?: number (default 8), on_error?: "throw" | "collect" }`. Under `on_error: "collect"`, ordinary failures resolve to `{ ok: false, stage, value: undefined, error }` (single-stage omits `stage`), while pass-through errors (`isPassThroughError(err)`) rethrow immediately.
- `await scheduleDAG(tasks, opts)` — Dependency-graph scheduler with upfront Kahn cycle detection (`DAGError` before running any task) and maximal concurrency. `opts`: `{ run: (task, depResults) => value, id? (default t => t.id), deps?/by? (default t => t.deps || []), concurrency? (default 8), on_error?: "throw" | "collect" }`. Returns `{ [taskId]: result }`; under `on_error: "collect"`, failed tasks resolve to `{ ok: false, error }` and downstream dependents resolve to `{ ok: false, skipped: true, blockedBy }`.
- `await parallel(tasks)` — Runs an array or plain object of thunks or promises concurrently as a barrier, preserving order or keys.
- `await checkpoint(key, fn)` — Semantic-key memoization backed by the persistent workspace (`store`/`load`), surviving cross-turn calls, worker respawns, and compaction (including falsy cached values `0`, `false`, `null`, `""`). Helpers: `checkpoint.has(key)`, `checkpoint.keys()`, and `checkpoint.clear(prefix?)`.
- `isPassThroughError(err)` — Returns `true` for non-retryable control errors (`cancelled`, `policy`, `approval`, `limit` / `LimitError`) that retry/fallback loops must rethrow.

## Default budgets and error classes

| Scope | Default limit |
| --- | --- |
| Per-cell `tools.*` calls | 128 |
| Per-cell `llm.query` calls | 64 (max 16 concurrent, 120,000 chars/prompt) |
| Per-cell `agents.*` runs | 64 (max 8 concurrent across `agents.run`, `agents.spawn`, and `agents.send`) |
| Per-cell timeout / output | 300,000 ms (max 1,800,000 ms) / 4,000 tokens (max 16,000) |

- **`ToolError`** (`err.tool`, `err.code`, `err.kind`, `err.passThrough`, `err.structuredContent?`, `err.artifactRef?`): Raised when a tool call fails, is rejected, or has invalid arguments. Unknown-tool errors suggest top BM25 matches; validation errors append the tool's compact `.d.ts` signature; `artifacts.*` unknown/snake_case options reject with exact camelCase hints.
- **`SchemaValidationError`** (`err.code`, `err.kind === "schema"`, `err.structuredContent?`): Raised when `llm.query` or `llm.map` output still fails the requested JSON Schema after lossless coercion and 1-shot repair. (`agents.run` and `agents.send` instead report schema validity on the result via `structured_valid`.)
- **`LimitError`** (`err.code`, `err.kind` `"limit"`, `err.passThrough === true`, `err.structuredContent?`): Raised when a per-cell limit or timeout is exceeded.
- **`DAGError`** (`err.code === "dag"`, `err.kind === "dag"`, `err.cycle?`, `err.missing?`): Raised upfront by `scheduleDAG` when task IDs collide, dependencies are missing, or a cycle exists.
- **Namespace `Proxy` diagnostics:** `artifacts`, `llm`, `agents`, and `workspace` are `Proxy`-guarded; calling a misspelled or unfamiliar method (such as `llm.query_batched`, `artifacts.readLines`, `agents.delegate`, or `workspace.get`) throws a `TypeError` naming the closest valid method and full namespace signatures.

---
name: using-code-mode
description: Use when working with run_code, large retained artifacts, multi-tool batching, persistent workspace variables, or sub-LM and subagent orchestration.
user-invocable: false
---
# Using Code Mode (`run_code`)

`run_code` runs plain ES2020 async JavaScript inside a persistent sandboxed QuickJS workspace. Top-level `await`, `return`, top-level `const`/`let`/`var` bindings, and warm top-level `function` definitions survive across main turns. Explicit `return` or `text()` emits cell output. Never declare top-level bindings that collide with reserved runtime globals (`tools`, `artifacts`, `llm`, `agents`, `workspace`, `phase`, `communicate`, `console`, `store`, `load`, `exit`).

Confined Node built-ins are available: `fs`/`fs.promises` (`readFileSync`, `writeFileSync`, `appendFileSync`, `readdirSync`, `statSync`, `lstatSync`, `existsSync`, `mkdirSync`, `rmSync`, `unlinkSync`, `renameSync`, `realpathSync` and promise equivalents), `path`, `Buffer`, and `process`, plus `require()`/`import()` for `fs`, `node:fs`, `fs/promises`, `path`, `buffer`, and `process`. Every filesystem operation is mediated by session policy and the selected sandbox, so confinement, not read-only access, is the boundary.

Persistent REPL: top-level bindings and `store()` survive across cells and compaction; functions/closures are live-only in the warm worker. Reuse workspace bindings before re-reading.

## Structural situation classes: `run_code` vs direct tools & shell scripts

When direct tools (`read_file`, `apply_patch`/`edit_file`, `shell`/`exec_command`, `task_list`, `delegate`) are available alongside `run_code`, route by the structural class of work. One-shot `shell` scripts die on exit and cannot call Evener's native orchestration APIs; `run_code` keeps structured state alive on the Code Mode side across turns and context compaction.

- **Use `run_code` for:**
  - **Stateful workflows & process management (where shell scripts fall short):** multi-stage pipelines (`pipeline`/`scheduleDAG`/`checkpoint`), retry/convergence loops, or iterative analysis over a dataset where parsed structures, failure ledgers, and handles stay in persistent `[workspace]` variables across turns and survive compaction instead of being re-parsed from disk or pasted into chat history.
  - **Native orchestration (`llm.*`, `agents.*`, `artifacts.*`, `tools.<server>__<tool>`):** anything combining programmatic control flow with zero-tool sub-LM calls (`llm.query`/`llm.map` with JSON schemas), parallel worktree-isolated subagents (`Promise.allSettled` over `agents.run`/`agents.spawn`), host-retained `artifact:` refs, or large MCP tool catalogs (use exact names returned by `tools.search()` / `tools.list()`). A bash/Python script in `shell` cannot call these APIs at all.
  - **High data-reduction ratio:** >30 KB logs, tables, or corpora where megabytes of raw text filter down in JS or via `artifacts.*` + `llm.map` into a compact verdict without entering chat context.
  - **High fan-out batching:** looping across many files, endpoints, or test matrix cells in one turn instead of N sequential round trips.
- **Use direct tools for:**
  - **Surgical local code edits:** direct `apply_patch` or `edit_file` avoids JS string/template-literal escaping (`\n`, `\x00`, backticks, `${...}`) and prevents whole-file `write_file` rewrites.
  - **Sequential judgment-dependent loops:** single targeted reads, single build/test/debug runs, or edge-case verification steps where your next choice depends on reading and reflecting on the full prior output.
  - **Rich media & interactive control:** inspecting multiple images/PDFs or steering long-lived interactive delegates (`delegate` + `delegate_send` + `job_watch`).

## Four-part stage recipe (inside `run_code`)

1. **Stage and gather:** call `phase("stage-name")`. Reuse existing `[workspace]` variables or warm helpers directly instead of re-reading files. Otherwise batch independent reads and probes with `Promise.all`.
2. **Edit surgically and gate:** read exact target lines with `tools.read_file` first, then edit existing source files surgically with `tools.apply_patch` (when available) or `tools.edit_file`. Reserve `tools.write_file` for **new files or short scripts** — do not rewrite an entire existing multi-hundred-line file inside a JS template literal. Branch on `r.exit_code` (`if (r.exit_code !== 0) return { ok: false, step, exit_code: r.exit_code, tail: lines(r.stdout).slice(-25) }`).
3. **Persist working state and track plans:** bind parsed data and raw inputs to named top-level variables (or `store(key, val)` / `checkpoint(key, fn)`). For multi-step tasks, track your checklist with `tools.task_list` so pending checks stay visible.
4. **Verify independently in a separate pass, then stop:** do not bundle final edits, happy-path tests, and sign-off in one cell. After the main suite passes, run one focused pass that checks the contract rather than your own helper: call changed public functions directly with default or minimal inputs, cover boundary cases, reconcile key outputs against primary inputs and authoritative specs when external definitions govern the result, and check required diff/size/latency/accuracy targets. Fix gaps, rerun the suite, and stop once every stated requirement passes.

## Choose the structure from what you see

| Observable situation | Structure to write inside `run_code` |
|---|---|
| Multi-file recon, build+test gate, or repetitive check sweep | **Gated Pipeline Cell:** `tools.*` + JS `if (r.exit_code !== 0)` gates in the root cell. Stay direct (zero `llm.*` or `agents.*` calls). |
| Prior result includes `[workspace] varName:...` with data you need | **Cross-Turn Reuse Cell:** compute on `varName` directly in JS without re-reading the file or re-running the probe. |
| CPU-heavy loops (>100K iterations), crypto/search, binary files, or native libs (`gcc`, `python3`, `sqlite3`, `z3`) | **Native Compute Cell:** write a focused C or Python script with `tools.write_file`, compile/run it with `tools.shell`, and inspect output in the same cell (QuickJS is un-JITted). |
| Truncated tool output (`r.artifactRef`) or >30 KB unstructured log/corpus needing semantic classification | **RLM Map-Reduce Cell:** inspect `r.artifactRef` with `artifacts.search(ref, pat, { limit, contextLines })` or `artifacts.lines(ref, { startLine, count })`. Parse structured logs (`JSON`, `CSV`, `key=value`) directly in JS first and return that reduction; escalate to `llm.map(..., { model: "fast", schema, concurrency: 6, on_error: "collect" })` in a follow-up cell ONLY for unstructured prose/code that remains >30 KB after JS filtering. |
| 2+ independent packages/subtasks needing separate tool loops or concurrent edits | **Parallel Subagent Fan-Out Cell:** fan out in `Promise.allSettled([...])`: use `agent_type: "subagent"` with the shell-less write-free `tools` list `["read_file", "grep", "glob", "web_fetch", "run_code"]` and `delegation_allowance: 0` for read-only analytical audits; include `shell` only when a confirmed enforcing read-only OS sandbox is active, and otherwise pass the merged `git diff <base>..HEAD` in the audit prompt; never pass your own rationale, retention rules, or expected formulas as acceptance criteria, and use the post-merge requirement audit only after merging multi-shard work (the `explorer` role is a low-effort scout that does not analyze; see `writing-code-workflows` for the audit recipe); use `agent_type: "subagent"` with mandatory `isolation: "worktree"` for every concurrent writer in a git repo. |

## Core tool and runtime contracts (exact keys and return shapes)

- `tools.shell({ command, cwd?, mode?, description?, timeout_ms?, intent })` -> `{ output, exit_code?, status, mode, truncated, job_id?, transcript_ref?, artifactRef?, timed_out }`
  - `.stdout` aliases `.output` directly (buffered environments also populate `.stderr`). Combined output is returned inline up to 256 KiB; `timeout_ms` enforces a per-command deadline bounded by the cell timeout. When `r.truncated` is true, inspect `r.artifactRef` via `artifacts.search` / `artifacts.lines`, or pass `r.transcript_ref` (`job:<id>`) to `tools.read_transcript`.
- `tools.read_file({ file_path, offset?, limit?, intent })` -> `{ content, raw, truncated, artifactRef? }` (or `{ mediaRef }` -> `await image(res)`). `.content` lines carry `N\t` (or `N:` for tab-indented lines) prefixes; `.raw` exposes the stripped text lazily without duplicating serialized output.
- **Surgical edits (preferred for existing files):**
  - `tools.apply_patch({ patch, intent })` -> `{ text, truncated }` (available on OpenAI/Codex profiles; wrap patch text in `String.raw` or `lines.join("\n")`).
  - `tools.edit_file({ file_path, edits: [{ old_string, new_string, replace_all? }], intent })` -> `{ text, truncated }`.
- **New files / short scripts:** `tools.write_file({ file_path, content, intent })` -> `{ text, truncated }` (when embedding Python/Bash/HTML/Markdown containing `\n`, `\x00`, backticks, or `${...}`, use `String.raw` or `lines.join("\n")` rather than plain template literals).
- **Planning & search:**
  - `tools.task_list({ add?, update?, intent })` -> view or track multi-step checklists.
  - `tools.grep({ pattern, path?, glob_filter?, output_mode?, context_lines?, intent })` -> `{ matches: [{ path, line?, text?, count? }], truncated, artifactRef? }`
  - `tools.glob({ pattern, path?, include_ignored?, intent })` -> `{ paths: string[], truncated, artifactRef? }`
  - `tools.list_dir({ path?, depth?, intent })` -> `{ entries, truncated }`
  - `tools.web_fetch({ url, question, intent })` -> `{ answer?, raw_file, markdown_file?, content_type, size_bytes, content_chars?, truncated?, fallback?, fallback_reason? }`. `answer` is a bounded summary; when exact formulas, constants, or full document text matter, read or grep `markdown_file`/`raw_file` through `fs`. Rendered HTML can omit image-only equations; if a formula looks missing, inspect `raw_file` or fetch a PDF. PDFs return `{ fallback: "raw", fallback_reason: "binary_content", raw_file, ... }` without a model summary; they are binary and in-cell `fs.readFileSync` caps at 2 MiB, so inspect PDFs and files over 2 MiB with `tools.read_file` (`pages`/`vision_prompt`) or `tools.shell` (e.g., `pdftotext`/Python), not text `fs` grep.
  - Discovery for MCP and other tools: `await tools.search(query)`, `await tools.describe(name)`, `await tools.list()`.
- `artifacts.*` (camelCase option keys; refs accept `artifact:<id>`, `job:<job_id>`, `call:<tool_call_id>`, or `"last"`):
  - `artifacts.stat(ref)` -> `{ ref, bytes, lines }`
  - `artifacts.read(ref, { offsetBytes?, maxBytes? })` -> `{ data, encoding, offsetBytes, bytesRead, totalBytes, eof }` (`encoding: "base64"` means decode `data` before reading text)
  - `artifacts.lines(ref, { startLine?, count? })` -> `{ lines, startLine, totalLines, eof }`
  - `artifacts.search(ref, pattern, { offsetBytes?, limit?, ignoreCase?, contextLines? })` -> `{ matches, truncated }`
  - `artifacts.list({ limit? })` / `artifacts.last(tool?)` -> retained outer-call lookups.
- `llm.query(prompt, { model?, reasoning_effort?, schema?, system?, max_tokens?, repair?, intent?, phase? })` -> validated object (with `schema`) or string; `llm.map(items, fn, { model?, schema?, concurrency?, on_error?, ... })` -> array (`{ ok, value | error }` when `on_error: "collect"`).
- `agents.run({ prompt, agent_type?, model?, reasoning_effort?, delegation_allowance?, isolation?, tools?, sandbox? (host-dependent; omit when absent), schema?, timeout_ms?, intent?, phase? })` -> `{ delegate_id, status, text, data?, structured_valid?, artifacts_dir?, transcript_ref?, worktree?, usage, warnings? }`; `const h = await agents.spawn(opts)` -> `{ id, transcript_ref, wait(), stop() }` (await `h.wait()` in the same cell; unawaited spawns are torn down at cell exit); `agents.send(delegate_id, message, { timeout_ms?, intent?, phase? })` resumes a settled child. The `run_code` cell timer pauses during `agents.run`, `h.wait()`, and `agents.send`, so `timeout_ms` on the delegate operation bounds the wait (for `h.wait()`, pass it in the `agents.spawn(opts)` call).
- **Waiting and background jobs (inside `run_code`):** for inline delegates prefer `agents.run(...)` or `await Promise.allSettled(items.map(x => agents.run(...)))`; if you use `agents.spawn(opts)`, call `await h.wait()` on each returned handle in the same cell (handles are cell-scoped; unfinished spawns are torn down at cell exit). Never poll with `tools.shell({ command: "sleep 30; ..." })` loops—they consume nested tool-call budget and wall time. For background shell jobs and durable delegates, the job tools are callable directly: `await tools.job_list({...})`, `await tools.job_status({ job_id })`, `await tools.job_stop({ job_id, max_wait_ms? })`, and `await tools.job_watch({...})`. Use them to inspect/stop jobs; do not poll `job_status` in a loop (unchanged repeat polls are refused, and the refusal tells you to end your turn, which is wrong for cell-owned inline delegates). `sleep(ms)` and `setTimeout` are host-backed JS timers (single `sleep` max 10 minutes) and do not consume nested tool-call budget; use them only for real timed waits, not shell polling loops.

## Walkthrough: persistent workspace + surgical edit + separate verification

```js
// Turn 1: batch recon + persist raw inputs in [workspace]
phase("recon");
const [specFile, env] = await Promise.all([
  tools.read_file({ file_path: "/app/spec.c", intent: "Read source spec" }),
  tools.shell({ command: "which gcc python3 && nproc && ls -la /app", intent: "Probe toolchain and layout" }),
]);
if (env.exit_code !== 0) return { ok: false, step: "env", tail: lines(env.stdout).slice(-20) };
const rawSpec = specFile.content; // persists in [workspace]
return { ok: true, env: env.stdout.trim(), spec_lines: lines(rawSpec).length };
```

```js
// Turn 2: apply surgical edit + run test gate (then run a separate edge-case verification pass)
phase("fix-and-test");
await tools.edit_file({
  file_path: "/app/spec.c",
  edits: [{ old_string: "uint64_t frontier = 0;", new_string: "uint64_t frontier = UINT64_MAX;" }],
  intent: "Default frontier to UINT64_MAX for default-constructed contexts",
});
const run = await tools.shell({ command: "make test", intent: "Run test suite" });
if (run.exit_code !== 0) return { ok: false, step: "test", tail: lines(run.stdout).slice(-25), ref: run.artifactRef };
return { ok: true, summary: lines(run.stdout).slice(-10) };
```

## RLM and parallel decomposition patterns

```js
// RLM map-reduce: narrow artifact -> disjoint primary-match batches -> schema llm.map -> JS rank
phase("rlm-classify");
const found = await artifacts.search(ref, "FAIL|ERROR|panic:", { limit: 100, contextLines: 0 });
const batches = [];
for (const m of found.matches) {
  const rec = (m.line ? `L${m.line}: ` : "") + m.text;
  if (!batches.length || batches[batches.length - 1].length + rec.length + 1 > 40000) batches.push(rec);
  else batches[batches.length - 1] += "\n" + rec;
}
const mapped = await llm.map(batches, (c, i) => ({
  prompt: `Classify failure root causes and counts (${i + 1}/${batches.length}):\n${c}`,
  intent: `Classify chunk ${i + 1}`,
}), { model: "fast", schema: causeSchema, concurrency: 6, on_error: "collect" });
const totals = {};
for (const r of mapped) if (r.ok) for (const c of r.value.categories) totals[c.name] = (totals[c.name] || 0) + c.count;
const failedBatches = mapped.filter((r) => !r.ok).length;
return { batches: batches.length, partial: found.truncated || failedBatches > 0, truncated: found.truncated, continuation: found.continuation, failed_batches: failedBatches, ranked: Object.entries(totals).sort((a, b) => b[1] - a[1]) };
```

```js
// Parallel task decomposition: read-only analytical subagent audits + mandatory worktree-isolated subagent writers
phase("decompose");
const settled = await Promise.allSettled([
  agents.run({ agent_type: "subagent", tools: ["read_file", "grep", "glob", "web_fetch", "run_code"], delegation_allowance: 0, prompt: "Audit pkg A for leaks", schema: auditSchema, intent: "Audit pkg A" }),
  agents.run({ agent_type: "subagent", isolation: "worktree", prompt: "Fix and test pkg B", intent: "Fix pkg B" }),
  agents.run({ agent_type: "subagent", isolation: "worktree", prompt: "Fix and test pkg C", intent: "Fix pkg C" }),
]);
return {
  lanes: settled.map((s, i) => {
    if (s.status !== "fulfilled") return { i, ok: false, err: String(s.reason) };
    const r = s.value;
    const valid = r.status === "completed" && (i !== 0 || r.structured_valid);
    return { i, ok: valid, status: r.status, out: valid ? (r.data || r.text) : r.text, worktree: r.worktree };
  }),
};
```

Helpers: `pipeline`, `scheduleDAG`, `parallel`, `checkpoint`, `chunks`, `lines`, `grepLines`, `store`/`load`, `image`, `exit`.
Companion docs load via `use_skill(skill_name="using-code-mode", doc=...)`: `references/{tutorial.md,api-reference.md,examples.md,workflows.md}`; skills: `writing-code-workflows`, `building-js-workbenches`.

# Code Mode Tutorial: Staging, Stateful Workspaces, RLM, and Task Decomposition

This tutorial teaches how to write complete, low-token `run_code` programs in Evener. It treats QuickJS as a persistent **control plane** and treats `tools.*`, native binaries, `llm.*`, and `agents.*` as the **execution plane**.

## 1. The mental model: why one cell beats ten turns

Every outer model round re-sends the full conversation history. Splitting a routine task across 10 small tool calls multiplies prompt tokens by 10 and floods history with raw logs.

Inside `run_code`:
- **QuickJS runs control flow:** `Promise.all` fan-out, `if (r.exit_code !== 0)` gates, regex filtering, JSON parsing, structured aggregation, and cross-turn variable persistence.
- **`tools.shell` runs native compute:** compilers (`gcc`, `go`), runtimes (`python3`, `sqlite3`, `z3`), and CPU-heavy loops (>100K iterations). QuickJS is a pure-Go bytecode interpreter with zero JIT and a lean memory cap (`GOMEMLIMIT=128MiB`); offloading heavy loops to C or Python is 100x to 1,000x faster.
- **The workspace persists across turns and compaction:** structured-cloneable top-level `const`/`let`/`var` bindings and `store(key, value)` survive across cells, worker respawns, and compaction checkpoints (functions, Promises, and WeakMap/WeakSet stay live within the warm worker only and restore as `undefined` after a respawn). Every cell output ends with a `[workspace] name:type` footer showing what is already in memory.

---

## 2. Pattern 1: Collapse a multi-step build into gated pipeline cells

Instead of burning separate turns for `ls`, `tar`, `configure`, `make`, `install`, and `verify`, combine every step that has a deterministic next action into one gated cell:

```js
// Cell 1: unpack, configure, build, install, and verify with exit_code gates
phase("build-sqlite-gcov");
const setup = await tools.shell({
  command: "mkdir -p /app/sqlite && tar -xzf /app/vendor/sqlite-src.tar.gz -C /app/sqlite --strip-components=1",
  intent: "Extract SQLite source tarball",
});
if (setup.exit_code !== 0) {
  return { ok: false, step: "extract", exit_code: setup.exit_code, tail: lines(setup.stdout).slice(-20) };
}

const build = await tools.shell({
  cwd: "/app/sqlite",
  command: "./configure --enable-gcov && make -j$(nproc) sqlite3",
  intent: "Configure with gcov and build sqlite3",
});
if (build.exit_code !== 0) {
  const errs = grepLines(build.stdout, /error:|undefined reference|fatal:/i).slice(0, 25);
  return { ok: false, step: "build", exit_code: build.exit_code, errs, tail: lines(build.stdout).slice(-25) };
}

const verify = await tools.shell({
  command: [
    "ln -sfn /app/sqlite/sqlite3 /usr/local/bin/sqlite3",
    "sqlite3 :memory: 'SELECT 1+1;'",
    "ls /app/sqlite/*.gcda | head -5",
  ].join("\n"),
  intent: "Symlink sqlite3 and verify gcov .gcda emission",
});
const buildResult = {
  ok: verify.exit_code === 0,
  step: "verify",
  exit_code: verify.exit_code,
  out: verify.stdout.trim(),
};
return buildResult;
```

Notice what happens on both paths:
- **Happy path:** 1 outer model round instead of 8, and zero compiler logs enter conversation history.
- **Failure path:** returns only the failing step name, exit code, and filtered error lines so Turn 2 diagnoses immediately.

---

## 3. Pattern 2: Cross-turn stateful workspace buffers and compaction resilience

When Turn 1 loads files or command outputs into top-level bindings, Turn 2 sees them in the `[workspace]` footer and computes directly on them without re-reading disk or pasting raw text into chat history:

```js
// Turn 1: batch parallel reads + env probe, persist full text in workspace, return compact digest
phase("recon-and-cache");
const [graphFile, env] = await Promise.all([
  tools.read_file({ file_path: "/app/university_graph.ttl", intent: "Load RDF turtle graph" }),
  tools.shell({ command: "python3 -c 'import rdflib; print(rdflib.__version__)'", intent: "Check rdflib" }),
]);
const graphTtl = graphFile.content; // persists in [workspace] across turns and compaction
const rawLines = lines(graphTtl).map((l) => l.replace(/^\d+[\t:]/, "")); // strip read_file N\t or N: prefixes
const prefixes = rawLines.filter((l) => l.startsWith("@prefix"));
return { rdflib_ok: env.exit_code === 0, line_count: rawLines.length, prefixes };
```

```js
// Turn 2: graphTtl is already listed in [workspace] — compute directly, write query, verify in one cell
phase("write-and-verify-sparql");
const cleanTtl = lines(graphTtl).map((l) => l.replace(/^\d+[\t:]/, "")).join("\n");
const depts = [...new Set((cleanTtl.match(/uni:[A-Za-z0-9_]+(?=\s+a\s+uni:Department)/g) || []))];
const sparqlQuery = [
  ...prefixes.map((p) => p.replace(/^@prefix\s+/, "PREFIX ").replace(/\.\s*$/, "")),
  "SELECT ?dept WHERE { ?dept a uni:Department } ORDER BY ?dept",
].join("\n") + "\n";

await tools.write_file({
  file_path: "/app/solution.sparql",
  content: sparqlQuery,
  intent: "Write SPARQL solution query",
});
const verify = await tools.shell({
  command: `python3 - <<'PY'
import rdflib
g = rdflib.Graph()
g.parse("/app/university_graph.ttl", format="turtle")
rows = list(g.query(open("/app/solution.sparql").read()))
print("ROW_COUNT:", len(rows))
for r in rows: print([str(x) for x in r])
PY`,
  intent: "Execute and verify SPARQL query with rdflib",
});
if (verify.exit_code !== 0) return { ok: false, tail: lines(verify.stdout).slice(-25) };
store("verified_sparql", { depts_found: depts.length, output: verify.stdout.trim() });
return { ok: true, depts_found: depts.length, query_output: verify.stdout.trim() };
```

**Before `compact_context`:** save your exact working set with `store("checkpoint_state", { ... })` so `note_to_self` stays short while tables, parsed findings, and file maps survive compaction with zero paraphrasing loss.

### Warm session helpers and resumable plain-data IR/DAGs

For repetitive multi-turn domain work (sweeping many services, branches, or MCP tools) or dependent multi-stage pipelines that must survive compaction or worker restarts:
- Keep **reusable functions** (accepting custom check lambdas/fragments) as warm top-level bindings so later turns call them directly in concise cells without redefining them.
- Keep **plans, parameters, stage dependencies, and results** as plain JSON-cloneable data (`{ params, stages: { id: { deps, done, result } } }`) persisted via `store(key, ir)` after each stage.

```js
// Turn 1: define warm helper + plain-data IR, run independent stages in parallel, checkpoint each stage
phase("etl-pipeline");
const etlIR = load("etl_ir") || {
  params: { batchSize: 500 },
  stages: {
    fetch: { deps: [], done: false, result: null },
    enrich: { deps: ["fetch"], done: false, result: null },
    validate: { deps: ["fetch"], done: false, result: null },
    publish: { deps: ["enrich", "validate"], done: false, result: null },
  },
};
async function runStage(id, fn) {
  const st = etlIR.stages[id];
  if (st.done) return st.result;
  st.result = await fn(etlIR);
  st.done = true;
  store("etl_ir", etlIR);
  return st.result;
}
await runStage("fetch", fetchFn);
await Promise.all([runStage("enrich", enrichFn), runStage("validate", validateFn)]);
await runStage("publish", publishFn);
return { ok: true, done: Object.keys(etlIR.stages).filter((k) => etlIR.stages[k].done) };
```

---

## 4. Pattern 3: RLM over large retained artifacts (`artifacts.*` + fat-chunk `llm.map`)

Use Recursive Language Model (RLM) map-reduce when a retained `artifact:` or large file (>30 KB) is too big for chat history and requires semantic classification, extraction, or root-cause grouping that plain regex cannot settle:

1. **Narrow deterministically first** using `artifacts.search(ref, pattern, { limit, ignoreCase, contextLines })` (camelCase options; returns `{ matches, truncated }`) or `artifacts.lines(ref, { startLine, count })` (returns `{ lines, totalLines, eof }`).
2. **Pack substantial disjoint batches** (20K to 80K chars of whole primary match records, or `chunks(text, 40000, 0)` for plain text) into modest concurrent calls (`concurrency: 4..8`) so each sub-LM call amortizes prompt overhead without double-counting matches across batch boundaries.
3. **Require a strict JSON `schema`** on `llm.map` so JavaScript can merge, deduplicate, and rank counts deterministically without fragile string parsing.

```js
phase("rlm-incident-audit");
const ref = "artifact:01J9XYZ";
const stat = await artifacts.stat(ref); // { ref, bytes, lines }
const found = await artifacts.search(ref, "WARN|ERROR|FAIL|panic|killed|timeout|expired|refused", {
  limit: 100,
  ignoreCase: true,
  contextLines: 0,
});
const batches = [];
for (const m of found.matches) {
  const rec = (m.line ? `L${m.line}: ` : "") + m.text;
  if (!batches.length || batches[batches.length - 1].length + rec.length + 1 > 40000) {
    batches.push(rec);
  } else {
    batches[batches.length - 1] += "\n" + rec;
  }
}

const schema = {
  type: "object",
  properties: {
    categories: {
      type: "array",
      items: {
        type: "object",
        properties: {
          root_cause: { type: "string" },
          count: { type: "integer" },
          sample: { type: "string" },
        },
        required: ["root_cause", "count", "sample"],
        additionalProperties: false,
      },
    },
  },
  required: ["categories"],
  additionalProperties: false,
};

const mapped = await llm.map(
  batches,
  (chunk, idx) => ({
    prompt: `Classify every distinct root-cause incident in slice ${idx + 1}/${batches.length} into normalized snake_case category names and exact line counts:\n\n${chunk}`,
    intent: `Classify incident slice ${idx + 1}/${batches.length}`,
  }),
  { model: "fast", schema, concurrency: 6, on_error: "collect" }
);

const totals = {};
for (const item of mapped) {
  if (!item.ok) continue;
  for (const c of item.value.categories) {
    totals[c.root_cause] = (totals[c.root_cause] || 0) + c.count;
  }
}
const ranked = Object.entries(totals).sort((a, b) => b[1] - a[1]);
const failedBatches = mapped.filter((x) => !x.ok).length;
const partial = found.truncated || failedBatches > 0;
store("incident_ranking", { stat, matches: found.matches.length, partial, truncated: found.truncated, continuation: found.continuation, ranked });
return { stat, matches: found.matches.length, batches: batches.length, partial, truncated: found.truncated, continuation: found.continuation, failed_batches: failedBatches, ranked };
```

---

## 5. Pattern 4: Task decomposition and delegation topologies

Only decompose via `agents.*` when a task has **2+ genuinely independent tracks** that each need their own multi-step tool loop or isolated git checkout. For a single-file or single-package fix, execute directly in the root cell (`tools.*` only, zero `agents.*` or `llm.*` calls).

Choose the simplest topology that matches the problem:

### Topology A: Parallel read-only audit fan-out + root synthesis
Best for auditing 3+ independent subsystems or testing competing root-cause hypotheses without polluting root context.
- Role selection (matters for tree-wide token cost):
  - **`agent_type: "explorer"`** (Hybrid mode: direct read/search/shell tools upfront with zero code-mode launch preload, plus deferred `run_code` on demand for large sweeps or >100 KiB artifacts): default for read-only audits, boundary/symbol lookups, and workspace scouts.
  - **Strict shell-less read-only sandbox:** pass `tools: ["read_file", "grep", "glob", "list_dir", "run_code"]` on `agents.run` to enforce the OS `read-only` sandbox floor with no shell access.
- Contract: pass a strict `schema` so every lane returns uniform JSON in `res.data`, and keep the child brief scoped to exact target paths.
- Resilience: wrap in `Promise.allSettled` so completed lanes are preserved if one lane times out or fails.

### Topology B: Mixed read-only audits + parallel worktree writers
Best when auditing several packages while implementing fixes in 2+ independent packages concurrently.
- **Read-only lanes:** use `agent_type: "explorer"` (direct tools upfront, deferred `run_code` on demand; add `tools: ["read_file", "grep", "glob", "list_dir", "run_code"]` when strict shell-less read-only confinement is required).
- **Hard requirement for writers:** in a git repo, every concurrent writer subagent (`agent_type: "subagent"`) MUST set `isolation: "worktree"`, even when packages live in disjoint directories. Concurrent writers in the same checkout collide on the git index, shared build artifacts, and `go test ./...`.
- Each writer commits inside its isolated worktree and returns `{ worktree, branch_or_commit, test_exit, summary }`.
- In the next step (after `Promise.allSettled` resolves), the root cell inspects each writer's diff/commit and merges or cherry-picks verified commits cleanly.

```js
phase("decompose-audits-and-fixes");
const budget = await workspace.budget();
if (budget.agent_runs_remaining < 5) {
  return { ok: false, reason: "insufficient_agent_budget", budget };
}

const leakSchema = {
  type: "object",
  properties: {
    pkg: { type: "string" },
    leaks: {
      type: "array",
      items: {
        type: "object",
        properties: {
          file: { type: "string" },
          line: { type: "integer" },
          resource: { type: "string" },
          mechanism: { type: "string" },
        },
        required: ["file", "line", "resource", "mechanism"],
        additionalProperties: false,
      },
    },
  },
  required: ["pkg", "leaks"],
  additionalProperties: false,
};

const settled = await Promise.allSettled([
  // 3 focused read-only auditors (direct explorer avoids code-mode preload overhead per child)
  ...["pkg/cache", "pkg/pool", "pkg/watch"].map((pkg) =>
    agents.run({
      agent_type: "explorer",
      prompt: `Inspect ${pkg} for resource leaks (unclosed files, unstopped tickers, leaked goroutines or contexts). Stay within ${pkg} and return exact file, line, resource, and mechanism.`,
      schema: leakSchema,
      intent: `Audit ${pkg} for resource leaks`,
    })
  ),
  // 2 isolated parallel writers
  ...["pkg/auth", "pkg/billing"].map((pkg) =>
    agents.run({
      agent_type: "subagent",
      isolation: "worktree",
      prompt: `Run go test ./${pkg}/..., diagnose and fix the failing test with the smallest clean edit in ${pkg} only (do not touch other packages), re-run go test ./${pkg}/..., commit your fix, and report the commit SHA and test output.`,
      intent: `Fix failing tests in ${pkg} in isolated worktree`,
    })
  ),
]);

const summary = settled.map((s, idx) => {
  if (s.status !== "fulfilled") return { lane: idx, ok: false, error: String(s.reason) };
  const r = s.value;
  const schemaOK = idx >= 3 || Boolean(r.structured_valid);
  const ok = r.status === "completed" && schemaOK;
  return { lane: idx, ok, status: r.status, data: schemaOK ? (r.data || null) : null, text: r.text, worktree: r.worktree || null };
});
store("fanout_results", summary);
return { ok: summary.every((x) => x.ok), lanes: summary };
```

### Topology C: Orchestrator -> dynamic worker pool
Best when the number of subtasks is only known after probing the repo. Ask `llm.query(..., { schema })` to partition work into `<= 4` disjoint groups, then dispatch `agents.run` via `pipeline(groups, fn, { concurrency: 4, on_error: "collect" })`.

### Topology D: Native-compute evaluator-optimizer convergence loop
Best for iterative optimization or test-fix loops with a fast deterministic oracle (benchmark, unit test, linter). Bound iterations (`MAX_ITERS = 3`), check `await workspace.budget()`, exit immediately on `exit_code === 0`, and break early if the exact same failure repeats (`if (err === lastErr) break`).

---

## 6. Common traps and exact fixes

| Trap | Exact fix |
|---|---|
| Calling global `phase()` inside concurrent `pipeline` or `parallel` callbacks | Pass `phase: "stage-name"` inside each `llm.*` / `agents.*` call's options object so concurrent lanes never overwrite each other's phase tag. |
| Reading `.text` or `.content` on `artifacts.read` / `artifacts.lines` | `artifacts.read` returns `.data`; `artifacts.lines` returns `.lines`; `artifacts.search` returns `.matches`. |
| Using snake_case options on `artifacts.*` | Use camelCase: `offsetBytes`, `maxBytes`, `startLine`, `ignoreCase`, `contextLines`. |
| Leaving `N\t` / `N:` line prefixes from `tools.read_file().content` when parsing or editing | Strip with `.replace(/^\d+[\t:]/, "")` per line before parsing numbers or passing text to `tools.edit_file`. |
| Shadowing built-in globals (`const [a, tools] = ...`) | Keep all top-level variable names distinct from `tools`, `artifacts`, `llm`, `agents`, and `workspace`. |
| Running `>100K`-iteration brute force in QuickJS | Write a small C or Python script with `tools.write_file` and run it via `tools.shell`. |
| Spawning concurrent writers without `isolation: "worktree"` | Always pass `isolation: "worktree"` for 2+ concurrent writer subagents in a git repo. |
| Spawning `"default"` or `"subagent"` for read-only audits | Use `agent_type: "explorer"` (Hybrid mode: zero per-child code-mode preload, direct tools upfront, plus deferred `run_code` on demand). |

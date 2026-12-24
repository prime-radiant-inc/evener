# `run_code` Practical Examples

Each snippet below is a complete async body for `run_code`.

## Basic A: chain the core tools in one cell

One cell can discover tools, inspect files, make a surgical edit, run a check, read an artifact, and retain its summary for the next turn. Follow the same shape for every bridge: `await tools.<name>({ ..., intent })` -> inspect the structured result in JS -> pass it to the next call.

```js
phase("find-edit-test");
const matches = await tools.search("edit file", { limit: 3 }); // MCP/registry discovery
const listing = await tools.glob({ pattern: "lib/**/reporter*.js", intent: "Find the reporter fixture" });
const target = listing.paths[0];
if (!target) return { ok: false, skipped: true, reason: "missing lib/**/reporter*.js fixture", tools: matches };
const source = await tools.read_file({ file_path: target, intent: "Read the target source" });
if (source.content.split("bail: false").length !== 2) {
  return { ok: false, skipped: true, reason: `expected exactly one "bail: false" in ${target}`, source_chars: source.content.length };
}
const edit = await tools.edit_file({
  file_path: target,
  edits: [{ old_string: "bail: false", new_string: "bail: true" }],
  intent: "Enable bail in the target config",
});
const test = await tools.shell({ command: "npm test", intent: "Run the package tests" });
let failures = [];
let pendingCheck = null;
if (test.status === "running" && test.job_id) {
  // A promoted foreground wait has no final exit code yet: keep its job id and
  // report the check as pending instead of reading the bounded preview.
  pendingCheck = { status: test.status, job_id: test.job_id };
} else if (test.exit_code !== 0) {
  const ref = test.transcript_ref || test.artifactRef;
  if (ref) failures = (await artifacts.search(ref, "FAIL|Error", { limit: 20, contextLines: 2 })).matches;
  else failures = lines(test.stdout || test.output || "").slice(-20);
}
const summary = { target, source_chars: source.content.length, edited: edit.text, status: test.status, exit_code: test.exit_code, job_id: test.job_id, pending_check: pendingCheck, failures };
store("last_code_run", summary); // survives the next turn and compaction
return summary;
```

## Basic B: carry state across turns, then dispatch subagents and resume one

Turn 1 leaves structured values in the persistent workspace. Turn 2 reads them back (the top-level binding would also survive; `store`/`load` survives compaction and worker restarts), asks a zero-tool sub-LM to choose targets, fans out inline delegates in the same cell, then resumes a settled verifier with a refinement request.

```js
// Turn 1: collect and persist a compact worklist
phase("gather-state");
const hits = await tools.grep({ pattern: "TODO", path: "src", intent: "Find TODO markers" });
const todoFiles = [...new Set(hits.matches.map((m) => m.path))];
store("todo_files", todoFiles);
return { todo_files: todoFiles.length, first: todoFiles.slice(0, 5) };
```

```js
// Turn 2: reuse persisted state, call llm.query, and dispatch subagents through Code Mode
phase("select-and-dispatch");
const targets = (load("todo_files") || []).slice(0, 4);
const pickSchema = { type: "object", properties: { files: { type: "array", items: { type: "string" } } }, required: ["files"], additionalProperties: false };
const pick = await llm.query(
  `Choose the highest-risk files to audit from: ${JSON.stringify(targets)}`,
  { schema: pickSchema, intent: "Choose audit targets" }
);
const handles = await Promise.all(
  pick.files.map((file) =>
    agents.spawn({
      agent_type: "subagent",
      delegation_allowance: 0,
      prompt: `Audit ${file} and return concrete findings plus one concrete next check.`,
      tools: ["read_file", "grep", "glob"],
      intent: `Audit ${file}`,
    })
  )
);
const settled = await Promise.allSettled(handles.map((h) => h.wait())); // wait in the same cell
const results = pick.files.map((file, i) => {
  const r = settled[i];
  return r.status === "fulfilled"
    ? { file, status: r.value.status, findings: r.value.text }
    : { file, status: "failed", error: String(r.reason) };
});

// The verifier is read-only and shares this checkout; keep it a leaf.
const verifySchema = {
  type: "object",
  properties: {
    findings: { type: "array", items: { type: "string" } },
    verdict: { type: "string", enum: ["confirmed", "refuted", "mixed"] },
  },
  required: ["findings", "verdict"],
  additionalProperties: false,
};
const verifier = await agents.run({
  agent_type: "subagent",
  delegation_allowance: 0,
  tools: ["read_file", "grep", "glob", "web_fetch", "run_code"],
  schema: verifySchema,
  prompt: `Verify these audit findings against the code:\n${JSON.stringify(results)}\nConfirm or refute each finding with exact file/line evidence.`,
  intent: "Verify audit findings",
});
if (verifier.status !== "completed" || !verifier.structured_valid || !verifier.data) {
  return { results, verifier: { status: verifier.status, text: verifier.text }, refinement: null };
}
// Resume the same settled child to refine the highest-risk finding in place.
const refinement = await agents.send(
  verifier.delegate_id,
  "Refine the highest-risk finding: cite exact file/line evidence and name one concrete next check. Do not run commands.",
  { intent: "Refine highest-risk finding" }
);
const refined = refinement.status === "completed" && refinement.structured_valid && refinement.data
  ? { status: refinement.status, findings: refinement.data.findings, verdict: refinement.data.verdict, text: refinement.text }
  : { status: refinement.status, structured_valid: refinement.structured_valid, text: refinement.text };
return {
  results,
  verifier: { status: verifier.status, findings: verifier.data.findings, verdict: verifier.data.verdict, text: verifier.text },
  refinement: refined,
};
```

For a verifier-selected check that needs shell execution or may outlive the cell, load `use_skill(skill_name="running-jobs")` and use the one-shot/background job flow instead of blocking the verifier; Basic B stays read-only.

## 1. Large MCP / multi-file fan-out and filtering

Discover tools dynamically, read many files with bounded concurrency, and return only the compact summary to conversation history.

```js
phase("discover-and-scan");
const matches = await tools.search("read file", { limit: 5 });
log(`discovered ${matches.length} candidate tools`);

const listing = await tools.glob({
  pattern: "agent/**/*.go",
  intent: "List Go source files under agent/",
});
const files = listing.paths.filter((f) => f && !f.endsWith("_test.go"));
const MAX_FILES = 100;
const sample = files.slice(0, MAX_FILES);
if (files.length > sample.length) {
  log(`scanning ${sample.length} of ${files.length} files`);
}

const hits = await pipeline(
  sample,
  async (filePath) => {
    const res = await tools.read_file({
      file_path: filePath,
      limit: 200,
      intent: `Scan ${filePath} for TODO markers`,
    });
    const matched = grepLines(res.content, /\bTODO\b/);
    return matched.length ? { filePath, count: matched.length, first: matched[0] } : null;
  },
  { concurrency: 8, on_error: "collect" }
);

const completed = hits.filter((r) => r.ok);
const summary = hits.filter((r) => r.ok && r.value).map((r) => r.value);
store("todo_summary", summary);
return { total_files: files.length, sampled: sample.length, scanned: completed.length, files_with_todos: summary.length, top: summary.slice(0, 10) };
```

## 2. Multi-MB `artifact:` chunking + strict JSON `llm.map` extraction

Inspect a huge retained log or test output without ever dumping raw bytes into the main model context.

```js
phase("extract-failures");
const ref = "artifact:01J..."; // replace with the retained artifact ref
const info = await artifacts.stat(ref);
log(`artifact size: ${info.bytes} bytes`);

// Narrow first with RE2 regex search on the host, then pack disjoint primary-match batches for llm.map.
const found = await artifacts.search(ref, "FAIL:|panic:", { limit: 100, contextLines: 0 });
const slices = [];
for (const m of found.matches) {
  const rec = (m.line ? `L${m.line}: ` : "") + m.text;
  if (!slices.length || slices[slices.length - 1].length + rec.length + 1 > 40000) {
    slices.push(rec);
  } else {
    slices[slices.length - 1] += "\n" + rec;
  }
}

const itemSchema = {
  type: "object",
  properties: {
    failures: {
      type: "array",
      items: {
        type: "object",
        properties: {
          test: { type: "string" },
          cause: { type: "string" },
        },
        required: ["test", "cause"],
        additionalProperties: false,
      },
    },
  },
  required: ["failures"],
  additionalProperties: false,
};

const extracted = await llm.map(
  slices,
  (chunk, idx) => ({
    prompt: `Extract distinct test failures from slice ${idx + 1}/${slices.length}:\n\n${chunk}`,
    intent: `Extract structured failures from slice ${idx + 1}`,
  }),
  { model: "fast", schema: itemSchema, concurrency: 6, on_error: "collect" }
);

const allFailures = extracted
  .filter((r) => r.ok)
  .flatMap((r) => r.value.failures);
const failedSlices = extracted.filter((r) => !r.ok).length;

store("extracted_failures", allFailures);
return { slice_count: slices.length, partial: found.truncated || failedSlices > 0, truncated: found.truncated, continuation: found.continuation, failed_slices: failedSlices, failure_count: allFailures.length, failures: allFailures.slice(0, 20) };
```

## 3. Parallel `agents.spawn` + worktree isolation and `opts.tools` narrowing

Launch independent specialists concurrently, keep writers isolated in git worktrees, and synthesize their structured outputs.

```js
phase("delegate-investigation");

const auditSchema = {
  type: "object",
  properties: {
    findings: { type: "array", items: { type: "string" } },
    risk: { type: "string", enum: ["low", "medium", "high"] },
  },
  required: ["findings", "risk"],
  additionalProperties: false,
};

const [reader, fixer] = await parallel([
  () =>
    agents.spawn({
      agent_type: "subagent",
      delegation_allowance: 0,
      prompt: "Audit error handling in agent/session_tools.go and return findings.",
      tools: ["read_file", "grep", "glob"],
      schema: auditSchema,
      intent: "Audit tool dispatch error handling",
    }),
  () =>
    agents.spawn({
      agent_type: "subagent",
      isolation: "worktree",
      prompt: "Draft a minimal fix and run targeted tests in agent/.",
      intent: "Prototype fix in isolated worktree",
    }),
]);

const [auditLane, fixLane] = await Promise.allSettled([reader.wait(), fixer.wait()]);
return {
  audit: auditLane.status === "fulfilled"
    ? {
        ok: auditLane.value.status === "completed" && Boolean(auditLane.value.structured_valid),
        status: auditLane.value.status,
        value: auditLane.value.structured_valid ? auditLane.value.data : auditLane.value.text,
      }
    : { ok: false, error: String(auditLane.reason) },
  fix: fixLane.status === "fulfilled"
    ? { ok: fixLane.value.status === "completed", status: fixLane.value.status, worktree: fixLane.value.worktree, summary: fixLane.value.text }
    : { ok: false, error: String(fixLane.reason) },
};
```

## 4. Image inspection (`image(mediaRef)`), persistence, and typed error recovery

Forward one image to the outer turn, persist intermediate state across turns, and recover cleanly from `ToolError` and `SchemaValidationError`.

```js
phase("inspect-and-verify");
// Reuse state from an earlier cell if present.
const prior = load("todo_summary") || [];

// Forward one screenshot or diagram to the outer model turn.
const img = await tools.read_file({
  file_path: "screenshots/layout.png",
  intent: "Load layout screenshot for visual inspection",
});
if (img.mediaRef) {
  await image(img.mediaRef);
}

// Recover cleanly when a tool or schema call fails.
let parsed = null;
try {
  parsed = await llm.query("Return JSON with key ok:true", {
    model: "fast",
    schema: {
      type: "object",
      properties: { ok: { type: "boolean" } },
      required: ["ok"],
      additionalProperties: false,
    },
    intent: "Validate structured extraction",
  });
} catch (err) {
  if (err instanceof SchemaValidationError) {
    log(`schema mismatch: ${err.message}`);
  } else if (err instanceof ToolError) {
    log(`tool ${err.tool} failed (${err.code}): ${err.message}`);
  } else if (err instanceof LimitError) {
    return { stopped_on_limit: err.code, prior_count: prior.length };
  } else {
    throw err;
  }
}

return { prior_count: prior.length, image_forwarded: Boolean(img.mediaRef), parsed };
```

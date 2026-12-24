# Programmatic Workflows in `run_code`

Prefer deterministic JavaScript control flow around narrow, well-typed `tools.*`, `artifacts.*`, `llm.*`, and `agents.*` steps rather than open-ended multi-turn loops. Mark sequential stage boundaries with `phase(title)`, pass explicit `phase` options on concurrent `llm.*`/`agents.*` calls (never mutate global `phase()` inside `pipeline`/`parallel` callbacks), emit compact milestones with `log(msg)`, and pass clear `intent` lines on nested calls.

## 1. Barrier-free multi-stage `pipeline()` (default for per-item chains)

Use variadic `pipeline(items, stage1, stage2, ..., { concurrency, on_error: "collect" })` so each item flows independently from stage to stage without waiting on slow stragglers. Stage 0 receives `(item, idx)`; stage `k >= 1` receives `(prevResult, originalItem, idx)`.

```js
const targets = ["pkg/auth", "pkg/billing", "pkg/search", "pkg/sync"];
const results = await pipeline(
  targets,
  // Stage 0: test + vet in parallel per package
  async (pkg) => {
    const [t, v] = await Promise.all([
      tools.shell({ command: `go test -count=1 ./${pkg}/...`, timeout_ms: 60000, intent: `Test ${pkg}` }),
      tools.shell({ command: `go vet ./${pkg}/...`, timeout_ms: 30000, intent: `Vet ${pkg}` }),
    ]);
    return { pkg, ok: t.exit_code === 0 && v.exit_code === 0, tail: lines(t.stdout + "\n" + v.stdout).slice(-30).join("\n") };
  },
  // Stage 1: classify only failing packages with zero-tool sub-LM (runs immediately as each pkg finishes Stage 0)
  async (scan, pkg) => {
    if (scan.ok) return { pkg, ok: true, diagnosis: null };
    const diag = await llm.query(`Diagnose root cause for ${pkg}:\n${scan.tail}`, {
      model: "fast",
      phase: "diagnose",
      schema: {
        type: "object",
        properties: { cause: { type: "string" }, file: { type: "string" } },
        required: ["cause", "file"],
        additionalProperties: false,
      },
      intent: `Diagnose ${pkg} failure`,
    });
    return { pkg, ok: false, diagnosis: diag };
  },
  { concurrency: 4, on_error: "collect" }
);
return {
  passed: results.filter((r) => r.ok && r.value.ok).map((r) => r.value.pkg),
  failed: results.filter((r) => !r.ok || !r.value.ok),
};
```

Reserve `parallel()` barriers strictly for when the next stage requires global dedup/merge across all items, early exit on zero hits, or prompts referencing other lanes' results.

## 2. Semantic-key `checkpoint()` for restart- and compaction-resumable workflows

Wrap expensive or multi-phase steps in `await checkpoint(key, fn)`. Checkpoints are keyed by semantic name (not call order), persist via the workspace store across turns, worker respawns, and compaction, and preserve falsy values (`0`, `false`, `null`, `""`).

```js
phase("resumable-release");
// Always run test gates against the current tree; reserve checkpoint() for expensive
// read-only analysis or completed stages keyed by commit SHA / semantic identity.
async function fullShellOutput(res) {
  if (!res.truncated) return res.stdout || res.output || "";
  const ref = res.transcript_ref || res.artifactRef;
  if (!ref) throw new Error("truncated shell output has no transcript_ref or artifactRef");
  const { bytes } = await artifacts.stat(ref);
  let out = "";
  for (let offset = 0; offset < bytes; ) {
    const page = await artifacts.read(ref, { offsetBytes: offset, maxBytes: 262144 });
    if (page.bytesRead === 0) throw new Error(`artifact read stalled at byte ${offset}`);
    const pageText = page.encoding === "base64"
      ? Buffer.from(page.data, "base64").toString("utf8")
      : page.data;
    out += pageText;
    offset = page.offsetBytes + page.bytesRead;
  }
  return out;
}

const testRun = await tools.shell({ command: "go test ./...", timeout_ms: 120000, intent: "Run full test suite" });
if (testRun.exit_code !== 0) {
  return { ok: false, step: "test", exit_code: testRun.exit_code, tail: lines(testRun.stdout).slice(-25) };
}

const headRes = await tools.shell({ command: "git rev-parse --short HEAD", intent: "Read HEAD SHA for checkpoint key" });
if (headRes.exit_code !== 0) {
  return { ok: false, step: "git_head", exit_code: headRes.exit_code, tail: lines(headRes.stdout).slice(-20) };
}
const head = headRes.stdout.trim();
const base = "HEAD~5";
const diffRes = await tools.shell({
  command: `git diff --no-ext-diff ${base}..HEAD`,
  intent: "Read the merged release diff",
});
if (diffRes.exit_code !== 0) {
  return { ok: false, step: "diff", exit_code: diffRes.exit_code, tail: lines(diffRes.stdout).slice(-20) };
}
const diff = await fullShellOutput(diffRes);
const maxBatchChars = 60000;
const batches = [];
// Split the diff text in JS, never by interpolating repository paths into a shell.
let batch = { files: [], text: "" };
for (const section of diff.split(/^(?=diff --git )/m)) {
  if (!section) continue;
  const file = /^diff --git a\/.+ b\/(.+)$/m.exec(section)?.[1] || "(unknown file)";
  for (const part of chunks(section, maxBatchChars, 0)) {
    if (batch.text && batch.text.length + part.length > maxBatchChars) {
      batches.push(batch);
      batch = { files: [], text: "" };
    }
    if (!batch.files.includes(file)) batch.files.push(file);
    batch.text += part;
  }
}
if (batch.text) batches.push(batch);
const audit = await checkpoint(`release:audit:${head}`, async () => {
  const reports = [];
  for (const batch of batches) {
    const res = await agents.run({
      agent_type: "subagent",
      delegation_allowance: 0,
      tools: ["read_file", "grep", "glob", "web_fetch", "run_code"],
      prompt: `Audit exported API changes in this merged diff and return breaking changes.\nFiles: ${batch.files.join(", ")}\n${batch.text}`,
      intent: "Audit exported API compatibility",
      phase: "audit",
    });
    if (res.status !== "completed") {
      throw new Error(`release audit of ${batch.files.join(", ")} ended ${res.status}: ${res.text}`);
    }
    reports.push({ files: batch.files, status: res.status, text: res.text });
  }
  return reports;
});
return { ok: true, checkpoints: checkpoint.keys(), batches: batches.length, audit };
```

## 3. Adversarial verification and judge panels

When reviewing high-stakes findings, run N independent skeptics prompted to refute each candidate (majority kills false positives), or fan out N independent design approaches and have a judge synthesize and score them.

```js
const verdictSchema = {
  type: "object",
  properties: {
    confirmed: { type: "boolean" },
    refutation: { type: "string" },
  },
  required: ["confirmed", "refutation"],
  additionalProperties: false,
};

const verified = await pipeline(
  candidates,
  async (finding) => {
    const votes = await llm.map(
      [
        "Try to prove this finding is a false positive by checking guards and callers.",
        "Try to disprove the failure trigger under realistic inputs.",
        "Verify whether the claimed impact is real or already handled upstream.",
      ],
      (lens, i) => ({
        prompt: `${lens}\n\nFinding:\n${JSON.stringify(finding)}\n\nDiff:\n${diffText}`,
        phase: "adversarial-verify",
        intent: `Adversarial check ${i + 1} for ${finding.id}`,
      }),
      { model: "fast", schema: verdictSchema, concurrency: 3 }
    );
    const confirms = votes.filter((v) => v.confirmed).length;
    return { finding, confirmed: confirms >= 2, confirms, votes };
  },
  { concurrency: 4, on_error: "collect" }
);
return { kept: verified.filter((r) => r.ok && r.value.confirmed).map((r) => r.value.finding) };
```

## 4. Exhaustive loop-until-dry and bounded convergence

Always deduplicate new findings against **all previously seen findings** (both confirmed and rejected) so rejected false positives never cycle forever. Log any deliberate top-N cap explicitly so nothing is silently truncated.

```js
const MAX_WAVES = 4;
const seenIds = new Set(load("audit_seen_ids") || []);
const confirmed = load("audit_confirmed") || [];
const cap = 40;
if (allFiles.length > cap) {
  log(`sampling ${cap} of ${allFiles.length} files (${allFiles.length - cap} omitted)`);
}
const scopedFiles = allFiles.slice(0, cap);

for (let wave = 1; wave <= MAX_WAVES; wave++) {
  const res = await agents.run({
    agent_type: "subagent",
    delegation_allowance: 0,
    tools: ["read_file", "grep", "glob", "web_fetch", "run_code"],
    phase: `hunt-wave-${wave}`,
    prompt: `Find bugs in ${scopedFiles.join(", ")}. Skip already-seen IDs: ${[...seenIds].join(", ")}.`,
    schema: findingsSchema,
    intent: `Hunt wave ${wave} excluding ${seenIds.size} seen findings`,
  });
  if (res.status !== "completed" || !res.structured_valid || !res.data || !Array.isArray(res.data.findings)) {
    return { incomplete: true, wave, status: res.status, structured_valid: res.structured_valid, text: res.text, seen: seenIds.size, confirmed };
  }
  const fresh = res.data.findings.filter((f) => !seenIds.has(f.id));
  if (fresh.length === 0) {
    log(`converged dry on wave ${wave}`);
    break;
  }
  for (const f of fresh) {
    seenIds.add(f.id); // track ALL seen findings, confirmed or rejected
    if (f.severity !== "false_positive") confirmed.push(f);
  }
  store("audit_seen_ids", [...seenIds]);
  store("audit_confirmed", confirmed);
}
return { seen: seenIds.size, confirmed_count: confirmed.length, confirmed };
```

## 5. Implement, validate, and resume with `agents.send`

Separate **controller judgment** (outer LLM: scope, conflict rulings, model tiers) from **bounded per-task execution** inside `run_code`. Keep both implementers and reviewers as strict leaves (`delegation_allowance: 0`), validate structured reports before acting, and resume the warm implementer via `agents.send` when a review returns findings rather than re-explaining context from scratch:

```js
async function fullShellOutput(res) {
  if (!res.truncated) return res.stdout || res.output || "";
  const ref = res.transcript_ref || res.artifactRef;
  if (!ref) throw new Error("truncated shell output has no transcript_ref or artifactRef");
  const { bytes } = await artifacts.stat(ref);
  let out = "";
  for (let offset = 0; offset < bytes; ) {
    const page = await artifacts.read(ref, { offsetBytes: offset, maxBytes: 262144 });
    if (page.bytesRead === 0) throw new Error(`artifact read stalled at byte ${offset}`);
    const pageText = page.encoding === "base64"
      ? Buffer.from(page.data, "base64").toString("utf8")
      : page.data;
    out += pageText;
    offset = page.offsetBytes + page.bytesRead;
  }
  return out;
}

const implSchema = {
  type: "object",
  properties: {
    status: { type: "string", enum: ["DONE", "NEEDS_CONTEXT", "BLOCKED"] },
    summary: { type: "string" },
    test_command: { type: "string" },
  },
  required: ["status", "summary", "test_command"],
  additionalProperties: false,
};

const reviewSchema = {
  type: "object",
  properties: {
    approved: { type: "boolean" },
    findings: { type: "array", items: { type: "string" } },
  },
  required: ["approved", "findings"],
  additionalProperties: false,
};

phase("implement-and-review");
const baseRes = await tools.shell({ command: "git rev-parse HEAD", intent: "Record the pre-implementation revision" });
if (baseRes.exit_code !== 0) {
  return { ok: false, step: "git_base", exit_code: baseRes.exit_code, tail: lines(baseRes.stdout).slice(-20) };
}
const baseRevision = baseRes.stdout.trim();
let impl = await agents.run({
  agent_type: "subagent",
  delegation_allowance: 0,
  phase: "implement",
  schema: implSchema,
  prompt: "Fix timeout handling in pkg/client, run go test ./pkg/client/..., and return a structured report.",
  intent: "Implement pkg/client timeout fix",
});
if (impl.status !== "completed" || !impl.structured_valid || !impl.data || impl.data.status !== "DONE") {
  return { ok: false, step: "implement", status: impl.status, delegate_id: impl.delegate_id, data: impl.data, text: impl.text };
}

for (let round = 1; round <= 2; round++) {
  const diffRes = await tools.shell({
    command: `git add -N -- pkg/client && git diff --no-ext-diff ${baseRevision} -- pkg/client`,
    intent: `Read the current pkg/client diff for review round ${round}`,
  });
  if (diffRes.exit_code !== 0) {
    return { ok: false, step: "diff", round, exit_code: diffRes.exit_code, tail: lines(diffRes.stdout).slice(-20) };
  }
  const change = await fullShellOutput(diffRes);
  const review = await agents.run({
    agent_type: "subagent",
    delegation_allowance: 0,
    tools: ["read_file", "grep", "glob", "web_fetch", "run_code"],
    phase: `review-${round}`,
    schema: reviewSchema,
    prompt: `Review the pkg/client changes for correctness and edge cases.\nDiff:\n${change}\nImplementer report: ${JSON.stringify(impl.data)}`,
    intent: `Review pkg/client fix (round ${round})`,
  });
  if (review.status !== "completed" || !review.structured_valid || !review.data) {
    return { ok: false, step: "review", round, status: review.status, text: review.text };
  }
  if (review.data.approved && review.data.findings.length === 0) {
    return { ok: true, round, delegate_id: impl.delegate_id, report: impl.data };
  }
  if (round === 2) {
    return { ok: false, step: "review_unresolved", round, delegate_id: impl.delegate_id, findings: review.data.findings };
  }
  // Resume the warm implementer in place (retains context without burning a new tree agent-run slot)
  impl = await agents.send(
    impl.delegate_id,
    `Address these review findings and re-run ${impl.data.test_command}:\n${review.data.findings.join("\n")}`,
    { phase: `fix-${round}`, intent: `Resume implementer with round ${round} review findings` }
  );
  if (impl.status !== "completed" || !impl.structured_valid || !impl.data || impl.data.status !== "DONE") {
    return { ok: false, step: "fix", round, status: impl.status, delegate_id: impl.delegate_id, data: impl.data, text: impl.text };
  }
}
```

## 6. Dependency graphs (`scheduleDAG`), verify-then-escalate, and monotone refinement

Use `scheduleDAG(tasks, { deps, run, concurrency, on_error })` when tasks form a dependency graph: cycles and missing dependencies fail upfront with `DAGError` before spending a token, independent tasks run in parallel, and dependent tasks start the instant their prerequisites settle. Put rules, invariants, and budgets in JS and reserve `llm.*`/`agents.*` for judgment:

```js
// Dependency DAG across worktree-isolated subagents: prerequisite lanes commit in their
// own worktrees and return commit SHAs; the integration lane cherry-picks them into its
// fresh worktree before running integration checks against the combined tree.
const dagCommitSchema = {
  type: "object",
  properties: {
    commit: { type: "string" },
    summary: { type: "string" },
  },
  required: ["commit", "summary"],
  additionalProperties: false,
};
const dagOut = await scheduleDAG(
  [
    { id: "auth", deps: [], prompt: "Implement pkg/auth fix and tests, commit in your worktree, and return the commit SHA." },
    { id: "billing", deps: [], prompt: "Implement pkg/billing fix and tests, commit in your worktree, and return the commit SHA." },
    { id: "integrate", deps: ["auth", "billing"], prompt: "Apply the upstream commits into your fresh worktree with git cherry-pick --no-edit (fail immediately on conflict), verify both fixes are present, run integration checks across auth and billing, and return the combined HEAD commit SHA." },
  ],
  {
    concurrency: 3,
    on_error: "collect",
    run: async (task, depResults) => {
      const upstreamCommits = task.deps.map((id) => depResults[id]?.commit).filter(Boolean);
      const depNote = upstreamCommits.length
        ? `\nApply these upstream commits first: git cherry-pick --no-edit ${upstreamCommits.join(" ")}\nUpstream summaries: ${JSON.stringify(depResults)}`
        : "";
      const res = await agents.run({
        agent_type: "subagent",
        isolation: "worktree",
        delegation_allowance: 0,
        phase: `dag-${task.id}`,
        schema: dagCommitSchema,
        prompt: `${task.prompt}${depNote}`,
        intent: `Execute DAG task ${task.id}`,
      });
      if (res.status !== "completed" || !res.structured_valid || !res.data || !res.data.commit.trim()) {
        throw new Error(`task ${task.id} ended ${res.status}: ${res.text}`);
      }
      return { status: res.status, commit: res.data.commit.trim(), summary: res.data.summary, worktree: res.worktree };
    },
  }
);

// Verify-then-escalate: try fast tier first, validate deterministically, escalate only failures
async function extractVerified(text, schema, isValid) {
  try {
    const fast = await llm.query(`Extract structured fields:\n${text}`, { model: "fast", schema, intent: "Fast-tier extraction" });
    if (isValid(fast)) return fast;
  } catch (err) {
    if (isPassThroughError(err)) throw err;
  }
  return llm.query(`Extract structured fields carefully:\n${text}`, { model: "session", schema, intent: "Escalated extraction" });
}

// Monotone best-so-far refine loop (raising maxIters never regresses quality)
async function refineBest(seed, maxIters, stepFn, scoreFn) {
  let cur = seed;
  let best = { state: seed, score: scoreFn(seed) };
  for (let i = 0; i < maxIters; i++) {
    cur = await stepFn(cur, i);
    const sc = scoreFn(cur);
    if (sc > best.score) best = { state: cur, score: sc };
    if (best.score >= 1) break;
  }
  return best;
}
```

For large corpora, keep parallel reduction associative: **summaries are not a monoid** (tree-folding LLM summaries weights later chunks more heavily than earlier ones). Run `llm.map()` to extract structured facts or per-chunk summaries, concatenate deterministically in JS, and run one final synthesis call at the end.

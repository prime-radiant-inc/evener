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
const testRun = await tools.shell({ command: "go test ./...", timeout_ms: 120000, intent: "Run full test suite" });
if (testRun.exit_code !== 0) {
  return { ok: false, step: "test", exit_code: testRun.exit_code, tail: lines(testRun.stdout).slice(-25) };
}

const headRes = await tools.shell({ command: "git rev-parse --short HEAD", intent: "Read HEAD SHA for checkpoint key" });
if (headRes.exit_code !== 0) {
  return { ok: false, step: "git_head", exit_code: headRes.exit_code, tail: lines(headRes.stdout).slice(-20) };
}
const head = headRes.stdout.trim();
const audit = await checkpoint(`release:audit:${head}`, async () => {
  const res = await agents.run({
    agent_type: "explorer",
    delegation_allowance: 0,
    prompt: "Audit exported API changes against HEAD~5 and return breaking changes.",
    intent: "Audit exported API compatibility",
    phase: "audit",
  });
  if (res.status !== "completed") {
    throw new Error(`release audit ended ${res.status}: ${res.text}`);
  }
  return { status: res.status, text: res.text };
});
return { ok: true, checkpoints: checkpoint.keys(), audit };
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

## 4. Exhaustive loop-until-dry and budget-guarded convergence

Always deduplicate new findings against **all previously seen findings** (both confirmed and rejected) so rejected false positives never cycle forever. Guard every loop on `await workspace.budget()` and log any deliberate top-N cap explicitly so nothing is silently truncated.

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
  const b = await workspace.budget();
  if (b.tokens_remaining < 80000 || b.agent_runs_remaining < 2) {
    log(`stopping before wave ${wave}: low budget`);
    break;
  }
  const res = await agents.run({
    agent_type: "explorer",
    delegation_allowance: 0,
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

## 5. Subagent-Driven Development (SDD) orchestration in `run_code`

Separate **controller judgment** (outer LLM: preflight conflict table, rulings, model tiers, breaker adjudication) from **deterministic per-task execution** (`run_code`: brief generation, leaf implementer dispatch, review package creation, task review, warm fix rounds 1-3 via `agents.send`, escalated fresh implementers on rounds 4-5, and ledger updates).

- Pass file paths (`task-N-brief.md`, `task-N-report.md`, `review-package.md`) instead of pasting diffs into JS strings or outer chat history.
- Always set `delegation_allowance: 0` on both implementers and reviewers so workers cannot spawn helpers or duplicate reviewers.
- Return immediately to the outer LLM on `NEEDS_CONTEXT`, `BLOCKED`, `plan_mandated` conflicts, or the round-5 breaker cap so the controller makes and records explicit rulings.

```js
const implSchema = {
  type: "object",
  properties: {
    status: { type: "string", enum: ["DONE", "DONE_WITH_CONCERNS", "NEEDS_CONTEXT", "BLOCKED"] },
    commits: { type: "array", items: { type: "string" } },
    test_command: { type: "string" },
    test_summary: { type: "string" },
    concerns: { type: "array", items: { type: "string" } },
  },
  required: ["status", "commits", "test_command", "test_summary", "concerns"],
  additionalProperties: false,
};

const reviewSchema = {
  type: "object",
  properties: {
    spec_pass: { type: "boolean" },
    approved: { type: "boolean" },
    findings: {
      type: "array",
      items: {
        type: "object",
        properties: {
          id: { type: "string" },
          severity: { type: "string", enum: ["Critical", "Important", "Minor"] },
          plan_mandated: { type: "boolean" },
          summary: { type: "string" },
          file_line: { type: "string" },
        },
        required: ["id", "severity", "plan_mandated", "summary", "file_line"],
        additionalProperties: false,
      },
    },
    cannot_verify: { type: "array", items: { type: "string" } },
  },
  required: ["spec_pass", "approved", "findings", "cannot_verify"],
  additionalProperties: false,
};

async function runSDDTask(cfg, task) {
  const planId = cfg.planId || cfg.planFile;
  if (!planId) return { interrupt: "missing_plan_id", task: task.num };
  const doneKey = `sdd:${planId}:task:${task.num}:done`;
  if (checkpoint.has(doneKey)) {
    return checkpoint(doneKey, () => null);
  }

  const baseRes = await tools.shell({ command: "git rev-parse HEAD", intent: `Record BASE for task ${task.num}` });
  if (baseRes.exit_code !== 0) return { interrupt: "git_failed", task: task.num, tail: lines(baseRes.stdout).slice(-20) };
  const baseSHA = baseRes.stdout.trim();
  const briefRes = await tools.shell({
    command: `bash ${cfg.sddScripts}/task-brief ${cfg.planFile} ${task.num}`,
    intent: `Extract task ${task.num} brief`,
  });
  if (briefRes.exit_code !== 0) return { interrupt: "brief_failed", task: task.num, tail: lines(briefRes.stdout).slice(-20) };
  const briefPath = briefRes.stdout.trim();
  const reportPath = briefPath.replace(/-brief\.md$/, "-report.md");

  // 1. Dispatch fresh leaf implementer (delegation_allowance: 0 blocks worker-spawned reviewers)
  const impl = await agents.run({
    agent_type: "subagent",
    model: task.model,
    reasoning_effort: task.effort || "high",
    delegation_allowance: 0,
    phase: `task-${task.num}-implement`,
    schema: implSchema,
    prompt: `${task.contextLine}\nRead ${briefPath} first — it is your requirements with exact values.\nWrite full report to ${reportPath}. Never dispatch subagents or reviewers.`,
    intent: `Implement task ${task.num}: ${task.title}`,
  });
  if (impl.status !== "completed" || !impl.structured_valid || !impl.data) {
    return { interrupt: "implementer_invalid_report", task: task.num, status: impl.status, delegate_id: impl.delegate_id, reportPath, text: impl.text };
  }
  const implReport = impl.data;
  if (implReport.status !== "DONE") {
    return { interrupt: "implementer_status", task: task.num, status: implReport.status, delegate_id: impl.delegate_id, reportPath, implReport };
  }

  // 2. Generate diff package and run task-scoped review
  let reviewBase = baseSHA;
  const headRes = await tools.shell({ command: "git rev-parse HEAD", intent: `Read HEAD after task ${task.num}` });
  if (headRes.exit_code !== 0) return { interrupt: "git_failed", task: task.num, tail: lines(headRes.stdout).slice(-20) };
  let headSHA = headRes.stdout.trim();
  const pkgRes = await tools.shell({
    command: `bash ${cfg.sddScripts}/review-package ${cfg.planFile} ${reviewBase} ${headSHA}`,
    intent: `Build review package for task ${task.num}`,
  });
  if (pkgRes.exit_code !== 0) return { interrupt: "review_package_failed", task: task.num, tail: lines(pkgRes.stdout).slice(-20) };
  const pkgPath = pkgRes.stdout.trim();

  const rev = await agents.run({
    agent_type: "explorer",
    model: task.reviewModel,
    delegation_allowance: 0,
    tools: ["read_file", "grep", "glob", "list_dir"],
    phase: `task-${task.num}-review`,
    schema: reviewSchema,
    prompt: `Review task ${task.num} for spec compliance and task quality.\nBrief: ${briefPath}\nReport: ${reportPath}\nDiff package: ${pkgPath}\nGlobal constraints:\n${cfg.globalConstraints}`,
    intent: `Review task ${task.num} spec and quality`,
  });
  if (rev.status !== "completed" || !rev.structured_valid || !rev.data) {
    return { interrupt: "reviewer_failed", task: task.num, status: rev.status, structured_valid: rev.structured_valid, text: rev.text };
  }
  let verdict = rev.data;
  const blocking = (v) => !v.spec_pass || !v.approved || v.findings.some((f) => f.severity === "Critical" || f.severity === "Important");

  // 3. Fix loop: Rounds 1-3 resume warm implementer via agents.send; Rounds 4-5 escalate fresh implementer
  for (let round = 1; round <= 5 && blocking(verdict); round++) {
    const planConflicts = verdict.findings.filter((f) => f.plan_mandated);
    if (planConflicts.length > 0 || verdict.cannot_verify.length > 0) {
      return { interrupt: "needs_controller_ruling", task: task.num, round, planConflicts, cannot_verify: verdict.cannot_verify, verdict };
    }
    const openBlocking = verdict.findings.filter((f) => f.severity === "Critical" || f.severity === "Important");
    const fixPrompt = `Fix round ${round}/5. Open findings (verbatim):\n${JSON.stringify(openBlocking, null, 2)}\nRe-run covering tests, append fix report (tests, command, output) to ${reportPath}, and commit.`;
    let fixRes;
    if (round <= 3) {
      fixRes = await agents.send(impl.delegate_id, fixPrompt, { phase: `task-${task.num}-fix-${round}`, intent: `Fix task ${task.num} round ${round} (warm)` });
    } else {
      fixRes = await agents.run({
        agent_type: "subagent",
        model: task.escalatedModel,
        delegation_allowance: 0,
        phase: `task-${task.num}-fix-${round}`,
        schema: implSchema,
        prompt: `A prior implementer attempted this task ${round - 1} times; you own it now. Read ${briefPath} and ${reportPath} for what was tried.\n${fixPrompt}`,
        intent: `Fix task ${task.num} round ${round} (escalated)`,
      });
    }
    if (fixRes.status !== "completed" || !fixRes.structured_valid || !fixRes.data) {
      return { interrupt: "fix_implementer_invalid_report", task: task.num, round, status: fixRes.status, delegate_id: fixRes.delegate_id || impl.delegate_id, reportPath, text: fixRes.text };
    }
    if (fixRes.data.status !== "DONE") {
      return { interrupt: "fix_implementer_status", task: task.num, round, status: fixRes.data.status, delegate_id: fixRes.delegate_id || impl.delegate_id, reportPath, implReport: fixRes.data };
    }
    reviewBase = headSHA;
    const fixHeadRes = await tools.shell({ command: "git rev-parse HEAD", intent: `Read HEAD after fix round ${round}` });
    if (fixHeadRes.exit_code !== 0) return { interrupt: "git_failed", task: task.num, round, tail: lines(fixHeadRes.stdout).slice(-20) };
    headSHA = fixHeadRes.stdout.trim();
    const fixPkgRes = await tools.shell({
      command: `bash ${cfg.sddScripts}/review-package ${cfg.planFile} ${reviewBase} ${headSHA}`,
      intent: `Build fix-round ${round} review package`,
    });
    if (fixPkgRes.exit_code !== 0) return { interrupt: "review_package_failed", task: task.num, round, tail: lines(fixPkgRes.stdout).slice(-20) };
    const fixPkg = fixPkgRes.stdout.trim();
    const reRev = await agents.run({
      agent_type: "explorer",
      model: task.reviewModel,
      delegation_allowance: 0,
      tools: ["read_file", "grep", "glob", "list_dir"],
      phase: `task-${task.num}-rereview-${round}`,
      schema: reviewSchema,
      prompt: `Scoped re-review round ${round}/5. Verify only these open findings and any new breakage in ${fixPkg}:\n${JSON.stringify(openBlocking, null, 2)}\nBrief: ${briefPath}\nReport: ${reportPath}`,
      intent: `Scoped re-review task ${task.num} round ${round}`,
    });
    if (reRev.status !== "completed" || !reRev.structured_valid || !reRev.data) {
      return { interrupt: "reviewer_failed", task: task.num, round, status: reRev.status, structured_valid: reRev.structured_valid, text: reRev.text };
    }
    verdict = reRev.data;
    if (round === 5 && blocking(verdict)) {
      return { interrupt: "breaker_cap_reached", task: task.num, commits: `${baseSHA.slice(0, 7)}..${headSHA.slice(0, 7)}`, open: verdict.findings };
    }
  }

  const record = { ok: true, task: task.num, commits: `${baseSHA.slice(0, 7)}..${headSHA.slice(0, 7)}`, deferred_minors: verdict.findings.filter((f) => f.severity === "Minor") };
  await checkpoint(doneKey, () => record);
  return record;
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

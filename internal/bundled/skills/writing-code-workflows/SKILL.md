---
name: writing-code-workflows
description: Use when designing multi-step programmatic workflows, barrier-free multi-stage pipelines, adversarial verification, exhaustive loops, or subagent-driven development orchestration inside run_code.
user-invocable: false
---
# Writing Code Workflows in `run_code`

Orchestrate multi-step work in deterministic ES2020 JavaScript inside `run_code`, combining direct `tools.*`/`artifacts.*`, zero-tool `llm.query`/`llm.map`, and resumable stateful `agents.run`/`agents.spawn`/`agents.send`.

## Choosing a workflow pattern

| Pattern | When to pick it | Primary primitives |
| --- | --- | --- |
| **Barrier-free multi-stage `pipeline()` (default)** | Processing N items through 2+ stages (discover -> analyze -> transform -> verify) where fast items should never wait on slow items | `pipeline(items, s1, s2, ..., { concurrency, on_error: "collect" })` |
| **Explicit `parallel()` barrier** | Justified only when the next stage needs global dedup/merge across all results, early exit on zero hits, or prompts referencing other lanes' findings | `parallel([...])`, `Promise.allSettled([...])` |
| **Prompt chaining + programmatic gates** | Sequential stages where JS validates invariants or routes via closed-enum JSON schemas between steps | `llm.query(..., { schema })`, JS checks, `phase()` |
| **Adversarial verify / Judge panel** | Filtering false positives (N skeptics prompted to refute; majority kills) or choosing among N independent designs via a judge | `llm.map(..., { schema })` or `parallel()` + `agents.run()` |
| **Exhaustive loop-until-dry** | Repeatedly hunting defects or iterating until convergence | `for`/`while`, `seen` set, `tools.shell` |
| **Resumable multi-phase / checkpointed workflow** | Long pipelines needing restart/compaction resilience or human review between phases | `await checkpoint(key, fn)`, `store()`/`load()`, single-phase cells across turns |
| **Dependency-graph `scheduleDAG()`** | Multi-task plans where tasks have prerequisite dependencies (`deps`) and should launch maximally as soon as their prerequisites complete | `scheduleDAG(tasks, { deps, run, concurrency, on_error })` |
| **Verify-then-escalate** | Extracting or classifying cheaply on `fast` with a deterministic JS invariant check, escalating to a stronger model only on failure | `llm.query(..., { model: "fast", schema })` + JS check + fallback |
| **Monotone best-so-far refine loop** | Iterative critique/revision where noisy revisions can regress quality; track `best` by score so more iterations never worsen output | bounded `for` loop + score comparator |
| **Subagent-Driven Development (SDD) orchestrator** | Executing a multi-task implementation plan with per-task review, warm fix rounds 1-3, escalated fresh fix rounds 4-5, and whole-branch final review | `agents.run({ delegation_allowance: 0, schema })`, `agents.send()`, `scheduleDAG()`, `checkpoint()`, `tools.shell` |

## Discipline for reliable workflows

- **Prefer `pipeline()` over unnecessary barriers:** `parallel` -> transform -> `parallel` wastes wall-clock waiting for the slowest straggler; chain the stages in one `pipeline(items, stage1, stage2, ...)` so each item flows end-to-end independently.
- **Never mutate global `phase()` inside concurrent callbacks:** global `phase("name")` races across concurrent lanes; pass `phase: "stage-name"` explicitly inside each `llm.*` and `agents.*` options object, and pass clear verb-first `intent` lines everywhere.
- **Checkpoint by semantic key, not call order:** wrap expensive stages or per-task units in `await checkpoint("task:3:review", async () => ...)` so editing earlier code or adding `log()` lines never invalidates completed checkpoints across turns, restarts, or compaction.
- **Dedup exhaustive loops against ALL seen items:** in a loop-until-dry review/hunt workflow, track every candidate ever seen (both confirmed and rejected) in a `seen` set; deduping only against confirmed findings causes rejected false positives to recur forever.
- **Never cap silently:** whenever slicing or sampling (`items.slice(0, N)`), emit `log(...)` stating exact dropped counts so downstream synthesis never treats a sample as exhaustive coverage.
- **Bound every loop and fan-out:** bound iterations (`MAX_ITERS`), exit immediately on zero failures, and stop early on identical repeated failures.
- **Enforce least privilege and leaf discipline:** pass `agent_type: "subagent"` with the shell-less write-free `tools` list `["read_file", "grep", "glob", "web_fetch", "run_code"]` and `delegation_allowance: 0` for read-only analytical audits (the `explorer` role is a low-effort scout that does not analyze; a write-free `tools` list activates the read-only floor when an OS sandbox backend is available and degrades to file-tool write blocking otherwise). Include `shell` only when a confirmed enforcing read-only OS sandbox is active; on a host without one, omit it and pass the merged `git diff <base>..HEAD` in the auditor prompt. Set `delegation_allowance: 0` on leaf implementers and reviewers so workers cannot spawn duplicate reviewers, and require `isolation: "worktree"` for every concurrent writer in a git repo.
- **Resume warm workers before replacing them:** use `await agents.send(res.delegate_id, msg, { intent, phase })` for SDD fix rounds 1 to 3 (retaining full worker context), and escalate to a fresh `agents.run({ model: higherTier, delegation_allowance: 0, ... })` on rounds 4 to 5.
- **Consume inline agent results directly:** `agents.run`, `agents.spawn().wait()`, and `agents.send` are cell-owned calls that are already settled when `run_code` returns (unfinished `spawn()` handles are torn down at cell exit), so read the returned result or resume later with `agents.send` instead of yielding the turn for a background completion wake that will never arrive. The `run_code` cell timer pauses during `agents.run`, `h.wait()`, and `agents.send`, so set `timeout_ms` on the delegate operation itself: in `agents.run`/`agents.spawn` opts (the spawn timeout also bounds `h.wait()`), and in `agents.send` opts.
- **Put the rules in code and the judgment in the model:** keep state transitions, retries, iteration bounds, review-round bounds, and invariant checks in deterministic JS while reserving `llm.*` and `agents.*` strictly for open-ended judgment.
- **Summaries are not a monoid:** never tree-fold LLM summaries hierarchically (earlier chunks get down-weighted). Run parallel `llm.map()` extraction/summaries, join results deterministically in JS, and run one final synthesis call.
- **Never swallow pass-through errors:** `cancelled`, `policy`, `approval`, and `LimitError` (`isPassThroughError(err)`) must abort loops and retries immediately (`pipeline`, `llm.map`, and `scheduleDAG` rethrow them automatically even under `on_error: "collect"`).
- **Split human-review checkpoints across turns:** there is no interactive approval pause inside a cell; end the cell with a compact structured summary and checkpointed state so the outer turn and human partner can review before launching the next phase.

## Contract-first sharding

- **Keep contracts boundary-only:** recon existing public constructors, signatures, call sites, tests, and cross-shard data shapes first, and record the starting base SHA (`git rev-parse HEAD`) before editing. Write and commit a contract containing only verified existing interfaces, ownership, data shapes, invariants, and test commands; worktrees fork committed HEAD, so uncommitted root files are invisible to shards.
- **Forward the real task text:** include the relevant verbatim requirements from the user's task in every shard prompt alongside the contract commit and owned paths. Do not substitute root-authored pseudocode for the original requirements; require each shard to verify its owned files against both the contract and the original prompt, and to run existing tests for those paths plus required tests.
- **Audit the merged diff against the task:** only after integrating multi-shard work and passing tests, run one fresh read-only analytical audit with `agents.run({ agent_type: "subagent", delegation_allowance: 0, tools: ["read_file", "grep", "glob", "web_fetch", "run_code"], prompt: "..." })` carrying the verbatim task requirements and the merged `git diff <base>..HEAD` text. Include `shell` in the tools list only when a confirmed enforcing read-only OS sandbox is active; otherwise omit it and paste the diff into the prompt. The `explorer` role is a low-effort scout and must not be used for this audit. Never pass the author's rationale, retention rules, or expected formulas as acceptance criteria. Have it analyze every requirement, external rule, edge case, default, literal string, event ordering, and public signature in the actual merged diff; fix gaps and rerun the full suite. Do not run this audit for single-agent/single-repo work.
- **Verify through public modules:** root integration tests must instantiate real public modules; never edit a test expectation to match the implementation.

For complete runnable JS patterns (including multi-stage `pipeline`, adversarial verify, loop-until-dry, and implement-review-resume with `agents.send`), load `use_skill(skill_name="using-code-mode", doc="references/workflows.md")` and `use_skill(skill_name="using-code-mode", doc="references/api-reference.md")`.

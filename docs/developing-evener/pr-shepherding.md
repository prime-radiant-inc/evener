# Shepherding a PR through RoboRev and the merge queue

This runbook covers pre-PR preparation, review rounds, RoboRev triage, merge-queue handling, parallel PR sequencing, and post-squash follow-up branching. For frontend formatting and gate rules before pushing, see [frontend-gates.md](frontend-gates.md).

## Pre-PR quality and skills

- Run `/simplify-code` before submitting a PR to improve code quality (or the dedicated simplification review pass below when `/simplify-code` is absent on the host).
- Use `/shepherd-pr` while shepherding a PR whenever the skill is installed.
- Run `par` on the finished change before opening the PR (fix verified Critical/Important findings and re-run up to 2 rounds on code, or 3 rounds on specs, until clean; escalate if still un-converged at the cap). Once the PR is open, RoboRev is the review; skip extra reviewer fan-out on subsequent rounds. Small debugging/logging-only patches may skip multi-round `par` ceremony.
- **Missing local review tools on any host or harness:** When local `par` CLI, `/simplify-code`, or `roborev` CLI is absent on a host or harness, run this approved substitute stack automatically without asking per PR: (1) inline two-subagent competing adversarial review (5 points for the most legitimate significant findings; false findings or inflated severity disqualify) in place of `par` CLI, (2) a dedicated simplification review pass in place of `/simplify-code`, and (3) GitHub CI RoboRev combined comments and checks in place of local `roborev` CLI. Required GitHub CI and RoboRev PR gates stay unchanged.
- Run `make` targets from the repository root. When touching web or AppWire TypeScript files, run Biome autofix from `cmd/evener-hub/frontend` across every touched file before running `make test-web` (see [frontend-gates.md](frontend-gates.md#running-biome-safely)).

## One push, one CI run, one review, one wait

Batch the whole round's edits under the triage and proportion rules below, push once, and wait once with the `shepherd-pr` settle detector. The detector exits once the PR head stops moving, all checks settle, and RoboRev's combined review names your exact head SHA.

Run the settle detector as its own background job. Avoid trailing `&` inside a shell job, which orphans the process when the parent command exits.

## Dropped CI runs

GitHub occasionally drops `pull_request` events, leaving a push with zero CI runs. After a push expected to trigger a workflow, run:

```sh
scripts/ops/pr-ci-watchdog.sh --pr <N>
```

The watchdog verifies that an expected run appeared on the pushed head and dispatches the workflow itself if GitHub dropped the event, without double-dispatching when GitHub delivered it. Its default workflow (`ios-swift.yml`) fires only on native-path pushes; pass `--workflow <file>` for other dispatchable workflows, such as `--workflow ci.yml` for a push whose CI run never appeared.

## Reading every RoboRev surface

`roborev_check=SUCCESS` confirms that the review ran; it does not mean the review is clean. Every round, inspect every available review surface:

1. **Combined review comment on the PR:** read the full comment body for findings. RoboRev edits its combined review comment in place, reusing the same comment ID across heads. Any custom watcher must deduplicate on the comment body and reviewed head SHA, never on comment ID or a coarse CI-state string.
2. **Per-commit reviews in the checkout (when local `roborev` CLI is installed):** run `roborev list --open` to catch findings attached to individual commits. Close a per-commit review only after its findings are genuinely resolved. Never blanket-close reviews, and leave other lanes' reviews untouched. On hosts where the local `roborev` CLI is absent, verify the exact-head combined review comment and GitHub RoboRev check on the PR instead.

## Triaging findings by evidence

Triage every finding from evidence rather than reflex:

- **Valid findings:** fix at the root red-test-first. Extend the nearest existing test or table with the reviewer's scenario, watch it fail, fix the cause, and watch it pass. Add a new test function only when no existing test reaches that code path.
- **Evidence comment:** post one PR comment per round covering every finding, showing both failing and passing runs and stating whether an existing test was extended or a new test function was added.
- **Wrong findings:** refute them directly using the code's own construction or the pinned toolchain. For example, verify any claimed TypeScript failure against `make test-web` under the repository's pinned `tsc` version before changing code.
- **Conflicting reviewers:** check whether each reviewer is right about a distinct scenario and pin both scenarios with tests.

## Proportion, size estimates, and filing unfixed findings

Keep review fixes proportional to the change and avoid designing for speculative future cases nobody reported:

- **Blocking findings (medium or above):** every valid finding at medium severity or higher blocks merge until fixed. Refute wrong findings with evidence. In rounds 1-4, batch all verified, reproduced real blocking fixes within agreed scope into one push automatically without pausing to ask whether to fix or defer.
- **Non-blocking findings (drop by default):** fix a non-blocking finding in the PR only when it invalidates the change's own behavior, even when the fix looks small and local. Drop cosmetic, speculative, and un-reproduced findings by default instead of turning them into backlog noise; file an unfixed non-blocking finding only when it meets all three criteria below.
- **Size estimates and spiraling tripwire:** line counts are estimates unless Jesse explicitly sets a hard numeric cap. Proceed without asking when verified in-scope correctness or clarity fixes exceed an estimate, and never compress code to fit an estimate. Stop and escalate to Jesse when an explicit hard cap is reached, scope expands beyond the agreed problem, or the PR spirals (net-new production diff exceeds `2x` the original estimate AND `>500` net-new production lines, net-new test-to-production ratio exceeds `2:1` on `>400` net-new production lines, or RoboRev flags `"Spiraling"`). When computing the `>2:1` test-to-production ratio, exclude verified moved or split existing tests (confirmed via `git diff -M` for whole-file moves, or `git diff -C` / matched deleted-and-added lines for split files) so only net-new test lines count against net-new production lines; all independent stop conditions (explicit hard cap, scope expansion, `>2x` estimate and `>500` net-new production lines, and RoboRev `"Spiraling"`) still apply.
- **New machinery:** a finding whose fix requires new machinery or changes the agreed user-facing behavior is a scope decision for Jesse at any severity, never an automatic review-round addition (corrections that restore the agreed behavior remain eligible for automatic triage in rounds 1-4).
- **Round-five stop check:** if review reaches round five or later with `CHANGES_REQUESTED` or open medium-or-above findings still unresolved, re-verify the root diagnosis against current `main` and bring the scope to Jesse. A growing round count on a large diff signals a design issue rather than polish. If round five or later returns `APPROVED` with zero open medium-or-above findings and all queue-edge gates below pass, follow ordinary auto-enqueue.

### When an unfixed finding earns a GitHub issue

This bar applies to every review source: `par`, `/simplify-code`, reuse,
efficiency, and altitude passes, and RoboRev, not only post-PR RoboRev rounds.
File an issue for an unfixed non-blocking finding **only** when all three hold:

1. **Concrete consequence:** the finding names a user-visible defect, data or work loss, crash/hang, broken contract, or real operational cost verified against current code.
2. **Reachable trigger:** you can point to a realistic path that hits it (not an un-reproduced theoretical race or a multi-step sequence with no user harm). If a reviewer claims a crash window or subtle bug without a reproducer, verify with a minimal probe or drop it.
3. **Outside over-engineering excess families:** do **not** file issues for:
   - cosmetic, style, naming, comment, or style-only cleanup nits with no measured operational cost;
   - speculative abstractions for future callers or hypothetical next variants (unifying two or three small switches, policy bags over a tiny closed union, meta-frameworks for "the next kind");
   - widening production wire, trace, or config schemas solely to shield a test script or pamper a rare edge case;
   - tests of test harnesses, unobserved theoretical guard windows, or extra machinery around one-time legacy migration paths;
   - unprofiled micro-optimizations (extra syscalls or a few bytes on a cold path with no measured bottleneck) or wording polish on rare error templates; stateful caches and custom decoders need a live profile sample, not just synthetic operation counts;
   - refuted findings (post the refutation comment on the PR and file nothing).

Before opening any issue, search open GitHub issues by symbol, file, and mechanism; if one already tracks the same mechanism, comment there instead of opening a duplicate. When an issue is warranted, include five details: location, reachable trigger, concrete impact, why it was left out of the PR (naming the simplest alternative if a fix would add machinery), and a link to the PR. Never open a public GitHub issue for a defect in code not yet merged to `main`; record deferred non-security branch findings in the PR body and file post-merge only if still live on `main`. Because this repository is public, never file details of an exploitable security issue publicly; raise security problems directly with the developer, including while a fix is pending.

## Merging through the merge queue

- **Symmetric Draft hold contract:** open ordinary unheld PRs **Ready for Review** so CI and RoboRev run immediately. Open or keep every held PR (explicit merge hold, or a prompt/tool-schema/skill edit awaiting live-model behavioral evals) as a **GitHub Draft PR** (`gh pr create --draft` or `gh pr ready --undo`). Never rely on prose in the PR description alone to hold a merge.
- **Pre-enqueue body and label check:** before calling `scripts/ops/merge-enqueue.sh`, inspect the PR's Draft state, labels, and body for any hold prose (for example `"HOLD MERGE"`, `"do not merge"`, `"no merge yet"`, `"stop after review"`, `"review first"`, or `"awaiting evals"`). If a Ready PR carries hold text, stop immediately instead of enqueueing, convert it to Draft (`gh pr ready --undo`), and alert Jesse.
- **Releasing a hold:** clear hold markers as each hold is resolved, keeping the PR in Draft while any hold (an explicit merge hold or pending live-model behavioral eval approval) remains active. Only after every applicable hold is lifted, mark the PR Ready for Review (`gh pr ready <N>`) and recheck every queue-edge gate below before enqueueing. Lifting holds does not authorize `--admin` override or merge-queue jumping; those still require separate explicit approval.

`main` requires one approving review, supplied by the `roborev-primeradiant` app a few minutes after its combined review names the PR head (approving when nothing is medium or above, and requesting changes otherwise). Pushing a new commit dismisses approval until RoboRev reviews the new head.

Once Jesse has approved the task with no merge hold, the PR is Ready for Review with zero hold text in its body or labels, every required CI check is green on HEAD, `gh pr view <N> --json reviewDecision` reports `APPROVED` (0 open medium-or-above findings), and merge state is `CLEAN`, enqueue the PR automatically without stopping at the queue edge:

```sh
scripts/ops/merge-enqueue.sh --pr <N> --wait 570
```

**Stop at the queue edge and ask Jesse before enqueueing when ANY of these gates applies (keep or convert the PR to Draft whenever merge is held or awaiting evals):**
- The PR modifies LLM system prompts, tool definitions/schemas, or bundled skills without approved live-model behavioral evals.
- Merging requires `--admin`, force-merge, ruleset bypass, or queue-jumping.
- Merging triggers or includes an intentional release (tagged release, TestFlight build, or release promotion) or a live hub deployment; routine `main` snapshot artifact publication (`.github/workflows/binaries.yml`) is allowed under ordinary auto-enqueue.
- Jesse explicitly held merge (`"no merge yet"`, `"stop after review"`, `"review first"`), or the PR is Draft or carries hold text in its body or labels.

Repeat the command while it prints `MERGEQ timeout`.

- Never use `gh pr merge --squash` for ordinary merges; it falls back to auto-merge, which this repository disallows.
- Avoid merging `origin/main` into the PR branch merely to catch up. The merge queue tests your PR on top of `main` and any PRs ahead of it.
- Pushing to a queued PR removes it from the queue.

## Handling merge-queue drops

If a fresh queue removal says `merged` while the PR still appears open, the waiter checks the PR once more. It reports `MERGEQ merged` only when the PR confirms the merge. If confirmation fails, `MERGEQ lookup failed` (exit 2) means to check the PR state before acting.

When a PR leaves the queue unmerged, `MERGEQ dropped` prints the removal reason and the PR's merge-group run:

- **`failed_checks`:** inspect the named merge-group run. Another candidate in the group or a transient lane may have caused the failure; re-enqueue when the failing lanes are unrelated to your change or transient.
- **`checks_timed_out`:** confirm that the named merge-group run completed green, then re-enqueue the same head.
- **Cancelled merge group:** a cancelled group posts no failure comment. Inspect the merge-group run before acting on any other removal reason.

### Repeated drops on an ambient base flake

When every lane on the PR head is green, the failing check lies outside your diff, and `main`'s own latest run fails the same row, the queue is retesting a flake already present on `main`:

1. Post the comparison linking the green PR run and failing `main` run on the PR.
2. Keep re-enqueueing the victim PR (intermittent flakes often clear on retry).
3. If the identical ambient flake drops the PR twice, spin up a parallel subagent worktree lane immediately to five-whys root-cause and fix the flake (no timeout/sleep bandaids or retry-masking).
4. Ask Jesse before jumping the flake-fix PR to the front of the queue or using `--admin` squash-merge. Admin override is a last resort requiring Jesse's explicit approval, never an automatic default:

```sh
gh pr merge <N> --repo prime-radiant-inc/evener --squash --admin --match-head-commit <head>
```

Never use admin override for a red check on the PR head, a stale review, or a failure your diff can reach.

## Admin merge for conclusively refuted findings

Post evidence-backed rebuttals directly on the PR so RoboRev can re-evaluate them on the next pass. If RoboRev still holds requested changes solely on conclusively refuted medium-or-above findings while every required CI check is green, ask Jesse for explicit `--admin` override approval before landing:

1. Merge `origin/main` if the branch is behind.
2. Wait for every CI check to finish green on that head.
3. Once Jesse explicitly approves `--admin` override and zero merge holds remain active, clear any resolved hold markers, mark the PR Ready for Review (`gh pr ready <N>`) if it is Draft, and merge with admin override (keep the PR in Draft and stop if any hold remains active):

```sh
gh pr merge <N> --repo prime-radiant-inc/evener --squash --admin
```

## Sequencing parallel and sibling PRs

Open and shepherd each slice against `origin/main` as soon as the symbols and behavior it depends on exist on `main`:

- **Overlapping files:** Hold a PR only when it depends on unmerged code. When two open PRs edit disjoint hunks in the same file, let the merge queue test and land both untouched; merge `origin/main` into the second open PR only if the first PR's landing produces an actual merge conflict or merge-ref failure (avoid rebasing or force-pushing an already-pushed PR without permission).
- **Local preparation before waiting:** When a slice depends on an unmerged PR to land, build, test, and run `/simplify-code` and `par` (or the missing-tool substitutes under [Pre-PR quality and skills](#pre-pr-quality-and-skills) when local tools are absent) on the stacked branch locally in an isolated worktree before yielding on a watch. Once the upstream PR squash-merges, run `git fetch origin main --no-tags` so local `origin/main` includes the squash commit, then replay only the unpushed stacked commits with `git rebase --onto origin/main <old-tip> <branch>` (see below) before pushing and opening the PR.

## Branching follow-ups after a squash merge

After a squash merge, the feature branch's commits still exist locally and on `origin`, with no ancestry link to `main`'s squash commit. Always branch follow-up work from `origin/main`, never from the merged branch's tip (which re-opens already-landed changes and conflicts with the squash commit).

If a follow-up branch was already cut from the old tip, repair it with:

```sh
git fetch origin main --no-tags
git rebase --onto origin/main <old-tip> <branch>
git diff --stat origin/main...HEAD
```

Confirm from `git diff --stat origin/main...HEAD` that only the new work appears.

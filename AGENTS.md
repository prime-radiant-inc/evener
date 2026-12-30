# Agent Instructions

## Worktree preference

Always create an isolated worktree for feature, bug-fix, and PR work; you have permission. Keep unrelated changes from the current checkout out of the worktree and PR.

`git stash list` is shared repo-wide across every worktree and the main checkout. Inspect `git stash list` before creating or popping a stash, and prefer file-scoped `git restore` for mutation checks inside worktrees. For `manage_worktree` and delegate worktree isolation, read [docs/developing-evener/worktrees.md](docs/developing-evener/worktrees.md).

## Supported platforms

Evener ships for Linux and Darwin only (`.goreleaser.yml`). Skip Windows-only work, findings, coverage, and checks, and treat existing Windows compile checks purely as build-tag cross-vet coverage. `GOOS=windows` remains a compile target only for build-tag cross-vet; see [docs/developing-evener/conventions/go-workspace.md](docs/developing-evener/conventions/go-workspace.md).

## Product behavior and evergreen documentation

Before changing product behavior, read [the product guide](docs/product/README.md) and the relevant row in [the subsystem map](docs/product/subsystems.md). Prefer automatic recovery, preservation of user work, and continued use of healthy parts; banners and repair buttons explain state and never substitute for recovery. Justify every restriction by the user intent it serves, the work it prevents, and who restores operation when the condition clears, rather than treating "fail closed" or "fully locked down" as a default goal. Honor user-chosen boundaries, reconcile uncertain outcomes without losing or duplicating work, and discuss consequential choices individually (keeping unresolved proposals, agreed outcomes, and deferrals distinct in [the friction punchlist](docs/product/friction.md)).

Keep product docs evergreen in the same change as the code: update subsystem ownership, contracts, and owning guides using stable filenames and present-tense behavior, omitting dated narratives, rollout logs, and PR progress. Verify recovery contracts with behavior tests, and remove resolved punchlist cases without renumbering remaining ones. Before changing session activity, navigation, or delegate projections, read [the session activity guide](docs/product/session-activity.md): keep navigation shallow, preserve explicit session/subtree scope and shared subscription lifetimes, align views on a settled run generation, and cover producer, routing, multi-page refresh/reconnect, and client-lifetime behavior.

When changing how the browser reads, stores, syncs or sends data, update the [browser data flows](docs/product/browser-data-flows.md) in the same change.

## Testing

Before adding or changing tests, read [docs/developing-evener/testing.md](docs/developing-evener/testing.md) (and [docs/developing-evener/web-testing.md](docs/developing-evener/web-testing.md) for frontend unit and Playwright E2E tests). Never assert on human-readable phrasing: no test may match copy, labels, or error messages against hardcoded strings or constants imported from the code. Assert behavior instead (see [Copy Is Not a Test Oracle](docs/developing-evener/testing.md#copy-is-not-a-test-oracle)).

Every time you touch a test, clean up the setup it uses. Find the suite that owns the behavior, reuse its fixtures, and fold related single-case files into it. Extend that suite or its table instead of creating a file for one case. Preserve runner and lifecycle boundaries. Follow [Test File Layout](docs/developing-evener/testing.md#test-file-layout) for placement and verification.

Default tests must be deterministic. Keep `make test` and `go test ./...` independent of provider credentials, network access, quota, current model behavior, and ambient machine state:

- **Evener plumbing:** use a scripted provider at the LLM boundary and exercise real Evener code below it.
- **Model or provider API behavior:** gate live tests behind an explicit opt-in (`EVENER_LIVE_TESTS=1` or `EVENER_*_E2E=1`) alongside the provider credential. A provider API key alone must never trigger live requests.

The gates are `make lint`, `make vet`, `make test`, and `make merge-approval-gate` (the canonical pre/post-merge sequence, including `make test-hub-integration`). Tool versions are pinned in `.tool-versions`; run `make tools` to install what CI runs. Run `make help` for every target summary, and see [docs/developing-evener/README.md](docs/developing-evener/README.md) for building, linting, coverage, fuzzing, and environment guides.

Run fast, targeted tests locally, use `make lint-changed` as a fast mid-branch check for untagged touched packages (it skips `-tags=evenerfuzz`, `-tags=eval`, cross-OS vet/lint, reverse-dependency packages, `lint-prompt-eval`, `lint-fuzz-registry`, `lint-go-module-consumer`, and `lint-generated`), and run the corresponding `make lint` or tagged targets before pushing when changes touch shared signatures, build tags, prompts, or generated artifacts. Let CI run the full test and lint suites (race, fuzz, and frontend lanes run faster in CI than locally), and reserve `make merge-approval-gate` for reproducing CI failures or other needed local full runs. Run heavy local gates (`make test-web`, `make vet`, `make lint`) one at a time to avoid CPU contention and timing-budget breaches.

## Building web UI

Before adding or changing UI in `cmd/evener-hub/frontend/src`, read [docs/developing-evener/design-system.md](docs/developing-evener/design-system.md). Build from `src/widgets` (imported through its barrel) and design tokens: no raw `<button>`, `<input>`, `<select>`, or `<textarea>` outside `src/widgets`, no CSS reaching into a widget's DOM, and no new widget or widget prop without asking Jesse first.

## Frontend gates

Before changing `cmd/evener-hub/frontend` or `appwire-client/typescript`, read [docs/developing-evener/frontend-gates.md](docs/developing-evener/frontend-gates.md) (covers Biome, `make test-web`, `make test-web-browser`, `npm run typecheck`, preflights, JS toolchain pinning, and `@evener/appwire-client` package imports) and [docs/developing-evener/web-testing.md](docs/developing-evener/web-testing.md) before writing or modifying web tests.

- **Never run `npx biome` from the repository root.** Root `npx biome` resolves an unrelated `biome@0.3.3` package that ignores arguments and exits 0 while checking nothing. Run Biome from `cmd/evener-hub/frontend` for web and AppWire files, and run `make` gates from the repository root.
- **Never run `npm ci` through a symlinked `node_modules`** in `cmd/evener-hub/frontend` or `appwire-client/typescript`. It wipes the shared install used by other worktrees; check `[ -L node_modules ]` first or rely on the Make preflights.

## Code conventions

- Every production symbol needs a production caller. A test-only seam needs a behavior test that cannot reach the failure any other way.
- Before writing a path, fsync, truncate, or clone helper, grep for the shared one and use it.
- Extract a shared abstraction only when it deletes more production lines than it adds across at least three real callers with the same lifecycle; never wrap two callers in a policy-bag generic.
- Comments state the invariant. History, review rounds, issue IDs, and spec section numbers belong in the commit message.
- No test file or test name carries a sprint, round, pass, or coverage-percentage label.
- New compatibility code names its removal condition in the PR description.
- Before editing `agent/prompts/system.md.tmpl`, tool definitions, bundled skills, or runtime tool result text, read [docs/developing-evener/system-prompting.md](docs/developing-evener/system-prompting.md).

## Agent workflow budget

- **Review.** Run `par` on the finished change before opening a PR (re-running up to 2 rounds on code until clean, or using the remote-host substitute stack in [pr-shepherding.md](docs/developing-evener/pr-shepherding.md#pre-pr-quality-and-skills) when local tools are absent). After the PR is open, RoboRev is the review; skip reviewer fan-out on each round.
- **Spec review.** A spec judged ready stays ready unless implementation reveals a defect in it. Three spec-review rounds without convergence go to Jesse.
- **Duplicate delegates.** Check running delegates for one already working on the same question or commit before starting another.
- **Polling and servers.** Avoid `sleep` and polling loops, and give any server or loop you start a time bound.
- **Parallel PRs.** Open independent slices against `origin/main` as soon as their symbol dependencies land, and prepare dependent slices locally before waiting; see [pr-shepherding.md](docs/developing-evener/pr-shepherding.md#sequencing-parallel-and-sibling-prs).
- **Host load.** Run no stress or CPU-burner jobs on this machine. Run lint once before pushing rather than after each edit: `make lint-changed` suffices for untagged touched packages, while changes touching shared signatures, build tags, prompts, or generated artifacts run the corresponding `make lint` / tagged checks (`lint-evenerfuzz`, `lint-eval`, `lint-prompt-eval`, `lint-generated`, or `make lint`) before pushing.
- **Scope.** Keep requests to find, research, or audit read-only until implementation is requested. Commit only to repositories the request names. Keep the workflow unchanged during a layout redesign.
- **Missing skill.** If a requested skill is not installed, say so directly without searching the filesystem for it.

## Shepherding a PR

Before submitting, pushing, shepherding, or enqueuing a PR, read [docs/developing-evener/pr-shepherding.md](docs/developing-evener/pr-shepherding.md).

- Run `/simplify-code` before opening a PR (or its substitute in [pr-shepherding.md](docs/developing-evener/pr-shepherding.md#pre-pr-quality-and-skills) when absent) and use `/shepherd-pr` while shepherding it.
- Batch each review round into one push and one background settle wait, inspect RoboRev's combined review comment and (when the local CLI is installed) `roborev list --open`, triage findings red-test-first with evidence, and drop cosmetic, speculative, and un-reproduced non-blocking findings by default; file an issue only for a verified, reachable defect or concrete operational cost after checking open issues for duplicates.
- The issue-filing bar applies to every review source (`par`, `/simplify-code`, and RoboRev). Never open a public GitHub issue for a defect in code not yet merged to `main`; record deferred non-security branch findings in the PR body and file post-merge only if still live on `main`, and send exploitable security findings privately to the developer, including while a fix is pending.
- Use the merge queue (`scripts/ops/merge-enqueue.sh`) automatically for clean ordinary PRs rather than bare `gh pr merge --squash` (honoring the must-ask gates in [pr-shepherding.md](docs/developing-evener/pr-shepherding.md#merging-through-the-merge-queue)), spawn a parallel root-cause lane when the same ambient base flake drops a green PR repeatedly, ask Jesse before any `--admin` override or queue-jump, and branch post-squash follow-ups from `origin/main`.

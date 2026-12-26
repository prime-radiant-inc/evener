# Test suite audit: synthesis

Read at `e07fce9ff7`, 2026-12-24. This merges eleven area reports in `areas/`, built from 84 verified slices in `verified/` (1,734 findings: 884 confirmed, 846 partly right and corrected, 4 refuted). After verification 55 are rated high, 1,084 medium and 591 low. The area leads later lowered a few of the high ones.

How to read the numbers:

- **Measured** means counted from the tree, a CI log, or a coverage profile. **Estimated** means someone read the code and judged it.
- **Every line saving is an estimate.** No seeded mutation has been run yet. Each removal needs one in its PR.
- Finding ids are the full ones, such as `llm-2-1`. [Appendix A](#appendix-a-findings-by-theme) lists every id by theme.

## 1. Executive summary

**Jesse: the suite is strong at catching bugs and expensive to own.** It holds about 2.27 million lines: 1,576,805 Go, 629,593 TypeScript, 68,380 Swift (measured). Go has 2.7 lines of test for each line of other Go code. About **210,000 lines, 9%, can go** (estimated) with every named behavior still covered. Treat that as a ceiling. The verifiers already cut the slices' first claims by 18%, and proofs will cut more.

**Four things matter more than size:**

1. **Some tests cannot fail.** 141 findings. The worst cover Codex logout, provisioning shutdown, relay notifications, quarantine refusals, upgrade locking and strict schemas. Fix these first, because later deletions rely on some of them as survivors.
2. **CI skips tests people think it runs.** 495 ordinary Go checks sit behind six fuzz selectors, so `make test` and `-race` never see them. The agent's real bubblewrap tests, nearly all macOS Go tests, and 317 of 344 iPhone UI tests run in no job.
3. **Nobody can see coverage.** No workflow measures it. The stored floors date from August and September.
4. **Kits exist, but tests cannot find them.** Helpers live inside topical test files, so the next author pastes the setup again.

**Where the lines are** (estimated, each line counted once):

| Theme | Findings | Net lines |
|---|--:|--:|
| 6. The same behavior tested several times, or a table written longhand | 539 | -81,200 |
| 5. Setup copied beside a kit that exists | 337 | -53,500 |
| 3. Unit scripts registered as fuzz targets, and coverage-wave files | 134 | -34,500 |
| 7. Tests of test code, dead code and other packages | 113 | -22,700 |
| 9. Layout, names, oversized files | 169 | -11,100 |
| 4. Hand-written waits and clocks | 140 | -7,100 |
| 1. Tests that cannot fail | 141 | -4,100 |
| 8. Wording as the check | 76 | -3,800 |
| 2. Tests no lane runs | 44 | -800 |
| 10. Coverage tracking and runtime | 35 | +700 |
| **Sum of the area reports** | **1,728** | **-218,100** |

I found about 5,000 more lines counted by both the cross-cutting report and an area, and I dropped one proposed kit (-450). Later folds will also delete some waits that theme 4 counts. That gives the 210,000. These figures leave out the prompt-arm harness (PE-01, -2,200, decision 4) and the hub deploy harness (PE-02, -100); the roadmap total of -218,682 includes both. In the roadmap, items worth -8,910 need your decision first, plus part of WB-17 (-1,155).

**The fastest wins:**

- One line in `ci.yml` gives Vitest 4 workers. It gets 2 today.
- Splitting `lint-golangci` in two shortens the longest wait on Go changes.
- Four delegate tests each wait out a 15 second deadline, one of them three times.

**The biggest surprise:** the agent module's `evenerfuzz` track adds 983 statements to 90,126 already covered by ordinary tests, one percentage point (measured, one macOS run with some failures). Most of the program-style targets can become a few ordinary tests.

**Order of work:** make tests honest, publish coverage, fix CI reach and speed, delete, share setup, fold tables, then split files.

## 2. Fix first: product defects and tests that hide bugs

### Product problems

| Problem | Status | Next step |
|---|---|---|
| A missing `@file` is reported as "escapes working directory" when the working directory is reached through a symlink. `measured-failures-1` | **Confirmed**, low. | Handled in a separate change, outside this roadmap. |
| The hub's "live updates unavailable" warning is dropped by current clients (`cmd/evener-hub/app_rpc.go:1852`, `appwire-client/typescript/reducer.ts:706`). `appwire-client-ts-2-19` | **Lead.** The drop is in the code. Not reproduced. | Trace whether the next `thread/read` restores live updates. If not, choose where the warning shows. Include iOS: `ThreadReducer.swift:338` has the same rule. |
| 18 of 31 prompt-eval arms abort against today's system prompt while their tests pass. `scripts-docs-python-2` | Verified by the slice. | Retire the harness or re-anchor the arms (decision 4). |
| The disposable web hub promises no network but clones two GitHub marketplaces at startup. `scripts-docs-python-12` | Verified by the slice. | Turn `plugin_auto_upgrade` off in the isolated home's `hub.toml`. |

**macOS fails today.** Two `agent/command` tests, `FuzzExpandTemplateProgram`, `FuzzStatefulSessionToolsProgram` and `TestHubRPCThreadStartWithFileDeliversInitialTurnAndServesScratchDoc` fail under the default macOS `TMPDIR`, which sits behind a symlink. The first three share the `@file` defect. The other two compare a physical path with a symlinked one, which is a test fixture problem. No Linux job can show this.

### Tests that hide bugs, in order

| # | Test | Why it passes with the bug present | Repair |
|--:|---|---|---|
| 1 | `cmd/evener-hub/app_auth_test.go:1421`. `hub-app-threads-relay-auth-1-2` | Stores `openai-codex`, then checks that `openai` is empty. Logout could keep the credential. | Check the key it stored. |
| 2 | `cmd/evener-dev/agentshards_coverage_test.go:107`. `go-rest-1-1` | **Dangerous.** Sends SIGTERM to real process group 9999 on every run, then checks an empty slice. | Use a real child group. |
| 3 | `cmd/evener-hub/app_host_provision_run_test.go:537`. `hub-app-host-b-1` | A stub worker runs, so the real worker's interrupted write is never checked. | Drive the real worker. |
| 4 | `server/appwire_mutation_test_helpers_test.go:68`. `server-appwire-internalapp-3-1` | **These tests check mocked behavior.** The fake supplies the turn rules, and two of them are the opposite of production. | Delete the fake. Keep `agent/session_control_wakes_test.go:41,70`. |
| 5 | `cmd/evener-hub/app_relay_test.go:297` and four like it. `hub-app-threads-relay-auth-1-1` | Looks for a leaked frame before one could arrive. | Fail on any frame before a later marker frame. |
| 6 | Quarantine refusal rows in `hostops`. `hub-internal-rest-1` | An earlier refusal returns the same sentinel. | Seed the aside and intent so only the named check can refuse. |
| 7 | `internal/selfupdate/install_lock_test.go:33`, `upgrade_bounds_test.go:100`. `go-rest-4-3` | The end state holds without the lock. Cancellation happens before `Upgrade` starts. | Hold the lock in the test. Cancel mid-install. |
| 8 | `llm/.../openaichat/strict_expressible_test.go:3593`. `llm-2-1` | Every `anyOf` is at the root, which is refused earlier. | Nest it. |
| 9 | About 20 live-frame tests in the shared client and native app. `appwire-client-ts-2-1`, `native-session-conversation-1-1` | The fixture has no snapshot identity, so the reducer rejects the frame. | Use `testHydrateV6` or the versioned flag, and assert the row landed. |
| 10 | `agent/internal/hooks/hooks_test.go:394`. `agent-internal-1-1`, `x-determinism-4` | Serial hooks take 200 ms and the limit is 350 ms. | Use a barrier both hooks must reach. |
| 11 | `agent/plugin_integration_test.go:226`. `agent-root-rest-1-2` | The test does the merge itself. **Also mocked behavior.** | Call `initPlugins`. |
| 12 | Read-before-write warnings, `agent/session_dod_definition_test.go:2479`. `agent-session-model-skill-memory-1-3` | Passes if no write event arrives. | Require the event, then check the guard state. |
| 13 | Image-orphan model switch (medium). `agent-session-model-skill-memory-1-5` | Recomputes the count it should read. | Read the marker. |
| 14 | `agent/internal/tool/breaker_repetition_hash_test.go:84`. `agent-internal-2-4` | Looks for "repeated", which the nudge never says. | Use the exported `IsBreakerNudge` check. |

## 3. Themes

Every deletion PR names the surviving test and shows a seeded bug failing it. The existing tools are `dev test-redundancy unique|mutate|proof` for Go and `scripts/ops/test-inventory.sh` for both languages. TypeScript mutations are done by hand. No theme needs a new gate or a new test of tests.

### Theme 1. Tests that cannot fail (141 findings, 15 high)

- **Cause.** The test was written to pass, and nobody broke the code to see it fail. Four patterns cover most cases: an earlier guard refuses first, "nothing happened" is checked too early, a fake supplies the rule, or any error is accepted.
- **Fix.** Repair in place, per section 2. Break the named line once in the PR.
- **Guardrail.** `dev test-redundancy mutate` in the PR for each repair. Reviewers ask one question: "what change makes this fail?"

### Theme 2. Tests no lane runs (44 findings, 9 high)

- **Cause.** The gate selects by name (`^(Test|Example)`), by `-short`, by build tag and by OS. A test that misses one is skipped quietly.
- **Fix.**
  1. Turn the selector lists into ordinary `Test` functions: hubcore 265, launchconfig 108, appsource 46, fspaths 40, hubedge 31, hostlock 5. Keep appsource's registry row until a real decoder target replaces it.
  2. Extend the existing real-bubblewrap step in `tests / root-repo` to run `agent/sandbox`, `agent/execenv` and `agent/internal/hooks` without `-short`, retaining `pass`-event checks so a skipped test fails.
  3. Shrink `FuzzTestSkip` (`internal/devtool/gatesurface/gatesurface.go:22`), which hides nine untagged tests.
  4. Run iPhone UI tests nightly, green classes first.
  5. Add a macOS Go job limited to sandbox, execenv, codemode and command paths (decision 3).
- **Guardrail.** The rule "a target whose input only picks a case is a `Test`" goes in `testing.md`. The enforcing step fails when bubblewrap is missing.
- **Not as bad as it looks.** `make fuzz` is required and replays these checks. Ordinary regressions are caught. Race bugs are not: `past_test.go:1917` says its test "has no assertions of its own" and depends on `-race`.

### Theme 3. Unit scripts as fuzz targets, and coverage-wave files (134 findings, 8 high)

- **Cause.** A coverage push scored the fuzz lane. That rewarded targets that ignore their input, call named tests, and drop results (`_, _ = forkSessionWithDeps(...)`). 342 Go files still carry a wave label (`x-layout-naming-1`).
- **Fix.** For each file: list what it asserts, move the unique assertions into ordinary tests, delete the file and its registry row, then delete any production seam only it used. Real fuzzers stay.
- **Order.** Delete replay targets first. They call `cov_*` tests by name, so they pin those files in place.
- **Guardrail.** `coverage.md` already says replay targets that discard results do not belong. `make fuzz-gap-check` keeps the registry honest. Coverage is reported from the test track, so a script no longer raises the number.
- **Ruling.** This carries out the October pruning ruling. It keeps the real behavior tests found in those files.

### Theme 4. Hand-written waits and clocks (140 findings, 6 high)

- **Cause.** `internal/testwait` has no channel receive, though its own docs tell channel helpers to use its budget. So tests carry about 1,245 private timeouts (counted by the cross-cutting report). 360 allow two seconds or less, which is short for a loaded race lane.
- **Fix.** Add `testwait.Receive[T]`, promoted from `awaitValue` in `agent/mcpauth/oauth_helpers_test.go:171`. Convert the 360 short waits first, the rest package by package after pruning. Use `testing/synctest` for "nothing happens". Replace elapsed-time verdicts with barriers.
- **Known flakes.** Issue 9130: the round timer mixes two clocks (`x-determinism-5`). Issue 9243: diagnose before changing (`x-determinism-6`).
- **Guardrail.** The testwait rule already in `testing.md`, plus the existing timing ratchet.

### Theme 5. Copied setup and hidden kits (337 findings, 5 high)

- **Cause.** Helpers live in topical files. Examples: 25 web files carry the same `ThreadModel` literal, project deletion tests copy one fixture about 22 times, and OAuth tests repeat about 60 setup lines.
- **Fix.** Move the helper to its family's helpers file, adopt it with no assertion changes, then fold. Section 4 lists the kits.
- **Guardrail.** One helpers file per family, and topical files never import from each other. A new helper needs three real callers and must delete more than it adds. `dev test-redundancy` clone output shows copies during review.

### Theme 6. One behavior tested many times (539 findings, 3 high)

- **Cause.** Each bug fix added its own scenario beside the old ones. Layers also re-prove each other's rules: shell over controller, web over shared client, server over agent, bash over the Go comparer.
- **Fix.** Fold tests that differ by one input into a table and keep every row. Keep a rule's full matrix at its owning layer, with one wiring test above.
- **Largest folds** (estimated): agent topics -35,048 across about 50 PRs, `tool/repair` explanations -2,030, web scenarios and tables about -11,000.
- **Guardrail.** Keep the `scripts/ops/test-inventory.sh` diff for top-level test names, and for Go folds (where `go test -list` lists top-level functions only) map each removed top-level `Test*` name in the PR description to its surviving `TestTable/<row>` subtest. The ownership table in section 4 goes in `testing.md`.

### Theme 7. Tests of test code, dead code and other packages (113 findings, 4 high)

- **Cause.** Production code moved or died and its tests stayed. `agent/test_only_helpers_test.go` and `wrappers_for_tests_test.go` keep 692 lines of former production code. 40 task-store tests sit in `agent` beside `agent/task`'s own suite.
- **Fix.** Point tests at production functions and delete the shadows. Send misplaced tests home and drop the twins. Delete tests of fakes and fixtures, including the `mergeq` directory-trust checker (-1,110) and the web probe self-tests.
- **Needs you.** The agent's API-log reader cannot be reached, because its only caller refuses its arguments. Removing it and its tests saves about 2,600 lines.
- **Guardrail.** Two existing rules cover this: "every production symbol needs a production caller", and no tests of helpers.

### Theme 8. Wording as the check (76 findings, none high)

- **Cause.** Many refusals have no typed error, so tests match the sentence.
- **Fix.** Match the sentinel, wire code or effect. Where none exists, add the typed cause in the PR that needs it. Do not sweep. Four `agent` sites must keep their text check until then.
- **Guardrail.** `testing.md` already bans it. Do not restore the deleted phrase ratchet.

### Theme 9. Layout, names and size (169 findings, 2 high)

- **Cause.** Files are named for how they came about. 49 Go and 37 TypeScript test files pass 2,500 lines (measured).
- **Fix.** Prune, fold, move helpers, then split. Split only what is still too big.
- **Your package question.** Tests pile up in `agent` because `Session` is one tight knot: 52% of the tests build one. The workable extractions remove at most 6% of its test lines, so do them for the design. The hub is different. Its providers code can move to its own package now.
- **Docs.** Split the 2,002-line `testing.md` into a short policy and reference pages.
- **Guardrail.** The naming rule in `AGENTS.md`, plus an empty inventory diff for moves. No length lint, per the ruling.

### Theme 10. Coverage and runtime (35 findings, 3 high)

See sections 4 and 5.

## 4. Target state

### Shared kits

| Kit | Change | Replaces |
|---|---|---|
| `internal/testwait` | Add `Receive[T](t, what, ch) T`, bounded by `BudgetOrCeiling` | About 1,245 hand-written waits |
| Beside `testwait` | Add `Swap(t, &v, x)`. It calls `t.Setenv` first, so a parallel test fails at once | About 500 save-and-restore blocks |
| `internal/testfs` | Add `WriteFile`, `CopyFile` and the FIFO guard | 13 clones, about 220 pairs |
| `internal/testperm` | Move up from the hub | 4 copies |
| `agent/sandbox/sandboxtest` | Add `ScrubEvenerEnv(retired ...string)` | 3 drifted `TestMain` copies |
| `agent/internal/agenttest` | Let script steps block and return errors. Move to `internal/llmscript` only if root packages adopt it | 3 scripted engines |
| `agent/testkit_test.go` | Keep `newSession`. Add `restoreSession`. Keep three event collectors | More than 20 restore helpers, a dozen collectors |
| `fuzz/fault` | At most `FailAt(k)`, if it replaces three plans | `faultPlan` and its copies |
| `llm/internal/registrytest` | New. One offline loader | 28 sites in 15 files |
| Hub family helpers | One file each for relay, stopped sessions, deletion, auth, hosts, spawn, navigation | About 11,300 lines |
| `appwire-client/typescript/testing` | Add `threadModel`, `ALL_CAPABILITIES`, `NO_CAPABILITIES`, socket helpers, wait helpers that throw | Literals in web, native and client |
| Web suite installers | One per area: session, composer, shell, stores, spawn | Pasted hooks |
| `mobile-native/src/vitestSetup.ts` | Default module mocks | About 200 suites |
| Swift | `ManualClock`, `eventually`, `FlakyPersistence`, `DemoConversation` | Local clocks and waits |

`llm` and `auth` cannot import the root module, so they keep local waits or use `synctest`.

### Layout and names

- Go: `<subject>_<behavior>_test.go`, with helpers in `<area>_helpers_test.go` and `TestMain` in `testmain_test.go`.
- TypeScript: `<Subject>.<behavior>.test.ts(x)`, with helpers in `<area>TestUtils` or `<area>TestHarness`.
- No wave, coverage, gap, branch, issue, phase or round labels. One topic and one build constraint per file.
- The root package's 38 test files move beside the scripts they test.

### Who proves what

| Proof | Owner | Layers above keep |
|---|---|---|
| Session rules: turns, queue, drain, goals | `agent` | One wiring test per method |
| Files, sandbox, jobs, OAuth, tool repair | The `agent/...` subpackage | Rows only the session can produce |
| Wire shape | `appwire`, one exact-JSON table | Nothing |
| Admission, ordering, capture | `internal/appserver` | Handler mapping in `server` |
| Transcript projection | `internal/apptranscript` | `transcriptindex` proves cold and incremental reads agree |
| Host lifecycle and crash recovery | The hub crash matrix | One end-to-end run |
| Client state, reducers, stores | `appwire-client/typescript` | Web and native prove host, reconnect and DOM wiring |
| Browser geometry, focus, PWA | The 13 Playwright tests | Nothing |
| Gate decisions | `cmd/evener-dev` in process | One shell test per forwarded flag |

### Coverage tracking

**What we know now** (measured on a macOS host at load 20 to 40; both agent runs had failing tests, so treat these as close, not exact):

| Area | Statements | Ordinary tests | With fuzz replay |
|---|--:|--:|--:|
| `agent` package | 58,787 | 90.7% | 91.7% |
| `agent/...` subpackages | 40,989 | 89.8% | 90.7% |
| Root module | 101,880 | 87.9% | 88.7% |
| `llm` | 16,347 | 94.1% | 95.5% |
| `auth` | 1,140 | 91.4% | 94.0% |
| `identifier` | 526 | 95.2% | 95.6% |
| `execsupport` | 465 | 83.9% | 84.1% |
| `fuzz` | 756 | 82.7% | 99.9% |
| `envvars` | 107 | 78.5% | 82.2% |
| web, native, iOS | | Not measured here | |

The checked-in floors say agent 94.7, root 97.3, llm 99.0 and web 96.1. The agent floor is above what we measured. The weakest subpackages are mcpprobe 76.4, hostresources 79.0, acpdelegate 80.6 and codemode 82.5.

**Design:**

1. `make coverage` prints one row per area: agent, hub, CLI and server, llm, small modules, web, shared client, native, iOS kit. It extends `coverage-floor.sh`.
2. The headline is the ordinary test track. Fuzz replay is a second column.
3. Dev tools and test helpers leave the denominator. Web excludes only three helper files by name today, and 67 more are scored.
4. Code tested from another module gets credit.
5. **A failed, timed-out or missing package prints no percentage.** The script also needs an explicit timeout. Go's ten-minute default is too short here.
6. A nightly and manual workflow merges the profiles, writes the table to the job summary, and posts one always-green commit status with the row. History then lives on the commits, with no service to run.
7. Web also gets one row per top directory. Native needs one dev dependency (decision 6).

It never blocks a merge. Land it **before** the large deletions so there is a before and after.

## 5. Runtime

All times come from CI logs and reports read by the slices. The local run was under heavy load, so use it for ranking only. Savings are arithmetic, not experiments.

**Critical path:**

- **Go changes** wait on `lint-golangci`: 905 s on the run studied, 536 to 905 s over seven pushes.
- **Web-only changes** wait on `web-unit`: 428 to 708 s.
- **Next longest:** `race-root / rest` 657 s, `lint-tagged` 594 s, agent race part 2 561 s.

| Payoff | Evidence | Change |
|---|---|---|
| **Vitest uses 2 of 4 cores.** `x-runtime-1` | 14 of 14 reports. `gate_budget 4 4` subtracts load, and only the Go lane opts out (`ci.yml:910`). | Set `LOAD_AWARE_LOAD1: "0"` on `web-unit`. |
| **Lint passes run in sequence.** `x-runtime-4` | linux, darwin, AppWire in one recipe. `lint-eval` sweeps the workspace for nine files. | Two matrix cells. Limit `lint-eval` to packages with the tag. |
| **Web-only PRs trigger agent lanes** | One perf test walks files, so the whole package counts as a repository reader (`cmd/evener-cilanes/workspace.go:270`). | Move that walk behind `internal/testfs`, or fix the classifier. |
| **Agent race part 2 is overloaded.** `x-runtime-3` | It runs 189 s of subpackages after 190 s of shards. The non-agent lane takes 141 s. | Move the subpackages there. By arithmetic, 561 s becomes about 372 s. |
| **Four delegate tests wait 15 s each time.** `x-runtime-2` | 15, 15, 15 and 45 s in every run, and again under race. | Settle the generation. Trace the inline one first, since it could be a product stall. |
| **`TestInstallTarget` compiles from scratch.** `x-runtime-10` | 106 to 133 s of a 258 to 310 s package. | Try `-trimpath`. It will not shorten the lane alone, because the hub shards take longer. |
| **12 web tests wait on real clocks.** Web step 1 | About 37 s of 597 s summed. | Fake timers, and delete the probe self-tests. |
| **Race lane reruns shell tests.** `x-runtime-6` | The root package has no production Go. | Leave it out of race runs (decision 7). |

**Watch out for two things.** Web test time is already 1.09 times its budget and the warning starts at 1.1, so more workers could trip it. Read a week of runs before resetting the row. Also rebaseline `testing-budget.json` last: 39 packages have no row, and `sshconn` is budgeted at 53 s but uses about 2.

**Do not bulk-add `t.Parallel`.** A past sweep of 340 tests failed 2 of 12 stress runs. Twenty serial agent tests hold a third of the serial time, so fix those.

## 6. Area scorecard

Grades are my judgment. Lines are measured. Net is estimated.

| Area | Test lines | Net | Catches bugs | Upkeep | First move |
|---|--:|--:|:-:|:-:|---|
| `agent` package | 517,811 | -57,756 | B | D | Repair oracles, then delete replay targets |
| `agent/...` subpackages | 255,546 | -29,793 | B+ | C | Repair oracles, then drop program targets |
| Hub Go | 386,330 | -27,389 | B | C | Four oracle groups, then unhide about 372 checks |
| Other Go (llm, server, CLI, tools) | 417,118 | -36,842 | B | C | `go-rest-1-1`, then delete replays |
| Web | 377,655 | -29,401 | A- | C | Fix the coverage denominator, then slow tests |
| Shared client | 90,049 | -18,536 for all three clients | B | C | Live-frame fixtures |
| Native | 164,477 | (in the row above) | B | C | Versioned fixtures by default |
| iOS | 68,380 | (in the row above) | B, but mostly unrun | A- | Run the UI tests nightly |
| CI reach and coverage | | -18,339 cross-cutting | D | C | Bubblewrap, macOS, `make coverage` |

Healthy parts to copy: the hub crash matrix, `hubtest`, the storage conformance suite, `FakeClient`, `gittest`, and `synctest` use.

## 7. Plan, conflicts and decisions

### Order of work

| Wave | Work | Depends on |
|--:|---|---|
| 1 | Section 2, the Vitest line, the lint split, real bubblewrap | Nothing |
| 2 | `make coverage`, corrected denominators, nightly report | Can run beside wave 1 |
| 3 | Unhide selector tests. Add `testwait.Receive` and convert short waits | |
| 4 | Delete replays, wave files, test-only code and misplaced twins | Waves 1 and 2 |
| 5 | Helpers files and kits, one family at a time, with no assertion changes | Wave 4 in that family |
| 6 | Tables and cross-layer folds | Wave 5 in that family |
| 7 | Splits, renames, docs, package moves, budget rebaseline | Last |

Areas can move in parallel. Inside a file, keep this order. Not all of it is worth doing: `ROADMAP.md` has a "Recommended cutoff".

### Conflicts reconciled

| Conflict | Ruling |
|---|---|
| Build a shared hook filesystem (`x-go-test-kits-6`), or not | **Do not build it.** Its model has two users, both deleted here, and ruling G7 phases `afero` out. |
| `Receive` or `Recv` | `Receive`. Never call it from a provider goroutine, because `Fatalf` is not allowed there. |
| Split files first or last | **Last.** Three web files split first because nobody can review them otherwise. This departs from ruling W2-19 and needs your agreement. |
| Move task tests whole, or delete twins | Delete twins and port what is unique. |
| Parallelize everything, or measure | Measure. |
| Move the scripted engine now, or widen it in place | Widen first. Move only if root packages adopt it. |
| Strengthen or delete `appwiretest.ScriptedTransport` | Delete. Nothing uses it. |
| `TestWebSocketReceiveCloseModes` | Keep. Two slices each deleted the other's survivor. |
| Timing budget tests: move whole, or fold | Add the missing in-process rows, fold, then move. |
| `sshconn` needs parallel tests | No. The budget row was stale. |
| Coverage on each push, or nightly | Nightly first, until its cost is known. |
| `testThread` or `wireThread` in web | `wireThread`. The shared `testThread` merges defaults and would change state. |
| Rewrite the `explain.go` checker (`agent-internal-2-2`) | Left out. Ruling Q18 stands unless you reopen it. |

### Decisions for you, Jesse

1. **Fold before splitting?** I recommend yes. It changes ruling W2-19.
2. **Delete the unreachable API-log reader?** Yes. About -2,600 lines, some of it production.
3. **Add a macOS Go job?** Yes, path-filtered. `testing.md` calls that suite manual today. macOS ships, and it fails there now.
4. **Retire the prompt-arm harness?** Yes, -2,200 lines. That is outside the totals in this file and inside the roadmap total. The "keep gate tooling" ruling covers it by its letter.
5. **Move hub providers into their own package?** Yes. The no-split ruling waited on W2-13, which is done. Write a design record for hosts next.
6. **Add `@vitest/coverage-v8` to the native app?** Yes. There is no number without it.
7. **Drop the root tooling package from the race lane?** Yes. The race detector cannot see its child processes.
8. **What should a closed session do with start, queue, promote, cancel and drain?** Test fakes and production disagree. First check that a client can reach it.
9. **Add about ten state attributes to web components**, so tests stop reading CSS classes? Yes, for real states only. Two are widget changes.
10. **Smaller deletions:** the finished import rewriter (-931), the chunk view except `pendingTextJoined`, which production uses (-470), the controller call-site inventory (-550), and the deadline audit once `Receive` lands. I recommend all four.
11. **Limit the darwin lint pass to 16 packages?** Not yet. Time each pass first.
12. **Should a hub without an operation store accept host mutations?** No. Production never runs that way.

Area reports hold a few smaller questions.

## 8. Looks like debt, should stay

- **Real fuzzers and models:** LLM stream differentials, patch and path targets, rapid state machines, `FuzzBuildTree`, `FuzzWebHandler`, `FuzzSchemaGeneration`.
- **Migration and persisted-state tests,** and every older-hub or older-daemon test. Rulings protect them.
- **The hub crash matrix** and the operation-worker exit tables.
- **Stop, resume, drain-hold and close race tests.** They look alike and pin different windows. Share the setup, keep the tests.
- **Recording, torn-write and crash filesystems.** A simple fault plan cannot replace them.
- **Real-git tests** where git's answer is the subject.
- **`flushIndexedDBUntil(() => false)`**, which pumps real storage transactions.
- **`TestSignalStopProgressLockedFull`**, which guards a deadlock.
- **The goleak and entry-kind audits**, and the web hygiene scans.
- **All gate tooling,** including `CHECK=1`, `BLESS=1` and `run-module-tests.sh` as bash.
- **The 13 Playwright tests** and the demo hub fixture.
- **Small single-topic files.** File count alone is not debt.
- **The hub's session core** at the root.
- **Coverage-named tests that check unchanged state after a refusal.** Rename them and keep them.
- **`agent-internal-1-24`**, the 129 MiB journal line test. It guards a removed cap.

## 9. What I checked, and what I did not

### Opened in the code

| Claim | Result |
|---|---|
| Section 2 rows 1, 2, 3, 5, 8, 10, 11 | Confirmed at the cited lines |
| Row 4, the turn-rule fake | Confirmed. It supplies "session is closed" and "no active turn to queue against". |
| Row 6, quarantine | Confirmed: `quarantine.go:432` returns the same sentinel, and the shared runner checks only the sentinel. The count of affected rows is the area lead's. |
| Row 7, self-update | Confirmed. The lock is at `update.go:637`. |
| Row 9, live frames | Confirmed the reducer rule and one native case. The other nineteen are the area lead's. |
| Row 12, write warnings | Confirmed the loop fails only on the word "WARNING". |
| Row 14, breaker | Confirmed: `breaker.go:378` never says "repeated". |
| Row 13, image orphans | Not opened. Slice and area lead only. |
| Hub warning lead | Both sides confirmed in code. Not reproduced. |
| `@file` defect | Confirmed, and reproduced by the macOS run |
| Selector fuzz targets | Confirmed for hubcore, including the race-only test |
| Discarded and replayed fuzz work | Confirmed in three `agent` files |
| Bubblewrap tests skipped | Confirmed: skipped under `-short`, which is dropped only for the root module. `tests / root-repo` currently names two `agent/sandbox` tests. |
| macOS and iPhone jobs | Confirmed. Every `ci.yml` job is Ubuntu, one UI test runs on PRs, and `BoardTests` (26) runs nightly. |
| Vitest workers | Confirmed the formula and the missing override. The 14 reports are the slice's. |
| Lint sequence | Confirmed in `make/linting.mk` |
| No coverage in CI | Confirmed by searching the workflows |
| Web coverage denominator | Confirmed three named exclusions. The count of 67 is the web lead's. |
| Agent coverage, and the 983 fuzz-only statements | Recomputed from the raw profiles |
| `testwait` has no receive | Confirmed |
| Unreachable API-log reader | Confirmed the 782-line file and its constant. Its only caller refuses `source`, `attempt_id` and `body` first (`agent/session_tools_transcript.go:349-360,399`). |
| File sizes and test line totals | Recounted |

### Limits

- **No mutation, benchmark or CI experiment was run.** Line and time savings are predictions.
- Theme sizes spread each area's deduplicated total over its findings. The area totals are firmer than the theme rows.
- Overlap between the cross-cutting report and the areas is uncertain by about 2,000 lines.
- The agent coverage runs had failures: two packages in each track. Several failures were timeouts under load, not diagnosed.
- The root module run was still writing when I read it, so I quote no number from it.
- Many medium and low findings rest on their slice and its verifier.

## Appendix A. Findings by theme

`17-20` means findings 17 through 20. Two findings are left out because their plans were rejected: `agent-internal-2-2` and `web-stores-1-13`. Four were refuted: `agent-internal-1-24`, `hub-root-rest-1-20`, `web-settings-spawn-panes-1-14`, `web-widgets-dev-e2e-rest-17`.

**Theme 1** (141 findings). `agent-cov-fuzz-files` 7, 18; `agent-delegate-resource-attention` 2, 14; `agent-delegate-tree-rest-1` 1-2; `agent-execenv-sandbox-1` 14, 16; `agent-execenv-sandbox-2` 4, 18; `agent-internal-1` 1-2, 9, 17, 22; `agent-internal-2` 4; `agent-jobs-watch-transcript-1` 4, 15-16; `agent-jobs-watch-transcript-2` 7; `agent-mcp-1` 5-6, 13, 18; `agent-mcp-2` 4; `agent-root-rest-1` 2-3; `agent-session-client-attention-ask-1` 1, 3-4; `agent-session-client-attention-ask-2` 2-3, 17, 20; `agent-session-goal-retirement-activity` 3, 19; `agent-session-model-skill-memory-1` 3-5, 9; `agent-session-model-skill-memory-2` 2-3; `agent-session-rest-1` 1; `agent-session-rest-2` 2-4, 24; `agent-session-tools-exec` 6, 15, 23; `agent-session-tools-rest` 5, 7; `agent-session-tools-worktree` 23; `agent-subpackages-1` 5; `agent-subpackages-2` 2-3, 16, 21; `appwire-client-ts-1` 6; `appwire-client-ts-2` 1, 19; `appwire-client-ts-3` 14; `evener-cli-1` 16; `evener-cli-2` 13; `go-rest-1` 1, 3, 5, 23; `go-rest-2` 4; `go-rest-3` 5; `go-rest-4` 3; `hub-app-host-a` 1, 3-4; `hub-app-host-b` 1, 11; `hub-app-rpc` 9, 18; `hub-app-threads-relay-auth-1` 1-2; `hub-internal-hubcore-appsource-1` 4, 15; `hub-internal-hubcore-appsource-2` 2, 5, 15; `hub-internal-rest` 1-3; `hub-root-rest-1` 6; `hub-root-rest-2` 5; `hub-root-rest-3` 5, 20, 24; `ios-swift-2` 13; `llm-1` 2, 5; `llm-2` 1-2, 17; `native-rest-1` 10; `native-rest-2` 6; `native-rest-3` 1, 22; `native-session-conversation-1` 1-3; `scripts-docs-python` 5, 9-10; `server-appwire-internalapp-1` 2, 4; `server-appwire-internalapp-2` 1, 3, 17, 26; `server-appwire-internalapp-3` 1, 10, 21; `web-session-rest-composer-1` 2; `web-session-rest-composer-2` 1-2; `web-settings-spawn-panes-1` 9, 11-12; `web-settings-spawn-panes-2` 14; `web-shell-1` 2, 7; `web-shell-2` 7, 14; `web-stores-1` 1; `web-transcript-pane-1` 10, 12, 25; `web-transcript-pane-2` 14-15, 20; `x-determinism` 4; `x-meta-tests-and-docs` 18; `x-oracles` 5, 10, 12.


**Theme 2** (44 findings). `agent-execenv-sandbox-1` 22; `agent-execenv-sandbox-2` 15; `agent-mcp-1` 4, 19; `appwire-client-ts-3` 18; `evener-cli-2` 14; `go-rest-1` 11; `hub-app-host-b` 17; `hub-app-rpc` 15; `hub-internal-hubcore-appsource-1` 1; `hub-internal-hubcore-appsource-2` 1; `hub-internal-rest` 4, 22; `hub-root-rest-3` 23; `ios-swift-1` 3-4, 10; `ios-swift-2` 1, 17; `native-rest-1` 22; `native-rest-2` 15; `native-session-conversation-2` 22; `scripts-docs-python` 1-3, 12, 16; `server-appwire-internalapp-3` 2; `x-coverage-tracking` 11; `x-determinism` 14; `x-fuzz-and-programs` 1-2, 12; `x-layout-naming` 3; `x-never-run` 1-8, 11-12.


**Theme 3** (134 findings). `agent-cov-fuzz-files` 2-6, 8-12; `agent-delegate-resource-attention` 5; `agent-delegate-tree-rest-1` 6-8, 12, 19; `agent-delegate-tree-rest-2` 2, 5-7, 9, 18; `agent-execenv-sandbox-1` 8; `agent-execenv-sandbox-2` 9; `agent-internal-1` 3-7; `agent-internal-2` 3; `agent-jobs-watch-transcript-1` 2-3, 11; `agent-jobs-watch-transcript-2` 8, 10-13, 22; `agent-mcp-1` 8; `agent-mcp-2` 12; `agent-session-client-attention-ask-1` 5-6; `agent-session-client-attention-ask-2` 18, 23; `agent-session-goal-retirement-activity` 1-2; `agent-session-model-skill-memory-1` 19-20; `agent-session-rest-1` 2; `agent-session-rest-2` 1; `agent-session-tools-exec` 1, 4-5, 20-21; `agent-session-tools-rest` 1-3, 6, 8-10; `agent-session-tools-worktree` 2, 7-9; `agent-subpackages-1` 7; `agent-subpackages-2` 1, 12, 14; `evener-cli-1` 7; `evener-cli-2` 6; `go-rest-1` 2, 4, 22; `go-rest-2` 6, 11-13; `go-rest-3` 1, 3-4, 17; `go-rest-4` 2, 9; `hub-app-rest` 20; `hub-app-rpc` 20; `hub-app-threads-relay-auth-1` 3, 24; `hub-app-threads-relay-auth-2` 18; `hub-internal-hubcore-appsource-1` 2-3, 5, 14, 18; `hub-root-rest-1` 2; `hub-root-rest-2` 4; `hub-root-rest-3` 3-4, 6-9; `llm-1` 1, 3-4, 22; `llm-2` 7; `llm-3` 1-2, 22; `server-appwire-internalapp-1` 1, 20; `x-determinism` 9; `x-fuzz-and-programs` 3-11, 13-19; `x-go-test-kits` 17; `x-never-run` 9; `x-oracles` 6.


**Theme 4** (140 findings). `agent-delegate-resource-attention` 1, 15, 19; `agent-delegate-tree-rest-1` 22-23; `agent-delegate-tree-rest-2` 10, 12; `agent-execenv-sandbox-1` 17-18; `agent-execenv-sandbox-2` 17; `agent-internal-1` 25; `agent-jobs-watch-transcript-1` 1, 8-9; `agent-jobs-watch-transcript-2` 18-19; `agent-mcp-1` 7, 14, 22-23; `agent-mcp-2` 10, 15; `agent-root-rest-1` 10, 12; `agent-root-rest-2` 4, 18; `agent-session-client-attention-ask-1` 19-20; `agent-session-client-attention-ask-2` 10; `agent-session-goal-retirement-activity` 4, 20-21; `agent-session-model-skill-memory-1` 6, 11-13; `agent-session-model-skill-memory-2` 4, 22, 24; `agent-session-rest-1` 8-10; `agent-session-rest-2` 6-7; `agent-session-tools-exec` 16-17, 24; `agent-session-tools-rest` 14, 17; `agent-session-tools-worktree` 14, 20, 22; `agent-subpackages-1` 2, 10-11; `appwire-client-ts-3` 6; `evener-cli-1` 6; `evener-cli-2` 7, 15; `go-rest-1` 8, 12, 21; `go-rest-2` 10, 17; `go-rest-3` 6; `go-rest-4` 13, 19; `hub-app-host-a` 2, 21-22; `hub-app-host-b` 5-6, 15; `hub-app-rest` 4-5, 15-16; `hub-app-rpc` 10, 21; `hub-app-threads-relay-auth-1` 14, 23; `hub-app-threads-relay-auth-2` 16-17; `hub-internal-hubcore-appsource-1` 13; `hub-internal-hubcore-appsource-2` 14; `hub-root-rest-1` 1, 18; `hub-root-rest-2` 15, 19; `hub-root-rest-3` 22; `ios-swift-1` 1, 15; `ios-swift-2` 11, 15-16; `llm-1` 6-7, 24; `llm-2` 16; `native-rest-2` 7; `native-rest-3` 2; `native-session-conversation-2` 12; `scripts-docs-python` 7, 11, 14; `server-appwire-internalapp-1` 14; `server-appwire-internalapp-2` 4, 7; `server-appwire-internalapp-3` 8-9; `web-session-rest-composer-1` 21; `web-session-rest-composer-2` 3, 17, 20; `web-settings-spawn-panes-1` 4, 10; `web-shell-2` 15-16; `web-stores-1` 11; `web-stores-2` 6, 18; `web-transcript-pane-2` 5, 12; `web-widgets-dev-e2e-rest` 2, 9, 16; `x-cross-layer-duplication` 16; `x-determinism` 1-3, 5-8, 13, 15-16, 18; `x-go-test-kits` 4-5.


**Theme 5** (337 findings). `agent-execenv-sandbox-1` 9, 11; `agent-execenv-sandbox-2` 3, 12, 14; `agent-internal-1` 15, 18, 27; `agent-internal-2` 11; `agent-mcp-1` 1-3, 9, 11, 15-16, 21; `agent-mcp-2` 1-2, 7, 11; `agent-root-rest-1` 20-22; `agent-session-goal-retirement-activity` 25; `agent-session-model-skill-memory-1` 23; `agent-session-rest-1` 12-14; `agent-session-rest-2` 14, 23; `agent-subpackages-1` 13; `agent-subpackages-2` 5, 17-19; `appwire-client-ts-1` 2, 9; `appwire-client-ts-2` 8-10; `appwire-client-ts-3` 1, 3, 8; `evener-cli-1` 4, 8-10, 12, 21; `evener-cli-2` 3-5, 17; `go-rest-1` 14, 17-19; `go-rest-2` 1, 9, 18-19; `go-rest-3` 7; `go-rest-4` 10, 14, 16, 18, 20, 22; `hub-app-host-a` 5-8, 12-13, 23; `hub-app-host-b` 2, 12-13, 19; `hub-app-rest` 6, 8, 11, 13, 18; `hub-app-rpc` 1, 3, 5, 7, 16-17; `hub-app-threads-relay-auth-1` 6-8, 12-13, 17, 19-20; `hub-app-threads-relay-auth-2` 1, 4-5, 9, 12-15, 21; `hub-internal-hubcore-appsource-1` 6-9, 19; `hub-internal-hubcore-appsource-2` 3, 10-12; `hub-internal-rest` 8-9, 14, 16, 21; `hub-root-rest-1` 3, 8-12, 14-16; `hub-root-rest-2` 2, 7, 11-13; `hub-root-rest-3` 1, 10, 12-14, 17-18; `ios-swift-1` 2, 5-8, 12-14; `ios-swift-2` 3-4, 8-10, 14; `llm-1` 8-12, 16, 25; `llm-2` 6, 8-11, 18-19; `llm-3` 4, 20; `native-rest-1` 1-3, 9, 12-18, 24; `native-rest-2` 4, 9, 11; `native-rest-3` 3-4, 6-7, 11-12, 15-18, 20; `native-session-conversation-1` 6, 10-11; `native-session-conversation-2` 1, 4-10, 18, 20, 23; `server-appwire-internalapp-1` 5, 11, 23; `server-appwire-internalapp-2` 9-10, 18, 20-21; `server-appwire-internalapp-3` 6-7, 12-13, 18, 20; `web-session-rest-composer-1` 4-8, 18-19, 23; `web-session-rest-composer-2` 4, 6-9, 14-16; `web-settings-spawn-panes-1` 1, 5-6, 16, 20; `web-settings-spawn-panes-2` 1-3, 8, 10-11, 19-21; `web-shell-1` 3, 9, 12, 17-20; `web-shell-2` 2-5, 19-20; `web-stores-1` 8-9, 17; `web-stores-2` 2-5, 12-14, 19; `web-transcript-pane-1` 1, 4, 8-9, 18, 20-21; `web-transcript-pane-2` 1, 6-7, 10, 16-18, 22; `web-widgets-dev-e2e-rest` 1, 4, 10; `x-determinism` 12; `x-go-test-kits` 1-3, 6-16, 18; `x-meta-tests-and-docs` 8; `x-ts-swift-test-kits` 1-16, 18-22.


**Theme 6** (539 findings). `agent-cov-fuzz-files` 13; `agent-delegate-resource-attention` 6-13, 18; `agent-delegate-tree-rest-1` 4-5, 10-11, 13-18, 24-25; `agent-delegate-tree-rest-2` 8, 11, 14-16, 19-20; `agent-execenv-sandbox-1` 1-7, 10, 12-13, 23; `agent-execenv-sandbox-2` 1-2, 5-7, 10, 13; `agent-internal-1` 8, 10, 13-14, 16, 19-21, 28; `agent-internal-2` 1, 6, 8-10, 12-15; `agent-jobs-watch-transcript-1` 5-7, 10, 12, 14, 17-18; `agent-jobs-watch-transcript-2` 4-6, 14, 16-17, 23; `agent-mcp-1` 10, 17; `agent-mcp-2` 3, 5-6, 8-9; `agent-root-rest-1` 6, 11, 14-19; `agent-root-rest-2` 8-13, 15-17; `agent-session-client-attention-ask-1` 2, 7-11, 14-18; `agent-session-client-attention-ask-2` 4-5, 7-8, 11-16, 19, 21, 25; `agent-session-goal-retirement-activity` 5-8, 10-16, 18, 22-24; `agent-session-model-skill-memory-1` 2, 7-8, 10, 14-18, 21; `agent-session-model-skill-memory-2` 1, 6-13, 15-16, 18-21, 25; `agent-session-rest-1` 3-6, 11, 15-18, 21-23; `agent-session-rest-2` 8-13, 15-20; `agent-session-tools-exec` 7-9, 11, 13-14, 18-19, 22; `agent-session-tools-rest` 4, 11-13, 15-16, 18, 20; `agent-session-tools-worktree` 1, 4-6, 11-13, 15-17, 21; `agent-subpackages-1` 1, 3, 6, 8-9, 12, 15; `agent-subpackages-2` 4, 6-11, 20; `appwire-client-ts-1` 3-5, 7, 10, 14; `appwire-client-ts-2` 2, 6-7, 11-14, 17; `appwire-client-ts-3` 2, 4, 9, 11-13; `evener-cli-1` 1-3, 11, 14-15, 22; `evener-cli-2` 2, 8-11; `go-rest-1` 6-7, 9-10, 15-16; `go-rest-2` 3, 7, 14-16, 22; `go-rest-3` 8, 10-11, 14-15; `go-rest-4` 1, 4, 6, 8, 12, 21; `hub-app-host-a` 9-11, 14-15; `hub-app-host-b` 3, 7, 9-10, 14; `hub-app-rest` 1, 3, 7, 10, 12, 17; `hub-app-rpc` 4, 6, 8, 12-14; `hub-app-threads-relay-auth-1` 4-5, 9-10, 15-16, 18; `hub-app-threads-relay-auth-2` 2, 6-8, 11, 19-20; `hub-internal-hubcore-appsource-1` 10-12, 16-17; `hub-internal-hubcore-appsource-2` 4, 6-9; `hub-internal-rest` 5-7, 10-12, 15; `hub-root-rest-1` 4, 17; `hub-root-rest-2` 3, 6, 8, 16-18; `hub-root-rest-3` 2, 15-16, 21; `ios-swift-1` 9; `ios-swift-2` 5-7; `llm-1` 13-15, 17, 19-20; `llm-2` 3-4, 12-15; `llm-3` 5-7, 9-13, 15-19, 21; `native-rest-1` 5-7, 11, 23; `native-rest-2` 1-3, 5, 12; `native-rest-3` 5, 10, 14; `native-session-conversation-1` 4, 7-9, 14; `native-session-conversation-2` 2-3, 11, 13, 17, 19; `scripts-docs-python` 4, 6, 13; `server-appwire-internalapp-1` 3, 6-7, 9-10, 12-13, 15-16, 19, 21-22; `server-appwire-internalapp-2` 5-6, 8, 11-16, 19, 23; `server-appwire-internalapp-3` 4-5, 11, 15-17, 19; `web-session-rest-composer-1` 1, 3, 10-13, 15-17, 20; `web-session-rest-composer-2` 10-13; `web-settings-spawn-panes-1` 2, 7, 13, 15, 17-18, 21; `web-settings-spawn-panes-2` 4-7, 9, 18; `web-shell-1` 1, 4, 8, 10-11, 15-16, 23; `web-shell-2` 6, 8-10, 18, 21; `web-stores-1` 2-7, 10, 14, 16, 18; `web-stores-2` 8-11, 15-17; `web-transcript-pane-1` 2-3, 5-6, 11, 13-16, 22-23; `web-transcript-pane-2` 2-4, 8, 11, 13, 23; `web-widgets-dev-e2e-rest` 5-7, 14; `x-cross-layer-duplication` 1-9, 11-14, 18-19; `x-meta-tests-and-docs` 2.


**Theme 7** (113 findings). `agent-cov-fuzz-files` 1, 16; `agent-delegate-resource-attention` 3, 17; `agent-delegate-tree-rest-1` 3, 9; `agent-delegate-tree-rest-2` 1, 3-4; `agent-jobs-watch-transcript-2` 1-3, 9, 15; `agent-root-rest-1` 1, 4-5, 7-9, 13, 24; `agent-root-rest-2` 1-3, 6-7, 14, 19-20; `agent-session-client-attention-ask-2` 1, 6, 9; `agent-session-model-skill-memory-1` 22; `agent-session-model-skill-memory-2` 14, 17; `agent-session-rest-2` 21; `agent-session-tools-exec` 2-3; `agent-session-tools-worktree` 19; `appwire-client-ts-1` 1, 11, 15; `appwire-client-ts-2` 20; `appwire-client-ts-3` 10, 17; `evener-cli-1` 17, 19; `evener-cli-2` 1, 12; `go-rest-2` 8, 20; `go-rest-3` 2; `go-rest-4` 7, 15, 23; `hub-app-host-a` 19-20; `hub-app-host-b` 4, 16, 18; `hub-app-rest` 9, 21; `hub-app-rpc` 11; `hub-internal-hubcore-appsource-2` 16, 18; `hub-internal-rest` 18-19; `hub-root-rest-1` 7; `hub-root-rest-2` 1, 10; `hub-root-rest-3` 19; `ios-swift-1` 16; `ios-swift-2` 12; `llm-1` 18; `native-rest-3` 13, 19; `native-session-conversation-1` 12-13; `native-session-conversation-2` 21; `scripts-docs-python` 8; `server-appwire-internalapp-1` 18; `server-appwire-internalapp-2` 2, 22; `server-appwire-internalapp-3` 3; `web-session-rest-composer-2` 21; `web-shell-1` 5-6, 13; `web-shell-2` 23; `web-stores-1` 15; `web-stores-2` 20; `web-widgets-dev-e2e-rest` 3, 13, 15; `x-coverage-tracking` 12; `x-determinism` 10-11; `x-meta-tests-and-docs` 1, 3, 5-7, 9, 13-17, 19; `x-oracles` 1, 8-9.


**Theme 8** (76 findings). `agent-cov-fuzz-files` 15; `agent-delegate-resource-attention` 16; `agent-delegate-tree-rest-1` 20; `agent-delegate-tree-rest-2` 17; `agent-execenv-sandbox-1` 15; `agent-execenv-sandbox-2` 11; `agent-internal-2` 7; `agent-jobs-watch-transcript-1` 13; `agent-mcp-1` 24; `agent-mcp-2` 14; `agent-root-rest-1` 23; `agent-root-rest-2` 5; `agent-session-client-attention-ask-1` 12-13; `agent-session-client-attention-ask-2` 22; `agent-session-goal-retirement-activity` 17; `agent-session-model-skill-memory-2` 23; `agent-session-rest-1` 7, 20; `agent-session-rest-2` 5; `agent-session-tools-exec` 10; `agent-session-tools-rest` 19; `agent-session-tools-worktree` 10; `agent-subpackages-1` 14; `agent-subpackages-2` 13; `appwire-client-ts-1` 8; `appwire-client-ts-2` 3, 15; `appwire-client-ts-3` 5, 16; `hub-app-host-a` 17; `hub-app-host-b` 8; `hub-app-rest` 14; `hub-app-rpc` 19; `hub-app-threads-relay-auth-1` 11; `hub-app-threads-relay-auth-2` 3, 22; `hub-internal-hubcore-appsource-1` 21; `hub-internal-hubcore-appsource-2` 13; `hub-internal-rest` 13; `hub-root-rest-1` 5, 13; `hub-root-rest-2` 14; `native-rest-1` 19; `native-rest-2` 8, 13; `native-rest-3` 8-9; `native-session-conversation-1` 15-16; `native-session-conversation-2` 14-15; `web-session-rest-composer-1` 14; `web-session-rest-composer-2` 18-19; `web-settings-spawn-panes-1` 8; `web-settings-spawn-panes-2` 13, 15; `web-shell-1` 21-22; `web-shell-2` 12-13; `web-stores-1` 12; `web-stores-2` 7; `web-transcript-pane-1` 17, 19; `web-transcript-pane-2` 19, 21; `web-widgets-dev-e2e-rest` 8, 12; `x-cross-layer-duplication` 15; `x-oracles` 2-4, 7, 11.


**Theme 9** (169 findings). `agent-cov-fuzz-files` 14, 17; `agent-delegate-resource-attention` 4, 20; `agent-delegate-tree-rest-1` 21; `agent-delegate-tree-rest-2` 13; `agent-execenv-sandbox-1` 19-21; `agent-execenv-sandbox-2` 8, 16; `agent-internal-1` 11-12, 23, 26; `agent-internal-2` 5; `agent-jobs-watch-transcript-2` 20-21; `agent-mcp-1` 12, 20, 25; `agent-mcp-2` 13, 16-17; `agent-root-rest-1` 25; `agent-root-rest-2` 21; `agent-session-client-attention-ask-1` 21-22; `agent-session-client-attention-ask-2` 24; `agent-session-goal-retirement-activity` 9, 26; `agent-session-model-skill-memory-1` 1; `agent-session-model-skill-memory-2` 5; `agent-session-rest-1` 19, 24; `agent-session-rest-2` 22; `agent-session-tools-exec` 12, 25; `agent-session-tools-rest` 21; `agent-session-tools-worktree` 3, 18; `agent-subpackages-1` 4, 16; `agent-subpackages-2` 15, 22; `appwire-client-ts-1` 12-13; `appwire-client-ts-2` 4-5, 18; `appwire-client-ts-3` 7; `evener-cli-1` 5, 13, 18, 20, 23; `evener-cli-2` 16, 18-20; `go-rest-1` 13, 20; `go-rest-2` 2, 5, 21, 23-24; `go-rest-3` 9, 12-13, 16, 18; `go-rest-4` 5, 11, 17, 24-26; `hub-app-host-a` 16, 18; `hub-app-rest` 2, 19; `hub-app-rpc` 2; `hub-app-threads-relay-auth-1` 21-22; `hub-app-threads-relay-auth-2` 10, 23-24; `hub-internal-hubcore-appsource-1` 20; `hub-internal-hubcore-appsource-2` 17; `hub-internal-rest` 17, 20; `hub-root-rest-1` 19; `hub-root-rest-2` 9; `hub-root-rest-3` 11; `ios-swift-1` 11; `ios-swift-2` 2, 18; `llm-1` 21, 23; `llm-2` 5, 20; `llm-3` 3, 8, 14, 23-24; `native-rest-1` 4, 8, 20-21; `native-rest-2` 10, 14; `native-rest-3` 21; `native-session-conversation-1` 5, 17; `native-session-conversation-2` 16; `scripts-docs-python` 15; `server-appwire-internalapp-1` 8, 17; `server-appwire-internalapp-2` 24-25; `server-appwire-internalapp-3` 14, 22-23; `web-session-rest-composer-1` 9, 22; `web-session-rest-composer-2` 5, 22; `web-settings-spawn-panes-1` 3, 19, 22; `web-settings-spawn-panes-2` 12, 16-17; `web-shell-1` 14; `web-shell-2` 1, 11, 17, 22; `web-stores-1` 19; `web-stores-2` 1, 21-22; `web-transcript-pane-1` 7, 24; `web-transcript-pane-2` 9, 24; `web-widgets-dev-e2e-rest` 11; `x-determinism` 17; `x-layout-naming` 1-2, 4-15; `x-meta-tests-and-docs` 4, 11-12, 20; `x-never-run` 13.


**Theme 10** (35 findings). `appwire-client-ts-2` 16; `appwire-client-ts-3` 15; `x-coverage-tracking` 1-10, 13-15; `x-cross-layer-duplication` 10, 17; `x-meta-tests-and-docs` 10; `x-never-run` 10; `x-runtime` 1-15; `x-ts-swift-test-kits` 17.

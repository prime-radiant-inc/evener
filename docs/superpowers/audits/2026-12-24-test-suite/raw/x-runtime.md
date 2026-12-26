# Test speed: critical path, slow tests, redundant work

Read-only audit at e07fce9ff7. No tests, builds or benchmarks were run. Numbers come from GitHub job steps and logs.

## Verdict

CI has two different critical paths. A change to Go waits on `lint-golangci`; a change to the web app alone waits on `web-unit`. The best single fix is one line: vitest gets 2 workers on a 4-core runner in every CI run checked, because the gate reads the runner's own setup load. The Go lanes fixed this in September (#2290); the web lane was missed. After that, the wins are in how work is split between lanes. Among individual tests, four spend 15 or 45 seconds waiting out a close deadline because they leave a delegate running.

## What was read

- **In full:** `make/testing.mk`, `ci.yml` lane definitions, `gate-budgets.sh`, `gate-root-shards.sh` headers, the lint targets, `cmd/evener-cilanes/lanes.go` catalog, `vite.config.ts` test settings, `hubEndpointConfig.test.ts`.
- **In part:** `run-module-tests.sh`, `agentshards.go`, `load-aware-workers.sh`, and the body of each slow test named below.
- **CI data:** six recent green runs by step; full lint logs for the slow web-only pushes and the runs before them; 21 main pushes by job; root and nonroot timing rows from six runs; vitest JSON reports from 14 runs.
- **Not opened:** most tests under 5 seconds, the iOS workflow, the native suite, Playwright tests, and `shardrun.go` beyond its constants.
- **Local Go data:** only a partial `agent` run existed (no package result, host load 35 to 40). It was used only as a cross-check.

## Inventory

Main push 51601585507 (84 Go files changed), job seconds and where they go:

| Lane | Job | Main cost |
|---|--:|---|
| lint-golangci | 905 | one lint step, 829: linux sweep, then darwin sweep, then AppWire sweep |
| race-root / rest | 657 | tests 578; CLI build 121 then CLI shards 188 beside them |
| lint-tagged | 594 | `lint-evenerfuzz` 332, then `lint-eval` 197 |
| web-unit | 563 | vitest 507; typecheck 62 and lint 12 run beside it |
| race-modules / agent-2 | 561 | build 110, shards 190, **then** subpackages 189 |
| race-root / hub | 443 | build 76, shards 294 |
| tests / root | 432 | hub build 127, hub shards 202; root package 259 beside them |
| tests / nonroot | 411 | agent build 88, shards 176, subpackages 68 |
| race-modules / agent-1 | 376 | build 113, shards 199 |
| fuzz | 328 | mostly compiling under `evenerfuzz`; the root and agent packages differ from every other lane |
| race-modules / nonagent | 141 | |

Same lanes by kind of change, over 21 main pushes:

| | Go files changed (7 pushes) | No Go files (14 pushes) |
|---|---|---|
| lint-golangci | 536 to 905 | 80 to 111 in 11 of 14; 236, 590 and 599 in the rest |
| lint-tagged | 429 to 594 | 71 to 117 |
| web-unit | 494 to 709 | 428 to 708 |
| agent-2 | 404 to 561 | 244 to 366, and 632 once |

So warm lint caches work: two warm runs logged `PASS lint-golangci (10s)` and `(14s)`. A six-file change in `agent/execenv` still cost 734, because everything that imports it is analyzed again, once per operating system. Two of the three slow web-only pushes (590, 599) found no Go build cache at all; finding 9 has the cause. The third (236) restored its caches and was not explained.

Slowest Go tests, averaged over the timing rows of five runs:

| Test | s | Why |
|---|--:|---|
| `TestInstallTarget` | 113 | full compile of evener from a fresh directory |
| `TestAppendEntryByEntryMatchesTheReference` | 73 | full window sweep after every appended line |
| `TestCodeModeAgentsE2E_*` (3 tests) | 56, 40, 33 | waiting for a `go build ./cmd/evener` inside the test |
| `TestColdResumeRestoresAReachabilityExcludedToolOnTheChild` | 45 | 3 close deadlines of 15 |
| `TestCorruptSidecarRebuilds` | 24 | full window sweep per corruption case |
| `TestModuleRunner*` (6 slowest) | 13 to 18 each | nested gate runs that link evener-dev |
| `TestColdRestoreRecovers...`, `TestLeasedRequestKeeps...`, `TestInlineDelegate_PostHookStop...` | 15 each | one close deadline each |
| `TestByteBoundMeasurementPassesAreBounded` | 15 | about 600 store commits, each rewriting and syncing the whole file |

Averages are over CI runs that reported the test above the 3-second flat ceiling.

## Findings

### 1. Vitest runs on 2 of 4 cores in CI (high, slow, +4)

- `gate-budgets.sh` `vitest_run_args` asks for 4 workers, minus the one-minute load average, never fewer than 2. `ci.yml` web-unit sets no override.
- Measured: in 14 of 14 downloaded reports, at most 2 of 883 files overlap. The run used here had 588 s of test time plus 343 s of between-file setup over a 469 s window.
- The same bug was fixed for the Go lane: `ci.yml:905-910` sets `LOAD_AWARE_LOAD1: "0"` with the comment "at 1.85 every Go budget came out as 2 of the 4 cores". Commit 4223d79e62 explains it. The race lanes pin their widths by hand. Only web-unit was missed.
- **Fix:** set `LOAD_AWARE_LOAD1: "0"` on the web-unit gate step. No other change.
- **Then:** look at one week of reports for new timing failures, and ask Jesse to reset the `web` wall budget (547 s), which would otherwise be too loose to catch anything.
- **Expected effect:** the same work on twice the workers. Not linear, because typecheck runs beside it for the first minute.

### 2. Four delegate tests wait out the 15-second stop deadline (high, slow, about +10)

- `closeStopJoinContext` (`agent/session_worktree_close.go:326`, called by `agent/delegate_tree_stop.go:872`) gives a delegate stop half of `defaultLaneClosePassBudget` (`agent/jobs.go:278`, 30 s). A test that commits a delegate start and never finishes it pays the full 15 s when the root closes.
- Every run agrees: 45.1 to 45.2, 15.1 to 16.0, 15.0, 15.0 to 15.2.
- Sites: `agent/delegate_cold_resume_restore_test.go:22` (three serial subtests), `agent/delegate_tool_ceiling_reachability_mcp_test.go:345`, `agent/session_compaction_withheld_marker_test.go:845`, `agent/delegate_inline_test.go:1302` (first subtest).
- A neighbor already does it right: `agent/delegate_resource_runtime_test.go:113-116` calls `FailCommittedRestart(started.lease, ...)` before closing.
- **Fix:** settle the generation in the first two tests as that neighbor does. In the leased test, detach the hand-seeded running row before `s.Close()`. The inline test needs its own look: the cause there is inferred from the matching 15 s, not traced.
- These tests also run in the race lanes, so the cost is paid twice. No assertion changes, so no coverage is at risk.
- Do not shorten the budget with `SetLaneClosePassBudget` here: it is process-wide and these tests are parallel.

### 3. Agent race work is split unevenly (medium, slow, about +25)

- agent-1 and agent-2 each run four shards. agent-2 then runs all 61 subpackages by itself: `agent:shards 189.76s`, then `agent:subpkgs 188.81s` (`run-module-tests.sh`, the `AGENT_SHARD_PART` block). Meanwhile nonagent finishes in 141.
- **Fix:** give the subpackages to the nonagent lane. By the numbers above agent-2 falls from about 561 to 372 and nonagent rises to about 330.
- **Must change together:** the runner's part rule, `TestModuleRunnerRunsAgentSubpackagesInOnePartOnly`, the nonagent entry in `cmd/evener-cilanes/lanes.go` (it must then also claim the agent module, or pull requests will wrongly skip it), and the cache comments.
- Running subpackages beside the shards was measured before and made things worse, so do not try that again.

### 4. The two lint lanes are the longest wait for any Go change (high, slow, about +45)

- `make/linting.mk:142` runs three golangci passes in a row in one lane: linux, darwin, AppWire. `lint-tagged` runs two unrelated targets in a row (332 and 197).
- **Step 1:** print a time per pass. The split between linux and darwin is not recorded anywhere, so its size is unknown.
- **Step 2:** run linux plus AppWire in one matrix cell and darwin in another. Same verdicts, nothing dropped.
- **Step 3, needs Jesse:** limit the darwin pass to packages whose file list differs on darwin. `go list` shows 16 of 216 packages and 29 files, but the 16 include `agent` and `cmd/evener-hub`, the two biggest, so the gain may be small. It would also miss a finding that depends on darwin types in a shared file.
- **Step 4:** `lint-eval` vets and lints the whole workspace for nine `eval` files in two packages (`agent`, `agent/internal/contextmgr`). Derive the package list by searching for the build tag. That keeps the property its comment asks for: the next eval file in any module is still covered.
- A new cache kind needs room, and the total is already 9.57 of 10 GB; see finding 9.

### 5. One import makes every gate compile the agent (medium, slow, about -5)

- `run-module-tests.sh` starts each Go lane with `go run ./cmd/evener-dev/bin dev check-gate-flags`: 12.5 to 49.9 s across ten runs, before any test starts.
- `cmd/evener-dev/bin/main.go:18` imports `cmd/evener-fuzz-harvest`, which imports `agent`. By `go list -deps`, the binary pulls in 117 repo packages. Without that import it pulls in 42 and never the `agent` package.
- It also defeats lane skipping: `lanes.go` runs web-unit whenever the dev binary changes, so today any change to the agent package runs the frontend suite for no frontend reason.
- **Fix:** give the harvester its own `main` and drop the subcommand. One caller: `scripts/fuzz/fuzz-drive.sh:211`. Update the usage text, the dispatch test's name list and `building.md`.

### 6. The race lane re-runs the shell-script tests (medium, slow, about +10)

- The root package has no production Go file, only 38 test files and 268 tests. They drive `make`, bash gates and nested `go` commands. Those child processes are not built with `-race`, so the detector sees only the test code. Only three of the 38 files use a goroutine, lock or atomic.
- The same tests run in full in `tests / root`, budgeted at 320 CPU seconds.
- **Fix:** leave `primeradiant.com/evener` out of the race run's package list. The production packages it imports are raced in their own suites.
- Keep `cmd/evener-dev` in the race lane: its shard runner is concurrent production code.
- **Risk check at PR time:** list the root tests that call production code in process and name the raced package that covers each.

### 7. The longest race lane hides its own costs (medium, coverage-tracking, about +15)

- `race-root / rest` prints `PASS . 578.14s` and nothing about which package took it; a green run deletes the log. The same holds for the subpackage phase in agent-2.
- **Fix:** before deleting, print the ten slowest `ok <package> <seconds>` lines in the phase summary. `go test` already wrote them.
- Do this before splitting the lane. Right now nobody can say what to split.

### 8. `TestCodeModeAgentsE2E_*` builds evener inside a test (medium, slow, about +15)

- `realCodeModeEvenerBinary` (`agent/codemode_agents_test.go:41`) runs `go build ./cmd/evener` once per process. The agent runs as 8 processes, so several may build at once while others hold test slots waiting. Tests take 4 s when the build is cached and 33 to 79 s when it is not.
- The hub had this problem and solved it: the shard runner builds once and passes the directory through `EVENER_HUB_LIVE_STACK_BIN` (`cmd/evener-dev/agentshards.go`, `prepareLiveStack`; off for the agent at :139).
- **Fix:** turn it on for the agent and read the directory in the helper, keeping the current build as the fallback for a plain `go test`. Check that the shared build may use the same `CGO_ENABLED=0`.

### 9. Replacing a cache entry leaves a gap that sends other lanes in cold (medium, slow, about +12)

- `go-cache-save` deletes the old entry, then uploads the new one. For those 12 to 16 seconds the kind has no entry, and any run restoring then compiles from nothing. Overlapping main pushes hit it:

| Old entry deleted | Other run's restore finds nothing | New entry saved | Cost to the other run |
|---|---|---|---|
| 09:24:50 (0a3fd462f) | 09:25:02 (fa4a012fc) | 09:25:06 | lint step 386 s on a one-file web test change |
| 09:33:00 (fa4a012fc) | 09:33:06 (20d6307fc) | 09:33:12 | lint step 477 s on a two-file web change |

- Warm, that step takes 10 to 14 s. That is 2 of the 14 web-only main pushes, in one lane; the other lanes and pull requests were not checked.
- Deleting first is deliberate (`.github/actions/go-cache-save/action.yml:48-61`): two generations do not fit in 10 GB. The comment names a failed save as the only cost and misses this one.
- Room is short: 18 entries, 9.57 GB. `testing.md` says to stay under 6 GB, while the action's comment expects about 8.9. The biggest are race-root-rest 1,149 MB, lint-tagged 1,049 and lint-golangci 978.
- **Fix:** in `go-cache-restore`, when nothing matches, wait about 30 s and restore once more. A truly cold run loses 30 s. Findings 4 and 6 also shrink the two biggest entries. Make the two budget figures agree.

### 10. `TestInstallTarget` compiles evener from nothing every run (medium, slow, +1)

- `install_test.go:330` copies the tree to a new temporary directory. Its own comment says a second copy "recompiles evener from scratch" because the build cache is keyed on directory. 106 to 133 s, the slowest test in the suite.
- **Fix to try:** add `GOFLAGS=-trimpath` in `installTestEnv` (:1602). `testing.md` already recommends it so worktrees share cache entries. The assertions are about layout and exit codes, so the flag should not weaken them. Confirm with a warm second run.

### 11. Two index tests repeat a full window sweep (medium, over-testing, about -10)

- `TestAppendEntryByEntryMatchesTheReference` (`internal/transcriptindex/append_test.go:185`) calls `assertAllWindows` after every appended line when not in short mode. Its comment admits "about 30s alone". `TestCorruptSidecarRebuilds` (:456) does one full sweep per corruption case.
- `TestWindowsEqualTheReferenceOnEveryBoundary` (`window_test.go:141`) already sweeps every boundary of every fixture, and the append test still sweeps the final transcript.
- **Fix:** use the existing `assertSampledWindows` at every earlier line in all modes, and in the corruption cases. Drop the short-mode branch.
- **Proof needed:** this depth was chosen on purpose (434c54efd4). Seed mutations in extend-time state (an item count or turn boundary left stale after an append, corrected by the next one) and show the sampled check catches them. If one escapes, keep the sweep for that case.

### 12. Tests that sit out fixed production timeouts (medium, slow, about +15)

| Test | Wait | Fix |
|---|--:|---|
| `job_watch_hub_continuation_recovery_test.go:200` (2 subtests) | 8 each | `job_watch_hub.go:1447` ignores the existing `testOnly.hubWatchRetryDelay`; use it, as :1640 does |
| `internal/acpbridge/vendor_group_test.go:146` | 10 | make `vendorGroupExitTimeout` a variable beside the existing probe seam |
| `cmd/evener-hub/device_pairing_test.go:110` | 5.5 | make the 5 s read deadline (`app_device_pairing.go:36`) a field |
| `agent/acpdelegate/stop_wait_test.go:372` | 5 | make `acpStopBudget` (`fence.go:27`) a controller field |

- Leave `TestProvisionWorker_SkillBatchTimeoutAndDropHandling` alone: its 10 s window was widened on purpose to stop a race-lane flake.

### 13. `hubEndpointConfig.test.ts` spends 22 of 25 seconds testing its own harness (medium, over-testing, about -90)

- Five results exercise only `hubEndpointConfigProbe.mjs`: a stalled config loader, a silent backend, a stalled shutdown, and the outer bound twice. `EVENER_PROBE_*` variables exist nowhere but the probe and this test. `testing.md` says not to test test-only helpers.
- Also reported in `web-widgets-dev-e2e-rest.md`; count it once.
- **Survivors:** the default, refusal, retired-setting and proxy-routing cases, which are the ones that read `vite.config.ts`. Keep the probe's own timeouts.

### 14. The timing budget has drifted and mostly warns (medium, coverage-tracking, 0)

- 39 of 197 measured Go packages have no budget row, `internal/codeworker` and `internal/devtool/testredundancy` among them.
- `cmd/evener-hub/internal/sshconn` is budgeted at 53.4 CPU seconds and used at most 2.2 in six runs. It could get 20 times slower unseen. One named test has a 40 s ceiling and took 0.53.
- One run printed 186 warning lines for root and 56 for nonroot. The four 15-second tests in finding 2 were in that list in every run and nobody acted.
- **Fix:** after findings 1, 2, 10 and 11 land, rebaseline once from CI rows, with Jesse approving any ceiling. Print the ten slowest unnamed tests instead of one line each.

### 15. Smaller cost: a byte-bound test commits 600 times (low, slow, about 0)

- `cmd/evener-hub/internal/hostops/retention_test.go:732` seeds 300 records through two durable commits each, rewriting the whole store every time (10.6 to 18.8 s). Seed the store file once, then make the one commit the test observes.

## Looked at and left alone

- **Hub tests are mostly serial** (288 `t.Parallel` calls for 4,613 tests; 440 `t.Setenv` calls). Process shards already keep about 3.75 of 4 slots busy in the race lane, so converting tests would be a large change for little gain.
- **Agent and hub compile time** (76 to 127 s per lane). It follows package size: `agent` holds 518k lines of tests in one package, compiled in three test lanes. Only deleting tests moves it, which other slices cover.
- **`vmThreads` and per-file isolation** in vitest. The config records why, with measurements.
- **Raising shard counts.** The slots are full.

## Recommended sequence

1. Finding 1 alone, then watch it for a few days.
2. Findings 2, 12 and 13: small test-only or seam changes, independent of each other.
3. Findings 5 and 7: cheap, and 7 is needed to plan the race lane.
4. The cache retry (9), then finding 4 steps 1, 2 and 4.
5. Findings 3, 6 and 8, each touching the gate and its tests.
6. Findings 10 and 11 with their proofs, then 15.
7. Rebaseline the budget (14) last.

By the job numbers above, findings 1, 3 and 4 remove four of the five longest waits. `race-root / rest` (657) is then the longest, and finding 7 says what to do about it.

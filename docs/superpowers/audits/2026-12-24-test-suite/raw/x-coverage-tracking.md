# x-coverage-tracking: how coverage is measured, and how to make it easy to follow

Read-only audit at e07fce9ff7. No suite was run for this report.

## What this report can and cannot say

- **Measured:** only `agent.test.cov` existed, and it is partial. It was last written at 06:49; the root `agent` package was still running after 35 minutes, so its own tests are missing. The module's other packages had finished and are in it.
- **Not measured:** the fuzz track for any module, and both tracks for root, llm, auth and the small modules. The web number is also not measured. **So there is no test-against-union table here.** A static proxy is given instead.
- **Read in full:** `coverage-floor.sh`, `coverage-floors.txt`, `coverage-gaps.sh`, `e2e-cover.sh`, `fuzzcov-ignore.txt`, `coverage.md`, `coverage.mk`, `covstmt.go` in `internal/devtool`, `package-coverage.mjs`, `test-kit.sh`.
- **Sampled:** `ci.yml`, `ios-swift.yml`, `run-module-tests.sh`, `cmd/evener-dev/covstmt.go`, the covstmt tests, `vite.config.ts`, `fuzzing.mk`.

## Verdict

The counting is sound: one Go primitive, deduped by position. Tracking is the weak part. Nothing in CI produces a coverage number, the stored numbers date from August, the local command is easily defeated, and the phone clients have no row.

## Numbers

### Agent module, test track, partial profile

`dev covstmt` on the raw file prints `41945 99764` (42.0%). That figure is wrong for the module, because the root package's tests are missing. Without the root package:

| Scope | Statements | Covered | % |
|---|---|---|---|
| all agent subpackages | 40,977 | 35,973 | 87.8 (lower bound) |
| root `agent` package | 58,787 | 5,972 | not usable |

These are lower bounds: root `agent` tests, other modules' tests and the fuzz track can only add to them. macOS run, so Linux-only paths count as missed.

| Missed | Total | % | Package |
|---|---|---|---|
| 778 | 6,958 | 88.8 | agent/execenv |
| 759 | 3,296 | 77.0 | agent/internal/codemode |
| 700 | 4,622 | 84.9 | agent/mcpauth |
| 303 | 2,809 | 89.2 | agent/sandbox |
| 232 | 2,034 | 88.6 | agent/internal/tool/repair |
| 227 | 2,166 | 89.5 | agent/internal/jobstore |
| 199 | 2,778 | 92.8 | agent/doctor |
| 161 | 1,228 | 86.9 | agent/internal/mcp |
| 151 | 778 | 80.6 | agent/acpdelegate |
| 139 | 693 | 79.9 | agent/schema |

Largest files: `codemode/bridge.go` 300, `tool/repair/explain.go` 185, `mcpauth/flow.go` 171, `mcpauth/transport.go` 169, `codemode/catalog.go` 135, `execenv/securepath_fdops_unix.go` 126, `execenv/read_window.go` 114, `codemode/pool.go` 107.

### Size of each area

Statements counted from source with a small AST script. On the agent module it gives 99,458 against the profile's 99,764.

| Proposed area | Packages | Statements |
|---|---|---|
| agent-core | `agent` | 58,603 |
| agent-packages | `agent/...` | 40,855 |
| hub | `cmd/evener-hub/...` without test helpers | 52,504 |
| daemon-cli | the rest of the root module | 37,602 |
| llm | `llm/...` | 16,277 |
| libs | auth, envvars, identifier, execsupport | 2,236 |
| excluded | dev tools, generators, e2e helpers in the root module | 11,530 |

### Where the test track alone misleads (static proxy)

Lines of test functions reachable only from a `Fuzz*` function, by name references within each directory. The repo total is about 77,000 lines and 527 targets. This measures test code the default gate never runs. It does not measure coverage.

| Lines | Functions | Fuzz targets | Package |
|---|---|---|---|
| 25,978 | 640 | 143 | agent |
| 6,880 | 269 | 3 | cmd/evener-hub/internal/hubcore |
| 4,733 | 117 | 20 | agent/execenv |
| 2,938 | 130 | 4 | internal/launchconfig |
| 2,857 | 83 | 11 | agent/internal/jobstore |
| 2,671 | 62 | 31 | llm |
| 1,691 | 28 | 18 | cmd/evener-hub |
| 1,534 | 51 | 10 | agent/internal/contextmgr |
| 1,275 | 27 | 7 | internal/plugins |
| 1,272 | 47 | 4 | cmd/evener-hub/internal/fspaths |
| 1,224 | 27 | 8 | agent/sandbox |
| 1,200 | 46 | 1 | cmd/evener-hub/internal/appsource |

`hubcore`, `launchconfig`, `fspaths` and `appsource` stand out: large check families behind few targets. Those are the packages whose test-track number to distrust first.

## Findings

### 1. Coverage is never measured in CI, on a PR or on main (high, coverage-tracking)

`.github/workflows/ci.yml` has no coverage step; every "cover" match in the workflows is prose or the word "recovery". `make/coverage.mk:28` says "Local/on-demand; not required CI". Nobody can see a trend, or what a PR did to it.

**Design: one command, one line, one commit status.**

1. `make coverage` prints one row per area: agent-core, agent-packages, hub, daemon-cli, llm, libs, web, client, native, ios-kit. `make coverage AREA=hub` measures the module that area lives in. It extends `coverage-floor.sh` rather than adding a second runner.
2. Area membership is a short text file of package prefixes. `dev covstmt` gains one mode that groups a profile by it. The per-package view stays `coverage-gaps`.
3. CI runs Go root, agent, other Go modules, web, native as jobs outside every required aggregate. The iOS kit number comes from the existing macOS lane. A final job writes the table to the job summary.
4. The same job posts **one GitHub commit status** named `coverage`, always `success`, whose description is the row: `agent 91.2 hub 88.0 web 96.1 ...`. The API caps descriptions at 140 characters; ten short names fit.
5. On a PR the job reads the status of the newest main commit that has one and shows the difference in the summary.
6. `make coverage-history` lists the status for recent main commits through `gh api`.

GitHub keeps commit statuses with the commit, so there is no service, no data branch and no bot commit. A fork PR's token cannot write statuses; the job summary still works there.

Do not add coverage to the existing test lanes. `tests-parts` and `web-unit` feed the timing ratchet (`ci.yml`, "Timing budget" steps), and instrumentation would move those rows.

**Cost for Jesse to weigh:** about five more jobs per run. The cheaper version measures on main pushes only and lets a PR opt in.

### 2. The stored floors describe a much smaller repo (medium, coverage-tracking)

`scripts/coverage/coverage-floors.txt` rows were last blessed on 2026-08-23 (b21db7bd78); only `execsupport` was added since. `coverage-floor.sh` records the root module as 33,141 statements in a comment dated 2026-08-19. It now has about 101,600. So 97.3% is a statement about a third of today's code, printed beside current numbers in the `floor` column.

**Plan:** once finding 1 lands, compare against main's last status and drop the floor column from default output. Keep `CHECK=1` and `BLESS=1`: the October ruling drops the floor as a protected gate and also says no gate tooling is deleted. Whether to retire the two flags and the floors file is Jesse's call.

### 3. One failing test, or a slow host, removes the whole number (high, coverage-tracking)

- `coverage-floor.sh:130-133`: any test failure prints `TEST TRACK FAILED` and moves on. No percentage, though Go had written a profile. In the measured run `agent/command` failed and its statements are still in the profile (78 of 88). The web row already does better: it reports with a "suite FAILED" suffix (`:202-213`).
- The agent track fails on a Mac today: `TestExpand_AtFileMissing` fails alone under the default macOS `TMPDIR` (see `areas/measured-failures.md`).
- `:130` and `:138` pass no `-timeout`, so Go's 10-minute default applies. The root `agent` binary had run 35 minutes here under load when I looked, and only because that run set `-timeout 1h`.
- `e2e-cover.sh` errs the other way: the unit run ends in `|| true`, so a broken run prints a normal-looking combined number.

**Plan:** set a timeout; when a track fails but wrote a profile, print the number with a `PARTIAL` mark and exit nonzero; do the same in `e2e-cover.sh`. Never post a partial number as a status.

### 4. Tests in one module get no credit for code in another (medium, coverage-tracking)

`-coverpkg` is each module's own `go list ./...`. Two functions show as wholly uncovered in the agent profile although root-module tests run them:

- `bucketsForStateGlob` (`agent/doctor/schedules.go:98`, 25 statements), run by `TestRun_SchedulesUsesHubConfigStateGlobAndPrecedence` (`cmd/evener-doctor/main_test.go:871`).
- `FindLogoutServer` (`agent/mcpconfig/config.go:1292`, 39 statements, the largest zero function), called from `internal/mcpresolve/resolve.go:135`, whose tests are `internal/mcpresolve/approval_test.go:14,59`.

Someone working from this list would write tests that exist.

**Plan:** instrument all workspace packages in every module run, then group by area. An area then reports what any test reaches. Do this with finding 5, since it grows the profiles.

### 5. The profile is written 61 times over (medium, slow)

`agent.test.cov` is 299 MB and 4,248,888 lines for 69,653 distinct blocks. Each test binary writes every block. The root module has 107 packages, so its file would be larger.

**Plan:** have the binaries write Go's binary coverage format to one directory and convert once with `go tool covdata textfmt`, which `e2e-cover.sh` already does. Expected form: `go test -cover -coverpkg=... ./... -args -test.gocoverdir=DIR`. I did not run it. Prove that the totals equal the current method on one small module before switching.

### 6. The floor script measures a different test set than the gate (medium, coverage-tracking)

`scripts/lib/gate-surface-lib.sh:5-7` says the gate and the ratchets measure the same surface. `run-module-tests.sh:199-200` and `test-timing-budget.sh:269` skip `GATE_HUB_INTEGRATION_RUN`. `coverage-floor.sh:131` skips only the fuzz names, so its root row also runs the hub's daemon-retirement, deploy and live-stack tests. That makes it slower and exposes it to those failures.

**Plan:** use the same `gate_shard_skip` expression. One line. If hub-integration coverage is wanted, measure it in that lane and union it.

### 7. Dev tools and test helpers count as product code (medium, coverage-tracking)

34 root-module packages (11,530 statements, 11%) are dev tools, generators or test support: `cmd/evener-dev` 2,485, `tools/tool-fluency` 1,744, `internal/devtool/*` 2,708, `internal/appwireswift` 765, `cmd/evener-fuzz-harvest` 714, `test/e2e/*` 667 and others. The agent module counts `internal/agenttest` (364) and `sandbox/sandboxtest` (291). The web row already excludes its fixtures and dev harness (`vite.config.ts:318`).

**Plan:** leave them out of the area file. They stay visible in `coverage-gaps`.

### 8. Native has no coverage number (medium, coverage-tracking)

`mobile-native/vitest.config.mts` has no `coverage` block, `mobile-native/package.json` has no coverage script, and the lockfile names `@vitest/coverage-v8` only as an optional peer. The app has about 89,000 lines of TypeScript under `src`, `modules` and `scripts` that are not `.test.` files, against 164,000 lines of tests.

**Plan:** add `@vitest/coverage-v8` at the version the web app pins (4.1.12), a coverage block that includes all of `src`, and a `test:coverage` script. About 35 lines plus the lockfile. The dependency needs a yes from Jesse.

### 9. The shared client is measured, but hidden inside `web` (low, coverage-tracking)

The brief said appwire-client has no coverage. It has no row of its own, but it is measured: `vite.config.ts:310,317` brings the package into the web run, and `package-coverage.mjs` fails the run if a compiled module is missing. The total merges the two, so a fall in either is diluted.

**Plan:** split `coverage-summary.json` by path into `web` and `client` when printing. About 10 lines; no second run.

### 10. iOS has no number, and only half of it can have a cheap one (medium, coverage-tracking)

`test-kit.sh` runs plain `swift test`; nothing under `ios/`, `scripts/`, `make/` or `.github/` enables coverage.

- **EvenerKit:** 93,340 source lines, 54,305 test lines, tested on macOS on every relevant run. `swift test --enable-code-coverage` gives the number in the lane that exists. Exclude `AppWireTypes/Generated`.
- **EvenerUI:** 36,627 source lines, 4,421 test lines, plus 9,248 lines of simulator tests. CI runs three selections of these on PRs and the Board suite nightly. A number needs simulator runs and would mostly describe which selection ran.

**Plan:** add a `--coverage` flag to `test-kit.sh` and the `ios-kit` area. Label EvenerUI "not measured" in the table.

### 11. Behavior checks that only the fuzz lane runs (medium, never-runs)

The table above: `hubcore` keeps 6,880 lines of checks behind 3 fuzz targets, `launchconfig` 2,938 behind 4, `fspaths` 1,272 behind 4, `appsource` 1,200 behind 1. `FuzzLaunchConfigBehaviorProgram` (`internal/launchconfig/behavior_program_fuzz_test.go`) names 108 `check*` calls; `coverage.md` says 98. CI does run them in the `fuzz` lane, so nothing is untested. A developer running `make test` or `go test ./internal/launchconfig` does not run them, and the test-track number misreports the package.

**Plan:** in those four packages, call input-independent checks from an ordinary `Test`, and keep in the fuzz target only what uses its input. This moves tests; it deletes none. Other slices cover the individual targets. Once done, most of the "two tracks" section of `coverage.md` can go. Run time moves from the fuzz lane to the test lane, so check the timing budget.

### 12. The counting tool preserves a deleted Python script byte for byte (low, over-testing)

`internal/devtool/covstmt/covstmt.go` keys blocks on raw text so that `010` and `10` differ, "because the deleted Python stmt_counts keyed on the raw text". `cmd/evener-dev/covstmt.go:289-375` reimplements Python's `repr()` and `surrogateescape` to print a search pattern. Tests pin all of it: `TestDedupKeyKeepsRawPositionText`, `TestDuplicatePositionStmtCountIsLastWins`, `TestPyReprMatchesPython`, `TestCovstmtGapsInMatchesRunesNotBytes`. The toolchain never writes such profiles.

**Plan:** use `%q` and `strings.Contains`, key on integers, delete those tests. Survivors: `TestDedupesByPosition`, `TestStmtCountsUnionCountsProfilesAsOne`, `TestBlocksReaderMatchesStmtCountsTotals`, and the two gap-report tests with "Python" removed from their names. Seeded mutation: drop the any-hit union; `TestDedupesByPosition` must fail. About -170 lines.

### 13. An incomplete profile looks like a real one (low, coverage-tracking)

`dev covstmt` printed `41945 99764` for the partial agent profile without a word. Nothing in the format says which packages ran.

**Plan:** the runner in finding 1 checks that `go test` finished, and only then counts. Direct `covstmt` use needs no change.

### 14. Uncovered behavior worth a test (medium, coverage-gap)

From the partial profile I listed functions with no covered statement (153 of 3,999, 773 statements). Most are small string methods, helpers, or code that tests elsewhere may reach. These stand out:

| Function | Stmts | Why it matters | Confidence |
|---|---|---|---|
| `parseDarwinPSOutput`, `measureSubtreeRSS` (`agent/internal/codemode/rss_darwin.go:33,19`) | 37 | measures code-mode worker memory on macOS | no test names either; also reported by the agent-mcp slice |
| `readExpandedPendingOutputMeta` (`agent/internal/jobstore/output.go:1353`) | 32 | reads job output while an append and a prune overlap | no test names it; the fuzz track may reach it |
| `recordBoundChallengeOnFailure` (`agent/mcpauth/transport.go:1851`) | 11 | saves the sign-in-again challenge; called from three failure paths | not reached by any finished agent binary |
| `DropSupersededDelivery` (`agent/provenance/provenance.go:190`) | 13 | keeps the watch-loop fuse counting correctly | no test names it; root `agent` tests may reach it through `watch_send_rail.go:892` |
| `LaunchLookupPath`, `AnchorRelativeCommands` (`agent/mcpprobe/anchor.go:40,17`) | 27 | rejects an MCP command found through a relative `PATH` entry | no test names either; CLI and hub tests may reach them |

**Plan:** confirm each against a finished agent, root and fuzz profile first. Then one table per function. About +170 lines at most.

### 15. Coverage docs and comments are wrong in places (low, docs)

- Five comments cite `evener dev coverage-floor`; no such subcommand exists (`cmd/evener-dev/main.go:17-28`). Sites: `gatesurface.go:63` (generates `gate-surface-lib.sh:7`), `coverage-gaps.sh:21`, `test-timing-budget.sh:10,127,180`.
- `coverage.md` gives fixed numbers that nothing refreshes: `appsource` 66.4% and 83.1%, 98 checks, "four modules ... fully covered".
- `coverage.md` calls the command a "ratchet" in its table and "a local report, not a gate" above it.
- `vite.config.ts` cites `scripts/fuzzcov-ignore.txt`; the file is under `scripts/coverage/`.
- `fuzzcov-ignore.txt:21` calls `evener-fuzzcov` a coverage reporter that parses profiles; `cmd/evener-fuzzcov/main.go:13-15` says that part was deleted.

**Plan:** fix with finding 1. `coverage.md` becomes: the command, the areas, how to read the status, how to find gaps.

## Recommended sequence

1. Findings 3, 6 and 15: make the current command give a number reliably.
2. Get one complete run on Linux in CI. It is also the before/after report the October ruling asked for ahead of pruning the coverage-wave files, so do it **before** those deletions.
3. Findings 1, 7 and 9: areas, summary, commit status.
4. Findings 4 and 5 together, with an equality check on one module.
5. Findings 8 and 10: native and iOS kit rows.
6. Finding 14, against the complete profiles. Then 11, 12 and 2.

## Questions for Jesse

1. Measure on every PR (about five more jobs), or on main with PR opt-in?
2. Is `@vitest/coverage-v8` in mobile-native acceptable?
3. After the status exists, retire `CHECK`, `BLESS` and the floors file, or keep them as local tools?

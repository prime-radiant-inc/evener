# Cross-cutting: kits, waits, fuzz lane, CI reach, coverage, layout

Read at e07fce9ff7. Merges the eleven `x-*` slices (186 findings). Nothing was built or run. Lines are estimates unless a count is quoted. Finding ids are shortened: `determinism-3` is `x-determinism-3`.

I opened the code behind all 13 high-severity findings. "Lead check" marks what I confirmed or corrected.

## Health

The base is good. `internal/testwait`, `synctest`, `gittest`, `agenttest`, `hubtest`, `FakeClient` and the storage conformance suite are sound and widely used. No tracked TS test uses skip, todo or only. The Go layers mostly have one exhaustive owner per contract. No product bug was confirmed in these slices.

Five things are wrong:

1. **CI does not run what people think it runs.** 495 plain Go checks sit behind six fuzz selectors, so `make test` and `-race` skip them. The 29 real bubblewrap tests, 36 of 38 Darwin-only tests and 317 of 344 iPhone UI tests run in no job.
2. **Positive waits have private deadlines.** My own scan finds 1,245 two-arm `select` hang guards in the agent and root modules. 360 of them allow two seconds or less.
3. **The fuzz lane is half unit tests.** 46 of 546 targets discard their input, and wrappers replay 1,066 tests that `make test` already runs.
4. **Coverage has no published number.** No workflow measures it, and the stored floors date from August.
5. **Kits exist but are unreachable or missing one primitive**, so tests copy them.

## Size

| Group | Net lines | Already claimed by a per-area slice | New here |
|---|--:|--:|--:|
| A. CI reach | -1,289 | -955 | -334 |
| B. Fuzz lane | -6,083 | -5,595 | -488 |
| C. Waits, clocks, seams | -7,725 | -1,510 | -6,215 |
| D. Go kits | -5,021 | -1,002 | -4,019 |
| E. Oracles | -1,349 | -935 | -414 |
| F. Cross-layer duplicates | -2,012 | -935 | -1,077 |
| G. TS and Swift kits | -4,424 | -2,845 | -1,579 |
| H. Dev-tool tests and docs | -5,870 | -4,391 | -1,479 |
| I. Layout and naming | -3,520 | -100 | -3,420 |
| J. Coverage | +397 | +10 | +387 |
| K. Runtime | +159 | -140 | +299 |
| **Total** | **-36,737** | **-18,398** | **-18,339** |

- The raw sum of the eleven reports is -40,821. About 4,100 lines of that was the same work counted twice inside these slices.
- **When adding areas together, use -18,300 for this area.** The "claimed" column comes from matching locations and titles against the per-area reports, so treat it as plus or minus 2,000.
- About -750 is opportunistic (history comments, Windows branches) and should not get its own PRs. The -1,800 for folding labelled files will shrink as pruning deletes some of them.

## Conflicts resolved

| Question | Ruling | Why |
|---|---|---|
| Channel wait saves -1,000 (`go-test-kits-4`) or -5,000 (`determinism-2`)? | -5,000 for full conversion, about -1,500 from the short guards alone | Lead check: 1,245 sites, 8,812 lines, 5,217 removable. Short guards: 360 sites, 1,501 lines. The -1,000 priced only a partial conversion. |
| `Receive` or `Recv`? | `testwait.Receive[T](t, what, ch) T`, bounded by `BudgetOrCeiling` | `Budget` panics in a synctest bubble. Leave guards in provider goroutines alone, since `Fatalf` is not allowed there. |
| Home for the env scrub: `internal/testenv` (`determinism-12`) or `sandboxtest` (`go-test-kits-7`, `meta-tests-and-docs-8`, `evener-cli-1-17`)? | `agent/sandbox/sandboxtest` | It already imports `envvars` and all three packages can import it. Moving `hubtestenv` whole changes how CLI child processes get their root. |
| Name-filtered tests: +/-30 or -240 lines? | -240 (`never-run-2`) | Unskip them all, then delete the oracle self-tests that `testing.md` forbids. |
| `TestWriteListRoundTrip`: keep or delete? | Add `Provider`, `Model` and `Address` to `TestEntryRoundTripIncludesAppWireEndpoint`, then delete it | Lead check: the survivor sets none of the three today. |
| sshconn and friends need `t.Parallel` (`determinism-1`)? | Dropped until the budget is rebaselined | The evidence was a budget row of 53.38 CPU s. CI logs show about 2 CPU s (`runtime-14`). The row is stale. |
| Fold the deadline audit's 11 fixtures (-150) or delete it (-476)? | Fold now. Deletion is a question for Jesse | The tooling ruling keeps similar audits, and about half of the marker comments sit on context timeouts. |
| Coverage job: each main push, or scheduled? | Nightly plus manual first, then main push once its cost is known | The agent package had not finished after about an hour in the loaded local run. |
| Root test package: leave it (`meta-tests-and-docs-12`) or split it? | Follow `package-boundaries-root.md` | That study looked closer. This area makes no separate proposal. |
| Byte-cursor readers: shared helper? | None now | Two different end-of-data behaviors, and most hosts are due for pruning. |

## Findings by root cause

### A. CI does not reach the tests

- **Checks reachable only through a fuzz selector (high).** `fuzz-and-programs-1`, `never-run-3`, `layout-naming-3`, `coverage-tracking-11`.
  - Lead check: counts are hubcore 265, launchconfig 108, appsource 46, fspaths 40, hubedge 31, hostlock 5. Each selector body is `list[int(selector)%len(list)](t)`.
  - `past_test.go` says its race test "has no assertions of its own" and relies on `-race`. Its only runner is `make fuzz`, which has no `-race`.
  - The required fuzz job does replay the seeds, so ordinary regressions are caught. Race regressions are not.
- **Real bubblewrap tests never run (high).** `never-run-1`. Lead check: `requireRealBwrap` skips under `-short`; `module_test_flags_array` drops `-short` only for module `.`; `tests / root` installs bwrap but runs one agent test by name. `TestEscapeProcAliasing` prints a pid count and never checks it.
- **macOS (high).** `never-run-4`, `determinism-14`. Lead check: every Go job in `ci.yml` is on `ubuntu-24.04`. `hub-lock-proof.yml` runs one hub package, only when that package changes.
- **iPhone (high).** `never-run-5`. Lead check: 344 UI tests, 26 in `BoardTests`, one on PRs. The live step passes a two-test `--filter`; without it `test-live.sh` runs every live suite.
- **Name filter.** `never-run-2`, `fuzz-and-programs-2`. Nine untagged tests match `FuzzTestSkip` and run nowhere.
- **Opt-in and orphan suites.** `never-run-6`, `-7`, `-8`, `-11`, `-12`, `-13`.
- **appsource has no real fuzz target.** `fuzz-and-programs-12`. 29 `json.Unmarshal` calls on remote-hub data; its one registry row is a selector.

### B. Unit tests dressed as fuzzing

All ids here are `fuzz-and-programs-N` unless named in full.

- 3: replays of ordinary tests. 4: ignored or tiny inputs. 5, with `oracles-6`: discarded results.
- 6, 7, 15: scripted programs, fixed exercises and second runs. 8: filesystem fuzzers that run the same store code on both sides.
- 13, 14: duplicate targets. 9: three of five mutation proofs no longer apply. 10, 11, with `never-run-9`: repeated steps.
- 16 to 19, with `go-test-kits-17`: readers, orphan corpora, docs and index-only failure names.

### C. Waits, clocks and seams

- **Hand-written hang guards (high).** `go-test-kits-4`, `determinism-2`, `determinism-3`. Lead check: `expectRelayResync` allows one second, while its sibling needed a race-only floor after issue #2977. `testwait.Budget` says channel helpers should use it, yet there is no channel helper.
- **Elapsed-time verdicts (high).** `determinism-4`. Lead check: the hook test fails only above 350 ms and its own comment puts serial execution at about 200 ms, so serial execution passes. The clamp test waits out a real five seconds.
- Poll loops: `go-test-kits-5`, `determinism-16`. Sleeps as signals: `determinism-7`, `-15`, `-18`. Mixed clocks (issue #9130): `determinism-5`. Voice flake (issue #9243): `determinism-6`. Goal e2e race: `cross-layer-duplication-16`.
- Seams: `determinism-8` (443 variables swapped by hand; one parallel test swaps `os.Stdout`), `determinism-9`, `determinism-13`.
- Tests about tests: `determinism-10`, `-11`, `meta-tests-and-docs-7`, `layout-naming-7`, `meta-tests-and-docs-19`.

### D. Go kits hidden or missing a primitive

`go-test-kits-1`, `-2`, `-3`, `-6` to `-16`, `-18`, `determinism-12`, `meta-tests-and-docs-8`.

### E. Oracles

`oracles-1` to `-5`, `-7` to `-12`, `cross-layer-duplication-15`. The largest is test-only copies of dead production logic (`oracles-1`), which four per-area slices also report.

### F. The same contract proven at two layers

`cross-layer-duplication-1` to `-14`, `-18`, `-19`. The one real gap is `internal/mcpstatus`: a 145-line decision function with no test file (`-6`).

### G. TS and Swift kits

`ts-swift-test-kits-1` to `-16`, `-18` to `-22`. The transport kit is healthy. Data builders are retyped: 28 `ThreadModel` literals and 76 capability sets.

### H. Dev-tool tests and docs

- **Timing comparer tested twice (high).** `meta-tests-and-docs-2`. Lead check: 62 root tests, mostly through bash, against 16 in process. `assertBudgetFailsInEveryMode` runs four postures per value and still looks for a Python traceback.
- **testing.md (high).** `meta-tests-and-docs-4`. Lead check: 2,002 lines, required by `AGENTS.md`. Its Post-Merge Gate section lists three commands; the make target runs nine.
- `meta-tests-and-docs-1`, `-3`, `-5`, `-6`, `-9`, `-11`, `-13` to `-18`, `-20`, `coverage-tracking-12`, `determinism-17`.

### I. Layout and naming

`layout-naming-1`, `-2`, `-4` to `-6`, `-8` to `-15`, `meta-tests-and-docs-12`.

### J. Coverage

- **No measurement in CI (high).** `coverage-tracking-1`, `meta-tests-and-docs-10`. Lead check: no workflow mentions a coverage step.
- `coverage-tracking-2` to `-10`, `-13` to `-15`, `ts-swift-test-kits-17`, `cross-layer-duplication-17`.

### K. Runtime

- **Vitest gets 2 of 4 cores (high).** `runtime-1`. Lead check: `vitest_run_args` calls `gate_budget 4 4`, which subtracts load, with a floor of 2. Only the `tests` lane sets `LOAD_AWARE_LOAD1`. `evener-dev` passes the environment through, so setting it on the web step will work.
- **Lint runs three passes in sequence (high).** `runtime-4`. Lead check: linux, darwin, then AppWire in one recipe. `lint-eval` sweeps the workspace for 9 files in 2 packages.
- `runtime-2`, `-3`, `-5` to `-15`, `never-run-10`, `cross-layer-duplication-10`.

## Target organization

**File scheme.** Name the subject, then the behavior. One topic and one build constraint per file. Shared Go helpers go in `<area>_helpers_test.go` with no build constraint; `TestMain` goes in `testmain_test.go`. TS files are `<Subject>.<behavior>.test.ts(x)` with `<area>TestUtils`. Ban wave, coverage, gaps, branches, issue, phase, round and lane-code labels. No lint: the rule has held since October without one.

**Fuzz rule.** A target whose input only picks a case is a `Test`.

**Lanes.** `make test` runs every deterministic `Test`. `make fuzz` runs seeds of real targets, rapid replay and tagged appwire. One scheduled workflow owns opt-in suites that need no provider key.

**Shared kits.** Every row extends something that exists, except the transcript seeder.

| Kit | Change | Users today | Net |
|---|---|---|--:|
| `internal/testwait` | add `Receive[T]` | 1,245 sites | -5,000 |
| `internal/testwait` neighbour | add `Swap(t, &v, x)`, which calls `t.Setenv` first so a parallel test fails at once | about 475 to 533 exact sites | -1,000 |
| `internal/llmscript` | move only the scripted adapters and builders out of `agent/internal/agenttest`; steps take a context and return an error | about 320 agent files, then root fakes | -890 |
| `internal/testfs` | add `WriteFile`; share the PR with `package-boundaries-root-3` | 13 clones, about 220 pairs | -1,100 |
| `agent/testkit_test.go` | no change; convert callers to `newSession` | 124 full blocks first | -1,000 |
| `fuzz/fault` | add `HookFS`, generalized from `jcpHookFS` | 76 candidate types | -450 |
| `agent/sandbox/sandboxtest` | add `ScrubEvenerEnv(retired ...string)` | 3 `TestMain`s | -90 |
| transcript seeder beside `schematest` | `Seed(t, path, header, turns...)` | about 50 outside agent | -300 |
| `internal/testperm` | move up from the hub | 25, plus 4 copies | -60 |
| `appwire-client/typescript/testing` | `threadModel`, `NO_CAPABILITIES`, `ALL_CAPABILITIES`, `navigationSession`, throwing `flushUntil` | web, native, client | -1,860 |
| `mobile-native/src/vitestSetup.ts` | default module mocks | 203 files | -470 |

`llm` and `auth` keep local waits, because they cannot import the root module.

**Coverage design.** `make coverage` prints one number per area: agent, hub, CLI and server, llm, small modules, web, shared client, native, iOS kit. Dev tools and test helpers are left out. A separate workflow, outside every required aggregate, unions the profiles, writes the table to the job summary and posts one always-success commit status. The iOS number is posted from `ios-swift.yml`. A failed, timed-out or missing package means no percentage for that area.

## Steps in order

Each step is a PR unless it says otherwise. "Proof" is the seeded mutation that must fail in the named survivor. Every deletion PR also carries the `scripts/ops/test-inventory.sh` diff.

### Phase 1. Make CI honest and cheaper

| # | Step and files | Net | Proof |
|--:|---|--:|---|
| 1 | Set `LOAD_AWARE_LOAD1: "0"` on web-unit in `ci.yml`; fix the sentence in `testing.md` | +6 | Read the web row over several runs. If it nears 821 s, take the budget to Jesse in the same PR. |
| 2 | Run bwrap tests non-short in `tests / root` for `agent/sandbox`, `agent/execenv` and `agent/internal/hooks`; fail if they skip. Check the pid count in `escape_test.go` | +15 | Drop the credential mask: `TestBwrapConfinesAndMasks` fails. Drop `--unshare-net`: `TestEscapeNetOff` fails. |
| 3 | Reduce `FuzzTestSkip` in `gatesurface.go` to `SeqFuzz`, `SchemaFuzz`, `FuzzBuildEnforces`; run `make generate`; move the task-aggregate test to an untagged file; extend the rendezvous survivor; delete the oracle self-tests | -240 | Stop writing `Provider`: the rendezvous survivor fails. Return the wrong current task: the moved test fails. |
| 4 to 8 | Turn scenarios into `TestX`, one PR per package: launchconfig, fspaths, hubedge with hostlock, hubcore, appsource. Drop selector files and registry rows 217, 219, 338, 459, 460, 462, 467. appsource also gains a JSON decoder target, or `fuzz-gap-check` fails | -550 | launchconfig: a mutation that passes `-run '^(Test\|Example)'` today and fails after. hubcore: drop the `UpdateMeta` copy-on-write and the renamed test fails under `-race`. |
| 9 | Split `lint-golangci` into two matrix cells, print a time per pass, derive the `lint-eval` package list from the tag. `make/linting.mk`, `ci.yml`, `cmd/evener-cilanes/lanes.go` | +45 | An eval file added to a new module must be linted. An empty tag search must fail. |
| 10 | Exclude the root tooling package from race runs only; print the ten slowest packages per lane; move agent subpackages to the nonagent race lane. `run-module-tests.sh`, `make/testing.mk`, `lanes.go` | +70 | With the variable unset, the root package is still in `tests / root`. A race seeded in one in-process production package fails in that package's lane. |
| 11 | Settle the four 15-second delegate closes. Trace the inline test before touching it, since it could be a product stall | +10 | Assertions unchanged. |
| 12 | Small speedups, two or three PRs: `-trimpath` in `install_test.go`, sampled window sweeps, injected timeouts, harvester split from `evener-dev`, cache-restore retry, code-mode prebuild; delete the self-tests in `hubEndpointConfig.test.ts` | -57 | Stale item count and stale turn boundary fail the sampled sweep. Drop the prebuild if the lane does not shorten. |
| 13 | Drop the live-provider loop and the repeated fuzz steps; run the parser limit tests in short mode; run the integration example test; delete the nine eval-only self-tests | -289 | Add a type error to a tagged agent file: the seed replay build fails. |

### Phase 2. Waits and kits

| # | Step and files | Net | Proof |
|--:|---|--:|---|
| 14 | Add `testwait.Receive`; convert the 360 guards of two seconds or less, starting with the relay suites and `internal/appserver`; delete `relayResyncTimeout`, its floors and two helper tests. Keep `raceDetectorEnabled` | -1,560 | Drop one send per package: the test fails naming its wait. |
| 15 | Convert the rest by package: hub, agent, appsource, appwire, sshconn, cmd/evener. Remove `TRIPWIRE` comments on converted guards. Several PRs | -4,000 | Same, once per package. |
| 16 | Convert parent-side poll loops in the same files as 15; delete helper self-tests | -760 | Hold the awaited state back: the test fails with its description. |
| 17 | Fix elapsed-time verdicts: hooks, cron, launch error, prober, close warning, clamp, device | -20 | Run hooks serially: the barrier test fails every time. |
| 18 | Use one clock in `session_model_call.go` and `session_lifecycle.go`; move `TestRoundTimings_Emitted` into package agent (issue #9130) | +20 | Drop one phase from the subtraction: the phase-sum check fails. |
| 19 | Diagnose issue #9243; replace lock sleeps with a hook; move silence windows to synctest | +35 | Move each check outside its lock: the test fails every run. |
| 20 | Delete `agent/deadline_sweep_residue_test.go`; fold the deadline-audit fixtures | -355 | Make the progress timer fire once: `TestProgressTimerFiresPeriodically` fails. |
| 21 | Widen the scripted engine in place, delete the contextmgr and session copies | -440 | Return nil in place of `ctx.Err()`: shutdown tests fail. |
| 22 | Move the engine to `internal/llmscript` (move only, with registry rows), then convert the CLI, server and hub fakes | -450 | Name the wrong tool in a reply: converted tests fail. |
| 23 | Small kits: env scrub, `testperm`, `testfs.WriteFile` clones, TLS helper, `FakeEnv` embeds, git runners; delete `appwiretest.ScriptedTransport` | -1,981 | Skip one variable in the scrub: its own test fails. Break each client path: `appwire/client_test.go` fails. |
| 24 | Add `Swap`; convert hub, plugins, execenv and cmd/evener | -1,000 | Calling it from a parallel test fails. |
| 25 | Convert `NewSession` blocks and hub dial blocks; add the transcript seeder | -1,700 | Break the setting under test once per batch. |

### Phase 3. Prune

| # | Step | Net | Proof |
|--:|---|--:|---|
| 26 | Pure replay files (`llm`, `auth/openai`, package unions, appwire sweep) the eight appwire seams, and fuzz-only production seams with no writer left | -1,460 | One break per package fails in `make test`. |
| 27 | Seed100 files, fluency coverage and dead helper copies in one coordinated series with `agent-session-tools-exec-1`, `agent-jobs-watch-transcript-2-10`, `go-rest-4-2` and `agent-cov-fuzz-files-1` | -1,650 | Make `waitDrainWake` ignore a store fault: the ported test fails. Accept a bad sandbox mode: `delegate_runtime_covtest4_test.go` fails. |
| 28 | Ignored-input targets and scripted programs, following the slice reports. Port asserting arms first | -2,480 | Skip the unlock rollback after a failed create: the named test fails. |
| 29 | OS-against-memory fuzzers. Strengthen the survivors first | -900 | Drop the last task on save: `FuzzTaskStore` fails. It would pass today. |
| 30 | Duplicate fuzz targets, corpus orphans, docs, and three re-derived mutation patches | -153 | Each patch turns its named target red. |
| 31 | `HookFS`, after the prune. Stop if the first package is not net negative | -450 | Remove the error check after the failed operation. |
| 32 | Go oracle work, folded into the owning slices | -849 | Drop one validation branch: its row is accepted and fails. |
| 33 | Cross-layer duplicates, about eight PRs. Start with the `mcpstatus` table, then outbox conformance, credentials, repair explanations, pending-ask | -2,012 | `insufficientScopeIssuerChanged` always false: the new table fails. Drop the `onlyAttempted` guard in SQLite: conformance fails on native. |
| 34 | mergeq fixture and fakes; timing-budget twins; maketargetsdoc wave; shard replay table; small audits. One PR each | -4,090 | Per comparer rule: the new in-process row fails. Drop each forwarded flag: the kept shell test fails. |
| 35 | Delete the finished import rewriter (needs Jesse) | -945 | Add a path-spelled import: `lint-package-imports` fails. |

### Phase 4. TS and Swift kits

| # | Step | Net | Proof |
|--:|---|--:|---|
| 36 | Capability constants, then `threadModel`, then `wireThread` | -1,480 | Break the component branch each fixture feeds. |
| 37 | Navigation rows and store seeding | -690 | Same. |
| 38 | Native mock defaults, FakeClient ports, storage and deferred copies | -800 | Rename one RPC in a production caller: the migrated suite fails. |
| 39 | Lifecycle installers, viewport stub, throwing `flushUntil`, sockets, storage pilot, generation echo, real-clock sleeps past settle windows | -1,125 | Disable the stale-read discard: an overlapping-read test fails. |
| 40 | Swift clock, waits, persistence hook, demo fixture; three helper-test deletions; activity kit | -369 | Make the refresher fetch when it should not: the converted test fails. |

### Phase 5. Coverage you can track

| # | Step | Net |
|--:|---|--:|
| 41 | Fix the script: explicit timeout, no number for a dead package, the same skip as the gate, stale command names, web globs, client row split out | +27 |
| 42 | Areas, cross-module instrumentation, `make coverage`, nightly workflow and status | +255 |
| 43 | iOS kit number, then native (new dev dependency) | +65 |
| 44 | mcpauth reauth table, once complete profiles confirm the gap | +50 |
| 45 | Drop Python parity from covstmt | -185 |

Steps 41 to 44 land after phase 1, in parallel with phase 2. A before-and-after report is wanted before the big prunes.

### Phase 6. Layout, last

| # | Step | Net |
|--:|---|--:|
| 46 | Split `testing.md` into a short policy and reference pages; delete the serial-prefix doc; new layout rules; dead citations | -640 |
| 47 | Fold or rename labelled files, one PR per subject. `cov_intg_mcp` keeps its `!short` constraint | -1,800 |
| 48 | Move the roughly 25 most-used helper groups and `TestMain` files | 0 |
| 49 | Fold one-scenario families (session_ask_fence, session_notes, app_threadread, thread_envelope and others) | -1,330 |
| 50 | Split files over 2,500 lines, under the approved W2-19 rule | 0 |
| 51 | Move the 124 agent tests that use no agent symbol | 0 |
| 52 | Rebaseline `testing-budget.json` from CI rows; replace per-test warnings with a ten-slowest list | +85 |

Order inside this phase matters: prune, fold, move helpers, split. Move-only PRs show an empty inventory diff.

### Any time

macOS seatbelt job (+40 with the two opt-in fixes), iOS nightly matrix (+25), scheduled opt-in workflow (+75). Clean Windows branches (-350), history comments (-400) and hand-written project ids only in files already open.

The numbered steps sum to -36,127. Adding these any-time jobs (+140) and the opportunistic cleanup (-750) gives the -36,737 total.

## Questions for Jesse

1. **macOS job.** `testing.md` calls the seatbelt suite manual. May a path-filtered PR job run it? The two known `agent/command` failures need fixing first.
2. **Root tooling package in the race lane.** Drop it? Its subjects are child processes the race detector cannot see.
3. **Darwin lint.** Limit it to the 16 of 216 packages whose file lists differ? It could miss a darwin type error in a shared file.
4. **Deadline audit.** Delete it once `Receive` lands?
5. **Finished import rewriter.** Delete it? Its header says it is a one-time tool.
6. **Native coverage.** Approve `@vitest/coverage-v8` in `mobile-native`?
7. **Provider-backed live suites.** Schedule them, or leave them manual?
8. **Token palette drift.** Nothing checks it since #8891, and `design-system.md` says something does. Restore a check or correct the doc?

## Leave alone

- Real fuzz targets: LLM stream differentials, patch and path targets, store fault targets, rapid state machines, `session_queue_lifecycle_program`.
- All gate tooling, `CHECK=1` and `BLESS=1`, and `run-module-tests.sh` as bash.
- `mutationDispatcher.test.ts` in the web app. Moving it needs a new fake storage adapter.
- Attempt-logging, listing and protocol provider fakes. They test what a script cannot.
- Recording, Stat-time, torn-write and crash-model filesystems.
- Fakes in `agent/execenv` (import cycle) and wrap-around byte readers (saved corpora depend on them).
- `flushIndexedDBUntil(() => false)`. It pumps real storage transactions.
- The Swift UI sleeps at `TranscriptTests.swift:1281` and `:2048`. A query there would change the layout under test.
- `TestSignalStopProgressLockedFull`. It guards a deadlock.
- Absence windows on real sockets, until each has a later marker to wait on.
- The other 375 one-test files. Many are real single topics.
- Coverage-labelled tests that check unchanged state after a refusal. Rename and keep them.

## Limits

- No suite was run. Every removal still needs its mutation shown failing.
- Coverage rests on one partial agent profile, so there is no trustworthy gap ranking yet.
- CI timings come from logs the slices read. Speedups are arithmetic.
- Outside the high-severity items I relied on the slices' verification passes.

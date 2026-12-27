# Area report: the packages below `agent/`

Scope: everything under `agent/` except `package agent` itself. That is 824 test files, 255.5k test lines and about 5,150 `Test` functions, against 114k production lines, at commit e07fce9ff7. Member findings are in `verified/<slice>.json`; ids here are shortened:

| Short id | Slice |
|---|---|
| ex1-N, ex2-N | agent-execenv-sandbox-1, -2 |
| mcp1-N, mcp2-N | agent-mcp-1, -2 |
| int1-N, int2-N | agent-internal-1, -2 |
| sub1-N, sub2-N | agent-subpackages-1, -2 |

This was reading, grep and arithmetic on the existing measurement files. No tests, mutations or builds were run. Line changes are estimates. Every deletion still needs its mutation proof in the PR.

## Health

**The tests are good and there are too many lines of them.** Most assert typed errors, real files, on-disk bytes or wire traffic. The deduplicated plan removes about **29,800 lines (12%)** while adding tests for the gaps found.

What holds it back, largest first:

1. The same scenario or setup is written out many times: one function per table row, or 40 to 60 lines of fixture per case.
2. Fixed scenarios are registered as fuzz targets, so `make test` never runs most of them.
3. Coverage-wave files sit beside the behavior tests they repeat.
4. A few tests cannot fail for the property in their name.
5. Real kernel sandbox enforcement, the riskiest behavior here, has almost no CI run on Linux or macOS.

### Coverage

From `agent.test.cov` (the `-short` test track, run on macOS) and `agent.fuzz.cov` (fuzz seed replay). I merged repeated blocks per statement. Credit crosses packages.

| | Statements | Test track | Test + fuzz | Fuzz only |
|---|--:|--:|--:|--:|
| All of this area | 40,989 | 89.8% | 90.7% | **384** |
| `sandbox` | 2,809 | 91.0% | 93.7% | 75 |
| `internal/jobstore` | 2,166 | 90.8% | 93.1% | 49 |
| `internal/tool` | 1,580 | 95.8% | 98.6% | 44 |
| `execenv` | 6,958 | 90.1% | 90.7% | 42 |
| `internal/contextmgr` | 1,727 | 94.4% | 95.7% | 21 |
| `plugin` | 619 | 91.3% | 94.2% | 18 |
| `internal/mcp` | 1,228 | 87.2% | 88.4% | 14 |
| `mcpauth` | 4,622 | 84.9% | 84.9% | 0 |
| `internal/codemode` | 3,296 | 82.5% | 82.5% | 2 |
| `doctor` | 2,778 | 93.4% | 93.8% | 12 |

- **All the fuzz targets together add 384 statements, under 1%.** The fixed-scenario programs can go without a large coverage loss, provided their unique assertions move first. Statement coverage does not show whether an outcome was checked, so the per-program lists of assertions to keep still decide.
- **Some of those 384 matter.** `quotedIncludePathValue` (`agent/sandbox/gitdir.go:538`) parses quoted git `include` paths so that an escaped quote cannot bypass include protection. Its only assertions are in the tagged `fuzz_policy_assembly_test.go:389`.
- **Limits.** Linux-only files are absent. `FuzzRuntimeBoundaryEdges` and `FuzzSecurePathEdgeContractProgram` replay only on Linux (`scripts/fuzz/run-fuzz.sh:36-41`), so the `execenv` fuzz-only figure is low. The fuzz track had two failing targets.
- **Weakest packages:** `mcpprobe` 76.4%, `hostresources` 79.0%, `acpdelegate` 80.6%, `codemode` 82.5%.

### Slow spots

Package times are from a host at load 35 to 40, so use them only for ranking: `doctor` 58 s, `execenv` 58 s, `htmlapps` 21 s, `sandbox` 18 s. `doctor` is mostly eight audit cap tests (37.6 s) whose fixtures sync every record. The checked-in timing budget gives `doctor` about 4 s, so expect a much smaller gain in CI.

## High-severity items

I opened the code behind each of these.

| Item | Result |
|---|---|
| int1-1: hook concurrency test passes when hooks run serially | **High, kept.** Two hooks each sleep 100 ms and the test allows 350 ms (`agent/internal/hooks/hooks_test.go:394-430`). Its own message says serial is about 200 ms. Same item as x-determinism-4. |
| ex2-15: macOS sandbox has no CI run | **High, kept.** Every Go job in `ci.yml` is Ubuntu. The one macOS Go job tests only `hostlock` (`hub-lock-proof.yml:35`). Same item as x-never-run-4. Reverses a documented choice, so it needs Jesse. |
| x-never-run-1: real bubblewrap tests run in no CI lane | **High, belongs to this area though no slice reported it.** `requireRealBwrap` skips under `-short` (`agent/sandbox/bwrap_integration_test.go:20-24`). The only CI step with bubblewrap for this module selects one test by name (`ci.yml:875-887`). |
| mcp1-1, mcp1-2: OAuth manager and login-flow setup | **High, kept, for size.** About 60 setup lines come before the behavior in each case at `agent/internal/mcp/oauth_session_test.go:37-98` and `:141-200`. `agent/mcpauth/flow_test.go` is 5,062 lines with 58 `newFlowTestService(` mentions. No bug is hidden. |
| int1-3, int1-4: jobstore and contextmgr programs | **Lowered to medium.** They are fixed scenarios with some discarded results. The seeds replay in the required fuzz job, and `task8_strategy_fuzz_test.go` is untagged, so `make test` runs it too. The same shape is medium in ex1-8, ex2-9 and sub2-1. |

## Findings by root cause

### A. Tests that cannot fail for what they claim

- Members: int1-1, int1-2, int1-9, int1-17, int1-22, int2-4, ex1-14, ex1-16, ex2-4, ex2-18, mcp1-5, mcp1-6, mcp1-13, mcp1-18, mcp2-4, sub1-5, sub2-2, sub2-3, sub2-16, sub2-21.
- Worst cases besides int1-1:
  - The breaker test looks for the word "repeated", which the nudge never contains (`breaker_repetition_hash_test.go:84`, `breaker.go:378`).
  - The sandbox test named for judging the opened directory never opens one (`sandbox_content_roots_test.go:96`). The real check is at `securepath_fdops_unix.go:168-173`.
  - The "after logout" refresh test never logs out, and its title contradicts the contract (mcp2-4).
  - `FuzzTaskStore` avoids the input for a bug that is already fixed (sub2-2).
- **Do these first.** Later deletions name some of these tests' replacements as survivors.

### B. Behavior that no lane, or the wrong lane, runs

- Members: ex2-15, x-never-run-1, ex1-22, mcp1-4, mcp1-19.
- `rss_darwin.go` enforces the code-mode memory ceiling on macOS and has 0 of 37 statements covered.
- `grepLines` and `setTimeout` are advertised to the model, but no test calls them or `clearTimeout`.

### C. Fixed scenarios registered as fuzz targets

- Members: ex1-8, ex2-9, int1-3, int1-4, int1-5, int1-6, int1-7, int2-3, mcp1-8, mcp2-12, sub1-7, sub2-1, sub2-12, sub2-14. Cross-cutting twins: x-fuzz-4, -6, -8, -14 and x-determinism-9.
- Same fix for all: move the unique assertions to untagged topical tests, delete the file and its registry row, then remove any production seam nobody else uses.
- Real fuzzers stay.

### D. One contract, one function per row

- Members: ex1-1, -2, -3, -4, -5, -6, -7, -10, -12, -13, -23; ex2-1, -2, -5, -6, -7, -10, -13; int1-8, -10, -13, -14, -16, -19, -20, -21, -28; int2-1, -6, -8, -9, -10, -12, -13, -14, -15; mcp1-10, -17; mcp2-3, -5, -6, -8, -9; sub1-1, -3, -6, -8, -9, -12, -15; sub2-4, -6, -7, -8, -9, -10, -11, -20.
- Largest single block: 128 `oneOf` explanation tests. At least 32 use validator locations that cannot occur (int2-1).
- Extra item found while checking: `TestAssertResolveRejectsOverBroadGrants` runs the whole contract table again against the real resolver (`agent/sandbox/contract_test.go:205-208`). `TestContractMatrix` makes the same call. Delete those four lines and keep the rejection half.

### E. Setup rebuilt instead of shared

- Members: mcp1-1, -2, -3, -9, -11, -15, -16, -21; mcp2-1, -2, -7, -11; ex1-9, -11; ex2-3, -12, -14; int1-15, -18, -27; int2-11; sub1-13; sub2-5, -17, -18, -19.
- Most of the saving comes from helpers that already exist and are not used.

### F. Serial or oversized without need

- Members: ex1-17, ex1-18, ex2-17, int1-25, mcp1-7, mcp1-14, mcp1-22, mcp1-23, mcp2-10, mcp2-15, sub1-2, sub1-10, sub1-11.

### G. Wording used as the check

- Members: ex1-15, ex2-11, int2-7, mcp1-24, mcp2-14, sub1-14, sub2-13.
- Fix these in the PR that already touches the file. Four sites have no typed cause today and need a small production change first: near-match edit location, symlink refusal, task blame ids, and the untrusted-command refusal in `mcpconfig`. Until then keep their text check, because dropping it leaves a test that cannot fail.

### H. Names, history comments, file size and dead symbols

- Members: ex1-19, -20, -21; ex2-8, -16; int1-11, -12, -23, -26; int2-5; mcp1-12, -20, -25; mcp2-13, -16, -17; sub1-4, -16; sub2-15, -22.
- Do the renames inside the PR that folds each file. Pure file splits go last.

### Dropped or not counted

- **int2-2 (rewrite the `explain.go` checker, -900) is ruled out.** Decision Q18 and roadmap W2-09 say the example-synthesis family stays and name `candidateSatisfies`. The finding gives a real argument, since review rounds kept fixing keywords the private validator got wrong. That is Jesse's call; it is not in this plan.
- **int1-24 was refuted.** The 129 MiB journal line test is cheap and guards against a removed 128 MiB cap coming back.

## Conflicts reconciled

| Conflict | Resolution |
|---|---|
| ex1-8 moves a process fake because `runtime_edges_fuzz_test.go` uses it; ex2-9 deletes that file | Convert the ex2-9 `execenv` programs first. Then no shared fake is needed. |
| ex1-3 updates `runtime_edges_fuzz_test.go` when it removes the environment wrappers | Do it after that file is gone. |
| ex2-9 may drop the `secureWrite` seam; ex1-22 needs it | Keep `secureWrite`. ex1-22 supplies the behavior test that justifies it. |
| int1-3 and int2-3: the jobstore union file uses four `jcp*` doubles from the lifecycle file | Delete both files in one PR. |
| x-go-test-kits-6 would build a shared hook filesystem from `jcpHookFS`; int1-3 deletes its only two users | Do not build it for this area. Use the existing `fuzz/fault` package. Decision G7 is also phasing out `afero`. |
| int1-4 deletes the only full check of the summarizer prompt | int1-17 lands first. |
| sub2-1 and sub2-12: each deletes the other's survivor in `provider` | One PR. |
| int2-3 relies on an output-store test that int2-12 folds | Keep `output_test.go:1045` as a named row. |
| int2-1, x-cross-layer-duplication-7 and agent-session-tools-rest-12 all touch the explanation tests | The `repair` package gets one table driven by the real validator. `package agent` keeps only rows that pin `offendingField` and `offendingKeywordLocation`. |
| int1-9 first proposed `testperm`; mcp1-15 moves it | The live-handle fix does not need `testperm`. |
| Four findings move or copy the permission probe | One move, counted once (mcp1-15). |
| ex2-18 and ex1-16 both edit `grep_cancel_unix_test.go` | One PR (step 3). |
| mcp2-1 converts handlers that mcp2-3 deletes | mcp2-3 first. |

## Target organization

**Rules**

- One contract has one table, in a file named for the behavior.
- A unit scenario is an untagged `Test`. A `Fuzz` target must have input that changes what production does, and a check on the result.
- Each package has at most one `<area>_helpers_test.go` per topic. Topical files do not define helpers that other files use.
- Where two implementations exist (plain and sandboxed, ripgrep and native), one test body runs once per implementation.

**Shared kit: adopt first, add little**

| Need | Use |
|---|---|
| Wait for a condition | `internal/testwait.Until` (exists) |
| Wait for one channel value | `testwait.Receive`, promoted from `awaitValue` in `agent/mcpauth/oauth_helpers_test.go:171`. Owned by x-go-test-kits-4. |
| Host ignores permission bits | Move `cmd/evener-hub/internal/testperm` to `internal/testperm` |
| Fail the k-th filesystem call | One small `fault.FailAt(k)` in `fuzz/fault`. Replaces `faultPlan`, `failAtPlan`, `taskFaultPlan` and the inline byte plans. |
| FIFO deadline guard | `withinFIFODeadline` and `mkfifoAt` in a Unix file in `internal/testfs`. Callers: `plugin`, `internal/plugins`, `skill`, `memorypages`. |
| Fake clock and concurrency proofs | `testing/synctest` (already common) |

**Package-local helpers to add**

| Package | Helper |
|---|---|
| `internal/mcp` | `oauth_helpers_test.go` with one manager fixture; one canned-tool server builder |
| `mcpauth` | `flow_helpers_test.go`; a gate on the scripted OAuth server's responses |
| `internal/codemode` | `bridge_helpers_test.go` with one scripted worker |
| `execenv` | `nativeGrepEnv`, beside the existing `rgFakeRgEnv`, in a file with no Unix tag |
| `sandbox` | one policy builder, one content-root builder, one structural checkout and one structural linked worktree |
| `mcpconfig` | `config_helpers_test.go`, mostly moved code |
| `transcript` | `transcript_helpers_test.go` with one strict entry reader |
| `internal/jobstore` | `newOutput(t, cap, chunks...)`, which registers Close |

A cross-package OAuth server kit (mcp1-16) comes last, and only for the scripted server, metadata and certificate client. It must not import `mcpauth`, or `mcpauth`'s own tests form an import cycle.

## Steps

Each step is one PR unless noted. "Proof" gives the main seeded mutation and what must fail; the verified JSON has the full list. Every fuzz step also removes registry rows and compares test-plus-fuzz coverage before and after.

### Phase 1: make the checks real

| # | Step | Files | Net | Proof |
|--:|---|---|--:|---|
| 1 | Fix oracles in `hooks`, `installid`, `delegatestore`, `contextmgr`, `tool` (int1-1, -2, -9, -17, -22; int2-4) | `hooks/{hooks,exitcode}_test.go`, `installid/lock_unix_covtest_test.go`, `delegatestore/store_covtest_test.go`, `contextmgr/cov_w3sub_context_manager_test.go`, `tool/breaker_repetition_hash_test.go`, `jobstore/store_cursor_covtest_test.go` | -105 | Run hooks in a serial loop; always report no lock contention; drop the 80k digest cap; always count a body as repeated (`TestBreakerDispatch_ChangingBodyIsNeverNudgedOrParked` fails) |
| 2 | Fix oracles and gaps in MCP and code mode (mcp1-4, -5, -6, -13, -18, -19; mcp2-4) | `singlecall/complete_test.go`, `mcp/cov_reconnect_test.go`, `mcpauth/{discovery,transport_session}_test.go`, new `codemode/rss_darwin_test.go`, `internal/codeworker/worker_test.go`, `codemode/bridge_test.go` | +30 | Elect waiters one at a time; remove the waiter's cancel case; drop the 1024 multiplier; make `clearTimeout` do nothing. If mcp2-4 cannot be made to fail reliably, delete it (survivor `transport_challenge_test.go:1053`) |
| 3 | Fix oracles and gaps in `execenv` (ex1-14, -16, -22; ex2-4, -18) | `sandbox_content_roots_test.go`, `read_window*_test.go`, `read_bounded_ctx_test.go`, `grep_cancel_unix_test.go`, `rg_capture_test.go`, `local_test.go`, `detach_test.go`, `dispose_scratch_unix_test.go` | -35 | Delete the check after open in `rootFd`; check cancellation only on entry; leave the temporary file after a failed write |
| 4 | Fix oracles in `transcript`, `task`, `provenance`, `events`, `schema` (sub1-5; sub2-2, -3, -16, -21, -22) | `writer_failures_test.go`, `failures_fuzz_test.go`, `store_crud_fuzz_test.go`, `provenance_fuzz_test.go`, `kind_of_test.go`, `snapshot_revision_flock_unix_test.go`, `snapshot_observed_by_test.go`, `snapshot_flock_unix.go` | +12 | Count a failure before the write settles; run task updates on the live store; skip the cross-process lock |

### Phase 2: small kits and cheap speed

| # | Step | Files | Net | Proof |
|--:|---|---|--:|---|
| 5 | Move `testperm`, delete its copies (mcp1-15, mcp2-11, sub2-19) | `internal/testperm`, 25 importers, `mcpauth/{store_unix,logout,flow}_test.go`, `mcp/oauth_recovery_test.go`, `sandbox/mcp_oauth_mask_test.go`, `plugin`, `memorypages`, `testing.md` | -80 | Helper move; its own tests cover it |
| 6 | FIFO guard into `internal/testfs` (sub2-17) | `plugin`, `internal/plugins`, `skill`, `memorypages` FIFO tests | -65 | Open the FIFO without the nonblocking guard; each caller fails at its deadline |
| 7 | Remove fixed waits and oversized fixtures (sub1-2, -10; mcp1-7, -22, -23; ex1-17; the contract rerun in D) | `doctor/{testhelpers,sessions}_test.go`, `acpdelegate/stop_wait_test.go`, `mcp/{manager.go,oauth_recovery_test.go}`, `codemode/workspace_test.go`, `execenv/grep_arm_parity_unix_test.go`, `sandbox/contract_test.go` | -14 | Remove the cancel branch in `cancelAndSettleRun`; remove the cleanup timeout; skip the quota check |

### Phase 3: retire the fixed-scenario fuzz programs

| # | Step | Files | Net | Must move first |
|--:|---|---|--:|---|
| 8 | `execenv` edge and runtime programs, then the `sandbox` assembly program; two or three PRs (ex2-9) | `securepath_edge_program_fuzz_test.go`, `runtime_edges_fuzz_test.go`, `fuzz_policy_assembly_test.go`, seams in `securepath_fdops_unix.go`, `local_probe.go`, `gitpath.go`, `bwrap.go`, `gitdir.go`, `resolve.go`, `run-fuzz.sh:39-40` | -850 | **The quoted-include table**, `mapOpenErr` and `toFsErr` mapping, granted-parent refusals, atomic-write cleanup, assembly tables |
| 9 | Four more `execenv` programs (ex1-8) | `process_runtime_`, `gitpath_`, `local_operations_`, `local_edge_program_fuzz_test.go` | -1,000 | Exit codes 127 and 1, signal once, `DetachAfterStart`, submodule call order, virtualenv roots |
| 10 | `jobstore` lifecycle and union, `tool` and `sessionlog` unions (int1-3, int2-3) | the four files; seams in `registry.go:1621`, `output.go:1153`, `sessionlog.go:46` | -1,360 | Read, seek and close faults not already in `output_fault_test.go`; short-write store; unmarshalable tool state |
| 11 | `contextmgr` (int1-4), after step 1 | `manager_lifecycle_program_`, `global_tails_`, `task8_strategy_fuzz_test.go` | -1,050 | Blocked log path, best-effort append, no second route after an ordinary error, log persistence. Use sentinel tokens for prompt checks |
| 12 | `hooks`, `agenttest`, `goal` (int1-5, -6, -7) | `runner_program_fuzz_test.go`, `agenttest/{env_deny_test,program_fuzz_test,global_tails_fuzz_test}.go`, `goal/lifecycle_program_fuzz_test.go` | -1,560 | `UpdatedInput` merge across hooks, `terminalSequence` on three events, canceled hook, blank session-start kind |
| 13 | `plugin`, `skill`, `schema`, `task`, `provider`; one PR per package (sub2-1, -12) | the five program files, `profile_overrides_fuzz_test.go`, three `provider` coverage files | -1,240 | The per-package lists in sub2-1; the `provider` nil guards and copy checks |
| 14 | OS-against-memory differentials (sub2-14) | `{transcript,task,schema}` persistence fuzzers | -520 | Reload equals live state, torn tail, second save, no stray temporary file; one real-disk rename per package. The `jobstore` twin goes too, but x-fuzz-8 counts it |
| 15 | `mcpconfig`, `mcp`, `diagnostic` (mcp1-8, mcp2-12, -13, sub1-7) | `discovery_program_`, `manager_program_`, `diagnostic_program_`, `package_union_fuzz_test.go`, two `cov_s5` files | -629 | Four-layer name precedence; closed and reconnecting gates; the full keyword and override tables |

### Phase 4: fold and share, by package

These can run in parallel across packages. Within a package keep this order.

| # | Step | Net | Main proof or survivor |
|--:|---|--:|---|
| 16 | `execenv` grep (ex1-1, -2, -9, -10, -12): `grep_shape`, `grep_truncation`, `grep_oversize`, `grep_readcap`, `grep_rg_oversize_unix`, `glob_ignore_budget`, `cov_s4_local`, `local` tests | -1,075 | Add case, brace and binary rows first. Break each in the native reader; `TestGrepEmitsOneShapeWithOrWithoutRipgrep` fails |
| 17 | `execenv` environment, resolver and small groups (ex1-3, -4, -21, -23) | -600 | Ignore `EnvPolicy` in `ExecCommand`; return unhandled from `localStructuralMainRoot` |
| 18 | `execenv` edit and read-window tables (ex1-5, -13) | -540 | Write before validating every edit; drop the BOM; number lines from zero |
| 19 | `execenv` plain and sandboxed pairs, dead roots (ex1-6, -7) | -590 | Break each rule in one implementation; only that subtest fails |
| 20 | `execenv` close-out: names, comments, parallel (ex1-11, -15, -18, -19, -20) | -150 | Moves proven with `test-inventory.sh` |
| 21 | `sandbox` cache floor (ex2-1, -2): `env_floor_test.go` | -280 | Ignore each npmrc source in turn. Treat a relative `GOENV` as empty; today's two tests miss that |
| 22 | `sandbox` content roots, grants, credential masks (ex2-3, -6, -7) | -560 | Return false from `maskOverlapsCarveOut`; append each grant to the file-tool roots; drop each credential child |
| 23 | `sandbox` contract, coverage files, structural fixtures (ex2-8, -12, -13, -14, -16, -17) | -970 | Return `/` as a write root; drop `O_NOFOLLOW`; drop the regular-file check |
| 24 | `execenv` sandbox tools and ripgrep capture (ex2-5, -10, -11) | -310 | Follow symlinks in `openInRoot`; join a stream that has a cut slot |
| 25 | OAuth manager fixture (mcp1-1, -9, -10, -11): `manager`, `oauth_session`, `oauth_recovery` tests; one file per commit | -1,210 | No scenario removed. Skip observer fencing; the same tests fail before and after |
| 26 | `mcp` close-out (mcp1-12, -14, -17, -24, -25) | -205 | Skip header injection; connect servers serially |
| 27 | Login-flow helpers, then the small OAuth server kit (mcp1-2, -16) | -810 | Delete a newer cached client on a stale `invalid_client` |
| 28 | `codemode` and `singlecall` helpers (mcp1-3, -20, -21) | -870 | Drop a host response; drop the document-capability check |
| 29 | `mcpauth` transport: duplicates, then the gate, then the split (mcp2-3, -5, -1, -9, -10, -16) | -1,295 | Skip pre-send adoption at `transport.go:752`; clear `SignInID` on refresh. Move that assertion first |
| 30 | `mcpprobe` (mcp2-6, -2) | -325 | Tie refresh to the probe's context |
| 31 | `mcpconfig` (mcp2-7, -8, -14, -15, -17) | -330 | Use the trusted expander for project files |
| 32 | `hooks` tables, then parallel (int1-8, -25; includes four rows from x-cross-19) | -530 | Route a PostToolUse exit 2 to the user |
| 33 | `delegatestore` (int1-10, -11, -13, -14) | -600 | Remove one validation at a time; do not latch after a failed rollback |
| 34 | `contextmgr` (int1-15, -16, -18, -26, -27) | -760 | Always return true from `ForceCompact`; let a follow-up replace the original task |
| 35 | `atif`, `artifactstore`, `globpattern`, `frontmatter`, `foldcache`, `worktree` (int1-19, -20, -21, -28; int2-14) | -1,295 | Change one step mapping; skip remote candidates in `Merged` |
| 36 | `jobstore` (int1-12, -23; int2-11, -12, -13) | -872 | Return final metadata while a pending file exists; ignore the append's seek |
| 37 | `tool/repair` explanation tables (int2-1, -6) | -2,030 | Ignore sibling bounds in the enum check. List any row no real input can reach |
| 38 | `tool` (int2-5, -7, -8, -9, -10, -15); two PRs: `apply_patch`, then definitions, registry and breaker | -1,690 | Disable a matching tier; re-add a removed parameter; keep only head lines |
| 39 | `doctor` audit (sub1-1, -3, -4, -12, -14) | -650 | Remove the `SessionRefs` truncation. No test catches that today |
| 40 | `doctor` remainder, `events`, `command`, `htmlapps`, `acpdelegate` (sub1-6, -8, -9, -11, -13, -15, -16) | -265 | Pass a background context to each reader; swap two event kinds |
| 41 | `transcript` (sub2-4, -5, -6) | -700 | Skip the rollback truncate; truncate before checking the header |
| 42 | `plugin` parsers and loader (sub2-7, -8) | -940 | Drop comma splitting; let the file win over inline servers |
| 43 | `schema`, `task`, `skill`, `memorypages` (sub2-9, -10, -11, -13, -15, -18, -20) | -875 | Rename one JSON tag; skip the fence in `ApplyBatch` |

### Phase 5: sandbox lanes, shared with the cross-cutting work

- **Linux:** run the real bubblewrap tests in the lane that already installs it (x-never-run-1). This does not depend on anything above and should go early.
- **macOS:** one path-filtered job for `sandbox` and `execenv`, with the live Seatbelt suite as its own step (x-never-run-4). Before it can be required, issues 9131 and 9132 and the defect below need fixes.
- About +40 lines together, counted by the cross-cutting report.

## Net lines after dedup

| Group | Net |
|---|--:|
| Phase 1: real checks | -98 |
| Phase 2: kits and speed | -159 |
| Phase 3: fuzz programs | -8,209 |
| Phase 4: `execenv` and `sandbox` | -5,075 |
| Phase 4: MCP, OAuth, code mode | -5,045 |
| Phase 4: `agent/internal` rest | -7,777 |
| Phase 4: `doctor`, `transcript`, `plugin` and other packages | -3,430 |
| **Total** | **-29,793** |

- The slices' revised numbers add up to -31,403. I removed 900 for the ruled-out `explain.go` rewrite and 714 for overlap between findings, and added 4 for the contract rerun.
- Nearly all of it is test code. Production loses only unused seams, a dead `decodeLog` parameter and a few symbols with no caller.
- The least certain figures are steps 8 to 13, because the assertions to move are not fully listed, and step 37.
- Not included: file splits, `jobstore`'s differential fuzzer, the CI lanes, and work in `package agent`.

## Product defect in this area

`@file` expansion reports a missing file as "escapes working directory" when the working directory is reached through a symlink (`measured-failures-1`, low). It also fails two ordinary tests and `FuzzExpandTemplateProgram` on a default macOS temporary directory. It is handled in a separate change, outside this roadmap.

## Leave alone

- `sandboxtest`'s golden contract table and `TestContractMatrix`. The rejection half of `TestAssertResolveRejectsOverBroadGrants` is the only check that this oracle can fail.
- Both arms of every plain/sandboxed and ripgrep/native pair. They are separate implementations.
- `execenv`: `sandbox_escape_test.go`, the edit and grep fuzzers, and the ignore-set cancellation tests.
- `mcpauth`: handlers that route on arrival order or bearer token, the secret-leak checks, and the three store-root tests.
- `mcp`: all three background-refusal recovery orders. `collectKinds` is not a copy of `collectAllAuthErrors`.
- `internal`: `output_fault_test.go`, `output_meta_publish_test.go`, `registry_schema_closed_test.go`, `apply_patch_sandbox_test.go`, the repair JSON tests, the envelope kind table, the three compaction models' invariants and the 129 MiB journal test.
- `transcript` corpus and shared-file race tests, `memorypages` migration tests, `schema` legacy-key and write-lock tests.
- Real fuzzers and rapid models.
- `explain.go` production code (Q18), the timing and coverage gates, and every persisted-state migration test.

## Needs Jesse

1. Should CI run the sandbox tests on macOS? `testing.md` documents the live suite as manual.
2. Optional: revisit Q18 for `explain.go`, given the validator bugs found in review.
3. Optional: narrow `appendBatch` to one turn, since production never passes more (sub2-22).

## Read coverage

I read every verified finding in the eight slices and opened the code for the high-severity items, the coverage outliers, the contract rerun and the product defect. I did not reopen the code behind the other findings, so their evidence rests on the slice and verification passes. The slices also list packages they saw only by function name, mainly the smaller `agent/internal` leaves, `codemodewire`, `activitybound`, `argrepair`, and parts of `jobstore`, `delegatestore` and `sandbox`. Nothing here calls those clean.

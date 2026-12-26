# hub-internal-hubcore-appsource-1

Slice: 86 files, 33,527 lines, 645 `Test` functions, plus about 70 `fuzzScenario*` functions. Paths are relative to `cmd/evener-hub/internal/` unless they start with another top-level directory. Line counts are estimates. No test, build or benchmark was run.

## What was read

- Read in full or nearly: all label-named appsource files (`coverage_completion`, `local_daemon_coverage`, `local_daemon_covtest`, `local_daemon_gaps`, `cov_rp_local_helpers`, `relay_session_gaps`), `wire_provenance`, `transport_loss`, the seven small list-projection files, `remote_hub_admin`, `remote_hub_subscription`, `remote_hub_mutations`, `remote_hub_source`, `registry`, `appsource_program_fuzz`; in hubcore `attached_hosts_store`, `deletion_store_write`, `external_edges`, `decision_store_failures`, `activity`, `favorite_authority`, `attention_question`.
- Read in large part: `remote_hub_refs`, `remote_hub_source_paging`, `relay_session`, `session_tools_binding_negotiation`, `transport_seams`, `local_daemon_test`, `deletion_store_test`, `attention_test`, `attention_waiting`, `creation_store`.
- Sampled: `relay_session_outline`, `relay_session_dispatch_evidence`, `local_daemon_relay_evidence`, `local_daemon_item_error_paths`, `session_creation`, `skill_input`, `archive`, `bounded_complete_corrections`, `paging_corrections`, `over_cap_prefix`, `flag_day_item_only`, `remote_hub_source_item_evidence`, `remote_hub_subscription_aliased_relay`, `recovery`, `remote_hub_attached_only`.
- Function inventory only: `remote_hub_images`, `remote_hub_tool_refs`, `remote_hub_outline`, `session_activity*`, `commit_hook`, `deletion_store_tree`, `remote_hub_subscription_aliased_retire`, and the remaining small files. No finding claims a duplicate in these.

## Inventory

| Group | Files | Lines | Notes |
|---|---|---|---|
| Remote hub source (appsource) | 20 | 12,653 | Two files at 2,836 and 2,478 lines; almost all serial |
| Relay session (appsource) | 5 | 4,264 | `relay_session_test.go` is 2,536 lines |
| Transport seams, item paging, activity, skills, session tools, other appsource | 25 | 7,151 | Three separate item fixtures |
| Local daemon source (appsource) | 20 | 4,878 | Three files named for coverage work |
| Hubcore stores, attention, archive, favorites | 16 | 4,581 | Strong tables; copy-matching in the deletion writer tests |

## Health

The behavior coverage is deep and most tests assert structured outcomes. The remote subscription, paging and store tests catch real races and corruption cases. The cost is in four places: a scenario wrapper that keeps 309 deterministic tests out of `make test` and both race lanes; coverage-wave files that restate stronger tests; scripted servers copied instead of shared; and fixed waits that add over 3 s of idle time to appsource.

## Findings

### 1. 309 deterministic tests are hidden behind two Fuzz wrappers (high, cross-cutting)

- `appsource/appsource_program_fuzz_test.go` registers 46 scenarios, `hubcore/scenarios_fuzz_test.go` registers 263. The fuzz input is an index modulo the table length, so mutation explores nothing.
- `scripts/lib/gate-surface-lib.sh:26` sets `GATE_TEST_RUN='^(Test|Example)'`. `scripts/gate/run-module-tests.sh:588,689` applies it, so `make test` and the `-race` lanes skip every scenario. `merge-approval-gate` (`make/testing.mk:229`) does not run `make fuzz`. Only the CI `fuzz` job (`.github/workflows/ci.yml:994-1013`) replays them, without `-race` (`make/fuzzing.mk:39`).
- `hubcore/past_test.go:1926` `fuzzScenarioUpdateMetaConcurrentWithRebuildIsRaceFree` discards every result. Its only oracle is the race detector, which never runs on it in CI.
- `docs/developing-evener/coverage.md:23` already reports the side effect: appsource reads 66.4% on the test track and 83.1% under its program target.
- A failure reports as `seed#N`, and a new scenario is silent until someone registers it (`docs/developing-evener/conventions/go-workspace.md:252`).

Plan: rename each `fuzzScenarioX` to `TestX`, delete both wrappers and their rows in `scripts/fuzz/fuzz-targets.txt:217,219`, and update `test/scenarios/sidebar-stable-order-feel.md:17-20` and `test/scenarios/status-vocabulary-roundtrip.md:86,108-111`. Two hubcore scenarios are called by thin Test wrappers (`roster_test.go:648,663`); fold those. Keep `FuzzBuildTree` and `FuzzHubcorePersistFS`. Prune the duplicates in findings 2 to 5 first so they are not renamed. Rebaseline `testing-budget.json` in the same PR. Net about -330.

### 2. Local daemon error mapping is tested four times over (high)

- `local_daemon_gaps_test.go:15-93`: 13 one-line tests of `localDaemonDialError`. `transport_loss_test.go:21-45` and `local_daemon_test.go:114-137` table the same shapes with a stronger assertion.
- `local_daemon_gaps_test.go:139-191`: seven tests vary only message text. `localDaemonCallError` (`local_daemon.go:1863-1885`) reads `appwire.IsTransportFailure` and ignores the text, so all seven run one branch.
- `local_daemon_gaps_test.go:195-237` repeats `wire_provenance_test.go:17` and `local_daemon_test.go:159-237`.
- `local_daemon_gaps_test.go:242-370` repeats `cov_rp_local_helpers_test.go:32-129`.
- `coverage_completion_test.go:129-141` and `transport_seams_test.go:1640` assert only that the result is non-nil. `local_daemon_coverage_test.go:174` passes for almost any result.
- `local_daemon_coverage_test.go:189` equals `relay_session_gaps_test.go:65`.

Survivors: `TestLocalAndRemoteSourcesShareTheTransportLossCore`, `fuzzScenarioLocalDaemonDialErrorMapsTransportFailures` (keeps the `websocket.CloseError` row), `wire_provenance_test.go`. Merge the local-helper cases into one table that keeps the SessionID fallback, the Preview fallback and the case tiebreak. Move `internalTransportFailure` and the `net.Error` assertion, which `local_daemon_test.go:171,214` use. Net about -380.

Mutations to prove it: drop `isTransportLoss` from `localDaemonDialError`; drop the `CloseError` arm; replace the `IsTransportFailure` check with `false`; remove the SessionID fallback.

### 3. Six promote/cancel tests match exact error text (medium)

`local_daemon_covtest_test.go:1-119` compares `err.Error()` with literal copy for Promote and Cancel across missing, malformed and foreign refs. That breaks the Copy rule. The general table at `coverage_completion_test.go:143-206` covers 20 other calls, omits promote and cancel, and accepts any error.

Plan: extend that table with promote and cancel, run each call against a missing, a malformed and a foreign ref, and assert no dial happened. For mutations assert `MutationOutcomeNotAccepted` and the mutation id where production sets them. Delete the covtest file. Net about -80. Mutation: make `CancelQueued` skip `entryForRef`.

### 4. The local RPC surface test checks only that calls succeed (medium)

`coverage_completion_test.go:17-123` calls 19 RPCs through empty handlers and asserts `err == nil`. A dropped ref, job id or mutation id passes. The remote side has the right model: `remote_hub_mutations_test.go:46` asserts method, ref, thread id and mutation id per row.

Plan: rewrite as a table that records the request and asserts method and identifying params. Net about +10. Mutation: clear `Ref` before `InterruptTurn` forwards.

### 5. Relay session arm tests pin guards and duplicate behavior tests (medium)

`relay_session_gaps_test.go` has 22 tests. `:12-57` calls nil and empty leases. `:145-246` pokes struct fields. Most assert only an error or no panic, and comments cite stale line numbers. Behavior survivors: idle close at `relay_session_test.go:1899`, release at `:1299`, listener close at `relay_session_dispatch_evidence_test.go:696`.

Plan: one table for refused Read and Listen (cancelled, closed, unknown lease, nil), one for the conditions that keep a session from idling (active lease, command owner, capture). Delete the rest. Whether production can hold a nil lease was not established, so keep one nil row. Net about -150. Mutation: remove each condition from the idle check in turn.

### 6. Eleven hand-built scripted remote servers (high)

- `remote_hub_subscription_test.go:31-129` `newPushableRemote` is a near copy of `remote_hub_source_test.go:50-125` `newScriptedClientForFeatures`. It adds an unsubscribe reply and `push`.
- More `net.Pipe` servers: `remote_hub_subscription_test.go:888,1853,2477,2693`, `remote_hub_source_paging_test.go:409`, `remote_hub_admin_test.go:999`, `remote_hub_mutations_test.go:870,938` (identical), `remote_hub_subscription_aliased_relay_test.go:155`.

Plan: one harness in `remote_hub_helpers_test.go`. The handler runs per request, and options cover features and concurrent replies. A handler that blocks replaces the never-answering servers. Net about -330.

### 7. Wire-error assertions unrolled beside existing helpers (medium)

`assertSessionUnavailable` (`transport_seams_test.go:195`), `assertMutationOutcomeBlocked` (`remote_hub_admin_test.go:1262`) and `assertMutationOutcomeUnknownAutomatic` (`wire_provenance_test.go:87`) exist. The same checks are written out at `remote_hub_admin_test.go:164-185,216-253,329-350,427-450,493-551`, `remote_hub_source_test.go:576-594,622-675`, `remote_hub_subscription_test.go:470-496`, `remote_hub_mutations_test.go:226-244,442-499,564-588,837-858,1048-1064`.

Plan: move the three helpers into `wireerror_helpers_test.go` and use them. Some sites accept a decoded map as `Data`; make the helper read through `appwire.ErrorDataOf` or keep those sites. Net about -200.

### 8. The relay read-reply-commit sequence appears 34 times (high)

In `relay_session_test.go`, 34 sites follow `readRelayAsync` with receive, reply, error check and `Handoff.Commit()` (for example `:378,928,953,999,1016,1189,1206,1306,1374,1512`). Four more are in `relay_session_outline_test.go`. The drain-and-acknowledge goroutine repeats at `:921,992,1074,1183,1368`. `openCommittedRelay` (`:2483`) already has the body, with three callers.

Plan: extract `commitRelayRead(t, daemon, lease, params, reply) relayReadCall` and `drainRelay(deliveries)`, and build `openCommittedRelay` on them. Leave sites that act between reply and commit. Net about -260.

### 9. Session-tools binding tests copy one daemon script four times (medium)

`session_tools_binding_negotiation_test.go:215-405,411-552,556-760,762-847` each rebuild the entry, source, scripted dial, method switch, `RunSessionTools` goroutine and cleanup. Only the bind behavior and one assertion differ.

Plan: a file-local fixture with `onBind` and `onMutation` hooks, plus `startSessionTools(t, source)` and a `receive(t, ch, what)` helper built on `testwait.Budget`. Net about -230.

### 10. Remote-ref translation scenarios repeat across files (medium)

- `remote_hub_source_test.go:251` and `remote_hub_refs_test.go:630`: the same excluded-filter test.
- `remote_hub_source_test.go:276` and `remote_hub_refs_test.go:580`: the same unfiltered list. The refs version also asserts the translated row.
- `remote_hub_source_test.go:697` and `remote_hub_mutations_test.go:988`: the same ReadThread diagnostics. The mutations version also asserts the bare child id.
- `remote_hub_mutations_test.go:595,703` and `remote_hub_refs_test.go:928`: overlapping job trees. `remote_hub_refs_test.go:702,846` share a body.
- `remote_hub_source_test.go:622` and `remote_hub_mutations_test.go:211,1044`: the same attach errors at different entry points.

Plan: keep the stronger of each pair, fold the job trees into the `:928` superset, and make one attach-error table of error class by entry point. Keep the raw notification tests at `remote_hub_subscription_test.go:2059,2293`; they cover a different JSON path. Net about -180.

### 11. Lost admin mutations: three tests fold into one table (low)

`remote_hub_admin_test.go:216,278,329` assert the outcomes that `:1190` already tables for `os.ErrClosed` and `net.ErrClosed`. Add rows for `io.ErrClosedPipe`, its wrapped form and a dropped response. Net about -90. Mutation: remove `io.ErrClosedPipe` from the loss classifier.

### 12. Cursorless-before refusals are four clones matched by message (low)

`remote_hub_source_paging_test.go:2079,2110,2135,2210` differ in the remote's message and the expected text. Fold to a four-row table. The remote message is wire input and stays literal. For the rewritten refusal, assert that the result differs from the remote's error; for the pass-through rows, assert equality with it. Net about -60.

### 13. Fixed waits add over 3 s of serial idle time (high)

Negative windows: `remote_hub_subscription_test.go:339,340,452` (200 ms each), `:987` (100 ms), `:1943` (200 ms); `remote_hub_admin_test.go:806,967` (100 ms each); `relay_session_outline_test.go:190` (100 ms); `session_tools_binding_negotiation_test.go:526,724` (1 s each). Real-time deadlines: `remote_hub_mutations_test.go:310,896,903,964,971`; `local_daemon_test.go:287,334`. The listed waits total over 3 s. `testing-budget.json` budgets appsource at 3.76 (line 45) and 9.67 (line 207), one CPU and one wall figure.

Some can also pass wrongly. `remote_hub_admin_test.go:1154` sleeps 50 ms to reach the queued window and says in its own comment that it may test the earlier one. `remote_hub_source_paging_test.go:438` detects overlap only if a second request arrives within 50 ms.

Plan: push a sentinel for the same subscriber and assert it arrives next. At `:452` the following push already does this, so delete the wait. Use the existing `onDemandDeadlineContext` in `remote_hub_admin_test.go` for deadlines. Run the two binding tests in `synctest`, which `relay_session_dispatch_evidence_test.go:56` already uses. Replace give-up timers with `testwait`. Then add `t.Parallel()` to the serial files. Keep the paced loop at `remote_hub_subscription_test.go:1441`. Drop `:344`: it pushes the same 4,097 frames and makes the same final check as `:1404`, which adds a stalled subscriber. Net about -60.

### 14. Seven list-projection files are one test (medium)

`local_daemon_{question,failure,model,subagent_tally,turn_ended,last_message,tasks}_test.go` (243 lines) each build a two-entry roster, call `ListThreads` and compare one field. `local_daemon_test.go:876` is an eighth.

Plan: one `local_daemon_list_projection_test.go` with a row per field and an optional mutate step, which keeps the aliasing checks from question, failure and tasks. Net about -165. Mutation: drop each field copy in turn; return the roster pointer uncopied for the three aliasing rows.

### 15. Deletion writer faults are matched by message and miss the shared writer (medium)

`hubcore/deletion_store_write_test.go:67-140` has five tests that match text through a hand-written `errContains` (`:172`). Production delegates to `writeStateFileAtomic` (`deletion_store.go:399`), which eight call sites share. `hubcore/state_file_test.go` covers its write, pre-rename and unsupported-sync cases, with no hard sync, close or rename fault.

Plan: move the faults to one table in `state_file_test.go` that asserts `errors.Is`, `renamed == false`, the old content intact and no temp file. Keep one deletion test proving the store surfaces the failure. Net about -70. Mutation: ignore the close error in `hostops/store_file.go`.

### 16. Attention flag tests are near clones (low)

`hubcore/attention_test.go:227-293` has four watcher tests that differ only in the flag. The ask version omits the session-gone step the others assert. `:127,163,178` repeat the setup of the table at `:140`. Fold the watcher tests to one four-row table, which adds the missing ask case. Net about -70. Mutation: remove each flag from the watcher's comparison.

### 17. Archive and favorite stores are tested by duplicated branches (low)

`hubcore/decision_store_failures_test.go:18-178` and `hubcore/external_edges_test.go:145-195` write every storage failure twice, once per store. `external_edges_test.go:277` `fuzzScenarioRemainingPureBranches` calls four functions and discards the results; only two checks assert anything.

Plan: a small adapter struct of `set`, `remove`, `read` closures drives one body. Move the `compareOrderText` and `BuildProjectTreeAt` checks to their own tests and delete the discarded calls. Net about -80.

### 18. `fakeSource` stubs a whole interface to use one method (low)

`appsource/registry_test.go:10-103,156-172` implements more than 30 methods. The registry tests call only `ID()`. Embed the interface: `type fakeSource struct { Source; id string }`. A future unexpected call panics, which is the right failure. Net about -105.

### 19. Three item fixtures build the same transcripts (low)

`flag_day_item_only_test.go:182-210`, `paging_corrections_test.go:16-28` and `local_daemon_item_error_paths_test.go:80-106` each define an item builder, a read response and, in two cases, a cursor encoder. `bounded_complete_corrections_test.go:118` has the general encoder. Use one set in `item_paging_helpers_test.go`. Positions differ (entry against item index), so the builder takes a position function. Net about -45.

### 20. Names and comments record history (medium)

- Files named for coverage or a review round: `coverage_completion`, `local_daemon_coverage`, `local_daemon_covtest`, `cov_rp_local_helpers`, `local_daemon_gaps`, `relay_session_gaps`, `*_evidence`, `*_corrections`, `flag_day_item_only`.
- `remote_hub_subscription_test.go` numbers its tests, with 31, 32 and 33 used twice (`:703,1958,2005,2054,2346,2387`).
- Round and ticket history: `remote_hub_admin_test.go:160,270,480,558,628,650,995,1109`, `remote_hub_source_paging_test.go:320`, `local_daemon_test.go:531`.
- `local_daemon_test.go:243` is named MapsIOTimeoutToSessionUnavailable and asserts a raw `context.DeadlineExceeded`.
- `remote_hub_subscription_test.go` (2,836 lines) mixes translation, replacement, teardown and backpressure.

Plan: after the folds, move survivors to topic files, split the subscription file into those four topics, and trim comments to the invariant. Net about -60.

### 21. Remaining copy-as-oracle checks (low)

`remote_hub_subscription_test.go:430` and `remote_hub_attached_only_test.go:25` match error text; `remote_hub_admin_test.go:250` matches the host name. Counted by pattern, `remote_hub_admin` has 6 such checks, `remote_hub_refs` 3, `remote_hub_mutations` 2, `transport_seams` 2. A host name passed in by the test is data and may stay. Replace fixed phrases with codes and "no request was forwarded" checks. Net about 0.

## Considered and left alone

- The corrupt-file tables in the creation, attached-hosts and deletion stores look alike. Each proves its own store refuses the file and leaves it untouched.
- `TestNativeProofFailurePreservesSnapshot` and `TestInverseNativeProofErrorPreservesSnapshot` cover opposite transitions.
- `TestClassifyFavoriteSession` and the public favorite tests overlap in part, but the table reaches index states the public path builds only indirectly.
- Archive schema migrations stay under the persisted-state ruling.

No product defect was confirmed.

## Recommended sequence

1. Coverage-wave folds: findings 2, 3, 4, 5.
2. Scenario rename: finding 1. This puts the survivors into `make test` and the race lanes. Expect that a scenario may fail under `-race` for the first time.
3. Shared harnesses: findings 6, 7, 8, 9, 19.
4. Folds on top of them: findings 10, 11, 12, 14, 15, 16, 17, 18.
5. Waits and parallelism: finding 13, then rebaseline.
6. File split, names, comments, copy checks: findings 20, 21.

Estimated total: about -2,700 lines. Each removal needs its named mutation shown failing on the survivor in the PR.

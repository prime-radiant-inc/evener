# agent-delegate-tree-rest-1

Slice: 88 files, 25,999 lines, all in package `agent`. Paths below are under `agent/` unless they say otherwise.

## Health

The core behavior tests here are strong: settlement, restart, shell repair, lane fences, MCP authorization and idle release use a real journal and usually state which race they pin. The weight comes from a coverage wave layered on top. It is 17 files (13 `cov*` files at 2,638 lines, 4 `_branches` files at 2,609) with one function per branch, many repeating the core tests and some asserting nothing useful. The two costliest problems are six lease-admission tests that cannot fail and a roughly 550-line inventory that counts controller call sites.

### What was read

- **Read in full or nearly so:** the attention, finish, reclaim and controller files with their `cov*` and `_branches` partners; runtime `cov*` and `_branches`; shell repair prefix files; isolation close; lane handoff fence; the freshness, probe and tool-ceiling files; name label; startup plan; quiet hub; report message; fork context; starter disclosure; lane branch disposal; messaging helpers; and most of the small single-test files.
- **Sampled:** `delegate_lifecycle_differential_test.go`, `delegate_lifecycle_model_test.go`, `delegate_shell_repair_test.go`.
- **Tail not seen:** `delegate_mcp_project_env`, `delegate_send_finalizing`, `delegate_intent_channel`, `delegate_name_arg`, `delegate_tree_reclaim_residency`, `delegate_hold_abandoned`, `delegate_tool_ceiling_workspace`, `delegate_schema`.

### Limits

- Nothing was run. Every proposed removal still needs its seeded mutation at PR time.
- Timings come from `data/go/agent.test.json`, which is an incomplete run (370 top-level tests finished, no package result). They only rank tests roughly.
- Net line counts are estimates.
- No product defect was found.

## Inventory

| Topic | Files | Lines | State |
|---|---|---|---|
| Reclaim and idle release | reclaim, branches, covtest, covtest2, residency, bench, fuzz | 3,065 | Core good; fixtures copied; cov files redundant |
| Controller | controller, 3 platform, covtest, covtest2, fuzz, children_index, cov | 1,840 | Shared kit is inside a topical file; inventory guard |
| Finish and completion | finish, branches, covtest, covtest2, fold, finish_error, completion | 2,540 | Good core, one reference copy of old code |
| Attention | branches, covtest, stop_attention_scope | 1,143 | One function per branch |
| Lifecycle harness | differential, model | 1,789 | Fuzz-shaped, never fuzzed |
| Shell repair | finish_prefix, durable_prefix, repair, covtest, sibling, evidence_memo | 2,101 | Strong behavior, hand-written event literals |
| Runtime and send | runtime branches and covtest2/3/4, send_*, report_*, tool_round_ack_retry | 3,411 | Mixed |
| Freshness and ceiling | freshness_*, probe_*, root_unknown, no_user_skills, tool_ceiling_*, late_registration | 2,150 | Good behavior, repeated setup, long comments |
| Isolation, lanes, MCP | isolation_close, lane_*, mcp_project_env, shared_workspace, stop_won | 2,780 | Good, slow |
| Everything else | name, schema, task list, fork, starter, quiet hub, startup plan and small files | 5,180 | Mostly distinct behavior |

## Findings

### 1. Six lease-admission tests cannot fail (high, weak-oracle)

`delegate_tree_controller_covtest2_test.go:118,136,155,173,191,209`

- `admitLeaseLocked(lease, phases ...)` (`delegate_tree_controller.go:1513`) ends with `if slices.Contains(phases, aggregate.Phase) {...}; return nil, nil, errDelegateTargetBusy`.
- All six tests call it with no phases, so it always returns an error. They assert only that `err` is not nil.
- Deleting the closing, reclamation, recovery, pending-stop, resumable and ready guards leaves all six green.

**Fix:** one table that starts from an admissible fixture, passes `PhaseRunning`, includes a passing control row, changes one field per row, and checks `errors.Is(err, errDelegateTargetBusy)`. Add the ancestor-fence row. **Proof:** delete each guard in turn; only its row fails. Net about -60.

### 2. Other tests that pass without the behavior they name (medium, weak-oracle)

- `delegate_freshness_revision_test.go:219`: all three cases probe with a nil environment. `EvidenceCurrent(nil)` returns false (`mcpconfig/config.go:1136`), so removing the short circuits in `probeCLIEvidenceFresh` changes nothing.
- `delegate_freshness_delegation_gate_test.go:110`: claims a plugin source skips the probe. The evidence would answer "not current" anyway, and nothing is asserted after the refresh, so a probe goes unnoticed. The test at :33 shows the right form (`stalledGitEnv`, then assert `started` stayed open).
- `delegate_runtime_covtest3_test.go:32,43`: the empty-id and empty-message cases have a nil controller, so they stop at `delegate_send.go:167` and never reach the check at :175.
- `delegate_tree_reclaim_branches_test.go:254`: `errors.Is(err, errors.New(...))` can never match.
- `delegate_tree_reclaim_branches_test.go:270`: never checks that `reclaiming` was cleared.
- `delegate_tree_finish_covtest_test.go:111`: says the controller clock is used, checks only a nil error.
- `delegate_tree_reclaim_covtest_test.go:91`: checks only for a non-nil slice.
- No assertion at all: `delegate_tree_attention_branches_test.go:454,460`, `delegate_tree_finish_branches_test.go:810`.
- `err == nil` only: `finish_covtest` 11, 39, 61, 71, 81, 91, 100; `controller_covtest` 80, 92; `controller_covtest2` 10-90 (should be `errDelegateStaleLease`).

**Fix:** assert the sentinel or the state change; delete cases that a named core test already covers. Net about -40.

### 3. The controller call-site inventory is a change detector (high, over-testing)

`delegate_tree_controller_test.go:254-759` and the darwin, linux and other platform files (46 lines).

- It type-checks the whole package with `packages.Load` and requires an exact call count for each file, function and method, over 80 rows.
- Lines 300, 362 and 371 test the guard itself. `docs/developing-evener/testing.md:51` says never to test guards-of-guards.
- The controller is live in production, so "dormancy" describes nothing now.
- 66 commits touch the file, several of them refactors that only updated counts.
- The comment at 288-298 is garbled mid-sentence.

**Fix:** delete it. Survivors are the controller, start, finish, delivery and steer behavior tests. **Decision for Jesse:** the standing ruling is that no gate tooling is deleted. This is a test rather than gate tooling, but it does act as a guard, so it needs his yes. Net about -550.

### 4. Seven tests run twice through wrapper tests (medium, duplicate-tests)

`delegate_legacy_dormancy_test.go:102-125`: six functions whose whole body calls another top-level test, seven in all. The originals are:

- `delegate_resource_watch_test.go:333`
- `delegate_resource_supervision_test.go:2858`
- `delegate_tree_reclaim_test.go:294`
- `delegate_resource_shell_test.go:29` and `:195`
- `delegate_resource_readonly_test.go:23`
- `delegate_resource_bootstrap_test.go:64`

**Fix:** delete the six wrappers. The originals are the same code, so no coverage changes. Keep the tests at :32 and :74. Net -24.

### 5. Shell repair cases repeat hand-written journals (medium, duplicate-tests)

`delegate_shell_repair_finish_prefix_test.go:18,121,344,466,528,574,638` and `delegate_shell_repair_durable_prefix_test.go:18,129`

- Nearly every test writes the same JobStarted, WatchRegistered, JobFinished and NotificationPending literals, then the same collect, Reconcile, execute sequence.
- 466, 574 and 638 differ only in background flag, reason and status.
- finish_prefix 18 and durable_prefix 18 differ only in whether NotificationPending is present.
- 344 and 528 are two rows of one consume test.

**Fix:** event builders and one reconcile-and-repair helper in `delegate_shell_repair_helpers_test.go`; three tables. Keep the durable callback case at :129 for its child-restore notice. **Proof:** skip the pending-notification append, then skip the terminal-notice collection; the matching rows fail. Net about -400.

### 6. One function per branch where a table belongs (medium, duplicate-tests)

- `delegate_tree_attention_branches_test.go`: 48-181 (11 eligibility functions), 187-258, 339-425, 532-590, 594-700 (8), 706-835 (10). The first group tests `delegatestore.AttentionProjectionEligible`, so its table belongs in `internal/delegatestore`.
- `delegate_tree_reclaim_covtest2_test.go` (19 functions, 348 lines) with `delegate_tree_reclaim_branches_test.go:208-239`: one table for `runtimeReclamationIntersectsProcessWorkLocked`.
- `delegate_tree_reclaim_branches_test.go:14-203`; `delegate_tree_controller_covtest2_test.go:10-115`; `delegate_tree_finish_covtest2_test.go:14-222`.
- `delegate_tree_finish_branches_test.go:279-513,626-699,705-827`.
- `delegate_shell_repair_covtest_test.go:19-165`; `delegate_legacy_state_covtest_test.go:59-134`.

**Gap to close in the same PR:** the reclaim predicate has a `releasing` branch (`delegate_tree_reclaim.go:365`), and no test in the package mentions `releasing`. Whether an idle-release test reaches it indirectly is unverified. Add a row.

**Proof:** invert each predicate clause; exactly one row fails. Net about -1,100.

### 7. Coverage files repeat tests that already exist (medium, duplicate-tests)

| Remove | Survivor | Keep |
|---|---|---|
| `delegate_tree_attention_covtest_test.go` (76 lines) | `attention_branches`; `delegate_attention_state_test.go:24,57,114` | :22 empty reconcile and :69 no fenced plans, as rows |
| `controller_covtest` 122, 133 | `finish_branches` 705, 752 | |
| `controller_covtest` 144 | `controller_test` 189 | |
| `controller_covtest` 80, 107 | `controller_test` 27-68 | :92 wrong root session, as a row |
| `delegate_runtime_covtest2_test.go` | `runtime_branches` 374 | HTML escaping of the delegate id |
| `runtime_covtest4` 104 | `runtime_branches` 41 | |
| `reclaim_covtest` 60 | `reclaim_branches` 108-150 | |

Net about -230.

### 8. Tests for nil receivers and empty arguments (medium, over-testing)

77 test names in the slice contain `Nil` or `Empty`. Not all are guard tests. Clear examples:

- `attention_branches` 339, 431, 454, 460, 470, 495, 507, 519, 532
- `runtime_covtest4` 318, 327, 336, 348, 359, 371, 381, 391
- `runtime_covtest3` 10, 21, 54; `reclaim_covtest` 9; `reclaim_branches` 245, 254; `shell_repair_covtest` 310

At least two callers already check for a nil controller (`session_attention.go:2222,2226`). Reachability was **not** traced for every guard.

**Fix:** trace callers per guard. If none can pass nil, delete the guard and its test together. If one can, keep one row in that function's table. Net about -250.

### 9. Production methods that only tests call (medium, dead-code)

A name search across the repo finds no non-test caller for these:

| Method | Test references | What production uses |
|---|---|---|
| `BeginSettlement` (`delegate_tree_finish.go:72`) | 38 | `BeginFinalization`, `BeginRunFinalization` |
| `AuthorizeMutation` (`delegate_tree_controller.go:618`) | 5 calls, 1 inventory row | `authorizeMutationLocked` |
| `holdAttentionRestore` (`delegate_tree_attention.go:1216`) | 4 | `holdAttentionRestoreLocked` |
| `AttachIdleRuntime` (`delegate_tree_attention.go:1369`) | 3 | `beginIdleRuntimeInstallation` |
| `reconcileDelegateAttentionFromTranscripts` (`delegate_tree_attention.go:106`) | 5 calls | `...Preserving` |
| `stableShellNotificationExcerpt` (`delegate_shell_repair.go:142`) | 8 calls | `...WithReadTranscript` |

AGENTS.md says every production symbol needs a production caller.

**Fix:** delete the wrappers. Call the real entry point where there are few sites; move `BeginSettlement` to the existing `wrappers_for_tests_test.go`. The settlement tests then visibly use a claim whose run result is unknown, which production's run path does not. Check whether `BeginRunFinalization` with a nil error needs its own rows. Net about -35.

### 10. Two ceiling tests have identical inputs, three guards are tautologies (medium, duplicate-tests)

`delegate_tool_ceiling_reachability_test.go:203` and `:249`

- Both call `cliMCPToolNames` with servers `{team, team__docs}`, prefixes `[team]`, the same server info and the same registry. The story differs; the test does not.
- :171, :226 and :273 assert that a slice literal contains the element just put in it.

**Fix:** fold 144, 203 and 249 into one table (namespace present, absent, solo server). The merge case that :249 describes needs real discovery: `TestShadowedCLIMCPEntryIsNeverContacted` (`delegate_tool_ceiling_reachability_mcp_test.go:204`) already checks the project namespace survives a CLI override. **Proof:** ignore `otherPrefixes`; the present row fails. Net about -110.

### 11. MCP freshness setup copied across eight files (medium, duplicate-helpers)

`DiscoverWithCLIOnlyAndEvidenceForProjectEnv` is called 16 times in the slice, usually after the same `hermeticInfraEnv`, git init, write `mcp.json`, build environment and set-names steps:

- `delegate_freshness_revision_test.go:51,55,140,183,259`
- `delegate_freshness_request_bound_test.go:71,139`
- `delegate_freshness_delegation_gate_test.go:165`
- `delegate_freshness_revision_join_test.go:38`
- `delegate_probe_single_flight_test.go:86,145`
- `delegate_root_unknown_test.go:45,119,139`
- `delegate_tool_ceiling_workspace_test.go:44`
- `delegate_no_user_skills_test.go:36`

Also, the changed-layer half of `TestProbeAgainstAChangedWorkspaceAnswersFalse` (:251) repeats `TestProbeReturnsTheAnswerToItsCaller` (:175). Several comments retell review rounds, which AGENTS.md sends to commit messages.

**Fix:** one `newMCPEvidenceWorkspace(t, projectJSON)` helper returning environment and evidence, in `delegate_freshness_helpers_test.go` with `stalledGitEnv` and `mountStallEnv`. Merge :175 and :251, keeping the other-workspace assertion. Net about -200.

### 12. The lifecycle harness is fuzz-shaped but never fuzzed (medium, over-testing)

`delegate_lifecycle_differential_test.go:1116-1143,1268-1306`; `delegate_lifecycle_model_test.go`

- Comments mention fuzz bytes, but the only callers are three tests over 9 fixed seeds.
- The determinism test (:1280) runs the corpus twice and compares operation names, which tests the harness. It is also the slowest of the three (0.86 against 0.43 and 0.33 in the partial data).
- `runDelegateLifecycleProgram` and `...Checked` differ by a recover.
- Some comments refer to spec tasks.

**Fix:** delete the determinism test and the unchecked runner; run each seed over both bindings in one test. **Decision for Jesse:** register a real fuzz target, or keep it as a scripted corpus and drop the fuzz wording. Net about -70.

### 13. Idle-release session fixture copied (medium, duplicate-helpers)

`delegate_tree_reclaim_test.go:1162,1248,1570,1669`

Four near-identical fake-clock sessions, each followed by the same create, look up and wait steps. `RetriesAfterPregateRefusal` (1162) is covered by `RefusalsKeepSingleGraceTimer` (1248) once 1248 also asserts the runtime is still resident after a refusal.

**Fix:** one fixture helper; fold 1162. **Proof:** stop re-arming after a refusal; 1248 fails. Net about -200.

### 14. Settlement tests overlap (medium, duplicate-tests)

`delegate_tree_finish_test.go`

- 117 and 149 are covered by the restart table at 240 once it asserts one `delegate_terminal_prepared` event, idle phase and a cleared prepared terminal.
- 855 is covered by 210. 439 folds into 416 (add the `CurrentRunOpen` check). 28 and 46 are two rows.
- 688-795 has about 25 field checks that could be one struct comparison.

**Proof:** append the prepared event twice, and leave the prepared terminal set; the restart table fails. Net about -150.

### 15. Three helpers reopen a controller (medium, duplicate-helpers, cross-cutting)

- `reopenDelegateController` (`delegate_tree_restore_test.go:773`, 17 call lines)
- `reopenDelegateControllerForTest` (`delegate_attention_consume_on_present_test.go:77`, 2)
- `reopenIntentController` (`delegate_intent_channel_test.go:540`, 2)
- Inline copies in `delegate_tree_finish_test.go` at 117, 149, 240, 457, and in other files

The second and third have the same body. Neither closes the first store; `reopenDelegateController` does, and it keeps the original limits and clock.

**Fix:** keep `reopenDelegateController` in the controller helpers file and switch the rest. Net about -90.

### 16. The "first result deferred behind a send" setup exists three times (medium, duplicate-helpers)

`delegate_send_deferred_head_test.go:24-125,147`; `delegate_report_size_test.go:44-104`; `delegate_tool_round_ack_retry_test.go:31-90`

All three wire `delegateDeliveryClassified` and `delegateSendBeforePositiveWaitAdmission` the same way. The first also has its own `deferredHeadAdapter`, which `messagingAdapter` (`delegate_messaging_test_helpers_test.go`) already covers.

**Fix:** one `deferFirstResultBehindSend` helper beside `messagingAdapter`; retire `deferredHeadAdapter`; move `deferredHeadToolResults` and `lastToolResultText` there too. Every scenario stays. Net about -120.

### 17. Delegate name checked one step at a time (low, duplicate-tests)

`delegate_name_label_test.go:193,211,227,244,260,272,340`

Seven tests each check one field at one step that the full-chain test (:287) crosses.

**Fix:** a two-row named and unnamed full-chain table; keep :340 (older packets without a name) and :306 (steered reply). **Proof:** drop the name at each step; the named row fails. Net about -85.

### 18. Tests compare against copies of removed production code (medium, weak-oracle)

- `delegate_tree_finish_fold_test.go:77-146`: `preFoldSettledGenerationFinish` is the logic "as it read before the fold", and it calls production `delegatePreparedFinish` itself.
- `delegate_tree_children_index_test.go:54`: `fixedPointSubtreeMembers` is "the pre-index membership algorithm".

**Fix:** write the expected outcome, disposition and reason per row, and the expected member set per target. Drop both copies and the history comment at `finish_fold` 14-17. Keep the corrupt-journal case. Net about -60.

### 19. A fuzz target that reads one bit, and a test of a fuzz helper (low, never-runs)

- `delegate_tree_reclaim_fuzz_test.go:12`: only `program[0]&1` matters, so it has two behaviors. It is behind `evenerfuzz`, so default runs skip the restart check.
- `delegate_tree_controller_fuzz_test.go:214`: tests the test-only `pendingDeliveryIDShapeError`.

**Fix:** turn the first into a normal two-row test (complete, abort) and remove line 69 of `scripts/fuzz/fuzz-targets.txt`. Delete the second. `FuzzDelegateControllerTransitions` stays. Net about -40.

### 20. Assertions on wording (medium, weak-oracle)

Error text, 21 sites:

- `tree_reclaim` 286; `attention_branches` 523; `intent_channel` 521
- `runtime_branches` 578, 599; `runtime_covtest4` 311, 446
- `shell_repair_covtest` 313, 344, 388, 400; `fork_context` 262
- `lane_branch_disposal` 112, 303, 342; `task_list` 103, 223, 257; `name_arg` 63, 66, 215

Other copy:

- `delegate_send_caller_rejected_test.go:20` pins a whole sentence.
- `delegate_starter_disclosure_test.go:32,67,70,135,142,157,191,252`
- `delegate_shared_workspace_test.go:186,241,261`; `delegate_schema_diet_test.go:290`
- `delegate_nudge_attribution_test.go:18` compares against copy functions from the code.
- `finish_branches` 36, 55, 341; `finish_test` 99; `runtime_branches` 41; `shell_repair_covtest` 137, 171, 236.

**Fix:** sentinels or typed errors through `errors.Is` and `errors.As`; for tool results, a structured code for `invalid_request` and `target_busy`. `delegate_send_busy_test.go` is the model to copy. The starter notice needs a kind of its own, since tests now find it by its opening sentence. This needs small production changes. Net about 0.

### 21. File names and helper locations (medium, organization)

- 13 `cov*` and 4 `_branches` files carry coverage labels, against testing.md. Comments cite old production line numbers (`delegate_legacy_state_covtest_test.go:10,34,58`).
- Real behavior tests live in them and must move: `runtime_covtest4` 21, 144, 256, 453; `shell_repair_covtest` 171, 236; `finish_branches` 87, 159; `delegate_tree_cov_test.go` 12, 48.
- The controller kit used across the package sits in `delegate_tree_controller_test.go:760-895`; reclaim seeds in `delegate_tree_reclaim_test.go:385-465`; attention accessors in `attention_branches` 14-42.

**Fix:** after items 6 to 8, move what is left into the topical files and delete the labeled ones. Put the kit in `delegate_controller_helpers_test.go`. Net about -100.

### 22. Close races and real waits (medium, slow)

- `delegate_isolation_close_test.go:72,269,338,430` repeat one harness. About 5.6 of the 16.0 seconds recorded for this slice are in this file.
- :508 sleeps `2*budget` twice, and matches warning copy.
- `shortenCloseCascadeBudget` changes package state, which keeps these serial.
- `delegate_tree_reclaim_test.go:968`: with a limit of 2 and 3 children, neither batch can meet the rendezvous, so each waits out its 500ms deadline.

**Fix:** share the harness and keep every race, because each pins a different window. Make the budget a per-session test setting. Signal the cap test when the limit is reached. Net about -120.

### 23. Serial tests with no stated reason (medium, slow)

By a text count, 212 of 617 top-level tests have no `t.Parallel()`, and 20 of those call `t.Setenv` directly. Largest groups (serial/total): `tree_reclaim` 29/35, `tree_finish` 22/22, `intent_channel` 12/12, `send_finalizing` 11/20, `finish_covtest` 10/10, `tree_controller` 10/14, `quiet_hub` 8/8, `controller_covtest` 8/10. Many use only the controller harness, which has its own temp directory and fixed clock.

**Fix:** add `t.Parallel()` file by file, checking for package state first (`hermeticInfraEnv`, `shortenCloseCascadeBudget`, `jobstore.DecodeJournalEvent`). Leave a comment where a test must stay serial. Run with race detection in CI. Net about +150.

### 24. Restore and worktree setup repeated (medium, duplicate-helpers)

- `delegate_startup_plan_test.go:148` and `:210` inline the reserve, commit, restore and cleanup steps that `restoreFixtureDelegate` (same file, :313) already provides.
- `delegate_mcp_project_env_test.go:439` and `:475` each build the full git, MCP server and worktree delegate fixture (1.34 and 1.93 in the partial data). The first is the creation half of the second.
- The session config block repeats at 74, 197, 316 and 550 of that file.
- `delegate_skill_append_projection_test.go:83` and `:165` share about 25 lines of setup.

**Fix:** use the existing restore helper; make creation the first phase of the cold-restore test; share the config block. Keep the authorization cases at 74, 197 and 550 separate. Net about -170.

### 25. Lane handoff refusals (low, duplicate-tests)

`delegate_lane_handoff_fence_test.go:217,247,356` and the first subtest of 424 all check that in-flight work refuses the handoff and that clearing it admits. **Fix:** one table with set and clear functions. **Proof:** drop each clause from the refusal check. Net about -70.

## Recommended sequence

1. Repair the tests that cannot fail (1, 2), and delete the repeated wrappers (4). This comes first so later proofs rest on real oracles.
2. Move the controller kit into a helpers file and merge the reopen helpers (15, kit part of 21).
3. Fold branch tests into tables, drop covered duplicates and unreachable guards, then retire the labeled files (6, 7, 8, rest of 21).
4. Remove test-only production methods (9). Item 3 edits the inventory rows for them if it has not landed.
5. Shared fixtures and folds by topic: shell repair (5), freshness and ceiling (10, 11), reclaim and finish (13, 14, 18), send and restore (16, 17, 24, 25).
6. Runtime work (22, 23), then fuzz cleanup (19).
7. Structured error codes and copy assertions (20), since they touch production.

Needs Jesse: deleting the call-site inventory (3), and fuzz target or scripted corpus for the lifecycle harness (12).

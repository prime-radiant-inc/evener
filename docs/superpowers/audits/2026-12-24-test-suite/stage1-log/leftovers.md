# Leftovers from the test removals

Line numbers are from `origin/main` at `57ace9f833`. Nothing listed here has been changed.

"Checked" means the lead read the callers on that commit. "Worker" means a worker reported it and the lead only located the line, so read the callers before deleting anything.

## 1. Unreachable production branches

### Checked

1. `agent/subagents.go:120`, field `closed` (read at `agent/subagents.go:2194`, `agent/subagent_manager.go:314`, `agent/delegate_attention_drive.go:106`). The only write sets it to false (`agent/subagents.go:2443`), so every "closed" case is dead.
2. `agent/tree_counter.go:124`, default for a limit of zero or less. Callers (`agent/session_init.go:324-325`) pass a config value already defaulted at `agent/session_config.go:677`, or a positive constant.
3. `agent/session_metrics.go:27`, the state half of the check in `ActiveTurnStartedAtMillis`. The start time is set only together with the Processing state (`agent/session_lifecycle.go:1437-1438`) and cleared when that state ends (`agent/session_state.go:655-656`, `agent/session_close.go:682-683`).
4. `agent/prompt_data.go:175`, fallback in `CatalogNameOrName`. Its one producer (`agent/session_prompts.go:228-230`) always sets the catalog name.
5. `agent/live_model_metadata.go:138`, blank model in `liveModelFor`. Callers (`agent/session_set_model.go:172`, `agent/subagent_model_selection.go:155`) pass a resolved profile's model.
6. `agent/live_model_metadata.go:59`, nil client or profile in `fillLiveModelMetadata`. Callers have already used the profile or hold a built client.
7. `agent/session_model_call.go:2129`, `haveContextMgr` false. The only caller (`:1571`) tests a field that is always set at `agent/session_init.go:2180`.
8. `agent/session_tools_job_status_stop.go:505`, nil record in `classifyStopOutcome`. The only caller (`:184`) has already dereferenced the record at `:178`.
9. `agent/delegate_tree_start.go:1006-1009`, default message in `normalizeDelegateStartFailure` as used by `startInputFailureBatch` (`:987`). Both callers (`agent/delegate_create.go:303-304`, `agent/delegate_send.go:428`) pass a failure that always has its message (`agent/delegate_create.go:965`).
10. `agent/delegate_tree_intents.go:485`, `!claim.runErrorKnown`. Claims are created only at `:382`, through `agent/delegate_tree_finish.go:80`, which always sets it to true.
11. `agent/delegate_tree_attention.go:111`, nil controller. The only caller (`agent/delegate_owed_bootstrap.go:114`) returns earlier without one.
12. `agent/delegate_shell_repair.go:143` (nil or unfinished record) and `:158-162` (non-shell record). The only call chain (`:107`, `:138`) is filtered at `:103` to finished shell records.
13. `agent/session_compaction.go:1429`, nil history in `runPreCompactHook`. The only caller (`:1047`) passes the compaction's own history.
14. `agent/jobs.go:2356`, the terminal-status and terminal-generation guards, each taken alone. Every writer of a finish event sets both together (`agent/jobs.go:1991`, `:2069`, `agent/internal/jobstore/reconcile.go:36`).
15. `agent/session_tools_job_watch.go:379`, nil job manager in `watchHolderSessions`. `agent/session_init.go:348-363` always sets one.
16. `agent/session_tools_job_watch.go:332`, nil session or controller in `stableWatchSourceSessions`. Bootstrap sets the controller (`agent/delegate_bootstrap.go:25`, `:89`). Less certain than the rest: bootstrap also has an early return for old saved state at `:30`.
17. `agent/responses_continuation_eligibility.go:181`, blank call id. Redundant: a blank id is never in the map, so `:184` gives the same answer.
18. `agent/session_outline.go:412`, nil thinking part in `turnPlainText`.
19. `agent/session_prompts.go:45`, empty system prompt (caller `agent/session_model_call.go:2419`). Rendering always installs text (`agent/session_prompts.go:93-94`).
20. `agent/session_prompts.go:420-424`, template execution failure. The template is embedded and parsed at startup, so only a code bug gets here.
21. `agent/session_tools_communicate.go:812-822`, artifact types other than an array in `hasMeaningfulRawOutput`, and the non-empty array case. Arguments are decoded JSON checked against a schema (`agent/internal/tool/definitions.go:922`), and non-empty arrays are already accepted at `:732-737`.
22. `agent/git_snapshot.go:67`, `:71`, `:89`, `:93`, `:127` and the blank-directory check just after `:130`: nil environment and blank directory in the three git snapshot functions, plus the relative-path case at `:229`. Callers (`agent/session_env_swap.go:135`, `:144`, `agent/session_init.go:260`, `:2051`, `:2060`) pass a real environment and an absolute directory.
23. `agent/session_init.go:2525`, default case in `modelFallbackEligible`. `llm.ErrorClass` has only the two values already handled.
24. `agent/session_tools_ask.go:1095`, out-of-range index in `questionsFromAskCalls`. Both callers (`:1054`, `agent/tools_only.go:544`) pass a loop index.
25. `cmd/evener-hub/internal/appsource/local_daemon.go:1891`, early return in `localDaemonCallError`. Redundant: the check at `:1901` gives the same answer.
26. `internal/maketargetsdoc/render.go:72`, `:177`, `:182`, missing marker, missing line ending and missing END marker. `validateGeneratedRegionMarkers` rejects such a document first, at `:167`.
27. `agent/diagnostics.go:132`, second whitespace trim of the provider name.
28. `agent/internal/jobstore/output.go:1051`, seeding a missing hash, with its error return and the matching error in `persistMetaLocked` (`:1027`). The only production constructor (`:251`) always sets the hash or fails.
29. `agent/internal/jobstore/output.go:346` and `:447`, empty metadata path. The constructor always derives one from the log path (`:1147`).
30. `agent/watch_fire.go:562`, empty chunk in `feedJobOutputWithProvenance`. The only production caller (`agent/jobs.go:1541`) runs only when bytes were written.

### Worker

31. `agent/responses_continuation_eligibility.go:177`, image type without image data. Production sets both together.
32. `cmd/evener-hub/internal/appsource/local_daemon.go:1953` and `:1983`, dial-error fallback. Only cancelled, timed-out or already mapped errors get there.
33. `internal/maketargetsdoc/render.go`, the "still open" error at the end of `validateGeneratedRegionMarkers`.
34. `agent/session_outline.go:481`, nothing left out in `boundOutline`. Dead at the current constants.
35. `agent/session_outline.go:123`, trailing data after a job result. The runtime writes one JSON value.
36. `agent/session_outline.go:294`, `callStatus` with no calls.
37. `agent/internal/jobstore/output.go:1087`, marshal error on a plain struct.
38. `agent/internal/jobstore/watch.go:271`, empty window.
39. `agent/internal/sessionlog/sessionlog.go:173`, marshal error on a plain struct.
40. `agent/atif.go:30`, marshal error on a plain struct.
41. `agent/jobs_nested.go:16`, `:26`, `:175`, `:189`, `:201`, `:239`, `:266`, `:278`, `:300`, `:353`, nil session and subagent guards.
42. `agent/session_tools_job_watch.go:167`, `:184`, `:289`, `:311`, `:347`, `:413`, nil receiver guards.
43. `agent/jobs.go:384`, `:419`, `:445`, `:1077`, `:1113`, `:1512`, nil job manager guards.
44. `agent/jobs.go:1534`, nil output store, and the nil receiver guard on the job's close signal (line not located).
45. `agent/session_jobtree_drain.go:92`, nil record in `isOwnedDrainJob`.
46. `agent/project_docs.go:74`, `:79`, nil environment, empty directory and blank document names in `loadProjectDocs`.
47. `agent/workspace_info.go:86`, root that is not a directory. The scan is called only from `agent/env_info.go:26`, with the session's directory.
48. `terminalWatchTargetStatus` error return in `tryTerminalCatchup` (line not located).
49. The first of two "is this still current" checks in `recordWatchSend` (line not located).
50. `agent/job_shell.go:397`, no output at all in `fullOutput`.
51. `tools/tool-fluency/cmd/evener-fluency/main.go:1346` and `:1985`, marshal errors on plain structs.
52. `agent/builtin_agents.go:26`, `:35`, `:44`, `:48`, read, parse and cached errors for embedded files that cannot change.
53. `agent/core_tool_names.go:23`, `:29`, setup errors with fixed inputs.

### Reported earlier, not on the list now

- The error branch of `parseMarketplaceSourceArg` and the nil `appendEvents` branch are gone from `main`.
- `agent/session_tools.go:724`, invalid hook replacement input. `TestIntg_ExecTool_PreToolUseInvalidUpdatedInputErrors` (`agent/cov_intg_hooks_test.go`) reaches it. Keep it.
- `agent/internal/tool/registry.go:1620`, the recover in `compileSchema`. It guards against panics on tool schemas from MCP servers and plugins, which are outside input. Keep it.

## 2. Code with only test callers

1. `agent/internal/jobstore/output.go`: `Match` (`:66`), `Grep` (`:770`), `GrepLimit` (`:776`), `GrepLimitLineBytes` (`:782`), `shiftMatches` (`:1586`), `grepReaderLimit` (`:1595`). Used by three test files and the registered fuzz target `FuzzCxjsGrepReaderLimit`, which would go too.
2. `agent/session_tools_vision.go:63`, `describeImage`. Production uses `describeImageCall`.
3. `agent/project_docs.go:68`, `LoadProjectDocs`. Production uses `loadProjectDocs`.
4. `SetFs` methods: `agent/execenv/local.go:286`, `agent/task/task_store.go:257`, and in `cmd/evener-hub/internal/hubcore`: `archive.go:109`, `favorite.go:34`, `past.go:239`, `pin_section.go:117`, `roster.go:465`. Tests use them to inject file errors, so they are test hooks rather than dead code.
5. `agent/transcript/transcript.go:1237`, `openWriterFS`. Also a file-error hook.
6. `cmd/evener/serve.go:244`, `:273`, `:1004-1005`, `serveCallbackObserver`. One test sets it (`cmd/evener/serve_failed_turn_test.go:120`) and reads nothing from it. Overlaps #9150, which was open when this was written.
7. `agent/status.go:24`, `detailedStatusMCPServers`. A replaceable variable that no test replaces; production calls it, so make it a plain function.

Test helpers now, with no production definition: `LiveWatchesForDescendant`, `LiveWatchesForSession` and `liveWatchStatuses` in `agent/test_only_helpers_test.go`.

## 3. Small coverage gaps

1. `agent/history_repair.go:193`, retrying pending watch sends after a history repair. Removing the call fails no test.
2. `internal/maketargetsdoc/render.go:278-279`, escaping `|` in the Proves, Trigger, Requires and Fails when columns. Only the summary and command cells are tested.
3. `agent/watch_frame.go:362`, the truncation marker added by `watchToolEndField`. No test names the function or the marker.
4. `agent/subagents.go:2295`, a delegate drive that stops because the session is closing.
5. `agent/watch_send_token.go:303`, load error in `restoreWatchSendPending`. Only the fuzz seed run checks it.
6. `agent/jobs_nested.go:312`, `nestedOrLocalJobManager`: the owner's store closing between two reads, and returning the wrong record from either lookup.
7. `agent/jobs.go:1868` and `:2148`, a job replaced while it finishes.
8. `agent/session_worktree_relock.go:84`, a worktree with no `.git` file. The gap was reported for session close; the exact close-time line was not confirmed.
9. `agent/internal/mcp/manager.go:2082`, the `!joinExisting` half in `attemptReconnect`.
10. `agent/transcript/append_tail.go:186`, failure to open the file.
11. `agent/workspace_info.go:243`, lowercase `makefile` (needs a case-sensitive filesystem to prove), and skipping recipe and comment lines.
12. `agent/schema/snapshot.go:1137`, sort order of the session list. Not tested in its own package.
13. Error returns that ran only under fuzz seeds that ignored the result: about 28 in `agent/session_init.go`, 7 in `agent/fork.go`, 3 in `agent/session_self_compact.go`, and one each in `session.go`, `session_events.go`, `session_tools_ask.go`, `session_tools_vision.go` and `transcript_authorship.go` under `agent`. Most need an injected fault.
14. Seven error returns in `appwire` that need an injected fault: `client.go:508`, `frame_recorder.go:53`, `jsonrpc.go:171` and `:177`, and three in `LaunchConfigLayer.MarshalJSON` (`types_auth_commands.go:633`).
15. `llm/closed_schema.go:92`, `llm/generate.go:494`, `llm/tool_validation.go:100`, errors adding a schema to the compiler.
16. `tools/tool-fluency/cmd/evener-fluency/main.go`, write or close failure on the results file after it opens. Needs a full disk.
17. Saved-history ownership in the hub, seven conditions: non-local targets, failed lookup, unconfirmed lookup, unrelated errors, and matching by session, thread or running subagent.
18. `scripts/gate/test-timing-budget.sh:351`, passing `--bless-full` on. The Go flag is tested, the forwarding is not.
19. `install.sh:183-185`, `mv` and `ln` failures, and the staged replacement.
20. `test/e2e/fakellm/fakellm.go:88` and `:262`: `Cancelled` never closing, and `PreviousToolCallID` returning the oldest id when only tool results carry one.
21. End-to-end test driver: its can't-listen report, its note files, and the rate-limit fake's model list and error body.
22. Web client replacement, untested since `790788efa7`: holding the old client's last cache write while keeping a useful successor, two failure cases of that cleanup, closing the app's own client only after the last background read, and a time limit on stuck disposal. Found by name search only.
23. Editorial preview page: the grandchild, resumed and question-answer samples.
24. Opt-in memory evaluation totals, since `FuzzEvalLifecycleProgram` was deleted without a replacement.

Things to know before pruning further:

- `agent/internal/contextmgr/context_manager_coverage_test.go` and `cov_w3sub_context_manager_test.go` in the same directory hold the only checks for threshold scaling, `HasClient`, elicited notes, truncation, code-fence stripping, the digest cap and `SetCumulativeUsage`. Move those first.
- `agent/transcript/cov_s4_transcript_fault_test.go` defines helpers that ten other test files used when last counted.
- `TestPersistPendingWatchSendEvictsBeforeStableVerification` (`agent/watch_batch_seam_test.go`) builds a state production cannot reach. It also hangs, rather than fails, when the second event is dropped.

## 4. Possibly flaky tests

1. `TestDrainSkipsChildWhoseLaneRefusedDriveValidation` (`agent/session_worktree_orphan_test.go:3106`). **Failed in five saved runs**, all broad `agent` runs, each time with `the drain blocked on a child whose lane refused revalidation: context deadline exceeded` after 41 to 86 s. One of the five had a deliberate bug applied. Other tests in the same file timed out in some of these runs. Passed three times out of three alone. Likely cause: load; not proven.
2. `TestInlineDelegate_PostHookStopOnSpawnFencesCell` (`agent/delegate_inline_test.go:1302`). **Failed in three saved runs**, all broad `agent` runs in which the test above also failed. Always the subtest where a hook stops the cell: at `:1404` it wanted the hook stop and got `code cell timed out after 5000 ms`. Passes alone. Likely cause: a fixed 5 s cell limit under load.
3. `TestCommunicateQuietYieldPreservesInFlightClientSteering` (`agent/session_communicate_quiet_yield_test.go:453`). **Failed once**, in temp-directory cleanup after its own checks, in a run with a deliberate bug applied. #9745 and #9747 address this kind of failure and no later saved run shows it. Probably fixed.
4. `TestSessionActivityWarmCountsFoldNewDescendantInBoundedSteps` (`agent/session_activity_warm_counts_test.go:736`). **No evidence.** The only failures found were under deliberate bugs, where it should fail. Earlier reports were wrong to call it flaky.

## 5. Swallowed registration errors

Three real tools drop their registration error beside others in the same function that return theirs. If one failed to register, the session would start without it and say nothing.

1. `agent/session_tools_file.go:59`, `edit_file`. `read_file` and `write_file` return theirs.
2. `agent/session_tools_shell.go:226`, `list_dir`.
3. `agent/session_tools_shell.go:377`, `apply_patch`.

The same `_ = ...Register(...)` pattern appears at 23 other places under `agent`. The lead did not check whether each is deliberate:

- `session_tool_definitions.go:588`, `session_tool_registry.go:493` (profile placeholders), `session_tools.go:151`
- `session_tools_ask.go:612`, `session_tools_communicate.go:664`, `session_tools_compact.go:41`, `session_tools_goal.go:14`
- `session_tools_hub.go:170`, `:228`, `:434`, `:889`, `:981`, `:1022`, `session_tools_hub_stop.go:56`
- `session_tools_notes.go:24`, `:40`, `:60`, `:79`, `session_tools_schedule.go:93`, `session_tools_task.go:694`
- `session_tools_web.go:37`, `session_tools_worktree.go:327`, `:366`

No test covers a failed `job_status` or `read_transcript` registration in `registerCoreTools`.

## 6. Stopped `createShell` rebuild

**Goal:** make the `createShell` test helper (`agent/jobs_testhelpers_test.go`) start shells through production code instead of its own copy.

**Branch:** `shell-start-test-helper`, local only, never pushed. Two commits (`eaf30ca1ee`, `a79f5a61e5`) on `9a4b2ba9f3`. The first has the new helper: about 10 lines using `newDelayedShell` and `commitDelayedShell`. It also gives child sessions in `newDelegateShellTree` a context, because they panicked without one. The deletions in the second commit already landed in #9800.

**Four tests fail with it:**

1. `TestDelegateResourceSupervision_QuietShellAttentionCompletesNoActionWithoutSecondReport` (`agent/delegate_resource_supervision_test.go:1234`)
2. `TestRetirementSafetyNotificationPinsDelegateResident` (`agent/session_retirement_evidence_test.go:3160`)
3. `TestRetirementSafetyDescendantShellResidentRunning` (same file, `:3261`)
4. `TestRetirementSafetyColdJobWatchContent` (same file, `:3308`)

**Why:** they start a shell on an idle delegate. Production allows that only while the delegate is running (`agent/delegate_tree_work.go:19-32`) and answers `stale_delegate_lease`. Every other caller passed: 682 tests and 11 fuzz seed programs.

**What the new fixture needs:** start the shell during the delegate's run, from a scripted model step or a real background shell call, then reach the state each test is about:

- Tests 1 and 2: the shell has finished and its notice is pending for a settled delegate.
- Test 3: retirement is attempted while the delegate's shell is running, probably with the delegate itself still running.
- Test 4: a crash with the shell still running, then a restore.

Moving the call into the run is not enough. A delegate waits for its own shells before it settles, so the send used up its full 60 s. A comment at `agent/session_worktree_relock.go:402-412` says a settled delegate with a live background job is a real state. Find out how production gets there first; it decides whether these fixtures are possible or the tests describe something that cannot happen.

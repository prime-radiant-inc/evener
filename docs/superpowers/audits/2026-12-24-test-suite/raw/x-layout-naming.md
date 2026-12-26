# x-layout-naming: names, grouping and package moves

Measured at e07fce9ff7. Nothing was built or run. Counts come from `git ls-files` plus small text scripts. The scripts are regex-based, so counts of helpers and of functions reached only by fuzz targets are close estimates; the compiler decides at PR time.

## What was read

- **Every Go test file (4,646 files, 1.58M lines) and every TS test file (1,343):** by script only, for name, size, build tag, test names and shared declarations.
- **Read in full:** `agent/deadline_sweep_residue_test.go`, both `store_cleanup_test.go` files, testing.md "Proportional Testing", "Copy Is Not a Test Oracle", "Test File Layout" and "Deleting and Consolidating Tests", and `areas/package-boundaries-agent.md`.
- **Opened in part:** about 45 files, for headers and test names (labelled files, oversized files, `TestMain` sites, `deadline_audit_test.go`, seven `.edge` files).
- **Used as input:** the per-slice reports in `raw/` and `areas/package-boundaries-*.md`. I did not repeat their checks. Where this report cites one for a duplicate or a split point, the claim is theirs.
- **Not opened:** most test bodies. No duplicate is claimed here on the strength of names alone.

## Health

- **The naming rule works, but the backlog was never cleaned.** 347 Go files (78,662 lines) match a coverage label in their name; 342 are real, 5 use the word as their subject. 319 of the 321 with a traceable add date were added from June to August 2026. The only one added after October is a legitimate name (`serving_coverage_test.go`). No lint is needed.
- **The helper rule does not hold.** By text count, about 3,150 shared helpers sit in 1,183 topical files and about 400 in helper files.
- **Most sprawl is one-scenario files.** 642 untagged Go files hold exactly one `Test` and fewer than 150 lines (43,050 lines).
- **495 checks in 58 ordinary-looking files never run under `make test`,** because they are named `checkX` or `fuzzScenarioX` and only a fuzz target calls them.
- **Package moves help little.** The boundary study found 124 `agent` tests that can move now, and at most 52 of 1,292 files if every extraction landed. Merging and retiring labelled files does more.

## Inventory

| Directory | Files | Lines | Median | One test or fuzz target | Over 2,500 |
|---|--:|--:|--:|--:|--:|
| agent | 1,292 | 517,811 | 220 | 287 | 18 |
| cmd/evener-hub | 684 | 277,194 | 197 | 170 | 9 |
| agent/execenv | 180 | 47,783 | 168 | 49 | 0 |
| cmd/evener | 176 | 63,696 | 170 | 62 | 1 |
| llm | 144 | 40,545 | 158 | 41 | 0 |
| server | 131 | 33,467 | 143 | 36 | 1 |
| hubcore | 124 | 37,462 | 183 | 19 | 2 |
| appwire | 92 | 18,762 | 108 | 19 | 0 |

Whole repo: 1,188 Go files hold one test or fuzz target; 732 of those are under 100 lines. 49 Go files (167,110 lines) are over 2,500 lines.

| TS area | Files | Lines | Over 2,500 | Over 1,000 with no `describe` |
|---|--:|--:|--:|--:|
| web | 727 | 378,077 | 25 | 72 |
| shared client | 175 | 90,049 | 7 | 11 |
| native | 428 | 164,477 | 5 | 16 |

One Swift file is over: `ios/UITests/TranscriptTests.swift` (4,017).

## The scheme

1. **Name = subject, then behavior.** `<production topic>[_<behavior>][_fuzz|_bench|_live][_<build constraint>]_test.go`. The topic is the production file's stem, or the feature when it spans files.
2. **Never in a file or test name:** cov, covtest, coverage (unless coverage is the subject), gaps, branches, misc, more, final, tail, exact, seed100, waves (s1 to s5, w2, w3), phases, tasks, review rounds, reviewer names, issue numbers, plan codes (k1, l3, 1b), two-letter fuzz lane codes.
3. **One file per topic and build constraint.** A new scenario joins the topic's file unless that file is near 2,500 lines. Start a new file only for a behavior likely to gather several tests.
4. **Shared helpers go in `<area>_helpers_test.go`.** `TestMain` goes in `testmain_test.go`, which 16 packages already do.
5. **Anything that checks behavior is a `TestX`.** A fuzz target is for input that mutation can change.
6. **TS:** `<Subject>.<behavior>.test.ts(x)`, never `.edge` or `.regression`. Helpers are `<area>TestUtils`, the form 64 files already use.

Renaming a file costs nothing in the gates: `scripts/fuzz/fuzz-targets.txt` keys on package and function, and `testing-budget.json` on package and test name. Three paths in `.golangci.yml` (219, 227, 236) name test files. Renaming a **function** is what needs care: see finding 2.

## Findings

### x-layout-naming-1. 342 Go files carry a coverage or wave label (medium, organization, about -1,800)

- By package: agent 165 name matches, cmd/evener-hub 14, auth/openai 11, internal/mcp 10, cmd/evener 9, execenv 8, jobstore 8, the rest in smaller numbers across 50-odd packages.
- 151 of them already have a file of the same topic, tag and package beside them (for example `cov_s2_fork` and `cov_w3init_fork` beside `fork`). 12 of those destinations are already over, or would pass, 2,500 lines. A fold only drops the header and import block, about 12 lines each.
- Some topics have four labelled files: `subagents` (`_branches`, `_cov`, `_covtest`, `cov_w3init_subagents`) and `delegate_runtime` (`_branches`, `_covtest2`, `3`, `4`), which has no plain topic file at all.
- Several mix subjects with nothing in common: `cov_s2_trivia` (hooks, queue, notifications, namer), `events_queue_covtest` (21 guards over about ten topics), `watch_pure_covtest`.

**Plan:** use the map in the appendix. Prune first, as ruled, using the slice reports; then one move-only PR per package. Check combined size before folding: `delegate_tree_reclaim`, `jobs` and `execenv/local` would pass 2,500 if nothing were pruned.

**Risk:** `go test` runs tests in file-name order, so a move can expose a test that depends on order. Treat that as a bug in the test.

### x-layout-naming-2. 677 test and fuzz functions in 158 files carry labels (medium, organization, 0)

- `TestS3Cov_` 57, `TestW2Tail_` 32, `TestS2Cov_` 30, `TestW3Sub_` 24, `TestW3Init_` 23, `TestS1Cov_` 21, `TestS5Cov_` 17, `TestCovX` about 330, 21 names ending in an issue number or `Issue831`, 40 fuzz targets such as `FuzzSessionLifecycleTailCoverage`.
- `-run Fork` finds the fork tests only by luck, and a failure named `TestS2Cov_MutatorsAfterClose` says nothing.

**Plan:** rename in the fold PR for that file, not in a move PR, since a move must have an empty name diff. Check three selectors first: `GATE_FUZZ_TEST_SKIP` (a test whose name contains `SeqFuzz` or `SchemaFuzz` is skipped) and `GATE_HUB_INTEGRATION_RUN` in `scripts/lib/gate-surface-lib.sh`, and `perTestCeiling` in `testing-budget.json`. A renamed fuzz target also needs its registry row and `testdata/fuzz/<name>` directory moved.

### x-layout-naming-3. 495 checks in untagged files never run under `make test` (high, never-runs, about -700)

The gate selects `^(Test|Example)` (`scripts/lib/gate-surface-lib.sh:26`). These functions take only a `*testing.T`, sit in files with no build tag, and are reached only from a fuzz target. In the six packages named below (478 of the 495) that target uses its input as a list index. The checks do run in the fuzz lane and in a plain `go test ./...`.

| Package | Checks | Lines | Files | Driver |
|---|--:|--:|--:|---|
| hubcore | 249 | 6,349 | 25 | `scenarios_fuzz_test.go:8` |
| internal/launchconfig | 108 | 2,449 | 15 | `behavior_program_fuzz_test.go:8` |
| appsource | 45 | 1,143 | 5 | scenario target |
| fspaths | 40 | 1,136 | 2 | `app_paths_program_fuzz_test.go:5`, `behavior_program_fuzz_test.go:8` |
| hubedge | 31 | 476 | 1 | `behavior_program_fuzz_test.go:8` |
| hostlock | 5 | 95 | 1 | `behavior_program_fuzz_test.go:8` |
| others | 17 | 949 | 9 | mixed; some may be real fuzz bodies |

Another 114 (6,049 lines) sit in tagged files. `past_test.go` is 2,647 lines with no `Test` function.

Four slice reports found this one package at a time (go-rest-3, hub-internal-rest 4, hub-internal-hubcore-appsource-1 and -2). It is one mechanical change: rename to `TestX`, delete the selector targets and their registry rows. Do it before any split or rename in those packages, so later diffs have real names. Remove `LaunchConfigThreeStateRoundTrip` from the gate skip list in the same PR, or that test stays skipped.

**Mutation:** break one row fold in `PastIndex`. Today `make test` stays green and only the fuzz lane fails; after the change `TestPastIndex_FoldReplacesStalerIndexedRow` fails.

### x-layout-naming-4. Shared helpers live in topical files (medium, organization, about 0)

testing.md says a helper two files need moves to the helpers file. In `agent`, 421 topical files export about 1,107 helpers; in the hub, 235 export about 745. This is what makes splits and package moves hard: the boundary study lists shared helpers as the first blocker for every move.

Move only the ones that matter. Files that use the helper, by text count:

| Helper home today | Users | Move to |
|---|--:|---|
| `agent/session_test.go` (`newFakeAdapter` 176, `fakeAdapter` 183) | 302 | `testkit_test.go` |
| `agent/delegate_tree_controller_test.go` (`newDelegateControllerTestHarness`) | 91 | `delegate_controller_helpers_test.go` |
| `agent/subagents_test.go` (`newTestSession`) | 88 | `testkit_test.go` |
| `agent/jobs_test.go` (`newTestJM`) | 80 | `jobs_helpers_test.go` |
| `agent/session_communicate_test.go` (`communicateCall`) | 66 | `testkit_test.go` |
| `agent/session_queue_entrypoints_test.go` (holds no test; 15 methods on `Session`) | 62 | `session_queue_helpers_test.go` |
| `agent/delegate_resource_create_test.go`, `_runtime_`, `_bootstrap_`, `_supervision_` | 60, 40, 40, 29 | `delegate_resource_helpers_test.go` |
| `agent/job_watch_test.go` | 59 | `job_watch_helpers_test.go` |
| `agent/session_openai_continuation_phase4d_test.go` (`drainSessionEvents` 49) | 57 | `testkit_test.go` |
| `agent/session_queue_persist_test.go` | 53 | `session_queue_helpers_test.go` |
| `agent/session_tools_worktree_create_test.go` | 51 | `worktree_helpers_test.go` |
| `agent/session_self_compact_test.go` | 50 | `session_compaction_helpers_test.go` |
| `cmd/evener-hub/web_test.go` (`scriptedAppSource` 50) | 77 | `app_source_helpers_test.go` |
| `cmd/evener-hub/e2e_turn_control_test.go` (`clientRequest`, `hubStack`) | 69 | `e2e_helpers_test.go` |
| `cmd/evener-hub/app_auth_instance_test.go`, `app_instances_test.go` | 38, 31 | `app_instances_helpers_test.go` |
| `cmd/evener-hub/app_host_admin_test.go` | 36 | `app_host_helpers_test.go` |
| `cmd/evener/scripted_provider_test.go` (helper file by content) | 50 | rename `scripted_provider_helpers_test.go` |
| `agent/execenv/securepath_test.go` | 47 | `sandbox_helpers_test.go` |
| `internal/transcriptindex/append_test.go` | 46 | `index_helpers_test.go` |
| `server/history_switch_test.go` | 44 | `history_helpers_test.go` |
| `sshconn/manager_test.go` | 35 | `manager_helpers_test.go` |

Settle the kits in x-go-test-kits.md first where the two overlap, so a helper is not moved and then deleted. Leave helpers with two or three users until their file is touched. Helper file names now use at least six styles (`_helpers`, `_test_helpers`, `_testhelpers`, `_fixture`, `_support`, `testkit`); use `_helpers_test.go` for new ones and rename the rest only in passing.

### x-layout-naming-5. 49 Go, 37 TS and one Swift file are over 2,500 lines (medium, organization, about 0)

W2-19 already approves splits as pure moves. The slice reports cover nearly all of them; the table names the plan to follow. Two things only show across slices:

- **Order.** Prune, then fold labelled files, then move helpers, then split. `session_client_mutation_queue` (4,048) is due a 1,346-line `_branches` file and `session_attention` (5,844) another 836 lines.
- **A split breaks finding 7's guard silently.**

`remote_hub_subscription_test.go` (2,836) has no line-by-line plan. Its topics by test: helpers (31 to 163, 694, 1514 to 1765, 2160 to 2208) to `remote_hub_helpers_test.go`; replacement and settle (711 to 1118, 1675 to 1735, 2210, 2352 to 2475, 2620) to `remote_hub_replacement_test.go`; routing and backpressure (1120 to 1460, 2692) to `remote_hub_routing_test.go`; reference translation (1637, 1962 to 2158, 2293) to the existing refs file.

| Lines | File | Split plan |
|--:|---|---|
| 6,229 | agent/delegate_resource_supervision_test.go | agent-delegate-resource-attention 4 |
| 6,103 | cmd/evener-hub/app_instances_test.go | hub-app-rest |
| 5,844 | agent/session_attention_test.go | agent-session-client-attention-ask-1 21 |
| 5,062 | agent/mcpauth/flow_test.go | agent-mcp-1 25 |
| 4,717 | cmd/evener-hub/app_rpc_thread_read_test.go | hub-app-rpc |
| 4,669 | agent/transcript_tools_test.go | agent-jobs-watch-transcript-2 20 |
| 4,470 | agent/session_ask_test.go | agent-session-client-attention-ask-1 21 |
| 4,214 | internal/plugins/marketplace_migration_test.go | go-rest-3 |
| 4,078 | cmd/evener-hub/app_relay_test.go | hub-app-threads-relay-auth-1 21 |
| 4,077 | cmd/evener-hub/internal/sshconn/manager_test.go | hub-internal-rest 17 |
| 4,048 | agent/session_client_mutation_queue_test.go | agent-session-client-attention-ask-1 21 |
| 3,830 | agent/transcript_test.go | agent-jobs-watch-transcript-2 20 |
| 3,779 | llm/providers/internal/openaichat/strict_expressible_test.go | llm-2 |
| 3,709 | agent/session_retirement_evidence_test.go | agent-session-goal-retirement-activity 9 |
| 3,630 | agent/session_memory_test.go | agent-session-model-skill-memory-1 1 |
| 3,607 | cmd/evener-hub/app_host_deploy_test.go | hub-app-host-a |
| 3,593 | cmd/evener/mcp_test.go | evener-cli-1 |
| 3,476 | agent/session_tools_transcript_branches_test.go | agent-session-tools-rest 1 |
| 3,416 | agent/mcpauth/transport_session_test.go | agent-mcp-2 16 |
| 3,410 | internal/plugins/marketplaces_test.go | go-rest-3 |
| 3,404 | agent/session_worktree_orphan_test.go | agent-session-tools-worktree 3 |
| 3,184 | agent/session_dod_definition_test.go | agent-session-model-skill-memory-1 1 |
| 3,120 | agent/jobs_activity_incremental_fold_test.go | agent-jobs-watch-transcript-1 14 |
| 3,077 | internal/devtool/mergeq/gh_test.go | go-rest-3; x-meta-tests-and-docs 1 |
| 3,011 | agent/internal/jobstore/store_incremental_test.go | agent-internal-2 11 |
| 3,010 | cmd/evener-hub/navigation_service_test.go | hub-root-rest-2 9 |
| 2,931 | agent/mcpconfig/config_test.go | agent-mcp-2 16 |
| 2,912 | agent/internal/mcp/oauth_recovery_test.go | agent-mcp-1 25 |
| 2,881 | agent/internal/codemode/bridge_test.go | agent-mcp-1 25 |
| 2,866 | agent/internal/mcp/oauth_session_test.go | agent-mcp-1 25 |
| 2,845 | agent/session_model_test.go | agent-session-model-skill-memory-1 1 |
| 2,845 | agent/deferred_tools_test.go | agent-root-rest-1 6 |
| 2,836 | cmd/evener-hub/internal/appsource/remote_hub_subscription_test.go | this report (below) |
| 2,785 | agent/session_tools_shell_test.go | agent-session-tools-exec |
| 2,763 | internal/devtool/mergeq/mergeq_test.go | go-rest-3; x-meta-tests-and-docs 1 |
| 2,738 | cmd/evener-hub/internal/hubcore/roster_test.go | hub-internal-hubcore-appsource-2 |
| 2,724 | agent/subagent_owned_job_drain_test.go | agent-delegate-tree-rest-2 13 |
| 2,702 | agent/transcript_render_test.go | agent-jobs-watch-transcript-2 20 |
| 2,668 | cmd/evener-hub/app_fork_capabilities_test.go | hub-app-threads-relay-auth-1 21 |
| 2,667 | cmd/evener-hub/spawn_test.go | hub-root-rest-3 |
| 2,660 | cmd/evener-hub/app_threadread_test.go | hub-app-threads-relay-auth-2 |
| 2,647 | cmd/evener-hub/internal/hubcore/past_test.go | hub-internal-hubcore-appsource-2 |
| 2,636 | llm/registry/instances_test.go | llm-3 |
| 2,579 | agent/mcpauth/transport_test.go | agent-mcp-2 16 |
| 2,555 | internal/plugins/resolve_test.go | go-rest-3 |
| 2,536 | cmd/evener-hub/internal/appsource/relay_session_test.go | none needed after the coverage prune (36 lines over) |
| 2,534 | agent/delegate_resource_runtime_test.go | agent-delegate-resource-attention 4 |
| 2,527 | cmd/evener-hub/app_force_stop_test.go | hub-app-threads-relay-auth-1 21 |
| 2,506 | server/appwire_server_test.go | server-appwire-internalapp-3 |

TS files over the guide: 25 web, 7 shared client, 5 native. The largest are `menu.test.tsx` (7,315), `threads.outlineCache.test.ts` (7,290), `useTranscriptScroll.test.ts` (6,556), `Rail.test.tsx` (6,279), `reducer.test.ts` (5,115) and `ProviderConnection.test.tsx` (5,094). Each has a plan in its web, client or native slice report, or needs one there.

### x-layout-naming-6. One topic over many small files (medium, organization, about -1,200)

267 one-test files under 150 lines (19,382 lines) sit beside a file for their parent topic: agent 88, hub 60, cmd/evener 25, appsource 10, hubcore 10. Folding saves only headers, but it makes the existing cases and setup visible to whoever adds the next one.

Worth a PR each:

| Family | Today | Target |
|---|---|---|
| `agent/session_ask_fence_*` | 10 files, 1,128 lines | 2: fence, fence restore |
| `agent/delegate_close_drain_*` | 11 files, 1,489 lines, 15 tests | 2: drain, drain hooks |
| `agent/session_notes_*` | 21 files, 5,990 lines | about 7; `k1`, `l1_retry`, `retry_race`, `roborev4` and `outer_journal` become `session_notes_retry` |
| `agent/transcript_only_*` | 7 files, 899 lines | 2: public view, history |
| `agent/deferred_schema_*` | 6 files, 511 lines | 1 |
| `agent/jobs_panel*` | 8 files, 2,817 lines | 3: panel, owner-authoritative, unix |
| `cmd/evener-hub/app_threadread_*` | 29 files, 9,974 lines; 15 are under 135 lines | about 10 |
| `cmd/evener-hub/session_observation_*` | 11 files, 2,292 lines | 4: core, rotation, admission, pagination |
| `cmd/evener-hub/attention_roster_*` | 5 files, 603 lines, 5 tests | 1 |
| `server/thread_envelope*` | 11 files plus helpers | 3 |
| `agent/execenv/grep_*` | 29 files, 5,101 lines | about 10, one per topic and build constraint |

16 parent files would pass 2,500 lines if everything were folded in (`session_ask`, `session_attention`, `app_relay`, `app_instances` and others). Fold their small files into a sibling topic instead.

Do not chase the other 375 one-test files; many are real single topics.

### x-layout-naming-7. A source guard is pinned to two test file names (medium, over-testing, -200)

`agent/deadline_sweep_residue_test.go` reads `session_model_test.go` (:37) and `job_watch_events_test.go` (:66) as text.

- When `session_model_test.go` is split, the guard keeps passing and stops checking every test that moved.
- When `TestProgressTimerFiresPeriodically` moves, it fails with "could not locate".
- `TestNoBareWallClockDeadlineInAgentTests` (`agent/deadline_audit_test.go:45`) already scans every test file in the package and rejects any bare literal that has no `TRIPWIRE:` reason, so it is the better form of the first check.

**Plan:** delete the file before the `session_model` split. agent-root-rest-1 and x-meta-tests-and-docs 7 reach the same conclusion for other reasons. **Mutation:** put a bare `5*time.Second` in a `context.WithTimeout` in `session_model_test.go`; the deadline audit must fail. What is lost: a 5-second bound that does carry a `TRIPWIRE:` comment would pass. For the second check, make the timer fire once: `TestProgressTimerFiresPeriodically` must fail.

### x-layout-naming-8. `agent`'s `TestMain` hides in the worktree create tests (low, organization, 0)

`agent/session_tools_worktree_create_test.go:65` sets HOME, XDG, temp and git for all 1,292 files. 16 packages use `testmain_test.go`. Also misplaced: `internal/worktree/predicates_test.go`, `internal/acpclient/session_test.go`, `internal/daemonprocess/process_unix_test.go`, `internal/devtool/testredundancy/runner_test.go`, `cmd/evener-cilanes/run_test.go`, the root's `timingbudget_test.go`, and `llm/main_test.go`. Move each whole. The `agent` one is a prerequisite for the finding 4 worktree helpers.

### x-layout-naming-9. Issue, phase, plan and review names (low, organization, 0)

| File | Rename or fold to |
|---|---|
| `agent/session_communicate_issue627`, `_issue831` | `session_communicate_repair` |
| `agent/session_tool_repair_issue621` | `tool_schema_explanation`. All 18 tests call `repair.ExplainSchemaError`, whose suite is in `internal/tool/repair`, but they take locations from the real validator through `agent` helpers (`offendingField`). Prune against `explain_oneof` (agent-session-tools-rest, agent-internal-2) before deciding where the rest lives |
| `agent/session_openai_continuation_phase0a`, `4d`, `9`, `10` | `session_openai_continuation` (one file, 1,332 lines) |
| `agent/session_openai_continuation_phase5b` | `apilog_session_attribution` (it tests transcript and API-log separation) |
| `agent/session_openai_continuation_phase12_live` | `session_openai_continuation_live`; its gate `EVENER_OPENAI_RESPONSES_PHASE12_E2E` (:28) needs a name without the phase, and appears in no other file |
| `agent/session_model_call_phase8` | `session_model_fallback`; its last test is about image results and belongs with vision |
| `agent/task4_token_budget`, `agent/final_fix_warning` | `session_token_budget`, `session_token_budget_warnings` |
| `agent/session_dod_definition`, `session_dod`, `session_dod_endturn` | gone after the split in finding 5; `session_dod` holds only fakes |
| `agent/provider_instance_1b_integration` | `provider_instance_routing` |
| `server/appwire_notes_k3`, `thread_envelope_notes_l3` | `appwire_notes`, `thread_envelope_notes` |
| `internal/apptranscript/issue2432_projector_turnid` | `projector_turn_id` |
| `evener-fluency/issue187`, `review` | named for their subjects |
| `contextmgr/task8_strategy_fuzz`, `jobstore/task8_output_recovery_fuzz` | drop `task8` |
| `repair/explain_oneof_review` | `explain_oneof` |
| `llm/adapter_timeout_review`, `response_idle_review` | fold into the timeout files |

### x-layout-naming-10. Fuzz files named by lane code (low, organization, 0)

About 36 files are `fuzz_<code>_*` (`ac`, `ar`, `ct`, `fc1`, `fc2`, `jd`, `lf`, `lx`, `mc`, `wv`, `wx`, `ap`) or start with `dr2_`, `lcfg_`, `areq_`, `cxjs_`. The codes are not explained anywhere I found. Everywhere else the form is `<area>_fuzz_test.go`. Rename files freely; leave the function names, since each is a registry row and may own a corpus. Do this after agent-cov-fuzz-files 2, 8 and 9 retire the finite-domain targets.

### x-layout-naming-11. Moving tests out of `agent` and the hub (medium, organization, 0)

I checked the claim in the brief against `areas/package-boundaries-agent.md` and `-hub.md` and adopt their numbers.

| Move | Ready? | Tests |
|---|---|--:|
| `agent` to `agent/task` (`task_store_test.go`: 41 of 59 tests) | yes | 44 |
| `agent` to `internal/tool`, `schema`, `delegatestore`, `events`, `plugin`, seven others | yes, after name-collision checks | 80 |
| Hub tests of `transcriptindex`, `fspaths`, `hubcore`, `launchconfig`, `appwire` | yes | 15 |
| Tool-call preparation, workspace scan, project naming | with production code | 135 |
| Hub providers | after a small seam change; whole file moves 32 | 411 |
| Hub hosts, navigation | needs a design record | 729 |
| `agent` root script tests to `scripts/*` | see package-boundaries-root | |

Answer to the question: no, the test-heavy subjects (delegates, jobs, watch, session) cannot move. Their tests build a `Session` or use unexported state. 5,643 of 9,643 `agent` tests are in that group. The hub's standing "no split" ruling was conditional on W2-13, which has landed, so it is due for a fresh decision by Jesse.

Every cross-package move is its own PR. Run `scripts/ops/test-inventory.sh go` on both packages, concatenate the lists before and after, and diff. The script takes one package at a time.

### x-layout-naming-12. TS: coverage-line files and flat suites (low, organization, about -150)

- 12 `.edge` files and 2 `regression` files (3,270 lines). Of the seven I opened, five say in the header that they exist for coverage, for example `SessionChrome.edge.test.tsx`: "close the remaining uncovered lines: onRename error catch (171-172)". Those production line numbers are already stale by design. The behaviors are real (a failed rename shows an error), so fold each into its sibling and drop the header. `CommandPalette` is already 3,075 lines, so its 487 go into topical files.
- 99 TS files over 1,000 lines have no `describe`, so a failure list and a split have nothing to group by. Add groups when a file is split, not before.
- testing.md names `<area>Fixtures.ts` and `<area>TestHarness.tsx`; 64 helper files use `TestUtils`. Change the doc to match.

### x-layout-naming-13. References to test files that no longer exist (medium, docs, about -40)

`token-contract.test.ts` was deleted in 65d5c4d5d3 (#8891). 56 lines in 42 files still cite it, not counting history docs, including `docs/developing-evener/design-system.md:15, 66, 118-119` and comments in shipped widgets (`widgets/chip/index.tsx:49`, `widgets/failureglyph/index.tsx:13`). They tell a developer that a test enforces the token rules. Others: `agent/job_watch_test.go:279` (`job_delegate_drivedown_test.go`), `agent/session_tools_worktree_livework_test.go:293`, `session_tools_worktree_errors_test.go:38`, `cmd/evener-hub/app_fork_capabilities_test.go:1408`, `cmd/evener-hub/internal/hubtest/ids.go:13` ("identifier_audit_test.go fails").

**Plan:** for each token rule, name the check that enforces it now, or say that none does. In every move PR, run `git grep <old file name>` and fix the hits. Prefer citing a test name over a file name, since names survive moves.

### x-layout-naming-14. Update the layout rules (low, docs, about +10)

testing.md bans "a sprint, round, pass or coverage label". It does not mention gaps, branches, issue numbers, phases or lane codes, and it says "Topical files import the helpers file", which does not apply to Go. Replace those bullets with the scheme above. No lint: the rule has held since October without one.

### x-layout-naming-15. History in test comments and titles (low, docs, about -400)

About 2,060 comment lines in 783 Go test files cite a kata, issue, review round or task number, and 124 TS test titles do. AGENTS.md puts that in commit messages. Clean each file when a fold or split opens it. A separate sweep would conflict with everything else here.

## Recommended sequence

1. **Make hidden checks run:** finding 3, one PR per package group.
2. **Remove the trap:** finding 7. Fix the stale token-contract references (13) and the doc rule (14).
3. **Prune:** the deletions in the slice reports, under the settled coverage-wave ruling.
4. **Helper homes and `TestMain`:** findings 4 and 8, move-only.
5. **Fold and rename:** findings 1, 2, 6, 9, 12, one package per PR. Folds and moves are separate from deletions.
6. **Split** what is still over 2,500 lines: finding 5, move-only.
7. **Package moves:** finding 11, `agent/task` first.
8. Findings 10 and 15 ride along.

Each move-only PR shows an empty `test-inventory.sh` diff. In `agent`, include the tagged lists (`-tags evenerfuzz`), since 100-odd files are invisible without the tag.

## Considered and left alone

- **The hub's `app_` prefix.** It says little, but renaming hundreds of files for it buys nothing.
- **`closeOnCleanup`** exists in both the hub and `hubcore` (25 and 22 lines). Two copies do not justify an export.
- **The two Windows-only test files.** agent-root-rest-2 covers the `agent` one; the hub one is a compile stub that `TestMain` needs.

## Appendix: destination for every coverage-labelled Go file

Destinations assume the prune has happened; whatever survives goes here. "(create)" means no such file exists yet. Names are without `_test.go`. "After its split" means the destination is over the guide today.

### `agent` (165 files, 44,252 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| aside_covtest | 134 | `aside` |
| cov_s2_fork | 166 | `fork` |
| cov_s3_status | 66 | `status` |
| cov_s3_workspace | 139 | `workspace` |
| cov_w3init_fork | 163 | `fork` |
| cov_w3init_session | 139 | `session` |
| cov_w3init_subagents | 95 | `subagents` |
| cov_w3sub_atif | 78 | `atif` |
| delegate_delivery_branches | 740 | `delegate_delivery` |
| delegate_shell_repair_covtest | 451 | `delegate_shell_repair` |
| delegate_tree_controller_covtest2 | 248 | `delegate_tree_controller` |
| delegate_tree_controller_covtest | 163 | `delegate_tree_controller` |
| delegate_tree_finish_branches | 838 | `delegate_tree_finish` |
| delegate_tree_finish_covtest2 | 223 | `delegate_tree_finish` |
| delegate_tree_finish_covtest | 119 | `delegate_tree_finish` |
| delegate_tree_reclaim_branches | 292 | `delegate_tree_reclaim` |
| delegate_tree_reclaim_covtest2 | 348 | `delegate_tree_reclaim` |
| delegate_tree_reclaim_covtest | 99 | `delegate_tree_reclaim` |
| delegate_tree_restore_branches | 406 | `delegate_tree_restore` |
| delegate_tree_start_branches | 641 | `delegate_tree_start` |
| delegate_tree_steer_covtest | 127 | `delegate_tree_steer` |
| delegate_tree_stop_branches | 604 | `delegate_tree_stop` |
| delegate_tree_work_covtest | 143 | `delegate_tree_work` |
| job_shell_seed100_fuzz | 332 | `job_shell_fuzz` |
| job_transcript_read_covtest | 451 | `job_transcript_read` |
| job_watch_branches | 668 | `job_watch` |
| job_watch_cov | 241 | `job_watch` |
| job_watch_covtest2 | 723 | `job_watch` |
| jobs_activity_branches | 1844 | `jobs_activity` |
| jobs_activity_cov | 193 | `jobs_activity` |
| jobs_cov | 306 | `jobs` |
| jobs_covtest2 | 713 | `jobs` |
| jobs_panel_covtest2 | 173 | `jobs_panel` |
| jobs_panel_covtest3 | 77 | `jobs_panel` |
| jobs_panel_covtest | 100 | `jobs_panel` |
| salvage_covtest | 169 | `salvage` |
| sandbox_delegate_covtest2 | 136 | `sandbox_delegate` |
| sandbox_delegate_covtest | 323 | `sandbox_delegate` |
| session_client_mutation_cov | 118 | `session_client_mutation` |
| session_client_mutation_persist_covtest | 568 | `session_client_mutation_persist` |
| session_namer_covtest | 209 | `session_namer` |
| session_queue_cov | 98 | `session_queue` |
| session_set_model_covtest | 90 | `session_set_model` |
| session_tools_covtest2 | 157 | `session_tools` |
| session_tools_covtest | 23 | `session_tools` |
| session_tools_jobs_cov | 353 | `session_tools_jobs` |
| session_tools_jobs_covtest2 | 1295 | `session_tools_jobs` |
| session_tools_worktree_branches | 951 | `session_tools_worktree` |
| session_tools_worktree_covtest | 639 | `session_tools_worktree` |
| subagent_manager_covtest | 163 | `subagent_manager` |
| subagents_branches | 541 | `subagents` |
| subagents_cov | 113 | `subagents` |
| subagents_covtest | 458 | `subagents` |
| transcript_lookup_covtest | 301 | `transcript_lookup` |
| tree_counter_covtest | 90 | `tree_counter` |
| worktree_porcelain_cache_covtest | 91 | `worktree_porcelain_cache` |
| cov_w3sub_session_tools_shell | 92 | `session_tools_shell` after its split |
| jobs_activity_past_covtest | 550 | `jobs_activity_past` after its split |
| session_attention_branches | 626 | `session_attention` after its split |
| session_attention_cov | 210 | `session_attention` after its split |
| session_client_mutation_queue_branches | 1346 | `session_client_mutation_queue` after its split |
| transcript_render_covtest | 125 | `transcript_render` after its split |
| cov_intg_hooks | 347 | `session_tool_hooks` (create) |
| cov_intg_mcp | 641 | `mcp_integration` |
| cov_mcp_warning_flush | 150 | `session_mcp_warnings` (create) |
| cov_reconnect_hint | 21 | `session_mcp_warnings` (create) |
| cov_s1_comparators | 86 | `watch_delivery` |
| cov_s1_configure_watch | 46 | `job_watch_config` |
| cov_s1_createshell | 30 | `job_shell` |
| cov_s1_event_filter | 46 | `job_watch_events` |
| cov_s1_job_log_helpers | 103 | delete (test-only loader); s1cov_writeJobLog to jobs_helpers |
| cov_s1_runshell | 73 | `job_shell` |
| cov_s1_watch_event_target | 45 | `job_watch_events` |
| cov_s1_watch_targets | 63 | `job_watch_config` |
| cov_s1_watch_validate | 40 | `job_watch_send` |
| cov_s1_watchlist_receiver | 56 | `watch_projection` (create) |
| cov_s2_afteraction | 47 | `context_strategy` |
| cov_s2_getters | 50 | `session` |
| cov_s2_lifecycle | 103 | `session_lifecycle` |
| cov_s2_modelcall | 34 | `session_model` |
| cov_s2_persist | 76 | `session_vision_native` |
| cov_s2_prepare | 84 | `session_model` |
| cov_s2_prompts | 61 | split: project_docs / session_set_model |
| cov_s2_restore | 31 | session_restore_guards (new) |
| cov_s2_selfcompact | 164 | `session_self_compact` |
| cov_s2_strategy | 43 | `context_strategy` |
| cov_s2_stream | 72 | `session_stream` |
| cov_s2_trivia | 127 | split by subject: hook_warnings, session_queue, notification, session_namer |
| cov_s3_communicate | 157 | `session_communicate` |
| cov_s3_filetools | 58 | delete (duplicate); see agent-cov-fuzz-files 12 |
| cov_s3_find | 255 | `session_tools_find_filters` |
| cov_s3_misc | 86 | split by subject: session_tools, session_tools_jobs, transcript_render |
| cov_s3_outline | 205 | session_outline (new) |
| cov_s3_render | 142 | transcript_render_values (new) |
| cov_s3_renderoutline | 118 | session_outline (new) |
| cov_s3_shelltools | 327 | session_tools_search (new) |
| cov_s3_vision | 184 | `session_vision_native` |
| cov_s5_agent_small | 86 | split by subject: builtin_agents, session_tools_task |
| cov_s5_helpers | 150 | split by subject: subagents, diagnostics, session_model |
| cov_s5_subagents_helpers | 148 | `subagents` |
| cov_stweb_fuzz | 463 | convert to Test functions first |
| cov_task_updated | 243 | `session_tools_task` |
| cov_tt_agent | 79 | split by subject |
| cov_w2conc_processoneinput | 21 | `session_lifecycle` |
| cov_w2conc_progresstick | 164 | `watch_progress_coalesce` |
| cov_w2conc_runshell | 55 | `job_shell` |
| cov_w2tail_find | 34 | `session_tools_find_filters` |
| cov_w2tail_namer | 64 | `session_namer` |
| cov_w2watch_clear | 71 | `job_watch` |
| cov_w2watch_configure | 77 | `job_watch_config` |
| cov_w2watch_detached | 159 | `job_watch` |
| cov_w2watch_list | 83 | `watch_projection` (create) |
| cov_w2watch_token | 37 | `job_watch` |
| cov_w3init_pending | 74 | `session_start_environment` |
| cov_w3init_restore | 122 | session_restore_guards (new) |
| delegate_tree_cov | 120 | `delegate_tree_steer` |
| events_queue_covtest | 397 | split by subject (21 guards) |
| job_transcript_read_locate_covtest | 147 | `job_transcript_read` |
| jobs_nested_seed100_more | 290 | convert or retire with its registry row |
| jobs_pure_covtest | 489 | split: jobs / job_watch |
| jobs_seed100_fuzz | 279 | convert or retire with its registry row |
| jobs_seed100_more | 311 | convert or retire with its registry row |
| jobs_seed100_range_a | 88 | convert or retire with its registry row |
| jobs_seed100_range_b | 39 | convert or retire with its registry row |
| jobs_seed100_range_c | 59 | convert or retire with its registry row |
| nested_drain_branches_fuzz | 214 | convert or retire with its registry row |
| nil_guards_covtest | 238 | split by subject (21 guards) |
| remaining_exact_coverage_fuzz | 93 | convert or retire with its registry row |
| retained_apilog_covtest | 435 | retained_apilog (rename) |
| session_engine_coverage_fuzz | 59 | convert or retire with its registry row |
| session_go_tail_coverage_fuzz | 218 | convert or retire with its registry row |
| session_init_seed100_exact_fuzz | 409 | convert or retire with its registry row |
| session_init_worktree_seed100_fuzz | 204 | convert or retire with its registry row |
| session_jobtree_drain_seed100_more | 126 | convert or retire with its registry row |
| session_lifecycle_tail_coverage_fuzz | 379 | convert or retire with its registry row |
| session_model_call_tail_coverage_fuzz | 258 | convert or retire with its registry row |
| session_tool_round_tail_coverage_fuzz | 248 | convert or retire with its registry row |
| session_tools_jobs_seed100_final | 31 | convert or retire with its registry row |
| session_tools_jobs_seed100_more | 56 | convert or retire with its registry row |
| session_tools_jobs_seed100_range_a | 67 | convert or retire with its registry row |
| session_tools_jobs_seed100_range_b | 58 | convert or retire with its registry row |
| session_tools_jobs_seed100_range_c | 83 | convert or retire with its registry row |
| session_tools_jobs_seed100_range_d | 134 | convert or retire with its registry row |
| session_tools_worktree_seed100_exact_fuzz | 244 | convert or retire with its registry row |
| steering_kind_coverage | 162 | keep: coverage of steering kinds is the subject |
| watch_pure_covtest | 762 | split: job_watch / jobs / subagents |
| apilog_read_covtest | 510 | `apilog_read` (create) |
| cov_w2tail_transcript_read | 65 | `transcript_read` (create) |
| cov_w3sub_session_tools_file | 95 | `session_tools_file` (create) |
| delegate_legacy_state_covtest | 134 | `delegate_legacy_state` (create) |
| delegate_runtime_branches | 602 | `delegate_runtime` (create) |
| delegate_runtime_covtest2 | 55 | `delegate_runtime` (create) |
| delegate_runtime_covtest3 | 60 | `delegate_runtime` (create) |
| delegate_runtime_covtest4 | 542 | `delegate_runtime` (create) |
| delegate_tree_attention_branches | 877 | `delegate_tree_attention` (create) |
| delegate_tree_attention_covtest | 76 | `delegate_tree_attention` (create) |
| delegate_tree_watch_branches | 493 | `delegate_tree_watch` (create) |
| delegate_tree_watch_covtest2 | 226 | `delegate_tree_watch` (create) |
| job_delegate_covtest | 150 | `job_delegate` (create) |
| s4cov_transcript_read | 450 | `transcript_read` (create) |
| session_tools_ask_covtest | 518 | `session_tools_ask` (create) |
| session_tools_transcript_branches | 3476 | `session_tools_transcript` (create) |
| session_tools_transcript_covtest2 | 207 | `session_tools_transcript` (create) |
| session_tools_worktree_dispose_branches | 382 | `session_tools_worktree_dispose` (create) |
| session_tools_worktree_dispose_covtest2 | 258 | `session_tools_worktree_dispose` (create) |

### `cmd/evener-hub` (14 files, 3,231 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| app_rpc_gaps | 755 | `app_rpc` |
| frontend_hash_gaps | 49 | `frontend_hash` |
| project_delete_gaps | 285 | `project_delete` |
| spawn_daemonlog_coverage | 432 | `spawn_daemonlog` |
| spawn_daemonlog_gaps | 199 | `spawn_daemonlog` |
| web_api_tree_gaps | 169 | `web_api_tree` |
| web_covtest | 588 | `web` |
| web_settings_gaps | 114 | `web_settings` |
| app_relay_coverage | 145 | `app_relay` after its split |
| app_relay_gaps | 158 | `app_relay` after its split |
| app_threadread_gaps | 47 | `app_threadread` after its split |
| spawn_gaps | 194 | `spawn` after its split |
| web_session_coverage | 35 | `web_session` (create) |
| app_credentials_coverage | 61 | `app_credentials` (create) |

### `auth/openai` (11 files, 1,476 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| cov_au_claims | 36 | `claims` |
| cov_au_config | 102 | `config` |
| cov_au_device | 149 | `device` |
| cov_au_manual | 24 | `manual` |
| cov_au_server | 63 | `server` |
| cov_au_service | 283 | `service` |
| cov_au_storage | 115 | `storage` |
| cov_au_tokens | 64 | `tokens` |
| cov_au_fs_errors | 94 | `fs_errors` (create) |
| cov_au_login_completion | 127 | `login_completion` (create) |
| cov_tt_auth | 419 | `auth` (create) |

### `agent/internal/mcp` (10 files, 1,719 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| cov_intg_manager | 110 | `manager` |
| cov_w2tail_manager | 64 | `manager` |
| cov_channelb | 71 | `channelb` (create) |
| cov_convmutex | 60 | `convmutex` (create) |
| cov_parallel | 142 | `parallel` (create) |
| cov_reconnect | 854 | `reconnect` (create) |
| cov_redial | 83 | `redial` (create) |
| cov_rollback | 148 | `rollback` (create) |
| cov_s5_headers | 66 | `headers` (create) |
| cov_twostage | 121 | `twostage` (create) |

### `cmd/evener` (9 files, 1,349 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| serve_gaps | 79 | `serve` after its split |
| cov_rp_evener_helpers | 43 | `evener_helpers` (create) |
| main_coverage_fuzz | 196 | convert or retire with its registry row |
| openai_auth_coverage_fuzz | 337 | convert or retire with its registry row |
| plugincmd_coverage_fuzz | 177 | convert or retire with its registry row |
| run_coverage_fuzz | 269 | convert or retire with its registry row |
| seed_coverage_fuzz | 125 | convert or retire with its registry row |
| serve_coverage_fuzz | 97 | convert or retire with its registry row |
| upgrade_seed_coverage_fuzz | 26 | convert or retire with its registry row |

### `agent/execenv` (8 files, 2,410 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| cov_s4_local | 844 | `local` |
| local_covtest | 146 | `local` |
| project_resolver_covtest | 275 | `project_resolver` |
| securepath_covtest | 88 | `securepath` |
| cov_w2conc_streamcommand | 125 | `streamcommand` (create) |
| project_resolver_misc_covtest | 85 | `project_resolver_misc` (create) |
| gitignore_covtest | 709 | `gitignore` (create) |
| command_runtime_covtest | 138 | same topic; the destination has a different build constraint, so keep a separate file |

### `agent/internal/jobstore` (8 files, 1,509 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| cov_w2tail_output | 189 | `output` |
| cov_w3sub_output | 240 | `output` |
| output_snapshot_covtest | 102 | `output_snapshot` |
| cov_s4_jobstore | 656 | `jobstore` (create) |
| jobstore_covtest | 23 | `jobstore` (create) |
| output_window2_covtest | 85 | `output_window2` (create) |
| output_window_covtest | 97 | `output_window` (create) |
| store_cursor_covtest | 117 | `store_cursor` (create) |

### `appwire` (6 files, 1,203 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| client_gaps2 | 79 | `client` |
| jsonrpc_coverage | 143 | `jsonrpc` |
| protocol_gaps | 40 | `protocol` |
| cov_rhub_appwire | 726 | `appwire` (create) |
| registered_coverage_default | 7 | keep: pairs with the reachability proof |
| registered_coverage_evenerfuzz | 208 | keep: `WireTypeRegistryCoverage` is selected by name in the gate skip list |

### `cmd/evener-hub/internal/appsource` (6 files, 1,341 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| local_daemon_coverage | 214 | `local_daemon` |
| local_daemon_covtest | 119 | `local_daemon` |
| local_daemon_gaps | 379 | `local_daemon` |
| relay_session_gaps | 276 | `relay_session` after its split |
| cov_rp_local_helpers | 129 | `local_helpers` (create) |
| coverage_completion | 224 | `completion` (create) |

### `internal/plugins` (6 files, 1,524 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| coverage_atomic_git_fuzz_unix | 189 | convert or retire with its registry row |
| coverage_doctor_gc_fuzz | 193 | convert or retire with its registry row |
| coverage_install_fuzz | 313 | convert or retire with its registry row |
| coverage_marketplaces_fuzz | 357 | convert or retire with its registry row |
| coverage_misc_fuzz | 260 | convert or retire with its registry row |
| coverage_source_manifest_fuzz | 212 | convert or retire with its registry row |

### `agent/internal/delegatestore` (5 files, 1,491 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| fold_cov | 191 | `fold` |
| fold_covtest2 | 399 | `fold` |
| store_covtest | 745 | `store` |
| delegatestore_covtest | 127 | `delegatestore` (create) |
| store_clone_covtest | 29 | `store_clone` (create) |

### `agent/internal/tool` (5 files, 929 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| breaker_covtest | 44 | `breaker` |
| cov_w2tail_apply_patch | 107 | `apply_patch` |
| cov_w3sub_apply_patch | 134 | `apply_patch` |
| cov_s4_tool | 463 | `tool` (create) |
| tool_covtest | 181 | `tool` (create) |

### `cmd/evener-dev` (5 files, 1,686 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| main_coverage | 16 | `main` |
| main_covtest | 38 | `main` |
| shardplan_gaps | 28 | `shardplan` |
| agentshards_coverage | 1369 | `agentshards` (create) |
| agentshards_gaps | 235 | `agentshards` (create) |

### `cmdutil` (5 files, 581 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| api_logging_gaps | 54 | `api_logging` |
| cov_rhub_cmdutil | 239 | `cmdutil` |
| legacymigration_gaps | 39 | `legacymigration` |
| cov_rp_listmodels | 85 | `listmodels` (create) |
| coverage_program_fuzz | 164 | convert or retire with its registry row |

### `agent/internal/contextmgr` (4 files, 559 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| context_manager_coverage | 294 | `context_manager` (create) |
| contextmgr_covtest | 37 | `contextmgr` (create) |
| cov_s5_strategies | 70 | `strategies` (create) |
| cov_w3sub_context_manager | 158 | `context_manager` (create) |

### `agent/provider` (3 files, 258 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| cov_w2tail_profile | 120 | `profile` |
| cov_w2tail_overrides | 109 | `overrides` (create) |
| provider_covtest | 29 | `provider` (create) |

### `agent/sandbox` (3 files, 256 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| gitsurface_covtest | 129 | `gitsurface` |
| session_scratch_covtest | 61 | `session_scratch` |
| sandbox_covtest | 66 | `sandbox` (create) |

### `cmd/evener-migrate` (3 files, 505 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| main_coverage | 249 | `main` |
| rewrite_gaps | 100 | `rewrite` |
| migrate_coverage | 156 | `migrate` (create) |

### `identifier` (3 files, 399 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| git_coverage | 247 | `git` |
| project_coverage | 27 | `project` |
| identifier_covtest | 125 | `identifier` (create) |

### `llm/apilog` (3 files, 567 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| codec_coverage | 279 | `codec` |
| header_coverage | 71 | `header` |
| record_coverage | 217 | `record` |

### `server` (3 files, 177 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| appwire_runtime_gaps | 101 | `appwire_runtime` |
| cov_rhub_server | 34 | `server` |
| server_gaps | 42 | `server` |

### `cmd/llmcall` (3 files, 645 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| cov_rp_llmcall | 418 | `llmcall` (create) |
| coverage_fuzz | 41 | `fuzz` (create) |
| coverage | 186 | rename for its subject |

### `agent/events` (2 files, 149 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| eventdata_program_coverage_fuzz | 58 | `eventdata_program_fuzz` |
| eventdata_covtest | 91 | `eventdata` (create) |

### `agent/internal/hooks` (2 files, 140 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| cov_s5_hooks | 94 | `hooks` |
| hooks_covtest | 46 | `hooks` |

### `agent/internal/installid` (2 files, 249 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| installation_id_covtest | 156 | `installation_id` |
| lock_unix_covtest | 93 | `lock_unix` (create) |

### `agent/plugin` (2 files, 109 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| evenerwide_covtest | 95 | `evenerwide` |
| cov_s5_eventtier | 14 | `eventtier` (create) |

### `cmd/evener-fuzz-harvest` (2 files, 614 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| raw_gaps | 77 | `raw` |
| coverage | 537 | rename for its subject |

### `cmd/evener-fuzzcov` (2 files, 560 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| main_coverage | 539 | `main` |
| run_covtest | 21 | `run` (create) |

### `cmd/evener-transcript-v2-upgrade` (2 files, 690 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| main_coverage | 176 | `main` |
| main_gaps | 514 | `main` |

### `internal/appprojector` (2 files, 387 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| appwire_projection_coverage | 357 | `appwire_projection` |
| appwire_projection_gaps2 | 30 | `appwire_projection` |

### `internal/devtool/scratch` (2 files, 82 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| scratch_coverage | 65 | `scratch` |
| scratch_gaps | 17 | `scratch` |

### `internal/launchconfig` (2 files, 159 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| merge_coverage | 55 | `merge` |
| coverage | 104 | rename for its subject |

### `internal/maketargetsdoc` (2 files, 1,161 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| main_coverage | 115 | `main` |
| main_gaps | 1046 | `main` |

### `agent/schema` (2 files, 226 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| schema_covtest | 63 | `schema` (create) |
| cov_s5_snapshot | 163 | `snapshot` (create) |

### `cmd/evener-doctor` (2 files, 153 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| coverage_fuzz | 44 | `fuzz` (create) |
| coverage | 109 | rename for its subject |

### `cmd/evener-internalcheck` (2 files, 135 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| coverage_fuzz | 28 | `fuzz` (create) |
| coverage | 107 | rename for its subject |

### `envvars` (2 files, 135 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| cov_ev_registry | 66 | `ev_registry` (create) |
| cov_ev_var | 69 | `ev_var` (create) |

### `tools/tool-fluency/cmd/evener-fluency` (2 files, 897 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| coverage_program_fuzz | 446 | convert or retire with its registry row |
| offline_coverage | 451 | `offline` (create) |

### `test/e2e/fakellm` (2 files, 350 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| fakellm_coverage | 176 | `fakellm` (create) |
| fakellm_covtest | 174 | `fakellm` (create) |

### `agent/diagnostic` (1 files, 94 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| cov_s5_diagnostic | 94 | `diagnostic` |

### `agent/internal/artifactstore` (1 files, 154 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| store_covtest | 154 | `store` |

### `agent/internal/atif` (1 files, 71 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| cov_s5_atif | 71 | `atif` |

### `agent/internal/globpattern` (1 files, 130 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| expand_covtest | 130 | `expand` |

### `agent/internal/goal` (1 files, 40 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| goal_covtest | 40 | `goal` |

### `agent/internal/sessionlog` (1 files, 60 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| cov_s5_sessionlog | 60 | `sessionlog` |

### `agent/internal/tool/repair` (1 files, 599 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| explain_covtest | 599 | `explain` |

### `agent/skill` (1 files, 74 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| cov_s5_skills | 74 | `skills` |

### `internal/devtool/covstmt` (1 files, 34 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| covstmt_gaps | 34 | `covstmt` |

### `llm/providers/internal/transport` (1 files, 97 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| api_attempt_coverage | 97 | `api_attempt` |

### `test/e2e/fake429` (1 files, 85 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| main_coverage | 85 | `main` |

### `agent/mcpconfig` (1 files, 24 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| cov_s5_globalpath | 24 | `globalpath` (create) |

### `agent/task` (1 files, 53 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| cov_s5_task | 53 | `task` (create) |

### `agent/transcript` (1 files, 878 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| cov_s4_transcript_fault | 878 | `transcript_fault` (create) |

### `cmd/evener-dev/bin` (1 files, 70 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| dispatch_covtest | 70 | `dispatch` (create) |

### `cmd/evener-fuzzregistry` (1 files, 346 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| coverage | 346 | rename for its subject |

### `cmd/evener/internal/launchcheck` (1 files, 337 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| coverage | 337 | rename for its subject |

### `.` (1 files, 56 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| coverage_covstmt_audit | 56 | keep: covstmt is the subject |

### `fuzz/promoter` (1 files, 313 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| coverage_fuzz | 313 | `fuzz` (create) |

### `internal/selfupdate` (1 files, 437 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| cov_rhub_selfupdate | 437 | `selfupdate` (create) |

### `internal/transcriptindex` (1 files, 182 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| serving_coverage | 182 | keep: serving coverage is the subject |

### `llm` (1 files, 147 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| stream_generate_coverage_fuzz | 147 | `stream_generate_fuzz` (create) |

### `test/e2e/fakellm/cmd` (1 files, 53 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| run_coverage | 53 | `run` (create) |

### `llm/providers/anthropic` (1 files, 54 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| response_coverage | 54 | `response` (create) |

### `internal/devtool/procgroup` (1 files, 11 lines)

| File (`_test.go`) | Lines | Destination |
|---|--:|---|
| procgroup_gaps | 11 | same topic; the destination has a different build constraint, so keep a separate file |

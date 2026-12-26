# Package boundaries: cmd/evener-hub, and briefly cmd/evener, server, llm

Read at e07fce9ff7 (2026-12-24). Read-only study: nothing was built or run, and no proposal has been compiled. Sizes are lines.

Verified by a second pass that recounted everything with a fully resolved type-check. Each proposal below is marked confirmed or partial; two were refuted and moved to [Refuted](#refuted).

## Verdict on the hypothesis

Jesse's hypothesis: tests sit in big flat directories because the modules are not factored well enough for tests to live inside them.

| Directory | Verdict | Evidence |
| --- | --- | --- |
| `cmd/evener-hub` | True for about a quarter of the tests, false for about a third, unproven for the rest | 1,140 of 4,638 test functions (46,680 lines) could move with the three clusters proposed below. 1,456 functions build the whole hub or run the real binary, and they belong at the composition root however it is split. Another 1,100 or so touch one cluster only, but it is mostly a cluster this report says to leave (thread reads, lifecycle, spawn, relay). |
| `cmd/evener` | Partly true | About 45% of the 894 test functions enter through `run`, `runServeWithDeps` or `main` (404 by the recount). The ACP server (12 files, 7,512 lines) is the one large cluster that could own its tests. |
| `server` | Mostly false | 534 of 640 test functions go through `NewServer`. The history projection looks like an exception, but its remaining tests are tied to it by a test hook (see Refuted). |
| `llm` | False | It is already factored into subpackages. 583 of 820 in-package root test functions touch only exported API. The root is big because it is the public SDK surface. |

**The real cause in the hub is that extraction stopped while features kept landing at the root.** File prefixes (`app_host_`, `app_auth_`, `navigation_`) do the job packages should do, and nothing enforces them.

| Date (commit) | Root production | Root tests | `internal/` production | `internal/` tests |
| --- | ---: | ---: | ---: | ---: |
| 2026-10-25 (7887662c9f, the commit the split ruling was based on) | 55,829 | 192,579 | 47,706 | 98,381 |
| 2026-12-24 (e07fce9ff7) | 84,684 | 277,194 | 52,487 | 109,136 |
| Change | +52% | +44% | +10% | +11% |

Two limits on what a split buys:

- **It will not empty the directory.** The three hub moves below take 41% of root production lines but only 76 whole test files out of 684. Another 46 test files would be split between the root and a new package.
- **Volume is a separate problem.** The root has 3.3 test lines per production line, against 2.1 in `internal/`. Splitting relocates tests. Deleting duplicates is the job of the other audit areas.

## The standing ruling should be reopened

DECISIONS.md says: no split of the hub main package for now, revisit after W2-13. **W2-13 has landed.** The host-record series ended with B6 (c957365371, #5477, 2026-10-29), and git log also shows its A, C, D and F commits. So the "revisit" condition is met.

The design record (`designs/w2-10.md`) gave two reasons to wait:

- "193k test lines resolve unexported names." Measured per cluster, this is much weaker for providers and hosts, where most tests name only their own cluster's symbols.
- "The cheapest seam is `hubconfig`." It is cheap but moves almost no tests by itself (0 whole files). It is only worth doing as a step of the host move. The record's one benefit, that an `sshconn` test would stop importing package `hub`, is already gone: that test file no longer exists.

The evidence now argues against a blanket "no split". I recommend: approve providers, write a design record for hosts, and decide on navigation after both. Keep the session core where it is. This is Jesse's call.

Correction to the brief: the directory is `package hub`, imported by `cmd/evener/main.go:24`. It is not `package main`.

## Method

A throwaway Go program parsed each directory with `go/parser` and type-checked it with stubbed imports, then listed every reference between top-level declarations, methods and fields. Files were grouped by name prefix. The verification pass repeated this with real imports loaded from source and got zero type errors in all four packages, so unresolved selectors are no longer a source of error. The hub classification matched exactly.

A test function's reach is every production symbol it touches, followed through test helpers and stopping at production code.

- **One cluster only is weaker than "could live in a package".** Reach stops at production code, so such a test can still run other clusters through the function it calls. The self-contained counts are the ones to plan with.
- **Self-contained** means the whole reach is inside the candidate files (plus config and wire-refusal helpers) and the test does not build the full hub.
- Limits: 9 of 684 hub test files are excluded by build constraints on darwin and were not classified. Calls through interfaces are not followed. The compiler is the final check.
- Reproduce the sizes with `ls cmd/evener-hub/*.go | grep -v _test.go | xargs cat | wc -l` and the `_test.go` equivalent.

## Measurements: the hub

### What the tests exercise

| Class | Test functions | Lines in those functions |
| --- | ---: | ---: |
| Builds the full hub (`NewWebServer`, `newHubAppServer`, `runMain` and similar) | 1,344 | 68,321 |
| Starts the real process stack (`hubStack`) | 112 | 10,268 |
| Several clusters, no full hub | 593 | 29,260 |
| One cluster plus root or RPC helpers | 403 | 17,324 |
| **One cluster only** | **1,905** | **63,320** |
| Root code only | 155 | 4,682 |
| No hub symbol at all | 126 | 4,099 |

By file: 185 files (46,706 lines) hold only full-hub or process tests, 300 files (104,396) hold none, and 167 (122,683) mix both. **The mixed files are the main cost of any split.**

### Clusters and coupling

"Out" is the number of distinct symbols the cluster uses from other clusters. "In" is how many of its symbols others use. Fields count.

| Cluster | Files | Lines | Out | In |
| --- | ---: | ---: | ---: | ---: |
| Hosts | 38 | 21,801 | 71 | 86 |
| Navigation, pins, archive, tree | 19 | 8,919 | 30 | 94 |
| Thread lifecycle, delete, force stop | 20 | 7,399 | 120 | 129 |
| Thread reads, item paging, output images | 10 | 6,862 | 59 | 145 |
| Instances and models | 8 | 5,251 | 76 | 69 |
| Startup, web, config | 14 | 3,756 | 193 | 159 |
| Session tools, reads, observation | 4 | 3,734 | 160 | 43 |
| Auth and credentials | 7 | 3,629 | 31 | 68 |
| Spawn and launch | 16 | 3,160 | 30 | 57 |
| RPC registration | 4 | 3,006 | 287 | 74 |
| Voice and speech | 9 | 2,964 | 10 | 11 |
| Thread list, search, sources | 9 | 2,762 | 39 | 96 |
| Relay | 7 | 2,713 | 22 | 27 |
| Docs, images, scratch | 13 | 2,339 | 28 | 26 |
| Update and restart | 5 | 2,090 | 29 | 62 |
| Schedule | 3 | 860 | 29 | 8 |
| Settings, pairing, harness, plugins, notices | 20 | 3,439 | 3 to 14 each | 7 to 37 each |

Shared state:

- `WebServer` (`web.go:26`) has 89 methods. 26 are in navigation files, 25 in thread lifecycle, 12 in models and 10 in docs. 14 of its 31 used fields are read by two or more clusters.
- `sessionOperations` (`session_tools.go:20`) shares 8 of its 11 used fields across clusters.
- `hubAuthController` shares 14 of 36, but nearly all of that is with instances. Auth and instances are one module in two sets of files.
- `hubHostManager` (`app_host_manage.go:34`) has 215 methods, all in host files, and shares 1 field of 11. `voiceBridge`, `provisionRunState`, `hostStore` and `navigationProjection` share none.

Helpers used most widely across clusters: `deletionFenceError`, `sourceForThreadWithDeletionFence` and `isTargetDeletedError` (`app_sources.go`), `isSessionUnavailableError` (`app_compact.go`), `hubLogFor` (`app_rpc.go`), each in 7 clusters; `wireRefusal` and `invalidParamsFor` (`wire_refusal.go`), each in 6. The deletion-fence helpers are what tie the session clusters together.

At cluster level, 17 of the 19 clusters other than root and RPC sit in one dependency cycle. The proposals below cut the few edges that pull their cluster into it.

## Ranked proposals

All three hub moves go under `cmd/evener-hub/internal/`. No existing internal package imports the hub, so each is cycle-free once its listed outward edges are cut.

| Id | Move | Production lines | Self-contained tests (functions / lines) | Whole test files | Files to split | Status |
| --- | --- | ---: | ---: | ---: | ---: | --- |
| package-boundaries-hub-1 | Auth and instances to `internal/providers` | 7,685 | 411 / 15,357 | 32 | 12 | Confirmed, with added blockers. Do first |
| package-boundaries-hub-2 | Host management to `internal/hostmanage` | 20,310 | 499 / 22,815 | 26 | 21 | Partial. Biggest gain, needs a design record |
| package-boundaries-hub-3 | Navigation service to `internal/navigation` | about 5,800 | 230 / 8,508 | 18 | 13 | Partial. Decide after 1 and 2 |
| package-boundaries-hub-5 | Misplaced tests to the package they test | 0 | 15 / about 570 | 1 | 8 | Confirmed, list extended. Chore |
| package-boundaries-hub-6 | ACP server to `cmd/evener/internal/acpserve` | about 7,500 | about 70 to 77 / 3,500 to 3,700 | 11 or 12 | 10 to 13 | Partial. Design first |

Two costs apply to all three hub moves:

- **Shared test helpers.** Helpers used by both moving and staying tests: 52 declarations (624 lines) for providers, 97 (1,014) for hosts, 27 (250) for navigation. A `_test.go` helper cannot be imported across packages, so each is duplicated or goes to a support package such as the existing `internal/hubtest`.
- **Test environment.** The hub's `TestMain` redirects HOME and the XDG bases. Each new package needs its own small `TestMain` calling `hubtestenv.Redirect`, as `hubcore/testmain_test.go` does. Without it the tests can touch the developer's real state.

### package-boundaries-hub-1: providers

**Files:** `app_auth.go`, `app_credential*.go`, `app_credentials.go`, `app_instances*.go`, `app_live_prefetch.go`, `app_provider_reload.go`, `app_write_applied.go`, `child_provider_config.go`, `openai_state_dir.go`.

**Status: confirmed.** The outward edges are as small as claimed. The inward side is wide and was missing from the first draft: **81 symbols are used from outside, 52 of them by `app_rpc.go`**. Most are RPC methods. The interface below has to shrink the rest.

**Why first:** only 8 outward symbols, all small helpers (`wireRefusal`, `invalidParamsFor`, `envToMap`, `fileModePerm`, `fileOwnerUID`, and three spawn file-operation variables). It needs no config extraction, and hosts then depend on a real package.

**Interface:** the Auth and Instances controllers (their RPC methods are already their public shape), one constructor taking options, `OnCommitted` hooks, child-provider config, and a live registry client.

**Blockers:**
- Remote provisioning drives the instances controller through six private steps: lock, check broken, check user layer, read, list implicit sources, write (`app_host_provision_remote.go:311-346`). Replace them with one exported merge-and-apply method on Instances. Do not export the steps.
- `app_rpc.go` reads and sets private fields such as `reg`, `noUserLayer`, `copilotRecordAdopted` and `credentialRejectionChanged`. These become constructor options.
- 93 of the 148 tests that stay behind reach a private field or helper that no production caller needs. For 74 of them it is only `stateDir` or `creds`, and that is easy: `newHubAuthControllerWithStore` already takes the state root (`app_auth.go:356`), so `newTestAuthController` can pass it instead of overwriting the field, and `credentialStore()` already returns the store.
- The other 19 need real rework. They replace the login exchange functions, the clock, the probe client, or the package-level `hubAuthControllerSetup` hook (`app_auth.go:156`). Do not export those. Move each test's subject into the package or drive it through a fake provider server.
- **Hidden shared state:** `child_provider_config.go` calls `spawnMkdirTemp`, `spawnWriteFile` and `spawnRemoveAll`, package variables in `spawn.go:89-91`. Six tests replace them, and most also launch a daemon through `HubSpawner`, so they stay in the root and could no longer reach the variable. `spawn.go` also uses eight `childProviderConfig` symbols. Settle this file first: put it in `hubcore` beside `ProviderRegistry`, or have cleanup take an injected function.
- `writeApplied`, `writeDidApply` and `savedWrite` (`app_write_applied.go`) are also used by launch, agents-doc and keybindings code. They belong in `hubcore` beside `ErrWriteApplied`, not in providers.

**Leave behind:** `app_models.go` (its cache lives on `WebServer`) and `app_mcp_oauth.go`.

### package-boundaries-hub-2: hosts

**Files:** `app_host_*.go` except `app_host_provision_remote.go` and `app_host_reconnect.go`, plus `host_diagnostics.go`, `host_free_space_*.go`, `host_routing_origin.go`. `deploy_flags.go` stays because it is command-line code.

**Why:** 21,801 of the hub's 84,684 lines are host code, and hosts already have five internal packages below them (`hostops`, `hostreg`, `hostlock`, `hostprovision`, `sshconn`). The manager on top was never moved. `hostManagerConfig` (`app_host_config.go:43`) already takes most dependencies as injected functions. 48 outward symbols remain, and 18 of them are `Config`, `HostConfig` and their fields and helpers.

**Status: partial.** The size, the coupling counts and the test counts hold. The first draft's list of edges was incomplete, and moving `config.go` breaks a generator. It needs a design record before any move.

**Interface:** build a manager from a config, boot it, register its handlers, list hosts, report retained rows, shut down. Today 51 symbols are used from outside.

**Edges to cut:**
- `NavigationService.Invalidate` becomes a "sources changed" callback.
- `registerRemoteHubSource` moves in, or becomes a callback.
- Launch-binary facts (`hubLaunchEntrypoint`, `hubRestartUsable`, `controllerLaunchDrift`) become injected functions.
- The provisioning plan's instances, plugins and agents-doc controllers become one small "local setup" reader interface.
- **Missed at first:** `provisionAuthSummaries` and `resolveUserFilesRootFor` live in `app_host_provision_remote.go`, which stays in the root and itself uses host symbols. Left there, they create an import cycle. Move them into the host package or below it.
- **Missed at first:** `isSessionUnavailableError`, `typedWireErrorData`, `evenerErrorInfoFromData`, `attachErrorClassifier` and `compareBool` are root helpers. All are small and pure, so they can move down to `hubcore` or `appsource`.

**Blockers:**
- Hosts need `Config`, `HostConfig` and `decodeConfig`. Move `config.go` and `endpoint_config.go` (691 lines) to `internal/hubconfig` first, as part of this work. They have no outward symbols, so there is no cycle.
- **Hidden path dependency:** `internal/knobtable/rows.go:670` reads `cmd/evener-hub/config.go` by path, and `configReads` (`:758`) counts readers of `Config` only inside `cmd/evener-hub`, with imports unresolved. After the move every reader disappears from its table. The scanner has to be changed in the same PR.
- `configReadFile` is a package variable that `app_host_record_commit_order_test.go` and `app_host_record_migration_test.go` replace in about a dozen places; 11 of the moving tests reach it. After the move it would cross a package boundary, so inject the reader into the record store. Do not export the variable.
- 70 of the 101 tests left behind name private host symbols. 37 call `newHubHostAdminController`, mostly provisioning tests that also build real instances and plugins controllers. A supported constructor covers those, but 49 tests name something beyond it. The largest group is 21 that wait on `hostManagerConfig.opsWG`, which need a real drain method such as `ShutdownHostOperations`.

### package-boundaries-hub-3: navigation

**Files:** `navigation_*.go`, minus the hub adapter at `navigation_service.go:1720-1920`, plus the project-bucket helpers at `web_api_tree.go:226-268`.

**Status: partial.** The counts hold, but the inward surface is not yet narrow enough to call this a deep package.

**Why:** the seam exists. `navigationSource` (`navigation_service.go:82`) is a two-method interface, and `webNavigationSource` is its hub implementation. Almost every outward edge is in that adapter.

**Blockers:**
- The service holds `attentionBroker` and `sessionDeleteHandler` fields (`:192`, `:196`) that others reach into. Move them to their owners first.
- 76 inward symbols, including every resource-kind constant. The read handler in `app_navigation.go` should move too: it alone uses 34 of them. `web_api_tree.go` uses another 16, nearly all fields of `navigationBuildInputs`.
- Four edges outside the adapter also need a home: `prettifyModelDisplayName`, `projectFavoriteForSources`, `appRefFromRouteID` and `defaultNavigationCacheBytes`.
- 48 of 129 remaining tests name private symbols, 23 of them `buildNavigationProjection`. Navigation is also changing often: 31 commits since 2026-11-24.

Decide after the first two land. If the inward surface cannot be cut to roughly a dozen names, leave it in the root.

### package-boundaries-hub-5: misplaced tests

**Status: confirmed.** The first draft's list was incomplete. 126 hub test functions touch no hub symbol. Most are self-tests of hub fixtures and belong beside them. The genuinely misplaced ones:

| Test | Belongs in |
| --- | --- |
| `replay_fuzz_test.go` (299 lines, 3 tests) | `internal/transcriptindex`, whose tests already import the same packages, so there is no cycle. Move its two seed directories under `testdata/fuzz/` too, and update rows 93 and 94 of `scripts/fuzz/fuzz-targets.txt`. |
| Four `TestValidateLaunchPath*` tests (`app_rpc_thread_start_test.go:321-361`) | `internal/fspaths` |
| `TestArchiveDecisionsFlowIntoTree` and `...ForSession` (`web_api_tree_test.go:133-226`) | `internal/hubcore`, which already has its own copy of their helper `buildTreeAtResolved` |
| `TestTreeNodeOrderBreaksTiesByCreatedThenRawTitleThenID` (`navigation_projection_test.go:1299`) and `TestNavigationTreeBuildStaysWithinAllocationBudget` (`navigation_build_scaling_test.go:88`) | `internal/hubcore`. The second shares a fixture with tests that stay. |
| `TestToEnvUsesExplicitConfigBeforeInheritedEnv` (`spawn_test.go:816`) | `internal/launchconfig` |
| `TestSkillInputSupportIsFailClosed` (`skill_input_test.go:23`), `TestManagerApprovalClosedAction` (`session_input_test.go:50`), `TestHostMutationResultUnionRoundTrips` (`app_host_remnants_test.go:508`) | `appwire` |

`TestWriteDaemonLogSnapshotSeekError` (`spawn_daemonlog_gaps_test.go:108`) is a bare `t.Skip`. Delete it.

`project_identity_propagation_test.go` (32 lines) sets struct fields and reads them back. Delete it.

Leave the Go and TypeScript parity pins (`app_auth_scheme_pin_test.go`, `diagnostic_keyword_parity_test.go`) next to the files they read.

### package-boundaries-hub-6: ACP server

**Status: partial.** Coupling is confirmed at 23 out and 28 in. The test counts move a little depending on which shared helpers are allowed.

`serve_acp*.go` is 12 of `cmd/evener`'s 59 production files. It uses 23 outside symbols and exposes 28, most of them fields of one config struct. 12 test files (2,523 lines) are self-contained if the shared launch-flag and serve-log helpers are allowed as dependencies.

Blocker: `serveACP` (`serve_acp.go:115`) takes the whole `serveDeps` bag plus twelve other parameters. It needs its own small dependency struct, and the owner, token and rendezvous helpers it shares with `serve` need a home. Write a design record before any move.

## Refuted

**package-boundaries-hub-4, `server` history projection to `server/internal/threadhistory`.** The production side is as clean as claimed: 1,882 lines, no outward symbols, 59 self-contained tests. The test side breaks the rule against exporting internals for tests:

- 86 tests would stay in `server`. 78 of them reach `threadHistoryPublishedHook` (`thread_history.go:43`), a package variable documented as "Test seam only", mostly through one helper, `watchHistoryPublications` (`history_switch_test.go`). That helper's `await` also reads the private `h.mu` and `h.published`.
- After a move, the hook and the published length would have to be exported only for those tests.
- `commitConversationProvenance` (`thread_conversation_provenance.go:25-29`) holds the history's own mutex across `adoptLocked`, so the lock order would not become private either.

It could come back if the server first gains a production way to wait for a published length.

**package-boundaries-hub-7, live-stack tests to their own directory.** The counts are right (43 files, 15,758 lines, no hub production symbol). It would exist only to move files, which the brief rules out. It needs 40 helpers from the hub's test files, provides 57 to 40 other test files, and would drag along `GATE_HUB_INTEGRATION_RUN` and the `TestMain` warm-up that scans the hub's own test sources. That is a large shared support package in exchange for a tidier listing.

**"Hub changes stop rerunning a moved package's tests" as a CI gain.** Not true in CI. See Effect on CI.

## PR-sized steps

Every move PR is behavior-preserving, carries an empty `scripts/ops/test-inventory.sh` diff across both packages, and updates `docs/product/subsystems.md` links. Moves above 500 production lines hit the "stop and escalate" size rule, so Jesse should approve them up front as pure moves.

**Providers**
1. Move `wireRefusal`, `invalidParamsFor` and the `writeApplied` helpers to `hubcore`. Give the file-mode and environment helpers a shared home. Settle `child_provider_config.go`.
2. Add the merge-and-apply method on Instances and switch remote provisioning to it.
3. Replace field pokes in `app_rpc.go` with constructor options. Move left-behind tests off private fields.
4. Split the 12 mixed test files in place.
5. Move the files. Update `FuzzAuthInstancesFactories` in `fuzz-targets.txt` and the `testing-budget.json` rows.

**Hosts**
0. Write the design record: interface, drain method, and what stays.
1. Extract `internal/hubconfig`, with the config reader injected and `internal/knobtable` updated.
2. Replace the navigation, source-registration and launch-fact references with injected functions. Move the small error helpers and the two provisioning helpers down.
3. Add the local-setup interface for provisioning plans.
4. Split the 21 mixed test files in place, in two or three PRs.
5. Move the files in one PR. The files call each other freely, so a partial move would force temporary exports.

**Navigation:** move the adapter and the two borrowed fields out, move the read handler in, recount the inward surface, then decide.

## Effect on CI

- **No pull request skips a lane because of a split.** The root module's race lanes run for every change (testing.md, "Pull Requests Skip Lanes a Change Cannot Reach"), because the root package's tests and the hub's tutorial tests count as whole-tree reads. The gain is local: a developer can run one package's tests without building the hub's 277k test lines.
- **Moved tests lose their shards.** Only `cmd/evener-hub` and `cmd/evener` are sharded (`scripts/lib/gate-root-shards.sh:19`). A new package runs as one process inside the `rest` lane. 499 host tests that are now spread over 12 race shards could become a long serial tail there. Measure their CPU time before the host move, and make them parallel or add a shard entry if needed.
- `testing-budget.json` needs a row for each new package and a lower hub row (514 CPU seconds today).
- Many docs, TypeScript comments and `test/scenarios` files cite hub files by path. `navigation_*` tests also read `testdata/navigation/`. `app_host_admin_test.go` and `app_auth_scheme_pin_test.go` read text files that frontend tests open by relative path, so those files should stay where they are.

## Leave alone

- **The session core:** thread reads, thread list, lifecycle, relay, session tools, schedule and docs, about 26,700 lines. They share the deletion-fence helpers, `sessionOperations` and the relay in both directions. Any cut today needs a wide interface or a cycle.
- **Voice.** It has the narrowest boundary in the hub (10 out, 11 in), but only 28 of 87 tests are self-contained, and 52 of the other 59 name private voice types. Many of those are `e2e_voice_*` tests that run the live stack and still use private voice types. The move would be easy for production code and would relocate 5 test files.
- **Spawn.** More than half of the tests that would stay name private spawn helpers, and several replace package variables such as `startResumeChild` and `daemonProcessCommand`.
- **Item page fitting** (`app_item_page_fit.go`, 2,053 lines). It has only 3 outward symbols and could be a good package later, but 20 of the 47 tests left behind name its internals.
- **Plugins, notices, pairing, harness, settings.** Each is under 800 lines. Separate packages would add boundaries without hiding much.
- **`llm`.** Public SDK, already split. `llm/registry` and the providers own their tests.
- **The rest of `server` and `cmd/evener`.** Their tests go through the entry point on purpose.

## One rule worth adding

The growth table shows the hub root growing four to five times faster than `internal/` in percentage terms. Moving code out without changing that habit buys a few months. Suggested line for AGENTS.md, for Jesse to accept or drop: a new hub subsystem starts in `cmd/evener-hub/internal/`, and the root holds only wiring, RPC registration and the session core.

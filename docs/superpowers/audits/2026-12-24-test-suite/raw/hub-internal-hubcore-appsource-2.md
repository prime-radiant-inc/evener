# hub-internal-hubcore-appsource-2: hubcore tests

Slice: 108 files, 32,881 lines, all `cmd/evener-hub/internal/hubcore/*_test.go`. Paths below are relative to that directory unless they start elsewhere. Findings are by reading; no test, build, race loop or mutation was run. "Vacuous" and "survivor" claims need the seeded mutation named in each finding at PR time.

## Health

The behavior tests are mostly strong: real SQLite, real rendezvous files, real daemon wire. The drag is structural. 263 ordinary tests are hidden behind one fuzz target, so they have no `-run` name and cannot run in parallel. Fixture setup is retyped rather than shared, and fields are pinned one test at a time where the package already has exhaustive reflective tests next door. Four needs-you exclusion assertions look unable to fail.

## Read, sampled, not opened

- Read in full or nearly so: roster_test, past_test, tree_test, past_search_mirror_test, prober_test, tree_live_{archived,agreement,overlay,waiting_order}, tree_{roots_only,rollup_golden,rows,dormant,wake_pending,tasks}, tree_live_subagents, production_subagent_sidebar_regression, root_index, root_index_toplevel, roster_fingerprint{,_question}, roster_admission, store_fault_helpers, scenarios_fuzz, past_{shown_fields,lookup,bench}, testmain, store_cleanup, and the per-field files (last_message, model, pending_question, turn_ended, resting_failure, subagent_tally).
- Sampled: keybindings and transcript-display stores, registry, store_handle_{close,count}, hub_identity, message_search, project_map_cache_guards, session_tree_stamp, sqlite_dsn, prober_pool, past_search_publish, producer_acceptance_matrix, pin_section, pin_section_source, roster_lifecycle, roster_unix, tree_title_order.
- Function names or grep hits only: voice_journal_* (8 files), resumelocks_*, prober_wire, prober_upgrade, tree_project_map, message_search_edges, pin_section_{faults,migration,contention}, recovery_store, past_{row,skips}, roster_{capabilities,listing,stale_reclaim}.
- Not opened: the rest, including remotecache, live_sessions_store, state_file, session_seen, past_slim_rows, past_rebuild_cache, past_admission_authority, past_root_signal, past_root_fingerprint, recent_projects, persist_fs_fuzz, fleet_snapshot, probe_result, project_use, hostplan, pendinglaunch, favorite, profile, inputsversion.

## Inventory

| Area | Largest files (lines) |
|---|---|
| Roster | roster 2738, roster_lifecycle 326, roster_stale_reclaim 308, roster_listing 273 |
| Past index | past 2647, past_search_mirror 1126, past_search_publish 489, past_row 443, past_slim_rows 376, past_skips 323 |
| Tree | tree 2483, tree_project_map 802, tree_live_agreement 385, tree_live_subagents 343 |
| Stores | transcript_display 603+272, recovery 536, pin_section 527, keybindings 412+216, store_handle_close 437 |
| Registry, search, prober | registry 1135, message_search 958+442, prober 449, prober_wire 431, prober_pool 428 |
| Voice, resume | voice_journal_* about 1,350, resumelocks_* 790 |

The whole package has 122 `t.Parallel()` calls. `testing-budget.json` lists it at :49 (3.48) and :211 (11.62).

## Findings

### 1. 263 deterministic tests run only through one fuzz target (high, organization, cross-cutting, about -330)
`scenarios_fuzz_test.go:8-280` lists 263 `fuzzScenario*(t)` functions. The body is `scenarios[int(selector)%len(scenarios)](t)`, so the only fuzz input is a list index. Failures print as `FuzzHubcoreScenarios/seed#N`, a scenario cannot be selected by its name, and `go-workspace.md:256-263` has to warn that an unregistered one never runs. 13 scenarios also have a Test wrapper and run twice (tree_test.go:2371, 2417, 2457; roster_test.go:363, 487, 540; prober_test.go:257, 277 and others). `scripts/fuzz/fuzz-targets.txt:219` spends fuzz budget replaying them.
Fix: rename each to `TestX`, drop the wrappers, list, corpus directory, target row and doc paragraph. Do the appsource target the same way. Keep `FuzzBuildTree` and `FuzzHubcorePersistFS`, which take real input. This removes a fake target; the fuzz tooling stays. Proof: the before/after inventory maps each scenario to one Test, with 263 bodies still running.

### 2. Four needs-you exclusion assertions look vacuous (high, weak-oracle, about -20)
Since #2629 a plain `awaiting` session with no pending ask never enters NeedsYou, and `tree.go:1450` drops it before `tierEligible` at :1459. These tests use exactly that state to prove an exclusion: tree_test.go:1353 (nested fork), :2388 (fork, tree and badge), :2034 (archived session), root_index_test.go:26 (its tree half, :40-54).
Fix: set `PendingAsk: true` in all four and fold :2388 into :1353 (same fixture). Mutation: skip the `tierEligible` check in the needs-you loop. Today the four should stay green; afterwards all must fail. Existing ask-carrying neighbours cover project archive (tree_live_archived_test.go:178) and subagents (tree_roots_only_test.go:121), so nested fork and session archive are the uncovered tree cases.

### 3. Past-index fixture retyped everywhere (high, missing-kit, about -450)
past_test.go has 71 `NewPastIndex*` calls and 42 copies of `"project-x-0123456789"`, each with TempDir, Join, MkdirAll, writeMeta, Rebuild and error checks (:1047, :1068, :1235, :1728, :2576). Six file-local kits exist already: past_search_mirror_test.go:21, past_search_publish_test.go:37 and :47, past_rebuild_cache_test.go:22, past_admission_authority_test.go:17, past_root_signal_test.go:21.
Fix: widen `searchContractIndex` into one `newPastFixture` (optional DB, metas) in `past_helpers_test.go`, and move the others onto it. Add `parkRebuild(t, idx)` for the paused/release goroutine block at past_test.go:204, :257, :311, :651, :2515. No assertion changes.

### 4. Roster fingerprint pinned field by field (medium, duplicate-tests, about -230)
About 15 tests each change one LiveEntry field and compare hashes: roster_test.go:651, 670, 688, 720, 858, 932, 947, 973, 1011; last_message_test.go:28; model_test.go:37; pending_question_test.go:34; resting_failure_test.go:34; subagent_tally_test.go:31; turn_ended_test.go:29. Production hashes a declared path list, and `TestRosterFingerprintCoversLiveEntry` (roster_fingerprint_test.go:31) checks only classification. The past index already has the exhaustive pair (past_shown_fields_test.go:62, :112).
Fix: add the same pair for the roster, reusing `fillNonZero` (it needs a map case), plus a short literal must-show list so moving a field to not-shown still fails. Then delete the per-field tests. Keep ordering, nil-equals-empty and onChange tests. Mutations: drop one shown path; make the hash skip maps; reclassify LastMessage.

### 5. No exhaustive aliasing test for CloneLiveEntry (medium, coverage-gap, about -40)
`roster.go:278` clones 14 reference fields by hand and promises to share nothing. Per-field tests cover some: activity_test.go:48, pending_question_test.go:50, resting_failure_test.go:52, roster_test.go:784. Reading found no missing clone today, but a new reference field would alias silently.
Fix: fill a LiveEntry with `fillNonZero`, clone, and assert deep equality with no shared pointer, slice or map backing at any depth. Fold the four in. Mutation: delete any one clone line.

### 6. Rank tables duplicated from hubapi (medium, duplicate-tests, about -55)
tree_test.go `fuzzScenarioAttentionRank`, `fuzzScenarioRollupRank` (about :1751-1796) and `fuzzScenarioAttentionRanks_Errored` (:1999) call only `hubapi`. Every row is already in hubapi/attention_test.go:9-67, which also covers the awaited-answer flag. Delete all three. Mutation: swap two ranks in `hubapi.RollupRank`; `TestRollupRank` fails.

### 7. Duplicate and stale past-index scenarios (medium, duplicate-tests, about -90)
- past_test.go:1728 and :1235 both use a directory as the DB path and assert the fallback search. Keep :1235.
- :1819 passes `"something"`, which `ValidateSessionID` rejects (past.go:2244) before the empty-glob check it names. Survivor: `TestPastIndexWithoutStateGlobIsEmpty` (past_lookup_test.go).
- :1835 claims to guard against a rebuild that `find` no longer does. Survivor: `TestPastIndexFindRejectsAnInvalidID` (past_lookup_test.go).
- :1047 and :1068 differ only by constructor. Make them two rows.
Also `sessionID == ""` at past.go:2250 is unreachable after validation. Mutations: remove the `stateGlob == ""` check; remove the validation; return nil from the fallback.

### 8. "Row carries X" tests overlap one exhaustive test (medium, duplicate-tests, about -90)
tree_test.go:2197, :2211, :2224, :2234, :2249 each check one flag on one builder. `EveryRowCarriesEveryLiveFact` (tree_live_agreement_test.go:210) compares every live field over Live, project, NeedsYou and leaf rows. It lacks an awaited answer and a second approval card.
Fix: add both to its fixture, assert the leaf's approval fields, then delete those five and `EveryRowCarriesTheFirstApproval` (:156) and `EveryRowCarriesAwaitingAnswer` (:310) where subsumed. Keep an active-status approval case, since this fixture is errored. Mutations: drop AskPending in `fieldsFor`; use the last card instead of the first.

### 9. Duplicate tree tests across sibling files (medium, duplicate-tests, about -130)
- tree_live_subagents_test.go:15 and :130: same parent and child fixture; :15 asserts more.
- production_subagent_sidebar_regression_test.go:39 is the golden row "idle root with an idle in-process child" (tree_rollup_golden_test.go:49).
- :56 there becomes one new golden row.
- tree_test.go:1444 and :1471 both prove name order beats recency; :1444 says a recency sort cannot pass it.
- The four rollup tests at tree_test.go:1032-1230 become golden rows.
A `treeMeta(id, dir, updatedAgo)` helper replaces the local `mk` closures at :903, :935, :966, :989, :1451, :1478.

### 10. Seventeen hand-written Prober fakes (medium, duplicate-helpers, about -110)
roster_test.go:426, 465, 1050, 1108, 1162, 1255, 1435, 1683, 1789, 2002, 2339, 2561, 2625; roster_capabilities_test.go:79; roster_listing_test.go:144; roster_stale_reclaim_test.go:24, 302. `Prober` has one method (roster.go:231). Add `proberFunc` and one gated prober; replace the fixed-result, fail-switch and gate variants (gateProber and gatedProbeWithFallback match). Keep fakes with real scripted logic. Fold the four ReadSpawnedThread publish tests (roster_test.go:795, 1952, 1974; model_test.go) into one full-thread case.

### 11. Four copies of a wrapping SQL driver (medium, duplicate-helpers, about -170)
store_fault_helpers_test.go:45-400 (locked and error drivers), store_handle_count_test.go:30-105, hub_identity_test.go:24-66. Each re-implements registration, Open, Prepare, Begin, BeginTx, ExecContext and QueryContext, with process-global atomics that rule out parallel tests. Replace with one `hookDriver` holding per-store hooks (open, begin, exec, query, commit, rowsAffected). Mutation per store: make the retry loop give up after one try; the transient-lock tests must fail.

### 12. Provider registry env block retyped (medium, missing-kit, about -80)
registry_test.go sets EVENER_PROVIDERS_CONFIG, XDG_STATE_HOME, HOME and usually GROQ_API_KEY by hand at :220, :707, :756, :796, :891, :1022, :1101 (29 Setenv calls). testmain_test.go:18 already redirects HOME and the XDG bases. Add `registryWithConfig(t, toml)` returning holder and path, and drop the redundant HOME lines. Keep a fresh XDG_STATE_HOME where cached state could leak between tests.

### 13. Tests that match wording (medium, weak-oracle, about 0)
registry_test.go:239-256 matches diagnostic text ("§14.1", "user layer: none"); keybindings_store_test.go:315 and transcript_display_store_test.go:360 match "overflow"; pin_section_source_test.go:24-37 compares whole error strings; pin_section_test.go:332 matches text it injected. testing.md forbids copy as an oracle. Use a revision-overflow sentinel, `errors.Is` on the injected error, and existing `ErrOldSchema`, `LoadError` and `WritesRefused` state. For the pin error, assert it contains the pin identity only.

### 14. Sleeps used as synchronization (medium, flaky-risk, about -15)
sqlite_dsn_test.go:166 holds a lock 200 ms and passes even if the writer never contended. roster_test.go:409 polls every 20 ms against 1 s; onChange can signal it. registry_test.go:1048-1069 polls and has a 2 s fallback; the load hook can close a channel. prober_pool_test.go:423 polls for close; its transport can expose a channel. Leave session_tree_stamp_test.go:152 and project_map_cache_guards_test.go:91: they wait on kernel timestamp granularity.

### 15. Race test with no assertion (low, weak-oracle, about +8)
past_test.go:1926 says it has no assertions and relies on fuzz-supplied schedules. In a non-race run it proves nothing. Assert the final index holds two rows with the renamed title and that no rebuild errored.

### 16. Implementation-detail and foreign-package tests (low, over-testing, about -50)
roster_test.go:2713 compares AllocsPerRun of two snapshots; its own comment calls the compile-time shape the strong claim. roster_test.go:374 tests `rendezvous.DefaultDir`, with the same inputs as `TestDefaultDir_RespectsHome` (rendezvous/rendezvous_test.go:187). Delete both.

### 17. Three files at or over the size guide (low, organization, about 0)
roster_test.go 2738, past_test.go 2647, tree_test.go 2483 against a guide of about 2,500. After the deletions, split by topic: roster into ownership/crash, publish, watch and spawned-thread; past into fold ordering, search, find and scan failures; tree into projects, needs-you, titles and forks. Move only, in a separate PR.

### 18. Windows skips (low, dead-code, about -12)
past_test.go:312, 622, 1696 and past_skips_test.go:293 skip on Windows, which Evener does not ship.

## Considered and dropped

- One generic suite for the keybindings and transcript-display stores. The tests mirror each other, but there are only two callers with different patch and conflict types. Sharing only the read-fault fs would save about 15 lines.
- Merging `tree_live_overlay_test.go` into the agreement test: it pins identity and times, which the agreement test zeroes.
- past_bench_test.go: benchmarks, no per-test cost.

## Sequence

1. Finding 2: fix the vacuous assertions, proven by mutation.
2. Finding 1: mechanical rename, so later diffs and failures have names.
3. Findings 6, 7, 9, 18: straight deletions.
4. Findings 4, 5, 8: exhaustive tests first, then remove the per-field ones.
5. Findings 3, 10, 11, 12: shared helpers, one PR each.
6. Findings 13, 14, 15, 16.
7. Finding 17: split files last.

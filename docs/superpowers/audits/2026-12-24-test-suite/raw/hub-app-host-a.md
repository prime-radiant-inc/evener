# hub app host tests, part A (deploy, remnants, admin, manage, records, receipts, tombstones)

Slice `hub-app-host-a`: 27 files, 25,691 lines, 394 top-level tests, all `cmd/evener-hub/app_host_*_test.go`. Below, `deploy:615` means `cmd/evener-hub/app_host_deploy_test.go:615`, and likewise for the other files.

## Method and limits

- Read-only. No test, build, race or mutation run happened. Nothing here is a measured timing, and every deletion needs its seeded mutation at PR time.
- Read in full or nearly so: every file except the two below. A few closing lines of `record_migration` and about 50 lines of `ops` (around 1150-1200) were not read. The start of `manage_channel_generation` and of `tombstones_web` was seen in a separate pass.
- Sampled: `deploy_e2e` (1-140 and 980-1192, function list for the rest). `manage_wiring` 955-975 was seen only through its neighbours.
- Counts marked "script" come from a regex over function bodies, so treat them as close estimates.

## Inventory

| File | Lines | Tests | State |
| --- | --- | --- | --- |
| deploy | 3,607 | 47 | Good behaviors, over the 2,500-line guide, heavy scaffolding |
| remnants | 2,272 | 29 | Strong scenarios on the hub.toml backend; two replay checks are weak |
| admin | 2,223 | 28 | Request tests fine; fan-out tests use wall clocks |
| manage | 2,202 | 36 | Mixed; overlaps remnants and manage_update |
| record_commit_order | 2,166 | 50 | Best coverage of the production backend; repetitive prologues |
| manage_update | 1,903 | 24 | Strong; three orphaned doc comments |
| record_migration | 1,288 | 27 | Keep (ruling); boot helper not always used |
| ops | 1,281 | 18 | Healthy; repeated plan preamble |
| deploy_e2e | 1,192 | 6 | One opt-in live test, five helper tests |
| manage_wiring | 1,174 | 16 | Real-server tests with a copied preamble |
| mutation_receipts | 1,043 | 19 | Healthy; wrong backend |
| tombstones | 1,037 | 18 | Healthy; wrong backend |
| records | 736 | 15 | Tests the hub.toml record format |
| receipt_retention | 629 | 11 | Healthy; wrong backend |
| mutation_lock_balance | 610 | 5 | Good table; failure points are hub.toml only |
| deploy_refusals | 379 | 17 | Parallel and short; two repeat deploy |
| deploy_safety | 360 | 5 | Behavioral, runs the scripts |
| readd_race, channel_generation, tombstones_web, ops_quarantine, save_failure, attach_commit, reconnect_detach, addr, admin_synctest | 1,503 | 23 | Small topical files |
| mutation_adapters | 86 | 0 | Helpers |

Healthy, leave alone: the commit-order crash scenarios as behaviors, the migration tests, the receipt codec and corruption tables, tombstone bounds, channel generation, quarantine.

## Findings

### 1. Most host-mutation tests run on a record backend that production mutations never use (high, coverage-gap)

Production builds one `WebConfig` (`hub_startup.go:768`) and sets `RemoteHostOpsStore` at `:825`. `bootRecords` (`app_host_record_boot.go:89`) then keeps records in the operation store. If the store failed to open, mutations are refused. Its comment gives the store-less mutable mode to "tests, embedders".

`bootHostManager` (`toml_store:98`) passes an empty `WebConfig{}`. `newUpdateFixture` (`manage_update:43`), `newRemnantFixture` (`remnants:59`) and `balanceManager` build on that mode, as do many inline managers. Script count: 162 of 394 tests boot a store-less manager and never touch a store, and 136 of those mutate hosts. Records are asserted by reading hub.toml through `loadWithRecords` at 54 sites.

The two backends behave differently. `TestMutationLockWindows` (`mutation_lock_balance:596`) notes that a store-backed removal writes hub.toml once; the store-less one writes three times. The rows "runtime flip fails" (sync 2) and "finalizing write fails" (sync 3) inject failures at hub.toml writes that production does not make at those steps.

Per file, store-less and mutating: manage 27, manage_update 23, remnants 22, mutation_receipts 16, tombstones 12, receipt_retention 10, manage_wiring 7, records 4, others 15.

Plan:
1. Make `bootHostManager` open a store under the test's state root, using `bootOverStore` (`record_migration:33`).
2. Point record assertions at the store (`mustRecords`).
3. Re-aim the write-failure rows with `hostops.OpenWithDirSync`, as commit_order:794 does.
4. Keep hub.toml-backed coverage for the upgrade path only: `legacyHub`, migration, and boot settlement of the old sections.
5. After that, ask Jesse whether the store-less mutable mode should go. It would be a production deletion.

Convert one file per PR. A newly failing test is a finding to triage. Proof: break the store's receipt write in `hostOpsRecordStore`; today the mutation_receipts tests should stay green, and after conversion they must fail.

### 2. Fan-out tests race the wall clock (high, flaky-risk)

Four tests give a wake 500 ms to be served, and tell it apart from a 1 s retry timer (`app_host_admin.go:143`): `admin:1259`, `:1363`, `:1473`, `:1583`. A loaded host can miss that. Negative checks wait 100-150 ms and pass if the bad event is merely late: `:951`, `:1647`, `:1709`, `:2175`, `:2219`. `:1105` sleeps two full seconds.

`admin_synctest` already runs three of these bodies in a synctest bubble through an indirection (`admin:844`, `:1132`, `:1190`). Its comment says the split exists to keep the other sleeps counted by the fixed-sleep audit.

Plan: move the fan-out tests whole into one `app_host_admin_fanout_test.go` under `testing/synctest`, replace sleeps with `synctest.Wait` or fake time, and share one source/controller setup. Tests that use a real socket stay where they are, if any do. Fold `:2126` into `:1659` (both drive add, deliver, remove, nothing after). Proof: drop the wake in `hostAttached`; drop the identity check in the removal callback; each must fail a named test.

### 3. Two replay checks do not replay (medium, weak-oracle)

`TestHostUpdateRepairKeepsTheCommittedGeneration` (`remnants:2195`) ends by claiming "The original mutationId replays its recorded outcome". It calls `updateRequestFor`, which mints a new id (`mutation_receipts:76`), and accepts either the committed or the failure arm. A fresh commit passes.

`TestHostUpdateFailureArmNamesItsOpenRemnant` (`remnants:2033`) cannot resend its key, so it uses `receiptArmForTest` (`remnants:2077`), a method added to the production type that repeats the lookup.

Plan: capture the request once and send it twice in both tests; assert the recorded arm. Delete `receiptArmForTest`. Fix the comment at `manage_update:508`, whose assertion is right but whose text says the original id is replayed. Proof: make `replayArm` return nil for updates.

### 4. The vanished-entry update test promises a cleanup it does not check, and the code does not do (medium, weak-oracle)

`manage_update:700` says derived state "is retired exactly as Remove retires it" and ends with `_ = sources; _ = cache; _ = forgotten`. `finalizeTeardown` states the opposite rule: "An edit's remnant leaves the name live and keeps its state" (`app_host_teardown_ops.go`, drop at `:374` for removals only). `:613` drives the same post-commit vanish and the same retry. The `parkedUpdate` fields `cache`, `forgotten` and `sources` have no reader.

Plan: keep `:613`, add the durable remnant check from `:700`, assert that the source registration survives the edit's repair, and delete `:700` and the unused fields. No product defect claimed. Proof: drop the `!ok && liveErr == nil` arm in `UpdateResult`, and call `dropHostDerivedState` for updates.

### 5. Commit-order and migration tests copy the boot helper (medium, duplicate-helpers)

`restartOver` (`record_migration:61`) builds document, seeded registry and manager. Script: 13 commit_order tests and 8 migration tests inline the same sequence. Commit_order sites: 426, 708, 794, 838, 1048, 1215, 1599, 1632, 1677, 1735, 1970, 2070, 2116. Migration sites: 659, 749, 790, 876, 914, 971, 1078, 1232. Many differ only by `HostTombstoneRetention` or a `configReadFile` swap.

Plan: let `restartOver` take `func(*hubcore.WebConfig)` options and call it. Leave sites that inspect the document before the manager boots.

### 6. The "staged, then file put back" crash prologue is written out about 24 times (medium, duplicate-helpers)

Script: 24 commit_order tests arm `cutStaged`. Most also save hub.toml, crash, and write the bytes back. The raced-host hook (`raced.example`) appears 8 times.

Plan: one `stageUnlanded(t, h, mutate)` helper returning the original bytes, and one raced-registry hook. Table `:961` with `:987` (unrelated setting versus sibling edit) and `:1367` with `:1396` (same setup, different assertion). Share the marker-filling block of `:1874` and `:1923`; keep both, since one is boot rollback and one is live refusal.

### 7. Hub-assisted restart scaffolding is copied 19 times (medium, duplicate-helpers)

`deploy:2355-3607` repeats scripted client, `channelLost` and `m.cfg.restartHub = hubRestartWireRequest` 19 times. Production sets that field itself (`app_host_config.go:472`), so the assignment is redundant. The slice also has 49 `Deploy` and 30 `Restart` calls with literal params, 69 `deployTestHub` preambles, and 31 identical `mintDeployToken(..., "v0.9.0", true, "v1.2.3")` calls.

Plan: one `hubAssistedFixture`, `runDeploy`/`runRestart` helpers, and tables for the subtests of `:2412`, `:2857` and `:3291` that vary only a script reply.

### 8. The restart-attach family repeats one preamble and four gate wrappers (medium, duplicate-helpers)

Tests: `deploy:1077, 1152, 1216, 1285, 1339, 1391, 1526, 1585, 1662, 1710, 1740`. `IncarnationID = "inc-new"` appears 13 times. `promotionFailingGate` (`:1438`), `holderTrackingGate` (`:1486`), `nthHoldAsFailingGate` (`:1635`) and `editingGate` (`:2015`) each wrap one or two gate methods.

Plan: one `hookedGate` with function fields; `:1077`/`:1152` as rows (never attached versus dropped); `:1285`/`:1339`/`:1391` as rows (transient, terminal, exhausted). Keep the rest separate.

### 9. Deploy refusals are tested twice (medium, duplicate-tests)

- `deploy_refusals:239` is a subset of `deploy:615` (running-version drift under the gate). Delete it.
- `deploy_refusals:258` repeats `deploy:674` (terminal operation lands during the probe); they differ in complete versus failed. Make them two rows of `:674`.
- `deploy_refusals:132, 146, 159, 172, 188, 224` share one shape and fold into a table. So do `:56` and `:84`.
- `deploy:1822`/`:1885` and `:1938`/`:1951` are deploy/restart twins; table over kind and keep the holder assertion.

Keep `refusals:132` beside `deploy:585`, and `refusals:203` beside `deploy:403`. They hit early versus late checks.

Proof: remove the running-version comparison and the terminal-operation check in the under-gate revalidation; `:615` and `:674` must fail.

### 10. Allow-list tests repeat the policy table (medium, duplicate-tests)

`TestHostAdminAllowListMatchesCatalog` (`admin:420`) records a decision for every catalog method. I checked by script that all 56 names in `admin:740` are `true` rows and all 9 in `manage:449` are `false` rows. `teardown-recover` (`admin:2040`) is a `false` row too. `:420` also sends every catalog method through the proxy: allowed ones must be forwarded, denied ones must return InvalidParams with no remote call. `admin:2008` requires every browser-list method to be allowed, and `:1859` requires the same of the mutation set, so the remaining checks in `:2040` are implied.

Plan: delete `admin:740`, `admin:2040` and `manage:449`. Correct the `:420` comment that names `TestHostManageNotForwarded`. Proof: add `evener/host/add` to the catalog allow-list, and remove `evener/plugin/list`; `:420` must fail both times. The trade: a deliberate policy flip needs one edit instead of two.

### 11. Teardown-failure removal is covered in two files (medium, duplicate-tests)

`manage:1370`, `:1449` and `:1939` drive a failing removal, then check the remnant, the pinned identity and restart durability. `remnants:91` covers the arm, remnant, receipt replay and retry.

Plan: fold `:1449` and `:1939` into `:1370`, the case with a real `sshconn.Manager`, keeping the identity and restart assertions. Proof: pin the new generation in `newTeardownRemnant`; skip the remnant in the finalizing write. Retained-facts tests `:913`, `:1191`, `:1267` share a fake-facts setup and can be a table over which lookup fails.

### 12. Parked-mutation scaffolding exists in eight copies, one test unsafe (medium, duplicate-helpers)

`startParkedRemoval` (`manage:1618`) and `startParkedUpdate` (`manage_update:831`) are near clones. The same channel, `sync.Once` and `testOnlyParkPostCommit` block is hand-written at `remnants:622`, `:721`, `:1464` (twice), `manage_update:700` and `manage:2144`.

In both subtests of `remnants:1464` the goroutine builds its request with a helper that takes `t` and can call `t.Fatalf`. Off the test goroutine that does not stop the test, and here the main goroutine then waits out its 5 s limit. `manage:2144` and `manage_update:700` already build the request first.

Plan: one `parkPostCommit(t, m, name) (parked, release)` helper in the helpers file, and build requests before the `go`. Fold the two subtests of `:1464` over the sibling action.

### 13. Fixtures are rebuilt inline (medium, duplicate-helpers)

- Hub.toml seed plus manager: `remnants:622, 721, 780, 1963, 2107`.
- Remnant staging that `seedOpenRemnant` (`deploy:505`) covers: `remnants:320, 1194, 1267, 1584, 1743`.
- Real SSH manager wiring that `wireAttachedManager` covers: `manage_update:450, 526, 1172, 1585, 1714`, `mutation_receipts:742`. `:1585` and `:1714` share about 50 lines.
- Three identical file readers: `readHostFileBytes` (records), `readHubTOMLBytes` (`manage_update:57`), `fileBytes` (record_migration).
- 32 `os.WriteFile(configPath, []byte(""), ...)` preambles, 16 in manage_wiring.

Adopt the existing helpers and keep one reader. Do this with the store conversion, since both touch the same lines.

### 14. Registry-removal cache tests overlap (medium, duplicate-tests)

`manage_wiring:743` (bounded churn) follows from `:696` (the entry is gone after a remove). `:501` (prune) is the opening of `:581` (in-flight republish). The `rowsFor` closure and the walk literal repeat across 501, 581, 886, 967 and 1051. `:786` and `readd_race:34` share a parked-list block.

Plan: delete `:743`, fold `:501` into `:581`, make `:886` and `:967` rows (with and without re-add), and use one `sideWalk`/`treeRowsFor` helper. Proof: skip `forgetLastGoodThreads` on removal (`:696` must fail); skip the cache removal (`:581` must fail).

### 15. Entry validation and update basics are asserted more than once (low, duplicate-tests)

`manage:56` and `:87` run overlapping bad entries, one for refusal and one for field; `manage_addr:14` adds address rows with an unused `tc.field == ""` branch. `manage_addr:48` repeats a row type from `manage_update:279`. `manage_update:250` repeats `:70` and `:131`; `:375` and `:408` differ only by manager presence; `:1041` is weaker than `:1172`. `manage:407` checks detachment on a manager that never attached.

Plan: one add-validation table with field, one update table; delete `:250`, `:1041` and `manage:407`, the last with `manage_reconnect_detach` or `manage_wiring:145` confirmed as survivor. `records:67` and `:710` use the same document and late seeding; merge them, asserting epoch and generation.

### 16. Split app_host_deploy_test.go (medium, organization)

At 3,607 lines it is well over the 2,500-line guide. Pure move, in this order: helpers (lines 1-340, `seedOpenRemnant`, scripted hub transport at `:2238-2355`) to `app_host_deploy_helpers_test.go`; restart-attach (`:1002-1822`); hub-assisted (`:2355-3200`); installer and cross-platform (`:3291-3607`). Tests that set `buildinfo.*` stay serial. Prove it with an empty `scripts/ops/test-inventory.sh go cmd/evener-hub` diff. Do it before findings 7-9.

### 17. Assertions on human copy (medium, weak-oracle)

`strings.Contains` on progress or error text: `deploy:1002, 1077, 1152, 1285, 1339, 1391`, `:764`, `:1965`; `remnants:320`, `:552`; `mutation_receipts:797`; `tombstones:762`; `records:146`, `:287`; `ops_quarantine` log text; `deploy_safety` child errors. Repo rules forbid this.

`deploy:1980` also has a nil dereference: when `record.Result` is nil, the failure branch prints `record.Result.Message`.

Plan: assert operation state, error code, or the recorded step. Where a refusal has no typed error, pair each corrupt row with its repaired twin that loads, so the row proves its own cause. Drop checks that only pin wording.

### 18. Orphaned and historical comments (medium, docs)

Nine doc comments describe tests that were renamed or deleted, most glued to a live test that contradicts them: `manage:33`, `:1926`; `manage_update:202`, `:439`, `:592`, `:685`; `deploy_e2e:67`, `:1189`; `mutation_receipts:945`. `manage_update:592` tells the reader the commit is undone, while the test under it proves it stands. `remnants:29` describes a missing `failingTeardownManager`, and `ops_quarantine:73` cites a test that does not exist under `cmd/evener-hub`.

Script: about 124 comment lines cite review rounds, roborev or "pre-fix", and 122 cite spec sections with a section sign. AGENTS.md puts both in commit messages.

Plan: delete the orphans, and rewrite the rest to state the invariant. One comment-only PR, first, so later moves stay clean.

### 19. flakyRegistry.Remove never runs (low, dead-code)

`remnants:34-57` wraps the registry, but the manager receives `hosts.Registry`, so the override and its error are unreachable. Only the atomics are used, by the `testOnlyTeardown` hook. Replace the type with two atomics in the fixture.

### 20. E2E script helpers are checked by text and by behavior (low, over-testing)

`deploy_e2e:998`, `:1032` and `:1141` match shell command text with `strings.Contains` and `Count`. `deploy_safety` runs the scripts in child processes and checks results. These helpers serve one opt-in test, `TestHostDeployNoEvenerE2E` (`:92`).

Plan: where `deploy_safety:189` or `:163` already runs the script, delete the text check. For the kill command, run it against a child process in place of matching text. Proof: make the kill command drop its config-path condition.

### 21. Probabilistic and silent waits (medium, flaky-risk)

`manage:1094` runs four busy readers against 24 adders and passes whenever the race does not occur. `manage:1496` covers the snapshot in order. `manage_attach_commit:88` polls for 2 s and continues silently on timeout, which its comment calls a pre-fix fallback.

Plan: replace `:1094` with one add parked at `testOnlyParkInCommit`, asserting that List blocks or omits the row. In attach_commit, assert the record directly once parked. Proof: publish the registry entry before the store row; move the retained-state reset after the insert.

### 22. Almost the whole slice is serial (medium, slow)

`t.Parallel()` appears 18 times: 17 in deploy_refusals, 1 in admin. Package-wide 65 of 684 test files use it, and `testing-budget.json:44` budgets 514 CPU seconds. Blockers are package variables: `configReadFile`, `hubTOMLSyncDir`, `bootRollbackFault`, `hostFileFirstSeam`, `hostOpsOpenRetryDelays`, `buildinfo.*`, plus `t.Setenv`.

A serial test may swap these safely, because Go resumes parallel tests only after every serial test has finished. So receipt_retention, tombstones, most of mutation_receipts and most of deploy can go parallel now if they set none of them. Check each with `-race` in CI. Leave commit_order and migration serial until those seams become manager fields; do that only if timing shows a gain.

### 23. Plan tests repeat a preamble (low, duplicate-helpers)

About 12 tests in `ops` write `planTestHubTOML` and build `planTestManager` by hand, and `newPlanManager` is defined twice as a closure. `ops:1027` (255 lines) runs target-path cases that suit a table. Promote the closure and use it.

## Recommended sequence

1. Comments (18), then small oracle fixes (3, 4, 19, and the nil dereference in 17).
2. Pure-move split of deploy (16).
3. Fan-out under synctest (2) and the two waits (21).
4. Store-backed fixtures, one file per PR (1), adopting helpers as it goes (5, 12, 13).
5. Folds and deletions with named survivors (6-11, 14, 15, 20, 23).
6. Copy oracles that remain (17), then parallelism (22).

Net estimate is about -2,100 lines in this slice. The store conversion itself is close to neutral and matters most.

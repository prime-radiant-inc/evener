# native-rest-2: mobile-native tests (112 files, 32,000 lines)

Paths are relative to `mobile-native/src/` unless they start with a repo directory. No tests were run; every claim comes from reading. Line savings are estimates.

## Health

The tests mostly drive real code (real SQLite double, SDK `FakeClient`, mounted screens) and check behavior through testIDs. The drag is size and repetition: four files hold 9,038 of the 32,000 lines, and each retells one scenario many times with hand-written setup. The second problem is ownership: shared `appwire-client` contracts are tested again in the native adapter suite. No product defect was found.

## What was read

- **In full:** `hub/ProvidersPage.test.tsx`, `hub/PluginsPage.test.tsx`, `nativeMutationRuntime.test.ts`, `mutationOutboxStorage.test.ts`, `draftRepository.test.ts`, `mutationOutboxStorage.conformance.test.ts`, the hub test utilities, `hosts/hostsTestUtils.ts`, `enrichedMarkdownPatch.test.ts`, `gestureHandlerSheetPatch.test.ts`.
- **Partly (the cited ranges):** `mutationOutboxStorage.queuedMessages`, `PluginsPage.connection`, `PluginsPage.installed`, `ProvidersPage.recovery`, `HubHome`, `hubUpdates`, `goalCommand`, `location`, `nativeMutationPendingRecovery`, `nativeMutationDispatch`, `nativeMutationRuntime.queuedMessages`, `DuoSplit`, `dependencySecurity`, `hostsController`, `hostStatus`, `liveCounts`, `hubHeader`, `DetailLevelPage`, `DisplayPage`.
- **Test names only:** `AddHub`, `FirstRunScreen`, `memoryContextRows`, the `draftDocument*` files.
- **Pattern greps only:** the rest, including `hubWeb/*`, `imageSelection`, `hubConnection`, `HostEditPage`, `keybinding*`, `launch*`, `markdown*`. No finding below judges their contents.
- **Outside the slice, for survivors:** the storage conformance suite (its enqueue-to-settlement tests), web `mutationOutbox.test.ts` (scan-cadence tests), `renderNative.testkit.tsx`, `vitestSetup.ts`.

## Inventory

| Area | Largest files (lines) |
|---|---|
| Hub pages | ProvidersPage 2471, PluginsPage 2469, PluginsPage.installed 1059, HubHome 611, PluginsPage.connection 555, DetailLevelPage 533, ProvidersPage.recovery 499 |
| Mutation runtime and outbox | nativeMutationRuntime 2411, mutationOutboxStorage 1687, nativeMutationRuntime.queuedMessages 492, nativeMutationPendingRecovery 426, nativeMutationDispatch 345 |
| Drafts | draftDocument.queuedMessages 943, draftRepository 728, draftDocument 463, draftLibrary 328 |
| Commands, location, forks | goalCommand 1128, location 737, forkActions 346 |
| Hubs, hosts, web cache | hubTranscriptCache 1148, AddHub 721, hubConnection 533, hostsController 347 |
| Rows, design, patches, small models | memoryContextRows 718; the rest are under 460 |

## Findings

### native-rest-2-1 (high, duplicate-tests): the marketplace-removal fence is retold about 30 times
`hub/PluginsPage.test.tsx:258-2340`. `PluginsPage.tsx` retires a fence on any publication newer than its baseline and ignores the list's contents, so tests that differ only in what the read carries reach one branch. Eight tests have a stricter or equal survivor:

| Remove | Survivor |
|---|---|
| 512 clears the guard on absence | 618, same script and assertions, then checks the warning too |
| 1308 blank re-add, one failed read | 1675, same re-add with every later read failing |
| 1437 re-add beside gamma | 1675, plus the `marketplaceBrowserModel.test.ts` case that names every registration an add left |
| 2023 other client, fresh stamp | 2102, the wire-identical row |
| 2060 other client, different source | 2102 |
| 1901 per-name baseline, by calling props | 945, same rule through the UI |
| 2342 plugin list re-read after a flap | `PluginsPage.connection.test.tsx:105`, which also checks the new row shows |
| 2369 marketplace re-read after a flap | `PluginsPage.connection.test.tsx:364`, same |

Keep the distinct branches: 945, 1359, 1510, 1595 (the negative case), 1675, 1725, 2102, 2301. Add one `reAddMarketplace(tree, source, name?)` helper beside `removeAcmeOnceMore`; the same Back / Add / GitHub / source / submit block is written out at 1308, 1359, 1437, 1675 and in the rest of the re-add family. Net about -450.

Seeded mutations: retire only when the row differs from the removed one (2102 fails); one shared baseline for all names (945 fails); do not report the add's own answer (1675 fails); skip the reconnect re-read (connection 105 and 364 fail).

### native-rest-2-2 (medium, duplicate-tests): native storage repeats the shared conformance suite
`mutationOutboxStorage.conformance.test.ts` already runs `appwire-client/typescript/testing/mutationOutboxStorageConformance.ts` against SQLite. I read both sides of each pair:

| Native test | Conformance survivor |
|---|---|
| 283 attachments, composer text, identity | 186 |
| 444 gap-free sequence | 223 |
| 564 markAttempted | 231 |
| 576 onlyAttempted guard | 415 |
| 689 settle clears attempt evidence | 431 |
| 706 receipt-only control | 555 |
| 882 transferToRecovery | 517 |
| 982 listTargetRefs | 531 |
| 1179 nextDispatchable | 444 |
| 1407 canceled row cannot be marked | 506 |

Delete these ten (about -170). **Keep** 95 (exact record), 314 (nothing written), 178 (real column migration), 1217 (checks `submitting`) and 1296 (also covers parked rows): each is stronger than its shared counterpart. Keep every migration, trigger-rollback, lock and collision test. The lost raw-column checks matter only if a column disagrees with the row reader, which the same adapter's `getOutbox` exposes.

### native-rest-2-3 (medium, organization): `MutationOutbox` is package code with no package test
`appwire-client/typescript/state/mutation/` has `outbox.ts` and no `outbox.test.ts`. The class is tested in web `mutationOutbox.test.ts` and again in native: scan cadence at `mutationOutboxStorage.test.ts:1026` and `:1043` (same names and scripts as web 1440 and 1484), and failed-setup unwinding at `nativeMutationRuntime.test.ts:2121-2200`, which never builds a `NativeMutationRuntime`. Delete the two native cadence tests and `recordingOutbox`; native 995 still proves SQLite reports no waiting work for a canceled row. Move the unwinding test whole to a new `state/mutation/outbox.test.ts`. The web discovery tests can follow later. Net about -65.

### native-rest-2-4 (medium, missing-kit): the mutation-runtime suites have no shared fixture
`nativeMutationRuntime.test.ts` builds a runtime 60 times, calls `beginAuthoritativeRead(` 62 times and ends with `await runtime.stop()` 71 times. A failed assertion skips that stop, so the runtime outlives its test; `nativeMutationPendingRecovery.test.ts:36-43` already stops runtimes in `afterEach`. `appliedReceipt` is identical in three files (runtime 52, pending recovery 87, dispatch 75), and `readResponse` is in two. The blocked-outcome `WireError` literal appears four times.
Add `nativeMutationTestUtils.ts` with `appliedReceipt`, `readResponse`, `outcomeUnknown()`, `mutationRuntime(options)` (counter ids, stopped in `afterEach`) and `settleRead(runtime, client, options)`. Use the existing `testing/deferred.ts` for the pending-response blocks. Net about -300.

### native-rest-2-5 (medium, duplicate-tests): restart recovery is tested at two levels with real one-second sleeps
`hub/HubHome.test.tsx:569` and `:590` replay `hub/hubUpdates.test.ts:101` and `:120` through the page and assert the controller's state. Each of the four sleeps for the real `RESTART_RECHECK_MS + 50` (1,050 ms): HubHome 584 and 607, hubUpdates 115 and 135. Delete the two page tests, and drive the two controller tests with fake timers. Keep HubHome 546 as the page wiring test and fix its oracle (finding 6). Net about -45.

### native-rest-2-6 (medium, weak-oracle): the HubHome restart test cannot fail on what it names
`hub/HubHome.test.tsx:546` is titled "clears it when the hub returns", but its last assertion is only `restartTimedOut` is `false`. A restart that never clears also satisfies that. Assert `{ restarting: false, restartTimedOut: false }`, as hubUpdates 83 does. Do this before deleting anything in finding 5. Net 0.

### native-rest-2-7 (medium, flaky-risk): debounce waits use real time
`marketplacesChanged` (`hub/PluginsPage.test.tsx:160`) sleeps the real 250 ms `REFETCH_DEBOUNCE_MS` and is called nine times. It arms its own timer right after the store arms an equal one, so it relies on timer order. `hub/PluginsPage.installed.test.tsx:563` sleeps a literal 300. The same file family also counts microtasks by hand: `await Promise.resolve();` appears 66 times in PluginsPage.test.tsx. Use fake timers in both, as ProvidersPage's `workLeavesList` (1521) does, and `settleMicrotasks` from the kit. Net about -50.

### native-rest-2-8 (medium, weak-oracle): copy used as the oracle
`docs/developing-evener/testing.md` bans matching copy or constants imported from code.
- `INCOMPATIBLE_VERSIONS` is imported and matched at `hub/ProvidersPage.test.tsx:286`. `PluginsPage.connection.test.tsx:224` shows the fix: `testIDSuffixes(tree, "first-load-")` equals `["fatal"]`.
- `marketplaceWarning(tree)` is matched against "clone cleanup failed" at 32 sites in PluginsPage.test.tsx, though the element has a testID. Assert that it is present.
- ProvidersPage also matches "Connecting to ... hub…" (313, 1036), "Showing 50 of 60 models" (2025) and full alert titles, messages and button text (1808-1834). Assert the button `style`, the named provider and the row count.
- `hub/hubHeader.test.ts:25-39` is a table of full status sentences. Changing it needs a structured return value from product code, so leave it for a product change.

Net about -10.

### native-rest-2-9 (medium, duplicate-helpers): Providers and Plugins page tests mount by hand
ProvidersPage.test.tsx has `mountProviders` (85) and `mountPage` (1162), yet casts props with `as unknown as ComponentProps<` 25 times and assigns `harness.connection = {` by hand 24 times to script a flap. PluginsPage.test.tsx has 10 such casts beside `mountMarketplace`. Have each mount helper return `{ tree, setConnection(next) }`, where `setConnection` re-renders with the same props, and use it for the literal mounts and flaps. `subtreeText` and `modalContaining` are copied between ProvidersPage (118, 127) and PluginsPage.connection (68, 97); move them to `renderNative.testkit.tsx`. Net about -220.

### native-rest-2-10 (medium, organization): the two page files mix unrelated topics
ProvidersPage.test.tsx (2,471 lines, 84 test declarations) holds connection and re-key, edit and removal reconciliation, sign-in, credential paste, and models, with helpers declared mid-file (407, 1514, 1538, 1803). After findings 1, 7 and 9, split it by moving tests whole into `ProvidersPage.models.test.tsx` and `ProvidersPage.signIn.test.tsx`, proved with `scripts/ops/test-inventory.sh`. In PluginsPage.test.tsx, move the add-form test (2427) to the installed suite and the draft-through-a-flap test (2396) to the connection suite, so the file is only about removal. Net about +40 for the repeated mocks.

### native-rest-2-11 (low, duplicate-helpers): small helpers copied across the slice
- `vi.mock("react-native-safe-area-context")` repeats the zero-inset mock in `vitestSetup.ts:72` at 10 slice sites: ProvidersPage 51, ProvidersPage.recovery 34, PluginsPage 58, PluginsPage.installed 46, PluginsPage.connection 30, HubDetailsPage 21, MarketplacePage 25, CredentialPasteSheet 36, FirstRunScreen 36, memoryContextRows 55. Delete them. `design/BarFrame.test.tsx:21` needs its own insets; keep it.
- `button` and `press` are copied in AddHub 89, FirstRunScreen 65, HubDetailsPage 50 and HubsPage 63. Export one pair from the kit.
- `deferred` is redefined in ProvidersPage.recovery 491 and CredentialPasteSheet 63; import `testing/deferred.ts`.
- `hosts/liveCounts.test.ts:7` is `liveSession` from `hostsTestUtils.ts:23`, field for field.
- The `transcript` snapshot builder is the same in DetailLevelPage 54 and DisplayPage 37 except for the config, and the `UpdateCheckResponse` builder is near-identical in hubUpdates 19 and hubHeader 5. Two callers each, so leave them unless a third appears.

Net about -95.

### native-rest-2-12 (low, duplicate-tests): table folds with every case kept
- `goalCommand.test.ts:185` (recovered `/project`: success, failure, newer text) is the `project` row of 789, which runs the same three outcomes for four commands. Add 185's one extra check, `unconfirmedComposer.recoveryIds` after a failure, to 789 and delete 185.
- `draftRepository.test.ts:87/96`: the same test with a different field name. Two rows.
- `draftRepository.test.ts:392, 423, 502, 545, 583`: saved-signature eras with one shape. One table that keeps every era; keep 456 separate.
- `hub/ProvidersPage.test.tsx:2050/2080`: the same test with "zzz" and three spaces. Two rows.
- `mutationOutboxStorage.test.ts:349/370/391`: an id collision by holding store. One table.
- `mutationOutboxStorage.test.ts:1623-1645` and `:1651-1673`: the old table's DDL and insert, copied. One `seedPreAcceptedAtRow()`.

Net about -190. Persisted-state coverage is unchanged.

### native-rest-2-13 (low, over-testing): decode tests pin the number of JSON columns
`mutationOutboxStorage.test.ts:1198` expects exactly 4 `JSON.parse` calls and `:1259` exactly 8, so adding a JSON column breaks both with no regression. The property is that the count does not grow with the queue. Measure one row, then assert the same count with three queued, and twice that count for two reopened rows beside an untouched one. Net about +5.

### native-rest-2-14 (low, docs): comments carry review history and stale line references
Lines naming PR or issue numbers, review rounds, RoboRev or audit ids: mutationOutboxStorage 16, ProvidersPage 11, PluginsPage.installed 9, PluginsPage 5, and one to three in each of about 23 more slice files. AGENTS.md keeps history in commit messages. The `Oracle: ... (mutationOutbox.test.ts:105)` pointers are already wrong: that web test is now at line 228. `PluginsPage.installed.test.tsx:1-13` and `pluginsPageTestUtils.tsx` both open with PluginsPage.test.tsx's removal-fence header, which describes neither file. Clean each file as it is edited. Net about -70.

### native-rest-2-15 (medium, coverage-tracking): the native package has no coverage number
`mobile-native/package.json`, `mobile-native/vitest.config.mts` and `scripts/native/run-tests.sh` contain no mention of coverage. The web package pins `@vitest/coverage-v8` 4.1.12 (`cmd/evener-hub/frontend/package.json:60`), the vitest version native uses. Without a number, the "same coverage" half of every deletion here rests on seeded mutations alone. Add the same provider and an opt-in report script, with no gate, before starting the deletions. Net about +15.

## Recommended sequence

1. Fix the HubHome oracle (6) and add the native coverage report (15).
2. Delete the storage duplicates and move the outbox tests (2, 3).
3. Fold the marketplace fence (1), then its timers and warning oracle (7, 8).
4. Drop the page-level restart duplicates (5).
5. Add the mutation-runtime fixture (4), then the page mount helpers (9).
6. Take the small helpers, table folds and decode oracles (11, 12, 13), cleaning comments along the way (14).
7. Split ProvidersPage last (10), once it is smaller.

Estimated total: about -1,605 lines, 5% of the slice.

## Looked at and left alone

- `dependencySecurity`, `gestureHandlerSheetPatch` and `enrichedMarkdownPatch` read package files. They guard native source this gate cannot compile, and say so.
- `DuoSplit.test.tsx:63-85` mocks about 20 sibling screens to null. Module mocks are hoisted per file, and the test runs the real navigator core.
- `mutationOutboxStorage.queuedMessages.test.ts` covers only SQLite rollback, receipts and migration beside its conformance suite. No overlap found by test name.
- `location.test.ts` is long, but each case read is a distinct saved shape.

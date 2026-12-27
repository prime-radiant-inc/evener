# web-settings-spawn-panes-2

Scope: 74 files, 37,745 lines under `cmd/evener-hub/frontend/src/panes/` (spawn, settings, zoom, welcome). Paths below are relative to that directory unless they start with `src/` (the frontend `src`) or `appwire-client/`. Nothing was run: evidence is source reading and pattern counts, and every line delta is an estimate.

## Health

The tests drive real components through `FakeClient` at the AppWire boundary, and only one file (notifications) uses `vi.mock`. Assertions mostly check wire params, drafts and storage. The weight comes from setup: the Spawn suite repeats four steps hundreds of times because `spawnTestUtils.tsx` does not own them. A smaller set of tests is duplicated, asserts styling, or is named after a review round. No product defect and no skipped test was found.

Coverage of this audit:

- Read in full or nearly so: `spawnTestUtils`, both spawn hook tests and their hooks, `AdvancedOptions.edge`, the MCP and skills host-scope tests, the Welcome tests, the settings TestUtils, `cascadeTestUtils`.
- Large parts read: Spawn.remoteHost, hostSwitch, instanceAvailability, modelDefaults, connection, submit, drafts, plugins, slashCommands and Spawn.test; mcp, mcpOAuth, marketplacesPlugins/index, Zoom, AdvancedOptions, spawnDefaults, transcript.
- Sampled: PluginSelectionPanel, MobileSettingRows, MarketplaceSheet, projectHostScope, indexHostScope, collectionFields, ActivityPeek, zoom/actions, inspectionOrigin.
- Titles or pattern counts only: PluginsSection, PluginDetailSheet, fields, startThread, Spawn.slashMenu, SpawnChunk, useProviderSetup, notifications, sessionCacheRow, storage, theme, settingsHostRoute, intent, marketplaceEdit and the remaining small files.

## Inventory

| File | Lines |
|---|---:|
| `spawn/Spawn.remoteHost.test.tsx` | 2552 |
| `spawn/Spawn.drafts.test.tsx` | 2406 |
| `spawn/Spawn.submit.test.tsx` | 2071 |
| `spawn/Spawn.hostSwitch.test.tsx` | 1750 |
| `spawn/Spawn.modelDefaults.test.tsx` | 1713 |
| `spawn/Spawn.connection.test.tsx` | 1575 |
| `zoom/Zoom.test.tsx` | 1531 |
| `settings/sections/mcpOAuth.test.tsx` | 1483 |
| `spawn/Spawn.instanceAvailability.test.tsx` | 1452 |
| `settings/sections/marketplacesPlugins/index.test.tsx` | 1232 |
| `settings/sections/marketplacesPlugins/PluginsSection.test.tsx` | 1068 |
| `settings/sections/transcript.test.tsx` | 891 |
| `spawn/Spawn.test.tsx` | 864 |
| `settings/sections/mcp.test.tsx` | 810 |
| `settings/sections/launchShared/collectionFields.test.tsx` | 795 |
| `spawn/AdvancedOptions.test.tsx` | 790 |
| `spawn/Spawn.plugins.test.tsx` | 753 |
| `settings/sections/launchShared/fields.test.tsx` | 713 |
| `zoom/actions.test.ts` | 671 |
| `spawn/startThread.test.ts` | 628 |
| `spawn/Spawn.slashCommands.test.tsx` | 584 |
| `spawn/MobileSettingRows.test.tsx` | 570 |
| `spawn/spawnTestUtils.tsx` | 568 |
| `zoom/ActivityPeek.test.tsx` | 551 |
| `spawn/Spawn.slashMenu.test.tsx` | 532 |
| `settings/sections/marketplacesPlugins/PluginDetailSheet.test.tsx` | 505 |
| `settings/sections/marketplacesPlugins/MarketplaceSheet.test.tsx` | 445 |
| `spawn/useSpawnSlashCatalog.test.ts` | 422 |
| `spawn/usePluginPreview.test.tsx` | 413 |
| `settings/sections/projectHostScope.test.tsx` | 358 |
| `zoom/inspectionOrigin.test.ts` | 356 |
| `spawn/spawnDefaults.test.ts` | 343 |
| `settings/sections/notifications.test.tsx` | 338 |
| `spawn/AdvancedOptions.edge.test.tsx` | 337 |
| `spawn/PluginSelectionPanel.test.tsx` | 298 |
| `settings/sections/sessionCacheRow.test.tsx` | 298 |
| `settings/sections/marketplacesPlugins/marketplaceEdit.test.ts` | 291 |
| `zoom/intent.test.ts` | 287 |
| `spawn/SpawnChunk.test.tsx` | 281 |
| `spawn/useProviderSetup.test.tsx` | 275 |
| `settings/settingsHostRoute.test.tsx` | 271 |
| `settings/sections/marketplacesPlugins/indexHostScope.test.tsx` | 265 |
| `settings/sections/project.test.tsx` | 249 |
| `welcome/Welcome.test.tsx` | 229 |
| `settings/sections/mcpHostScope.test.tsx` | 222 |
| `spawn/instanceAvailability.test.ts` | 218 |
| `spawn/spawnDrafts.test.ts` | 192 |
| `spawn/Spawn.fileMention.test.tsx` | 173 |
| `settings/sections/theme.test.tsx` | 167 |
| `settings/sections/storage.test.tsx` | 167 |
| `spawn/connectDialogChunk.test.ts` | 153 |
| `spawn/spawnLaunch.test.ts` | 147 |
| `settings/sections/skillsDirsHostScope.test.tsx` | 127 |
| `spawn/accessMode.test.ts` | 122 |
| `settings/sections/launchShared/LaunchConfigForm.toastLeak.test.tsx` | 122 |
| `spawn/spawnSlashMenu.test.ts` | 118 |
| `settings/sections/launchShared/SettingsModelCatalogHostScope.test.tsx` | 114 |
| `zoom/cascadeTestUtils.ts` | 106 |
| `settings/sections/skillsDirs.test.tsx` | 102 |
| `welcome/welcome.overflow.test.tsx` | 87 |
| `settings/sections/useConnectedEffect.test.ts` | 87 |
| `spawn/preflight.test.ts` | 80 |
| `spawn/SessionInstanceList.test.tsx` | 71 |
| `settings/settingsHost.test.ts` | 65 |
| `settings/sections/pluginsDirs.test.tsx` | 55 |
| `welcome/index.test.tsx` | 53 |
| `spawn/urlPrefill.test.ts` | 36 |
| `settings/sections/settingsField.test.tsx` | 32 |
| `settings/sections/sectionGate.test.tsx` | 30 |
| `settings/sections/settingsFieldTestUtils.ts` | 22 |
| `settings/sections/reasonTestUtils.ts` | 22 |
| `settings/sections/marketplacesPlugins/marketplacesTestUtils.ts` | 16 |
| `settings/sections/settingsTestUtils.tsx` | 15 |
| `spawn/index.test.tsx` | 10 |

## Findings

### 1. The Spawn kit lacks the four steps its suites repeat most (missing-kit, high, about -750)

`spawnTestUtils.tsx` owns `readyClient`, `renderSpawn` and `settled`. Counts across the Spawn files:

- 61 identical four-line local+buildbox `seedSources([...])` literals (hostSwitch 39, remoteHost 14, connection 3, instanceAvailability 3, submit 1, modelDefaults 1). A `REMOTE_SOURCES` const already exists, private to remoteHost.
- 62 five-line `evener/launch/resolve` handlers returning only `effective` plus empty layers and provenance (instanceAvailability 27, modelDefaults 13, connection 10, slashCommands 5, remoteHost 3, hostSwitch 2, drafts 1, plugins 1).
- 104 click-Start-then-wait-for-`thread/start` pairs in two spellings, and 95 `find(thread/start)?.params` reads.
- 101 casts of the form `(getByTestId("spawn-submit") as HTMLButtonElement).disabled`. `waitForStartReady` exists only at instanceAvailability:31.

Plan: move `REMOTE_SOURCES`, `answerRemoteHost` (remoteHost:869), `readyRemoteHost` (:922) and `waitForStartReady` into the kit. Add `resolvesTo(effective)`, `startButton()` and `submitAndReadStart(user, fake)`. Adopt file by file with no assertion changes. Do not fold submit pairs whose test holds `thread/start` pending and asserts between click and dispatch.
Proof: seed a wrong `cwd` and a dropped `source` in the start params and confirm the same tests fail before and after.

### 2. The controller answer table is written out four times (duplicate-helpers, medium, about -70)

`readyClient` and `routedDiscoveryDefault` in `spawnTestUtils.tsx` list the same discovery answers. remoteHost:811 and `answerRemoteHost` (:869) list them again. Another 33 inline override handlers exist outside the kit.
Plan: `readyClient` registers each method from `routedDiscoveryDefault`. Keep the `dirs/create` echo, and keep `launch/resolve` deliberately unregistered. The :811 test keeps its own `MOUNT_DISCOVERY_METHODS` list, because that list is the oracle.

### 3. Image-decode stubs are copied between Spawn and Composer (duplicate-helpers, medium, cross-cutting, about -100)

`installCanvasStubs` (`spawnTestUtils.tsx:325`) is byte-identical to `session/composer/composerTestUtils.tsx:320` (diffed). `installStalledDecodeStub` (submit:994) and `installGatedDecodeStub` (submit:1016) match composerTestUtils:363 and :386 except for `export`, and their comments say they mirror the composer. Further FakeImage copies are in `useAttachments.test.ts:44` and `encodeImage.test.ts:103`. A home already exists: `session/testing/imageEncoding.ts`.
Plan: keep one copy beside that kit and import it everywhere. Check the last two FakeImage variants for behavior differences before folding.

### 4. Two hook suites re-test one shared read hook (duplicate-tests, medium, about -380)

`usePluginPreview` and `useSpawnSlashCatalog` are thin wrappers over `useScopedHostRead`, whose store has its own suite at `appwire-client/typescript/scopedHostRead.test.ts` (debounce, cancel, retained response, errors, retry, disabled). Both wrapper suites restate those rules in near-clone tests:

- usePluginPreview :171, :195, :217, :258, :308, :351, :378
- useSpawnSlashCatalog :24, :49, :72, :104, :149, :183, :216

Inside usePluginPreview the matrices at :26, :75 and :130 already cross request change, late outcome and retained response.
Plan: usePluginPreview's matrices remain the React-binding owner, plus :171 (params), one coalescing test and :396 (host proxy). useSpawnSlashCatalog keeps :24, :232, :260, :315, :340 and :406, plus one compact request-key case for harness, overrides and revision.
Mutations the survivors must catch: drop `client` or `cwd` from scope comparison; drop harness or plugin revision from the slash key; accept a late response.
Two defects to fix here: the "retry can recover" tests (:378 and :216) never exercise a retry, and the slash tests at :340, :378 and :406 sit outside the `describe` whose `afterEach` restores real timers.

### 5. "Remote launch writes no controller defaults" is proved many times (duplicate-tests, medium, about -130)

Pane level: remoteHost:60, :100 and :1513. Unit level: spawnDefaults:114, :144, :174, :191, :224 and :263. The pane needs to prove only that `remoteLaunch` reaches `saveDefaults`. Four unit tests repeat "blob without a model, global scalars untouched".
Plan: keep :1513 and move :100's remount half into it; delete :60. Fold the unit cases to three: no stored model, stored model kept, unnamed fields kept, each asserting the globals.
Mutations: stop passing `remoteLaunch`; remove each `!input.remoteLaunch` guard in `spawnDefaults.ts` (:133, :145, :161, :167).

### 6. Four hostSwitch and remoteHost tests repeat a sibling (duplicate-tests, medium, about -115)

- hostSwitch:182 (selecting an online host does not attach) is contained in :240 (choosing any host does not attach). Delete :182.
- hostSwitch:1732 and submit:958 are the same refused `/model foo`. :1732 checks copy; :958 checks the error toast, no start, and a usable Start. Delete :1732.
- remoteHost:1718 repeats :283 through a recent-directory pick. Both end in `commitLastWorkingDir` (Spawn.tsx, near :3115). :283 also has the local positive control. Keep :283 and add the recent pick as a second step.
- hostSwitch:1687 and remoteHost:189 are the same fallback retirement, with and without a remount. Make one two-row table.

Mutations: attach on select; skip the provider check on a remote `/model`; drop `!remoteLaunch` from `commitLastWorkingDir`; stop retiring the fallback on host change.

### 7. Same-shape Spawn tests should be tables (duplicate-tests, medium, about -330)

- hostSwitch :373, :1147, :1172, :1217, :1255, :1298: draft host by manifest state to `params.source`. :1217 is a prefix of :1255 except that it submits while offline; keep that as a row.
- hostSwitch :1560/:1588: a two-row slash-forwarding table. :1332/:1417 share setup.
- modelDefaults :206/:248/:292/:323: field by order of change. :402 is contained in :371, since `expectEffortDefaultNames` already checks the readout. Move :402's pre-resolve check into :371 and delete it.
- Spawn.test:191 is contained in modelDefaults:104, which also checks the disabled button and chord.
- instanceAvailability :360 and :391 share a fixture and :391 adds effort preservation. :824, :860 and :896 repeat a 35-line openrouter fixture. :999, :1020 and :1038 are one opted-in default family.

### 8. Connection tests repeat one 14-line client 18 times (duplicate-helpers, medium, about -200)

Spawn.connection.test.tsx has 18 exact copies of the "save key, probe succeeds" handlers around `teamInstanceList(saved)` (for example :204, :470, :534, :574, :614, :661, :708, :752, :797, :879). 22 tests register `evener/auth/apiKey/set`.
Plan: a file-local `teamConnectClient({ modelsBefore, effective, catalog, probe })`. The same-page and foreign credential-generation tests ("retires on a same-page credential change", "still refuses a foreign credential generation") differ only by `originClientId` and become two rows. The `models_changed` test stays separate because it expects adoption.
Mutation: treat own-page `auth/updated` as harmless; only the same-page row should fail.

### 9. MCP section tests replay their own add and remove flows (duplicate-tests, medium, about -180)

mcp.test :700, :719, :732 and :745 repeat :182, :225, :274 and :310 only to count overview reads. :765 repeats :417's failure. :364, :383 and :403 are one failure table. Nine tests spy on `fetchLaunchLayer` and drain three times to flush, though `launchLayerLoaded()` exists at :37. :455 and :476 overlap mcpHostScope:69 and :49.
Plan: add the overview-count assertion to the four flow tests and :417, then delete the five replays. Use `launchLayerLoaded()`. Keep the host-scope pair in mcpHostScope.
Mutation: remove the overview refresh from each of the four save paths in turn; make a failed save refresh.

### 10. mcpOAuth needs a file-local dialog driver and four tables (duplicate-helpers, medium, about -200)

`overviewOf` appears 36 times and the redirect type-and-complete sequence 11 times.
Plan: add `openRedirectDialog()` and `completeRedirect(url)`. Table :680/:702 (late response or failure after unmount), :780/:815/:848 (cancel in flight), :924/:967 (stale fingerprint) and :1016/:1052 (retry clears the notice). Every row keeps its own wire assertion.

### 11. Host-scope settings tests each rebuild the same remote harness (missing-kit, medium, cross-cutting, about -200)

16 `host/list` beta stubs (projectHostScope 6, mcpHostScope 4, indexHostScope 3, skillsDirsHostScope 3) and 23 "unexpected forwarded method" proxies in eight files, plus matching reset blocks. `forwardHostMethod` is private to mcpOAuth:74.
Plan: one `hostScopeTestUtils` with the reset hooks and `connectWithBeta({ local, beta })`. The proxy must keep throwing on unlisted methods, because that proves nothing else crosses. Other slices own more HostScope files; design it once for all of them.

### 12. `AdvancedOptions.edge.test.tsx` is a coverage-filling file (organization, medium, about -120)

Its header says it exists to close uncovered lines, and its section comments cite source line numbers. It copies `option`, the catalog, the resolved fixture and `renderPanel` from AdvancedOptions.test.tsx.
Plan: move its real behaviors into AdvancedOptions.test.tsx. Table the four refusals (:214, :268, :282, :296) and the two resolve failures (:113, :126). Also delete AdvancedOptions:625, contained in :674.
Mutations: accept an env entry without `=`; accept a duplicate MCP name; swallow a resolve failure.

### 13. Tests assert styling, DOM shape and absent past UI (over-testing, medium, about -220)

`web-testing.md` bans class names, layout metrics and exact DOM structure.

- Styling: Spawn.test :117, :378, :389, :404; mcp.test:117 with its `requireClass` constants :20-33; PluginsSection:863; PluginSelectionPanel:170; Welcome:104; welcome.overflow:76; MobileSettingRows :97 and :104; one width assertion at Zoom:638.
- Order, or UI that is gone: Spawn.test :96, :205, :221, :258, :447, :456; MobileSettingRows :119 and :378 (contained in the exact row list at :52); Welcome :119 and :124; PluginSelectionPanel :92 and :181.

Plan: delete them, and remove single style lines from tests that otherwise earn their place. MobileSettingRows:104 keeps its full-path text check. Spawn.test:456 keeps the access row's presence if nothing else asserts it. Where a visual rule matters (48px targets, long-title overflow), add it to `responsive-smoke` first.

### 14. Comments claim layout coverage that was removed (coverage-gap, medium, about +20)

Spawn.test:235-240 and :305-310, welcome.overflow:73 and mcp.test:632 say the custom `layoutguard`/`overflowguard` cases measure the geometry. Commit 42fa43f55f replaced that suite with Playwright. The reader is told a phone-width control row, a long resume title and a long MCP server name are measured when those cases are gone.
`e2e/responsive-smoke.spec.ts` has three tests (desktop overflow and submit, mobile overflow with composer and drawer, phone pane slot), and a search of `e2e/` finds no `spawn-submit`, `Jump back`, MCP or long-string case.
Plan: add one Playwright case that loads long values into the three surfaces at phone width and checks for horizontal overflow, then delete the comments.

### 15. Product copy is used as an oracle (weak-oracle, medium, about -20)

Confirmed sites: submit:841 and :863 (full "Start failed: ..." sentences), hostSwitch:1417, :1449 and :1732, slashCommands (`/model: unknown value "foo"`), connection and remoteHost (`/discarded last-used model/i`), plugins ("Waiting for the host", "Resolve the plugin selection"), mcp.test:684 (expected text built with the imported `friendlyErrorMessage`).
Plan: use `toastKinds`, `toastReasons` and `reasonTestUtils`, which exist. Server-supplied sentinels are legitimate and stay. The negative `queryByText(/discarded last-used model/i)` checks matter most: they pass silently if the copy changes.

### 16. Split and regroup the largest Spawn suites (organization, medium, about 0)

Spawn.remoteHost is 2,552 lines, over the ~2,500 guide, and Spawn.drafts is 2,406. remoteHost and hostSwitch divide one topic by history.
Plan: move the iPhone share block out of drafts (roughly :1102-1250 and :1479-2406) into `Spawn.shares.test.tsx`, with `deliverSharedText`, since the raw `shareText` MessageEvent dispatch repeats throughout. Regroup the host files as host picker and attach, remote submission, host catalogs and reconciliation, and directory re-seed. Do it after findings 1 and 5-7, as whole-test moves, and compare titles with `scripts/ops/test-inventory.sh`.

### 17. History labels in test names and stale comments (docs, low, about -60)

About 45 names carry kata IDs, "(roborev)", "floor §1.9", "spawn.js:NN" or "round eight": modelDefaults :79-:323, Spawn.test :456, :581, :600, :623, :797, spawnDefaults :29-:329, plus submit, startThread, accessMode, preflight and urlPrefill. AGENTS.md forbids these. `spawnTestUtils.tsx` has doc comments detached from their functions, `openWorkingDir` aliases `cwdRowTrigger`, and `effortSelect` duplicates `effortControl`.

### 18. Welcome overflow duplicates Welcome's fixtures (duplicate-tests, low, about -75)

welcome.overflow.test.tsx re-declares `node()` (:17) and seeding (:32) for two tests. After finding 13 removes :76, move :64 into Welcome.test as one case. Fold Welcome :95 into :112, which already finds and clicks the button.

### 19. Marketplace removal tests ignore the helpers in their own file (duplicate-helpers, low, about -70)

`openMarketplaceSheetAndConfirmRemoval` (index.test:991), `beginPendingRemoval` (:1003) and `settleLateOutcome` (:1018) are declared after the tests that need them. :711, :737, :768, :813, :842 and :937 inline the same steps. :737 also waits out a real 250ms debounce with a 2,000ms limit, and MarketplaceSheet:141 drains with a real `setTimeout(0)`.
Plan: hoist the helpers, adopt them, and drive :737's debounce with fake timers.

### 20. Transcript settings concurrency tests share a repeated deferred-patch setup (duplicate-helpers, low, about -40)

transcript.test.tsx repeats the `PatchResult` type, `responses` array and handler in three overlap tests (winner first, A-B-A, loser first). They check toast count and alert insertion, which the store suite does not, so all three stay. Add a file-local `queuePatchResponses(client)`.

### 21. Zoom fixtures overlap the cascade kit (duplicate-helpers, low, about -40)

`fixture()` in Zoom.test registers its own `thread/read`, `activity/read` and `delegates/list` handlers although `cascadeTestUtils` provides `cascadeClient` and `cascadeContext`, which ActivityPeek and actions use. Zoom also defines a private `installMobileViewport`; ActivityPeek uses the one in `session/testing/mobileViewport`. The phone-title test asserts the same document-order check twice.
Plan: build Zoom's fixture on `cascadeClient`, keeping its identity, epoch and status overrides local, and adopt the shared viewport helper.

## Recommended sequence

1. Deletions with named survivors: findings 5, 6, 13 and 18, each with its seeded mutation.
2. Spawn kit and adoption, one file per commit: 1, 2, then 8.
3. Hook suite consolidation: 4.
4. Cross-cutting kits, agreed with the owners of the other web slices: 3 and 11.
5. Tables and local drivers: 7, 9, 10, 12, 19, 20 and 21.
6. Geometry gaps and copy oracles: 14 and 15.
7. File moves, then names and comments: 16 and 17.

Estimated total: about 3,300 fewer lines in this slice.

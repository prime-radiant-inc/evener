# web-shell-2: rail, palette, workspace, session menu and status bar tests

Scope: 66 files, 31,834 lines, all under `cmd/evener-hub/frontend/src/shell/`. Paths below are relative to that directory unless they start with another top-level directory. Line numbers are at commit e07fce9ff7.

## Health

Behavior coverage is broad and most tests drive real stores through a fake hub client. There is one `vi.mock` in the slice (`rail/useRailReveal.test.tsx:9`). The drag is concentrated in three files: `rail/Rail.test.tsx` (6,279 lines), `rail/RailRow.test.tsx` (3,840) and `palette/CommandPalette.test.tsx` (3,075), all past the 2,500-line guide in `docs/developing-evener/testing.md:1854`. They hand-write the same resource literals and mounts, and hold several clusters of tests that repeat one another. A smaller set asserts CSS classes, DOM order or copy, which `docs/developing-evener/web-testing.md` bans, or proves less than its title says.

**Read in full or nearly in full:** Rail.test, RailRow.test and CommandPalette.test (small gaps, listed below), CommandPalette.edge, commands.edge, SessionMenu.test, SessionMenu.edge, paneRestore, useIsMobile, paletteTestUtils, needsYouTestUtils.
**Read in part:** seatMappingLifecycle (nearly all), actions.test (1-725), workspace.test (39-60, 291-480, 945-1220), commands.test (60-420, 519-610, 845-866), routing (20-180, 285-391), RailHost (1-470), Rail.liveBands (1-300), railResources (180-255), StatusBar (roughly the first half), PinSectionPicker (1-95), activityRows.watches (1-120), Rail.statusJourney (1-90), sessionCycle, paneRegistry and paneActions (fixtures only), railHostChunk and insecureContextStartup (first part).
**Titles only:** everything else, including search.test, CommandPalette.inSessionHistory, railNodes, liveBands.test, sessionPlacement, paneLifetime, ScopeCrumbs, RailResizeHandle, Rail.backgroundDemand and the files under 110 lines. No finding claims duplication inside them.
**Gaps in the three large files:** Rail.test about 1496-1525 and 5000-5060, CommandPalette.test about 1660-1840 (partly seen).

No tests or builds were run. Times come from the existing CI Vitest report in the audit data. Line changes are estimates.

| Slowest files (CI) | Seconds | Cases |
|---|---:|---:|
| rail/Rail.test.tsx | 7.7 | 193 |
| palette/CommandPalette.test.tsx | 7.6 | 92 |
| rail/RailRow.test.tsx | 4.2 | 258 |
| palette/CommandPalette.inSessionHistory.test.tsx | 2.9 | 19 |

Every other file in the slice is at or under 1.2 seconds.

## Inventory

Declaration counts are `test(`, `it(` and `.each(` sites, so tables count once.

| File | Lines | Declarations |
|---|---:|---:|
| rail/Rail.test.tsx | 6279 | 176 |
| rail/RailRow.test.tsx | 3840 | 201 |
| palette/CommandPalette.test.tsx | 3075 | 90 |
| workspace.test.ts | 1803 | 98 |
| rail/railNodes.test.ts | 1126 | 53 |
| palette/CommandPalette.inSessionHistory.test.tsx | 1024 | 12 |
| palette/commands.test.ts | 1019 | 59 |
| rail/actions.test.ts | 888 | 45 |
| rail/Rail.liveBands.test.tsx | 771 | 19 |
| paneRestore.test.ts | 731 | 15 |
| palette/search.test.ts | 676 | 40 |
| rail/RailHost.test.tsx | 674 | 21 |
| useIsMobile.test.ts | 635 | 22 |
| seatMappingLifecycle.test.ts | 506 | 21 |
| palette/CommandPalette.edge.test.tsx | 487 | 18 |
| rail/liveBands.test.ts | 479 | 34 |
| statusbar/StatusBar.test.tsx | 465 | 13 |
| sessionPlacement.test.ts | 415 | 19 |
| rail/RailResizeHandle.test.tsx | 395 | 22 |
| routing.test.ts | 391 | 52 |
| rail/activityRows.watches.test.ts | 386 | 37 |
| sessionMenu/SessionMenu.test.tsx | 366 | 23 |
| rail/index.test.tsx | 359 | 10 |
| rail/railActivity.hook.test.tsx | 325 | 12 |
| rail/PinSectionPicker.test.tsx | 316 | 10 |
| rail/railResources.test.ts | 300 | 16 |
| paneLifetime.test.ts | 265 | 7 |
| rail/Rail.backgroundDemand.test.tsx | 250 | 2 |
| statusbar/ScopeCrumbs.test.tsx | 229 | 7 |
| paneActions.test.ts | 219 | 13 |
| useVisibleInterval.test.ts | 208 | 10 |
| useKeyboardInset.test.tsx | 188 | 9 |
| palette/commands.edge.test.ts | 181 | 18 |
| popoutResizeRegression.test.tsx | 175 | 2 |
| rail/Rail.statusJourney.test.tsx | 166 | 1 |
| rail/railHostChunk.test.ts | 147 | 7 |
| sessionCycle.test.ts | 143 | 9 |
| statusbar/statusScope.test.ts | 112 | 5 |
| rail/railPending.test.ts | 109 | 7 |
| sessionMenu/SessionMenu.edge.test.tsx | 108 | 4 |
| rail/railActivity.test.ts | 105 | 12 |
| rail/railIcons.test.tsx | 97 | 7 |
| rail/railExpansion.test.ts | 97 | 9 |
| rail/railController.test.ts | 97 | 8 |
| palette/paletteContext.test.ts | 96 | 9 |
| rail/archiveDate.test.ts | 95 | 7 |
| useBrowserConnection.test.tsx | 75 | 3 |
| openInNewTab.test.ts | 75 | 6 |
| paneRegistry.test.ts | 65 | 4 |
| rail/needsYouCycle.test.ts | 64 | 8 |
| palette/paletteController.test.ts | 63 | 5 |
| needsYouTestUtils.ts | 63 | 0 |
| pinchVeto.test.ts | 62 | 4 |
| rail/useRailReveal.test.tsx | 60 | 2 |
| palette/recentCommands.test.ts | 60 | 8 |
| useMountAutofocus.test.tsx | 58 | 3 |
| palette/paletteTestUtils.tsx | 56 | 0 |
| palette/commandScore.test.ts | 49 | 8 |
| statusbar/scopeTestUtils.ts | 45 | 0 |
| sessionStatus.test.ts | 45 | 5 |
| rail/liveSessionCycle.test.ts | 40 | 5 |
| singlePane.test.ts | 35 | 6 |
| sessionMenu/ForceStopDialog.test.tsx | 27 | 1 |
| palette/mode.test.ts | 27 | 3 |
| palette/blocked.test.ts | 25 | 3 |
| rail/sessionKind.test.ts | 22 | 3 |

## Findings

Every deletion below is planned, not proven. Each PR should seed the named mutation, show the survivor fails, and attach the `scripts/ops/test-inventory.sh` diff.

### Large drag

**1. Rail.test.tsx is one 6,279-line file with seven topics.** high, organization
`rail/Rail.test.tsx:423, 785, 833, 4358, 4966, 5063, 5810`. The "resource-backed Rail" block alone runs from 833 to 4357 and mixes folds, reveal, empty states, project mutations, header chrome and dialogs.
Plan: move the shared builders (:71-420) to `rail/railTestHarness.tsx`, then move whole tests into `Rail.sessionOrder`, `Rail.reveal`, `Rail.mutations`, `Rail.hostGrouping`, `Rail.archived` and `Rail.filter`. No assertion edits in the move PR. RailRow.test (split at :462 status, :1188-1820 context card, :2470 project row) and CommandPalette.test follow the same way. Net about +60. Do it after the deletions so less moves.

**2. Rail tests hand-write resource literals the file already has builders for.** medium, duplicate-helpers
`rail/Rail.test.tsx:225-330` defines `sectionResource`, `projectResource`, `locationResource`, `catalogResource`, `graphProjectResource`. `generation_id: "g1"` still appears 108 times and `kind: "location"` 30 times. Examples: :587-600 (a location literal beside the helper), :840-850 (archived catalog, pin catalog, pin section), :940-960 (test runs). `locationResource` cannot set tier rows or top-level refs and `catalogResource` only builds "projects". `activityRoot` (:3490-3527) and `projectRoot` (:3572-3608) are near copies, and `projectRows`/`pageRows` (:430-465) repeat the project shape.
Plan: give `locationResource` a session override, `catalogResource` a catalog argument, add one `pinSection(id, name, rows)`, and merge the two root builders into `graphProjectResource`. No new file. Net about -400.

**3. The palette mount is pasted 96 times.** medium, duplicate-helpers
A multi-line script count of `render(<NeedsYouProvider><CommandPalette /></NeedsYouProvider>)` finds 70 in CommandPalette.test, 16 in CommandPalette.edge and 10 in inSessionHistory; 79 are followed directly by `act(() => openPalette(...))`. `palette/paletteTestUtils.tsx:8` exports `renderPalette`, which only adds the client provider. All three files import it.
Plan: make `renderPalette(options?)` mount the provider and palette, with `extra` children for the Toast case, plus `openedPalette(query)`. Net about -430.

**4. Three byte-identical ThreadModel builders in the palette tests, nine across the frontend.** medium, duplicate-helpers, cross-cutting
`palette/commands.test.ts:79`, `palette/CommandPalette.edge.test.tsx:45`, `palette/CommandPalette.test.tsx:71` (diffed, identical). Six near copies outside the slice: `src/panes/sessionPanels/sessionPanelPane.test.tsx:41`, `src/panes/session/chrome/TasksPanel.test.tsx:20`, `NotesPanel.test.tsx:30`, `DetailsPanel.test.tsx:19`, `StatusRow.test.tsx:22`, `ModelSwitch.test.tsx:29`; the diffs are refs, names and model strings. `item`/`turn` and `focusSession` are also copied (CommandPalette.test:109-135, edge:83-90).
Plan: add `testThreadModel(overrides)` to `src/threadTestUtils.ts`, next to `testThread` and `ALL_CAPABILITIES`; move `item`, `turn`, `focusSession` to `paletteTestUtils`. Net about -260 over nine callers.

**5. The dockview double and pane descriptor are copied per file.** medium, duplicate-helpers
`FakeDockviewApi`: `workspace.test.ts:952`, `paneRestore.test.ts:59`, `seatMappingLifecycle.test.ts:76`. The last two are byte-identical; the first differs by one field name (`toJSONResult` against `serialized`). paneRestore's comment says "duplicated here". `restorePanels` is byte-identical at `paneRestore.test.ts:367` and `seatMappingLifecycle.test.ts:107`. `fixtureDescriptor` is in `workspace.test.ts:39`, `paneActions.test.ts:13`, `sessionCycle.test.ts:15`, `paneRegistry.test.ts:10`, and outside the slice in `attentionHistory.test.ts:18`, `focusedSession.test.ts:21`, `activitybar/TasksTab.test.tsx:38`.
Plan: one `workspaceTestUtils.ts` with `FakeDockviewApi`, `asDockviewApi`, `restorePanels`, `sessionPanel`, `fixtureDescriptor`. Net about -140.

### Duplicate tests

**6. Two layout-restore cases are pinned twice, and the restore fixtures are written out twice each.** medium, duplicate-tests
- `paneRestore.test.ts:419` and `seatMappingLifecycle.test.ts:410`: same cascade drilled one level deeper, same saved seat, same assertion.
- `paneRestore.test.ts:705` and `seatMappingLifecycle.test.ts:360`: two tab identities restore one layout and get different seats.
- `paneRestore.test.ts:141-205`, `:222-250`: the panels are written once as saved JSON and again as fake panels, though :298 and :367 already derive them.
- Nine tests repeat `installLocalStorage` plus try/finally around `setMutationClientIdentityForTests`.
Plan: keep the seat-lifecycle versions, delete the paneRestore copies, use `restorePanels`-style derivation throughout, and move the identity reset to `afterEach`. Mutations: make the saved-seat check compare the exact leaf ref; fall back to the pane id as the seat. Net about -150.

**7. Nine tests assert menu items that no longer exist.** medium, over-testing
`rail/Rail.test.tsx:3244, 3332`; `rail/RailRow.test.tsx:341, 2361, 2373, 2396, 2404, 2412, 2419`. Seven assert that "Tasks" or "Notes" is absent; `sessionMenu/SessionMenu.tsx` has no such item. The other two open a `sessionDetails` pane and check that "Overview" exists.
Survivors: the exact item lists at `rail/RailRow.test.tsx:2328` and `:2338`, and the check-mark test at `:2380`. The desktop/mobile split adds nothing because the menu reads no viewport for these items; confirm that at PR time. Mutation: add a "Tasks" item to SessionMenu; :2328 and :2338 must fail. For the retained-pane pair: make a `sessionDetails` pane mark Overview as open. If no survivor catches that, keep one of the pair and assert the exact name. Net about -130.

**8. "Delete project..." is offered eight times over an unconditional item.** medium, duplicate-tests
`rail/RailRow.test.tsx:3055, 3076, 3096, 3113, 3126, 3136, 3144, 3151`. `rail/RailRow.tsx:430` pushes the item for every project row and its comment at :382 says the Rail owns the refusal, which `rail/Rail.test.tsx:3794` pins.
Plan: keep :3055 (offered and dispatches) and one row whose sources name a remote owner (:3136), since hiding it there is the regression the split guards. Delete six. Mutation: withhold the item when `sources` includes a non-local host; :3136 must fail. Net about -75.

**9. Tests that are strict subsets of a neighbor.** medium, duplicate-tests

| Delete | Survivor | Why |
|---|---|---|
| rail/Rail.test.tsx:475 | :524 | same seed and order assertion; :524 adds "loadProject not called" |
| rail/Rail.test.tsx:876 | :905 | same fixture, both end on "1m"; add the "now" check to :905 |
| rail/Rail.test.tsx:1802, 1813 | :1821 | :1821 ends on the settled empty state; :1813 only checks the words "command line" are absent |
| rail/RailHost.test.tsx:207 | :183 | both seed a manifest count and read the badge; no legacy state is seeded in either |
| palette/commands.test.ts:188 | :332 | same focus and assertions; :332 adds the count |
| palette/commands.test.ts:859 | commands.edge.test.ts:18 | the edge test also checks that no fallback textarea appears |
| workspace.test.ts:367 | :348 | same reopen with `keepExistingFocus`; :348 also counts notifications |
| workspace.test.ts:463 | :425 | default placement, two panes against three |
| workspace.test.ts:1102 | :1077 | both use an id outside the union; its comment says so |
| rail/actions.test.ts:241 | :226 | same call, exact params checked in both |

Also `palette/commands.test.ts:403-415` and `commands.edge.test.ts:119-150` cover the same matcher and should be one table. Mutations: sort by created time in the local fallback; freeze the rail clock; read the badge from resources rather than the manifest; notify on an unchanged reopen; drop the unregistered-type skip. Net about -190.

**10. Desktop/mobile, favorite/archive and grouping pairs are cloned bodies.** medium, duplicate-tests
In `rail/Rail.test.tsx`: Overview action :3255/:3286/:3313; partial fan-out :3711/:3738; mid-session branch :4767/:4805; at-rest shape :4848/:4882; reveal :1055, 1097, 1129, 1176, 1212. In `rail/RailRow.test.tsx`: Archive, Delete and Pin omission loops :2264, 2293, 2313 (six cases that open the same menu; one two-row test can check the exact list); nine launch tests :2626-2838. In `workspace.test.ts`: :1077, 1127, 1151 differ only in the bad panel.
These pin different branches, so fold them into named `test.each` rows and keep every case. Net about -420.

**11. The .edge files are line-number coverage leftovers.** medium, organization
`palette/CommandPalette.edge.test.tsx:1-10`, `palette/commands.edge.test.ts:1-4` and `sessionMenu/SessionMenu.edge.test.tsx:1-5` open with uncovered-line lists ("onClose handlers for rename dialog (line 169)"). The tests are real behavior. The harness is copied: `SessionMenu.edge.test.tsx:29-58` repeats `SessionMenu.test.tsx:45-74`.
Plan: fold each into its sibling (for the palette, into the topical split), drop the headers, table the three Escape cases at `SessionMenu.edge.test.tsx:65-101`. Nine more `.edge` files exist outside this slice. Net about -170.

### Oracles

**12. Class names and DOM order used as oracles.** medium, weak-oracle
Matches for class access: RailRow.test 21, Rail.test 15, RailHost.test 14. Sites opened: `rail/RailHost.test.tsx:134-143, 159-165, 313-350` (button variants, `parentScrollBody`); `rail/Rail.test.tsx:834` (first child is a text node), `:984` (chevron order), `:1735, :1745` (style modules), `:3388` (drawer); `rail/RailRow.test.tsx:457, 2036, 2948, 3533, 3546, 3748, 3772`; `sessionMenu/SessionMenu.test.tsx:98, 116` (compareDocumentPosition, where an item list says the same).
Plan: delete pure styling checks; replace scroll ownership with a data attribute only if a browser test does not cover it; use exact item lists for menu order. Net about -160.

**13. Assertions on copy.** medium, weak-oracle, cross-cutting
`rail/Rail.test.tsx:2349, 3711-3755, 4082` match toast sentences by regex although `toastKinds()` is available and used nearby. `rail/RailRow.test.tsx:937` checks a wording table beside the structural table at :952. `rail/RailRow.test.tsx:3444, 3493` match "Restart required". `rail/activityRows.watches.test.ts:84-105` and `rail/RailRow.test.tsx:1821-1895` compare full strings such as "armed · every 10m · 3 deliveries".
`testing.md` bans this. For toasts, assert kind plus the host name, which is data. For watch strings the output is the function's only product, so assert that the data parts (duration, count, reason) appear and in what order, and flag the exception to Jesse if he wants exact strings kept. Net about -60.

**14. Titles that promise more than the test checks.** medium, weak-oracle
- `palette/CommandPalette.test.tsx:1882` says "with wraparound" but moves from row 0 to row 1. Every arrow press in the three palette files was listed; :894 covers ArrowUp from no highlight, and nothing moves down from the last row or up from the first. Production wraps at `palette/CommandPalette.tsx:878`.
- `palette/CommandPalette.test.tsx:2309` "does not throw" only checks a dialog; :2011 already mounts Toast. Delete.
- `rail/Rail.test.tsx:1638` says "without a transport read" and never checks for one.
Plan: press ArrowDown past the last row and ArrowUp from the first; assert `client.calls` is empty in the third. Mutation: clamp instead of modulo at :878. Net about -5.

### Speed and isolation

**15. The mobile-search journeys run on real timers and pack several tests into one.** medium, slow
`palette/CommandPalette.test.tsx:2320-3075`. The search debounce is 150 ms (`palette/CommandPalette.tsx:124`). The "remote search results" block at :1638 fakes that clock and explains how; the `openSearchPalette` tests do not, and each types and waits several times. :2320, :2415, :2532, :2675, :2711 and :2998 are 60 to 140 lines with numbered steps ("1.", "2.", "3.").
Plan: put them under the same fake-timer setup, moved to `palette/CommandPalette.mobileSearch.test.tsx`, and split each numbered step that starts from a fresh open into its own case. Keep steps together where the point is the transition. Net about +20. The file takes 7.6 s in CI; how much is debounce was not measured.

**16. Key rebindings are undone in the test body.** low, flaky-risk
`palette/CommandPalette.test.tsx:1268-1318`: three tests call `restoreDefaultBinding` as their last line, so one failed assertion leaves the shared registry rebound for later help tests. `:1247` overrides `navigator.platform` with no restore; jsdom's default already resolves to "Ctrl", so that one is harmless today. `:2012` and `:2135` replace `indexedDB` with no restore.
Plan: reset the registry in `afterEach`; use `vi.spyOn(navigator, "platform", "get")` as `src/widgets/sendicon/sendicon.test.tsx:28` does. Net about -8.

### Placement and shared kits

**17. Eleven pure adapter tests sit in the render suite.** low, organization
`rail/Rail.test.tsx:2013, 2072, 2233, 2355, 2385, 5086, 5098, 5109, 5117, 5546, 5588` call `adaptNavigationResources` and never render. Their home is `rail/railResources.test.ts`. :2233 (newest-created join) overlaps the comparator cases at `railResources.test.ts:180-214` but also covers the adapter's join, so keep it. Move whole; net 0.

**18. Shared-client functions are tested from the web shell.** low, organization
`rail/activityRows.watches.test.ts:7-15` imports `buildWatchRows`, `watchMeta`, `watchFacts`, `watchIsScheduled` and others from `@evener/appwire-client`. `palette/commands.edge.test.ts:90-181` tests `slashCommandInvocation` and `visibleCatalogCommands`, also from that package. The code is in `appwire-client/typescript/activityRows.ts`, `commandCatalog.ts` and `catalogCommands.ts`, and the native app shares the package.
Plan: move them beside the source, checking first against `slashCompletion.test.ts` and `sessionActivityPresentation.test.ts` there. The watch test takes two label helpers through `RailRow.tsx:226`; import them from the package. Net 0.

**19. About fifteen default session-summary builders.** medium, duplicate-helpers, cross-cutting
`rail/Rail.test.tsx:71`, `rail/RailRow.test.tsx:200`, `rail/railNodes.test.ts:38`, `rail/Rail.liveBands.test.tsx:48`, `rail/liveBands.test.ts:15`, `rail/PinSectionPicker.test.tsx:20`, `rail/railResources.test.ts:24`, `rail/railPending.test.ts:7`, `rail/railActivity.test.ts:10`, `sessionMenu/SessionMenu.edge.test.tsx:14`, `sessionMenu/SessionMenu.test.tsx:215`, `rail/needsYouCycle.test.ts:16`, `needsYouTestUtils.ts:9`, `statusbar/scopeTestUtils.ts:6`, `rail/Rail.backgroundDemand.test.tsx:29`. `@evener/appwire-client/testing/navigation` already exports `completeSession`. The settled ResourceState wrapper repeats too: `SessionMenu.test.tsx:21-44`, `PinSectionPicker.test.tsx:50-68`, `RailHost.test.tsx:186-202, 211-226`, `CommandPalette.test.tsx:234-265`, `needsYouTestUtils.ts:22-42`.
Plan: build on `completeSession`, keeping one-line local wrappers where defaults matter; add `settledResource(key, data)` to the same kit; have the palette file use `installNeedsYouPage`. Net about -220.

**20. Local stubs where a kit exists.** medium, missing-kit, cross-cutting
- `rail/Rail.test.tsx:191` redefines `deferred`, which 85 files import from the client testing kit; inline versions at :638, :3156, :5564.
- `RailBoundaryObserver` (`rail/Rail.test.tsx:5615`) is stubbed and torn down in try/finally six times; `activitybar/activityPagingTestUtils.ts` has a sibling class.
- `stubScrollIntoView` (:369) is re-inlined at :1056-1064 and :2651-2659.
- The mobile matchMedia stub is pasted three times in `rail/RailHost.test.tsx:314-321, 338-345, 450-457`, and `rail/Rail.test.tsx:6226` hand-rolls one, though `installMobileViewport` (`src/panes/session/testing/mobileViewport.ts:3`) and `installSwitchableViewport` (`appShellTestUtils.tsx:112`) exist. 34 frontend test and helper files assign or stub matchMedia.
Plan: adopt the kits, and give the observer one describe-level setup and teardown. Net about -130.

### Small

**21. routing.test.ts and useIsMobile.test.ts want tables.** low, over-testing
`routing.test.ts:22-55, 93-150` is about 25 one-line tests; the round trips at :151-178 repeat both directions; `:105` and `:136` both pin the transcript null. The host-carry tests at :293-375 are one table of (from, to, expected). `useIsMobile.test.ts:510-613` loops over eight named cases inside one test, so the first failure hides the rest; make it `test.each`. Net about -140, all cases kept.

**22. History labels and orphan comments.** low, docs
A pattern search finds 43 lines across 14 files with issue numbers, review rounds or kata ids. Examples: `rail/actions.test.ts:506` ("Round nine supersedes round eight's shape"), `routing.test.ts:359` ("L-2 (round 4)"), `rail/RailResizeHandle.test.tsx:245`, `rail/liveSessionCycle.test.ts:37`, `palette/commands.test.ts:279`. `rail/RailRow.test.tsx:3400-3437` keeps about 35 lines describing stylesheet tests that are gone; one focus test remains. Test names say "v2" while the mode is v3 at `rail/Rail.test.tsx:1802, 1839, 1902, 1957, 2453`, and `:1821` is a table of the single value "v3".
Plan: keep the invariant, drop the history. Net about -70.

**23. Dead setup and a compatibility prop.** low, dead-code
`rail/RailHost.test.tsx:36-49, 114-118` stubs `fetch` with a navigation body; no production file under `rail/` calls `fetch`. `resetNavigationStoreForTests()` is called twice in a row at `rail/Rail.test.tsx:408`, `palette/commands.test.ts:243`, `rail/RailHost.test.tsx:111`. `sessionMenu/SessionMenu.tsx:85-86` keeps `treeNode` as a "Compatibility input" that only `rail/RailRow.tsx:466` and one edge test pass; `session` does the same thing.
Plan: delete the stub (run RailHost once to confirm nothing fetches), the repeated resets, and the alias. Net about -35.

## Recommended sequence

1. Deletions with named survivors: findings 7, 8, 9, 6. One PR each for rail, workspace and palette, each with mutation evidence.
2. Oracle repairs: findings 14, 16, 12, 13. The wraparound test closes the one coverage gap found here.
3. Kits: finding 5, then 3 and 4, then 2, 19 and 20.
4. Table folds: findings 10 and 21.
5. Splits, whole-test moves only: findings 1, 11, 15, 17, 18.
6. Findings 22 and 23 ride along with whichever PR touches the file.

Estimated net: the findings sum to about 3,100 fewer lines, roughly 10 percent of the slice. Findings 2, 3, 4, 19 and 20 touch some of the same fixtures, so the real total will be somewhat lower.

No product defect was found. Nothing here argues against a settled ruling.

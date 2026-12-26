# web-shell-1: shell, mobile stack, dock host and activity sidebar tests

Paths are relative to `cmd/evener-hub/frontend/src/shell/` unless they start with `src/` (`cmd/evener-hub/frontend/src/`).
Net line counts are estimates. No suite was run and no mutation was tried; every removal below needs its mutation proof at PR time.
`dev test-redundancy` covers Go only, so each web removal needs a hand-seeded mutation plus a `scripts/ops/test-inventory.sh` diff.

## What was read

- **In full:** `mobile/StackHost.test.tsx` (except a few import lines), `AppShell.routing.test.tsx`, `DockHost.test.tsx`, `needsYouActions.test.ts`, `AppShell.liveNavigation.test.tsx`, `AppShell.clientLifecycle.test.tsx`, `AppShell.shortcuts.test.tsx`, `keybindingsMigration.test.tsx`, `liveSessionController.test.ts`, `PaneTab.test.tsx`, `chrome/webNotBuilt.test.ts`, `chrome/ToastRegion.test.tsx`, `NotFound.test.tsx`, `appShellTestUtils.tsx`, `activitybar/activitySidebarTestUtils.tsx`, `activitybar/activityPagingTestUtils.ts`.
- **In part:** `AppShell.attentionNavigation.test.tsx` (820-2575 closely, 1-820 by names and steps), `ConnectionBanner.test.tsx` (1-330), `AppShell.mobile.test.tsx` (135-425), `AppShell.claimHandoff.test.tsx` (1-140), `AppShell.activityDrill.test.tsx` (268-420), `activitybar/activityApi.test.tsx` (1-420), `activitybar/activityRows.test.tsx` (1-240), `activitybar/activitySidebarStore.test.ts` (480-676), `cheatsheet/*` and `holdhints/HoldHints.test.tsx` (setup only), `mobile/EdgeGutterRail.test.tsx` (40-135).
- **Test names or targeted grep only:** `activitybar/ActivitySidebar`, `AboutTab`, `TasksTab`, `JobsWatchesTabs`, `ActivityScrollRetention`, `mobile/MobilePanel`, `mobile/IPhoneSessionHeader`, `DockRegion`, `AppShell`, `AppShell.openAtUnread`.
- **Not reviewed beyond line and test counts, or a helper excerpt:** `DockHost.slotGeometry.regression`, `ActivityViewRetention`, `ActivityPageBoundary`, `LinksTab`, `attentionHistory`, `focusedSession`, `iPhoneHost`, `iPhoneGlass`, `TreeDrawer`, `stackTransition`, `dockHostChunk`, `installPrompt`, `gitLocation`, `clientContext`, `insecureContextStartup`, `PopoutHeaderAction`, `chromeStore` (18-30 opened).

Outside the slice, opened to check survivors: `liveSessionController.ts`, `useBrowserConnection.ts` and its test, `needsYouTestUtils.ts`, `src/testConsoleGuard.ts`, `src/panes/session/testing/mobileViewport.ts`, and parts of `AppShell.tsx`.

## Inventory

55 files, 34,383 lines. Tests are `test(`/`it(` call sites, so a `test.each` counts once and a few names built in loops are missed.

| File | Lines | Tests |
|---|---|---|
| mobile/StackHost.test.tsx | 4390 | 106 |
| AppShell.routing.test.tsx | 3217 | 88 |
| DockHost.test.tsx | 2983 | 73 |
| AppShell.attentionNavigation.test.tsx | 2575 | 34 |
| needsYouActions.test.ts | 2146 | 39 |
| activitybar/ActivitySidebar.test.tsx | 1591 | 32 |
| activitybar/activityApi.test.tsx | 1384 | 24 |
| AppShell.liveNavigation.test.tsx | 1195 | 18 |
| AppShell.mobile.test.tsx | 1070 | 23 |
| AppShell.clientLifecycle.test.tsx | 1035 | 15 |
| AppShell.claimHandoff.test.tsx | 771 | 17 |
| activitybar/ActivityScrollRetention.test.tsx | 753 | 16 |
| AppShell.activityDrill.test.tsx | 748 | 3 |
| AppShell.shortcuts.test.tsx | 691 | 27 |
| activitybar/activitySidebarStore.test.ts | 676 | 33 |
| activitybar/AboutTab.test.tsx | 673 | 20 |
| attentionHistory.test.ts | 581 | 17 |
| activitybar/activityRows.test.tsx | 521 | 36 |
| appShellTestUtils.tsx | 502 | kit |
| ConnectionBanner.test.tsx | 484 | 24 |
| DockHost.slotGeometry.regression.test.tsx | 484 | 12 |
| activitybar/TasksTab.test.tsx | 475 | 11 |
| keybindingsMigration.test.tsx | 452 | 12 |
| AppShell.test.tsx | 427 | 2 |
| holdhints/HoldHints.test.tsx | 392 | 12 |
| cheatsheet/CheatsheetOverlay.test.tsx | 381 | 14 |
| activitybar/JobsWatchesTabs.test.tsx | 374 | 7 |
| the other 28 files | under 300 each | |

Four files exceed the 2,500-line guide in `docs/developing-evener/testing.md`: 13,165 lines together.

The behavior tests are strong: real stores, real dockview, a fake only at the AppWire transport. The bulk is setup. The same state machine is also tested at controller level and again through the whole shell.

## Findings

### web-shell-1-1 (high) Cancellation matrices run at both controller and full-shell level: live navigation

`liveSessionController.test.ts` (261 lines) exercises the demand state machine with no DOM. `AppShell.liveNavigation.test.tsx` (1,195 lines) repeats it through a full shell. Its own header (105-111) says it pins wiring only.

| Shell test | Controller survivor in liveSessionController.test.ts |
|---|---|
| 306 newer press supersedes | "a direct step in the other direction supersedes the demand" |
| 528 rapid presses | "a repeated press while the load is fresh waits on the same load" |
| 471, 584 previous to the tail | "walks every remaining page to the tail", "an unloaded section demands its first page" |
| 729 generation change | "goes inert when the client reconnected mid-flight" |
| 1058 leave and return | "goes inert when the route changed mid-flight" |
| 1132 stale owner adoption | "a press against a stale owner adopts the load" |
| 666 opposite press on an unloaded page | none: add a 10-line controller case first |

Keep in the shell the tests that pin what `AppShell.tsx:668-697` wires: 117 (demand), 183 (retry against the background owner), 373 and 413 (`canDemandUnloaded`), 624 and 1004 (`completionBlocked`), 770 and 839 (focus), 875 (see finding 2), and one of 729/1058 in a two-row table for `generation` and `routeEpoch`. 950 folds into 624.
Net about -400.

Mutations: drop `deps.routeEpoch() !== owner.routeEpoch`; drop the `intent` bump; key `demanded` by offset alone. Each must fail a controller case. In AppShell, make `routeEpoch` return a constant: the kept shell row must fail.

### web-shell-1-2 (high) Weak oracle: "a live demand can be re-issued" passes without the re-issue

`AppShell.liveNavigation.test.tsx:875-940`. The comment at 924 says to wait for the invalidation's own refresh to settle, but the two waits cannot do it: `toBeGreaterThan(0)` (926) is already true, and `toBeGreaterThanOrEqual(beforeDemandPress)` (927) is true by definition. The final `toBe(beforeDemandPress + 1)` (932) is satisfied by the invalidation's own page-two read. A stale dedupe key that swallows the second press therefore need not fail the count.
Related: 1036-1051 appends an `<input>`, focuses it and never removes it, and its last wait (1049) is already true.

Fix: count the chord's demands at `loadSection`, as 183-304 already does, and assert the press added one. Remove the input with `onTestFinished`.
Mutation: remove `demanded.delete(key)` in `liveSessionController.ts`.

### web-shell-1-3 (high) needsYouActions.test.ts re-scripts the navigation client 29 times

29 inline `params.resource === "manifest"` handlers. 11 tests hand-build a held page (`let releasePage!`: 683, 885, 932, 987, 1036, 1102, 1621, 1680, 1925, 1983, 2049) although `heldNeedsYouPage()` (44-67) does that and six tests use it. The "wait for the first section" predicate is pasted 8 times. Seven sites sleep on `setTimeout(resolve, 0)` (130, 185, 225, 1775, 2096, 2139, 2143) where `whenNavigation` or the kit's `nextMacrotask` states the condition.

Fix: a local `needsYouClient(pages)` scripted by offset, `heldNeedsYouPage(ref?)`, and `whenSectionSettled()`. Then fold:
- 930 into the `test.each` at 1229: its push, replace and same-path-back legs are rows there.
- 883, 1034, 1619 and 1678 into one "held Next is cancelled by" table.
- 985 into the table at 1275 as an append-and-remove row, which keeps the childList observer path.

Net about -650. Mutations: drop each identity check the controller makes in turn (focus epoch, route history, generation, cascade binding, thread instance); each must fail its row.

### web-shell-1-4 (medium) AppShell.attentionNavigation repeats controller cases and itself

- 1435 (A to X to A once) is the first pass of 1584, which loops the same steps twice. Survivor 1584.
- 1028 (next page after the last row) is the keyboard leg of 1971-2117, with the same 50-row fixture and assertions. Survivor "the palette next-needs-you command is Mod+J from the same state".
- 1161, 1181 and 1213 repeat needsYouActions 681, 155 and 732. 971 keeps Mod+J demand wiring.
- 1089 repeats needsYouActions 883. 1106 keeps the shell-level cancellation.

Net about -230.

### web-shell-1-5 (medium) A 215-line owner tracker counts controller internals

`trackNeedsYouOwners` and its expectations (1652-1891) spy on three store `subscribe` methods, `observeRouteHistory`, `window.addEventListener`, `MutationObserver` and every controller method. `needsYouActions.test.ts:1539-1614` already proves the controller registers and releases each of those exactly once.
The shell only needs: one live owner, the same owner across rerender and host swap, disposed on unmount.
Fix: shrink the record to `{controller, disposeCalls, nextCalls, selectRefs}` and drop the per-resource counters. Net about -150.
Risk: StrictMode's discarded controller (2173-2229) is checked for registering nothing. Keep that with one controller-level test: creating a controller without subscribing registers no observer.

### web-shell-1-6 (high) 255 lines of dead helpers in AppShell.clientLifecycle

Lines 467-729 except `combineErrors` have no live caller. The five roots carry an underscore, which silences the unused check: `_threadsHistory` 515, `_runHeldCleanupSafely` 650, `heldReleaseFailureFixture` 671 (used only as a type at 693), `_heldReleaseFailureCleanup` 692, `_expectHealthyBackgroundUsable` 711. Below them, `versionedClient`, `currentVersionedThreadRead`, `deferredSignal`, `instrumentBackgroundLifetime`, `armReleaseWriteHold` and `runHeldCleanup` are reached only from those roots.
Commit 790788efa7 (#8163) deleted the tests that used them and renamed the leftovers.
Fix: delete them and the imports they strand. Net about -260. No behavior at risk.

### web-shell-1-7 (high) Coverage gap: nothing proves a replaced client's background owner is retired

#8163 also deleted "a client replacement holds the predecessor's real release cleanup and keeps a useful successor". What remains:
- `AppShell.clientLifecycle.test.tsx:868` is named "...and the old demand is retired", but its first client is `closed`, never owns anything (874-875), and it asserts only that the stale client has no unsubscribes.
- `useBrowserConnection.test.tsx:35` replaces the client but passes no `startBackground`.
- The disposal tests at `useBrowserConnection.test.tsx:16` and 56 cover unmount only.

`useBrowserConnection.ts` disposes the owner in the effect cleanup keyed on `client`. No test read here would fail if that ran only on unmount.
Fix: give the hook's replacement test a `startBackground` spy; expect one disposal of the first owner and one live second owner. Rename 868. Net about +12.
Mutation: move `background?.dispose()` into an unmount-only effect.

### web-shell-1-8 (medium) Owner-lifetime tests overlap, with hand-rolled error plumbing

`AppShell.clientLifecycle.test.tsx` 809 is 825 seen through the wire: same render, rerender and unmount. 825, 883 and 915 each wrap the body in the same catch/finally/`combineErrors` block of about 15 lines, which `onTestFinished` replaces.
Fold 809's unsubscribe assertion into 825. Net about -70.

### web-shell-1-9 (high) Eight AppShell suites paste the same 62-line lifecycle

`beforeAll`, `beforeEach` and `afterEach`, comments included, are near-identical in clientLifecycle (74-137), liveNavigation (40-103), shortcuts (41-105), attentionNavigation, mobile, routing, activityDrill and AppShell.test. Each warms four routes. liveNavigation and clientLifecycle never open `/new` or `/settings`, so they pay for two unused full-shell renders plus the Settings and Spawn imports.
Fix: `installAppShellSuite({ routes: ["/", "/s"] })` in `appShellTestUtils.tsx`, registering the three hooks. Net about -380.
Risk: hook order. Files with extra resets keep their own hooks after the call.

### web-shell-1-10 (medium) keybindingsMigration.test.tsx is a second copy of AppShell.shortcuts

It re-declares `navigationRead` 49, `navClient` 74, `installLocationForRoute` 87 and `installNeedsYouRows` 130, all exported by `appShellTestUtils.tsx`. Its header (12-15) says no shared module exists, which is now false. The copies have drifted: `navClient` answers protocol `evener-appwire-v3` and its `navigationRead` throws for the manifest.
- 286 (Mod+J from an input) duplicates `AppShell.shortcuts.test.tsx:325`.
- 368 (Mod+I and Mod+J under a modal) is a superset of shortcuts 195: keep 368, delete 195.
- The rest is real chord policy and moves whole into the shortcuts file, whose name describes it.

Net about -270. Mutation: set Mod+J's editable policy to suppressed; shortcuts 325 must fail.

### web-shell-1-11 (medium) StackHost Back tests are nested subsets

`mobile/StackHost.test.tsx`:
- 1651 (walks multiple levels, one pane per tap, ending on welcome with no Back) covers 1406, 1443, 1634 and 1676, and its last line covers 1400.
- 1256 covers 1265 once the visibility attribute is added to it.
- 897 is the `nested=false` row of 1751 plus one "no Sessions button" assertion.
- 1246 asserts only that a "Pop out" button is absent.

Net about -110. Mutations: push the left pane on Back (ping-pong), and return welcome after one pop. Both must fail 1651.

### web-shell-1-12 (medium) StackHost scroll, notes and iPhone setup is pasted

- The three-line scroll dispatch appears 40 times. Local `scroll` closures are defined at 771, 3427, 3596, 3676 and 4316.
- `registerScrollablePaneForTests` + `render(routeDeferred)` + `openPane` + `defineProperty` setup repeats at 2860, 2910, 2975, 3663, 3988, 4074 and 4289.
- 3399-3431 and 3563-3600 are the same notes setup.
- Native iPhone stubs are hand-written at 476, 730 and 821 beside `installNativeEdgeHost` (3224-3264).

Fix: `mountScrollPane()` returning `{bar, scroller, scrollTo}`, `mountMobileNotes()`, and options on `installNativeEdgeHost` for user agent and queries. Net about -300. Do it as the first step of the split in finding 14.

### web-shell-1-13 (medium) Leftovers in StackHost: a one-row table, dead branches, orphan comments

- 2326-2365: `test.each(["session origin"])` still branches on "missing farther ancestor" and "mixed cycle", which its comment says were retired.
- 2135-2141 tests `resetChromeStoreForTests`, a test-only reset. `chromeStore.test.ts:22-27` does too.
- 2285-2296 describes a CSS-source test that is gone.
- Task-report and history comments: StackHost 1911-1913 and 1995-2002, DockHost 2911-2928, liveNavigation 817-825 (which reasons aloud, "Hmm - the URL changes to A").

Net about -70.

### web-shell-1-14 (medium) Four files over the size guide mix unrelated topics

- StackHost (4390): Back stack, URL sync, slide motion, tablet board, floating bar and notes, activity drawer, native iPhone host.
- AppShell.routing (3217): session routes, settings routes, saved-layout precedence, gone-session repair.
- DockHost (2983): two-slot layout, titles, cascade inspectors, layout persistence, phone reconstruction.
- AppShell.attentionNavigation (2575): history restore, Mod+J demand, owner lifetime.

StackHost also puts tests (67-217) before the fixtures and hooks they depend on.
Do this after findings 3-5, 9 and 11-13 so moves carry less. Suggested files: `StackHost.{back,urlSync,motion,board,scrollBar,iPhone}.test.tsx` with `stackHostTestHarness.tsx`; `DockHost.{layout,titles,cascade,persistence}.test.tsx` with `dockHostTestHarness.tsx`. Move tests whole and prove it with the inventory diff. attentionNavigation falls below the guide from deletions alone.

### web-shell-1-15 (medium) DockHost: covered basics, repeated reload and phone-first setup

- 813 repeats the second half of 758: close the only main pane, welcome returns.
- 214 (renders an opened pane) is a precondition of nearly every later test.
- 390 (second pane opens right) is covered by 726, which counts one then two groups with main still present.
- 1043 (focusPane activates the tab) is covered by 2966.
- 2528, 2533 and 2539 are one three-row table.
- The reload sequence (unmount, reset, `setItem(LAYOUT_KEY)`, remount) is hand-written at 1624, 1678, 1838, 1895, 1928, 1965, 1999 and 2131.
- 2317 and 2387 share about 35 lines building the same phone document workspace.

Fix: `reloadWith(saved)` on the inspector fixture, `onTestFinished` in place of ten try/finally blocks, one `openPhoneDocuments()`. Net about -190.
Mutations: skip the welcome relaunch in `closePane` (758); open the second pane in main (726); make `focusPane` ignore tabs (2966).

### web-shell-1-16 (medium) Routing: one strict subset, one duplicated flow, three table candidates

- `AppShell.routing.test.tsx:2851-2878` has the same client and steps as 2797-2849 with fewer assertions. Its name says "remains closed" while it asserts the pane opens in main. Delete; survivor 2797.
- 977 repeats 944's NotFound to Go home flow to spy for a React warning. Its comment says a warning is invisible without the spy, but `src/testSetup.ts:37` installs a guard that fails any test on unexpected console output. The spy also drops every other error it catches. Delete 977 and keep the reason as a short comment on 944.
- 1568, 1588 and 1608 are one table: focused panel, route, expected main.
- 1491/1505 and 2246/2265 are two-row tables.

Net about -130. Mutations: subscribe AppShell to `workspaceStore` through `useSyncExternalStore`, then run 944 alone and in the full file, since React may report that warning once per component; drop the late-location reconciliation (2797).

### web-shell-1-17 (medium) Needs-you and location resources are hand-built although a kit exists

`needsYouTestUtils.ts` exports `needsYouRow` and `installNeedsYouPage`. Separate builders remain in `keybindingsMigration.test.tsx:130`, `mobile/TreeDrawer.test.tsx:24`, `appShellTestUtils.tsx:356`, `src/panes/zoom/Zoom.test.tsx:210` and `src/panes/session/Session.needsYou.test.tsx:51`. `whenNavigation` is copied in `needsYouActions.test.ts:26` and `src/panes/session/NextNeedsYou.test.tsx:73`.
The "gone" location tombstone is written out at routing 568, 612 and 2004 and at `AppShell.attentionNavigation.test.tsx:2543`. A full location literal is spelled at routing 654, 694, 3089 and 3167.
Fix: adopt the kit, move `whenNavigation` into it, and add `installGoneLocation(ref)` beside `installFailedLocation`. Net about -170.

### web-shell-1-18 (medium) matchMedia stubs: one shared helper, 25 files with their own

`src/panes/session/testing/mobileViewport.ts` exports `installMobileViewport(queries)`. A grep for `matchMedia` stubs finds 25 other files under `src/`. StackHost alone has 16 stub lines, although it already uses the shared helper in places. In this slice, `appShellTestUtils.tsx:81,100,112`, `holdhints/HoldHints.test.tsx:42`, `cheatsheet/CheatsheetOverlay.test.tsx:43`, `AppShell.shortcuts.test.tsx:389` and `DockHost.test.tsx:2483` define their own; two say "verbatim" copy in a comment.
Fix: move the helper to `src/viewportTestUtils.ts`, make it live (`setMatches`), and adopt it. Files that test the media-query hook itself (`useIsMobile.test.ts`) keep their own. Net about -180 across the web suite, about -110 here.

### web-shell-1-19 (low) Keybinding store helpers copied across five files

`resetRegistryToDefaults` is identical in `cheatsheet/cheatsheetController.test.ts:16`, `cheatsheet/CheatsheetOverlay.test.tsx:55`, `holdhints/HoldHints.test.tsx:54`, `src/stores/keybindings.test.ts:24` and `src/panes/settings/sections/keybindings.test.tsx:32`. `overridesPayload` and `wireClient` are in four of them, with the same reset blocks.
Fix: `src/stores/keybindingsTestUtils.ts`. Net about -70.

### web-shell-1-20 (low) `fixtureDescriptor` copied seven times, thread fixtures twice

`fixtureDescriptor` has the same body in `attentionHistory:18`, `paneActions:13`, `paneRegistry:10`, `workspace:39`, `focusedSession:21`, `sessionCycle:15` and `activitybar/TasksTab:38`.
`fixtureThread` and `NO_CAPABILITIES` are spelled out in `DockHost.test.tsx:1066,1093` and `PaneTab.test.tsx:13,29`. Five more test files define `NO_CAPABILITIES`, and `src/panes/spawn/spawnTestUtils.tsx:377` exports it.
Fix: `paneRegistryTestUtils.ts` and one `threadModelTestUtils.ts`. Net about -130.

### web-shell-1-21 (medium) Copy used as oracle or landmark

`docs/developing-evener/testing.md` forbids asserting on phrasing, including through imported constants.
- `chrome/webNotBuilt.test.ts:53-57` asserts the exact `NOT_BUILT_MESSAGE`. Delete: 14 covers the behavior.
- `ConnectionBanner.test.tsx:93-96, 141-146, 169, 209` match message text, one through the imported `SIGN_IN_PROMPT_MESSAGE`. The closed banner sets `data-reason` (`ConnectionBanner.tsx:253`), which 193, 206 and 221 already read.
- "loading transcript", "No session open" or "Page not found" appears on 141 lines in 13 files as a landmark. `emptyStateReasons()` exists for the empty states. One copy edit would break most of the shell suite.

Fix: `findShellLandmark("welcome" | "session" | "not-found")` in appShellTestUtils, reading testids and reasons. Net about -20.

### web-shell-1-22 (low) Class-name, inline-style and DOM-order assertions

`docs/developing-evener/web-testing.md` rules these out in jsdom.
- StackHost: 3159-3161 (two rail classes absent), 3209 (`not.toMatch(/inside/)`), 3761 and 3766 (style contains `-100%`), 10 `compareDocumentPosition` checks.
- `activitybar/activityRows.test.tsx:42-139`: `className` contains "alive", "working", "attention" or "danger", beside `data-state` and `data-shape` assertions that already carry the state.
- `activitybar/ActivitySidebar.test.tsx:395-410`: focusBody, quiet, secondary and squareMd classes.

Drop the class checks where a data attribute already proves the state. Where layout is the point, name the browser guard that covers it before removing. Keep DOM order where it is the tab order. Net about -40.

### web-shell-1-23 (low) Small tables

- `PaneTab.test.tsx:87-129`: seven dot tests become one table of thread status and expected dot.
- `activitybar/activityRows.test.tsx:36-117`: four "stays fresh and working" tests become a table of activity age and clock advance. 101 and 154 render the same failed delegate; merge them.
- `mobile/StackHost.test.tsx:463` is contained in 468.

Net about -90.

## Checked and left alone

- StackHost 1995-2028 pins a disclosed limitation of two consecutive browser Backs. It is deliberate.
- The DockHost cascade restore tests (1572-2164) cover saved-layout migrations. They stay; only their setup shrinks.
- `useBrowserConnection`, `backgroundTranscripts` and `liveSessionController` tests are the right level and are the survivors above.
- No product defect was found.

## Recommended sequence

1. Delete the dead helpers and close the client-replacement gap (6, 7, 8).
2. Fix the re-issued live demand oracle (2), then cut the live-navigation matrix (1).
3. Collapse needsYouActions (3), then attentionNavigation (4, 5).
4. Add the shared AppShell suite hooks (9) and fold keybindingsMigration into shortcuts (10).
5. Adopt the viewport, needs-you, keybinding and pane fixtures (17-20).
6. Trim StackHost, routing and DockHost (11, 12, 13, 15, 16), then split them (14).
7. Sweep copy, class-name and table items (21-23) file by file while the files are open.

Estimated net: about -3,800 lines of 34,383, before counting files outside the slice.

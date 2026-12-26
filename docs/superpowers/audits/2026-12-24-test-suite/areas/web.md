# Area report: web (`cmd/evener-hub/frontend`)

Read at e07fce9ff7 (2026-12-24). Read-only: no suite, build or mutation was run. Line changes are estimates; timings come from 14 distinct CI Vitest reports already on disk.

Finding ids are shortened. Example: `T1-4` is `web-transcript-pane-1-4`.

| Prefix | Slice | Prefix | Slice |
| --- | --- | --- | --- |
| T1, T2 | web-transcript-pane-1, -2 | S1, S2 | web-stores-1, -2 |
| C1, C2 | web-session-rest-composer-1, -2 | H1, H2 | web-shell-1, -2 |
| P1, P2 | web-settings-spawn-panes-1, -2 | W | web-widgets-dev-e2e-rest |

Paths are relative to `cmd/evener-hub/frontend/src` unless they start with `appwire-client/`, `mobile-native/`, `scripts/` or `e2e/`. `pkg/` means `appwire-client/typescript/`.

## Health

**The tests are good at catching bugs and expensive to maintain.** They drive real stores, components and fake-indexeddb, with the fake at the AppWire client. `vi.mock` is rare and no skipped tests were found. No product defect was found.

| Measure | Value |
| --- | --- |
| Vitest files / lines (excluding `e2e/`) | 722 / 377,655 |
| Files over the 2,500-line guide | 25, holding 95,292 lines (25%) |
| CI test time, summed over files, median of 14 reports | 597 s (range 497 to 741), 883 files including the shared package |
| `web` budget in `testing-budget.json` | 547.26 s, so the median is already 1.09x and the gate warns at 1.1x (limits scale with run speed) |
| Slowest files (median) | ProviderConnection 28.1 s, hubEndpointConfig 25.2 s, outlineCache 12.4 s, AppShell.routing 12.4 s |
| Findings | 239 kept, 2 refuted (P1-14, W-17) |
| Net lines | **about -29,400** after dedup (-31,071 as reported), 7.8% of the area |

What is wrong:

1. Setup is pasted, often next to a kit that already exports it. This is almost half of the removable lines.
2. Scenarios are proved twice: at controller level and again through the shell, or in the shared package and again in the web store.
3. A small group of tests cannot fail for the reason they give. Few lines, but the most important to fix.
4. About 37 s of summed test time sits in 12 tests that wait out real clocks, test a probe, or lex an oversized input.
5. The one `web` coverage number includes test helpers in its denominator and mixes the app with the shared package.

## High-severity items (code opened for this report)

- **`widgets/menu/menu.test.tsx`, 7,315 lines (W-1).** Confirmed. The first 13 tests sit above the import block at line 908, with no `describe` and no `afterEach`. Each geometry test defines its own window size, `getBoundingClientRect` mock and observer class, then restores them in `finally` (403-480, 645-720). The scenarios differ and must all stay. The verifier worried that `onTestFinished` would restore stubs after the global unmount. It does not: Vitest runs those hooks last-in first-out (`callTestHooks(..., "stack")` in the installed `@vitest/runner`), and `testSetup.ts:153` registers the unmount first.
- **`dev/hubEndpointConfig.test.ts` (W-2).** Confirmed. Five of its results (the stalled config loader, silent WS backend, stalled shutdown, and outer probe at 0 and 3,500 ms) exercise only `hubEndpointConfigProbe.mjs`. They take 22.3 s of the file's 25.2 s. Keep the default-origin, refused-value, retired-setting and real-proxy tests. Keep the `empty` row: `vite.config.ts` uses `??`, and only that row catches a change to `||`.
- **`stores/threads.outlineCache.test.ts`, 7,290 lines (S2-1).** Confirmed. The first `describe` runs 567 to 3400, over the guide by itself, and mounts the transcript reader (`mountPagingReader`, 1139). The last is named "outline review regressions" (5541). `REF`, `THREAD_ID` and `port` are reassigned in `beforeEach` (542), so the fixtures file must own them.
- **`panes/session/transcript/flow/useTranscriptScroll.test.ts`, 6,556 lines (T1-1).** Confirmed. 23 top-level `describe` blocks, and 117 `renderHook` blocks take 1,257 lines. Most repeat the same five options (3751-3770).

## Findings by root cause

The lines column is after dedup. The appendix lists every finding with its counted net and its step.

| Root cause | Lines | Findings |
| --- | ---: | ---: |
| 1. Setup copied instead of shared | -14,085 | 72 |
| 2. The same scenario tested twice in the app | -4,785 | 38 |
| 3. Tables written longhand | -4,317 | 32 |
| 4. Web store tests repeat, or stand in for, package tests | -1,961 | 11 |
| 5. Dead code and tests of test code | -1,724 | 10 |
| 6. Copy, CSS and DOM shape as oracles | -1,340 | 18 |
| 7. Oversized, `.edge` and history-labelled files | -525 | 24 |
| 8. Assertions that cannot fail, and coverage gaps | -384 | 18 |
| 9. Real sleeps and clock dependence | -280 | 16 |

### 1. Setup copied instead of shared

- **ThreadModel literal.** 25 test files carry the same 33 to 38 line object. T1-4 found all 25; C1-4 (12) and H2-4 (9) are subsets. Counted once.
- **Suite hooks.** Seven Session files share one hash and seven Composer files share another (C1-6, C2-8). Eight AppShell files paste a 62-line block (H1-9).
- **Threads-store hooks.** Eight store files paste a 33-line `beforeEach`/`afterEach`. I hashed them: five are identical, two share a second form, and `stopCancellation` differs only in the connection reset. S1-9 and S2-4 are the same work, counted once at -320.
- **Staging inside one topic.** Menu geometry, scroll-hook mounts, transcript geometry, palette mounts, Spawn submit steps, ProviderConnection's held check, the wedged-storage ladder.
- **Image decode stubs.** C2-16 and P2-3 describe the same copies in Composer and Spawn. Counted once at -150.

### 2. The same scenario tested twice

- Live navigation and needs-you behavior are proved in `liveSessionController.test.ts` and `needsYouActions.test.ts`, then again through a full AppShell (H1-1, H1-4).
- `keybindingsMigration.test.tsx` is a drifted copy of `AppShell.shortcuts.test.tsx` (H1-10).
- `usePluginPreview` and `useSpawnSlashCatalog` both retest `useScopedHostRead` (P2-4).
- StackHost Back tests are nested subsets of the test at 1651 (H1-11).

### 4. The package boundary

Two opposite problems:

- **Retested in web:** extensions, hubUpdate, connection, transcriptDisplay, navigation, tool summaries (S1-3, S1-4, S1-14, S2-11, W-5, T2-11, T2-13).
- **Tested only from the apps:** keybindings store behavior moves to the package (S1-6). The mutation dispatcher and outbox stay put, because their tests need the web IndexedDB adapter (S1-2). A pointer comment is enough.

Rule: a rule in `pkg/` is pinned by a test in `pkg/`. The web file keeps only the wiring: which client, which host, reconnect, DOM effects.

### 8. Assertions that cannot fail, and real gaps

| Finding | Problem |
| --- | --- |
| S1-1 | Dispatcher tests assert only `state === "submitting"`, which is also the pre-send state |
| C2-1 | Four checks read the v1 draft key, which typing already clears |
| H1-2 | "A live demand can be re-issued" passes without the re-issue |
| T2-14 | Tools-barrel test passes for an unregistered tool |
| T1-10 | The "contiguous group" test passes with two split groups |
| P1-11 | `expect` inside a FakeClient handler becomes a rejected request, not a failure |
| H1-7 | Gap: nothing proves a replaced client's background owner is retired |
| H2-14 | Gap: palette list wraparound is never tested |
| T1-25 | Gap: a rejected `loadOlder` has no discriminating test |

## Conflicts reconciled

| Conflict | Resolution |
| --- | --- |
| `flushUntil`: T2-6 keeps a local copy, S2-5 wants one shared helper | Both are right. The helpers drain different queues, and the macrotask form hangs under fake timers. Name them by queue: `flushMicrotasksUntil`, `flushMacrotasksUntil`. Make both throw on expiry, after converting the `() => false` callers. |
| `installMobileViewport`: H1-18 points to `appShellTestUtils`, H2-20 to `panes/session/testing` | The caller decides. HoldHints already imports AppShell, so the shell kit suits it. RailHost does not, so it uses `panes/session/testing/mobileViewport.ts`. |
| `testThread`: use the shared builder, or `wireThread` | `wireThread` for the local copies (C2-15, T2-18). The shared `testThread` merges `evener` over an authoritative base and would silently change state. |
| CSS class checks: delete, or keep | Delete pure styling checks. Keep a class check that is the only sign of a real state until an attribute exists. |
| Survivors deleted by another finding | Each step re-checks that its named survivor still exists on `main`. |

## Target organization and shared kit

**Layout.** Tests stay beside their source. One topic per file, under about 2,500 lines, no `.edge` files. Pure functions are tested in their own file, not in a render suite.

**Kit.** Extend what exists. New files only where marked.

| Home | Add |
| --- | --- |
| `threadTestUtils.ts` | `testThreadModel(ref, overrides)`, `NO_CAPABILITIES` |
| `panes/session/sessionTestUtils.tsx` | `installSessionSuite()`, `renderSession(fake, ref)` |
| `panes/session/composer/composerTestUtils.tsx` | `installComposerSuite()`, `acceptTurnStart(fake)` |
| `panes/session/testing/imageEncoding.ts` | one restorable decode stub for Composer and Spawn |
| `stores/threadsSessionActionsTestUtils.ts` | `installThreadsStoreLifecycle()` |
| `stores/testing/stalledIndexedDB.ts` | `withWedgedStorage`, `expectNoDurableRow`, `holdStoreReads` |
| `shell/appShellTestUtils.tsx` | `installAppShellSuite({ routes })` |
| `shell/palette/paletteTestUtils.tsx` | `renderPalette` mounts the palette; `openedPalette(query)` |
| `panes/spawn/spawnTestUtils.tsx` | `REMOTE_SOURCES`, `resolvesTo`, `waitForStartReady`, `submitAndReadStart` |
| `panes/session/transcript/transcriptReaderTestUtils.tsx` | `mountReadingBody` |
| `stores/keybindingsTestUtils.ts` (new) | registry reset, override payload, client wiring |
| `shell/workspaceTestUtils.ts` (new) | `FakeDockviewApi`, `restorePanels`, `fixtureDescriptor` |
| `panes/session/transcript/tools/toolTestUtils.tsx` (new) | `toolItem`, `renderToolBody` |
| `panes/settings/sections/hostScopeTestUtils.ts` (new) | strict remote proxy, host stub |
| One harness per large topic (new) | menu, transcript scroll, Find, rail, StackHost, DockHost, outline cache, ProviderConnection |

Kit rules: a suite installer registers its own hooks and restores everything it stubs. Geometry and wire shapes stay explicit in each test. No helper takes behavior flags.

## Coverage tracking

Two problems, neither in a slice report:

- **Test helpers count as product code.** `vite.config.ts` includes `src/**/*.{ts,tsx}` and excludes only `testSetup.ts`, `storageTestUtils.ts` and `resizeObserverTestUtils.ts` by name. Another 67 helper files (5,279 lines) are scored, and this plan adds more. Exclude `src/**/*TestUtils.{ts,tsx}`, `src/**/testing/**`, `src/testing/**`, `src/**/*.testFixture.ts` and `src/test[A-Z]*.ts`. New harness files need to match a pattern, so name them `*TestHarness.tsx` and exclude that too.
- **One number hides everything.** `scripts/coverage/coverage-floor.sh` reports a single `web` line figure (floor 96.1) covering the app and the shared package. The per-file data is already in `coverage-summary.json`. Print one line per top-level directory plus one for the package, as a report only. About 25 lines.

Do this first. The denominator change moves the number, so before/after comparisons for later steps need the corrected baseline. It is about +35 lines, not in the total. The floor is a local report under the settled ruling; reset the row by hand.

## Steps

Order: fix the measurement, remove slow and blind tests, delete, share setup, fold tables, then split files. Splitting last avoids moving lines that are about to go.

**Proof for every step**

- `scripts/ops/test-inventory.sh` diff in the PR.
- Coverage from one before/after run.
- For each removal, a seeded mutation that the survivor catches. `dev test-redundancy` is Go-only, so web mutations are applied by hand and restored with a file-scoped `git restore`.
- Helper adoption changes no assertions. Seed one mutation per suite and confirm the same tests fail before and after.

Steps above roughly 1,500 lines ship as several PRs, one per directory. The step is the unit of ordering.

### Step 0. Coverage baseline (about +35)
`vite.config.ts`, `scripts/coverage/coverage-floor.sh`, `coverage-floors.txt`. Proof: the scored file list loses only helper files.

### Step 1. Slow and clock-bound tests (-256)
- **Files:** `dev/hubEndpointConfig.test.ts` and its probe, `widgets/markdown/setextGate.test.ts`, `ProviderConnection.test.tsx`, `useTranscript.test.ts`, `useFindInSession.test.tsx`, `askDockStore.test.ts`, `Session.tsx`, `Session.recovery`, `Session.find`, `Composer.queuedMessages`, `useAttachments.test.ts`, `tokenFlood.test.tsx`, `shellTool.test.tsx`.
- **Effect:** 12 of these tests total about 37 s of the 597 s; most of that goes. Wall-clock effect is not measured.
- **Proof:** default origin, `??` to `||`, and Origin rewrite each fail a surviving hubEndpoint test. Disable the setext gate: `pinnedProbes === 0` fails. Offer Copilot's unverified action: its test fails. Leave a withdrawn demand registered: the retry rows fail. Release the landing hold on typing: the Find test fails.
- **Care:** switch to fake timers only after fake-indexeddb work settles, or fake just the named timers.

### Step 2. Assertions that cannot fail, and gaps (-385)
- **Files:** `mutationDispatcher.test.ts`, `TranscriptBody.test.tsx`, `transcriptRows.test.ts`, `tools/index.test.ts`, `toolFoldPolicy.test.ts`, `Composer.{submit,slash,integration,controls}`, `AppShell.liveNavigation`, `useBrowserConnection.test.tsx`, `CommandPalette.test.tsx`, `RailRow.test.tsx`, `CredentialsSection.test.tsx`, `InstanceRow`, `hosts.test.tsx`, the background-thread suites, `threads.stopRetry` and `threads.stopDurability`.
- **Proof:** the mutation passes today and fails after. Return early from dispatch (S1-1). Skip the draft clear (C2-1). Remove each barrel import in turn, `jobWatch` included (T2-14). Dispose the background owner only on unmount (H1-7). Clamp instead of wrap (H2-14). Remove `loadOlder`'s `.catch` (T1-25).
- If a stronger draft assertion fails on current code, that is a product bug. Report it.

### Step 3. Dead code (-1,749)
- **Files:** `scripts/sdk/rewrite-package-imports.mjs` and `frontend/scripts/rewrite-package-imports.test.mjs` (-931), unused helpers in `AppShell.clientLifecycle.test.tsx` (467-729, keep `combineErrors`) and `threads.test.ts` (95, 100), editorial-preview `boundary.test.ts`, `daemonResidents.ts` generation counter, dev-page copy tests, tests of test resets.
- **Proof:** grep shows no callers. A path-style import still fails `package-import-paths-check.sh`. Always start a new daemon refresh: the shared in-flight test fails.

### Step 4. Package boundary (-2,096)
- **Files:** `stores/{extensions,hubUpdate,keybindings,credentials,threads.connection,transcriptDisplay,mutationOutbox}.test.ts`, `notifications/index.test.ts`, tool summary tests, matching `pkg/` tests, and the outbox conformance suite with its web and mobile callers.
- **Order inside each PR:** add the missing package case, prove it with a mutation in the core, then delete the web copy. S1-3 needs the remove/refresh/edit params, catalog retirement and errored-catalog cases first. S1-4 needs the `restartTimedOut` clear. S1-7 needs its two package survivors extended first. S1-14 needs a refusal-while-connecting case in `fakeClient.test.ts`.
- **Wiring proof:** drop one `connectionChanged` call in `extensions.ts`; a kept web test fails.

### Step 5. Duplicate scenarios: shell (-2,100)
- **Files:** `AppShell.{liveNavigation,attentionNavigation,clientLifecycle,shortcuts,routing}`, `keybindingsMigration` (deleted), `StackHost`, `DockHost`, `paneRestore`, `seatMappingLifecycle`, `Rail`, `RailRow`, `workspace`, palette and SessionMenu `.edge` files.
- **Survivors:** the controller suites, StackHost 1651, routing 944 and 2797, shortcuts 325, RailRow 3055 and 3076.
- **First add:** the opposite-press case on an unloaded page (H1-1); `next()` recovery in needsYouActions 155 and a `next()` press in 732 (H1-4); an ended state for the Delete omission rows (H2-10).
- **Proof:** drop the `routeEpoch` comparison, the intent bump and the offset key in turn. Remove both route-cancellation paths together. Push the left pane on Back.

### Step 6. Duplicate scenarios: session, transcript, stores (-1,653)
- **Files:** `Transcript.test.tsx`, `JobLog.test.tsx`, `ToolCallItem`, `useTranscriptScroll.edge` (deleted), `Composer.{integration,submit,slash,recovery}`, `Composer.test.tsx`, `AskDock`, `ModelSwitch`, `Session.recovery`, `SessionChrome`, `SessionAboutParts`, `TasksPanel`, `threads.{sessionActions,stopDurability,readOnlyRequests,stopCancellation,notificationRouting}`.
- **First tighten:** JobLog 330 asserts the third request right after the Refresh click (today the poll satisfies it). AskDock 1327 gains Escape on the radio. `scrollPredicates.test.ts` gains the undefined case.
- **Proof:** remove the Refresh handler, open failed rows by default, drop draft text from the drain input, strip `attachmentRefId`, drop the retire broadcast.

### Step 7. Duplicate scenarios: settings, spawn, widgets (-1,587)
- **Files:** `ProviderConnection`, `hosts`, `agentsDocHostScope`, `LaunchConfigForm.edge` and `AdvancedOptions.edge` (both folded into siblings), `useSpawnSlashCatalog`, `usePluginPreview`, `spawnDefaults`, `Spawn.{hostSwitch,remoteHost}`, `mcp`, Welcome, `sheet`, `tooltip`, `hovercard`.
- **Do not delete** ProviderConnection 2127 until 2401 names the saved-access Close button. Do not claim the guard at `spawnDefaults.ts:161` as proved; no test can catch it.
- **Proof:** attach on select, skip the provider check on remote `/model`, drop client or cwd from scope comparison, drop footer forwarding in Sheet, remove the refresh from each MCP save path.

### Step 8. Model, thread and workspace fixtures (-1,100)
- **Files:** `threadTestUtils.ts`, the 25 literal sites, `workspaceTestUtils.ts`, `keybindingsTestUtils.ts` and adopters. DocPane derives fields from a wire thread, so it passes overrides.
- **Proof:** no test names change.

### Step 9. Suite installers (-3,005)
Four PRs: Session, Composer, threads stores, AppShell. Add `renderSession`, `acceptTurnStart` and `emitHistoryUpdated` adoption with the matching suite.
- **Care:** converge drifted hooks on the full reset. Keep the membership release in `threads.test.ts` local. Convert `() => false` pumps before unifying `flushUntil`.

### Step 10. Store staging and tables (-2,150)
- **Files:** `threads.{stopRetry,stopDurability,sendResumes,resumeFences}`, new `threads.resumeRetry.test.ts`, `mutationDispatcher`, `prefs`, `pendingTurnsStore`, `sourceState`, deferred adoption, image stubs.
- **Proof:** make Promote eligible for the fallback, then drop Drain from it; one named row fails each time. Swap the first two rejection-reason fallbacks.

### Step 11. Menu, virtual list and widget stubs (-2,675)
- **Files:** `menuTestHarness.tsx`, `menu.test.tsx`, `virtuallist.test.tsx`, `resizeObserverTestUtils.ts`, `LoadOlderRow`, tooltip, popover, hovercard, `streaming.test.ts`.
- First PR converts menu tests in place and removes none. Second PR moves whole tests into rail/dismissal, viewport, popup layout, keyboard and popout files.
- **Proof:** seed "layout change never dismisses" and "every correction dismisses"; the same named tests fail before and after conversion. Leave virtual list 3048 and menu's per-element observer (3530) alone.

### Step 12. Scroll hook and transcript body (-2,520)
- **Files:** `useTranscriptScroll.test.ts`, `viewAnchor.test.ts`, `TranscriptBody.test.tsx`, `ToolCallItem.test.tsx`, `ThinkBlock.test.tsx`, `transcriptAnchors.test.tsx`, `useTranscript.test.ts`, `NotificationCard`, hydration and authority suites.
- Split `useTranscriptScroll`, `TranscriptBody` and `transcriptAnchors` by topic with moves only, then adopt the harness, then fold. These three split first because their `describe` blocks already match topics and little is deleted.
- **Proof:** flip each branch in `useReaderGestures.ts`; invert the rect comparison, then the range fallback; disable prepend correction per group kind.

### Step 13. Tool rows (-2,320)
- **Files:** `tools/{jobWatch,taskCard,jobTools,subagentModule,displayHtml,sandboxEscalation,compactContext,editTools,webTools}`, `toolRowGrammar.test.tsx`, new `toolTestUtils.tsx`.
- Every input stays as a named row. **Proof:** leak the raw end reason, compare stamps as strings, change `startsWith` to `includes`, map `command_killed` to unknown.

### Step 14. Rail, palette and shell tables (-1,470)
- **Files:** `Rail`, `RailRow`, `CommandPalette*`, `commands`, `needsYouActions`, `PaneTab`, `routing`, `useIsMobile`.
- **Care:** `locationResource` uses `rawResource`, while the hand-written literals use `resource()`, which attaches a graph. Change the builder before adopting it.
- **Proof:** drop each identity check in the needs-you controller, together with its paired cancel.

### Step 15. Session and Composer tables (-985)
- **Files:** `Session.transcript`, `Composer.{controls,integration,resume}`, `Composer.share` (new), `NotesPanel`, `NextNeedsYou`, `ActivityWatchDetail`, the four Find renderer files.
- **Proof:** drop the read-only gate per status; arm no obligation for one status; let `/clear` bypass the fence.

### Step 16. Settings and Spawn kits (-2,207)
- **Files:** `spawnTestUtils.tsx`, `Spawn.*`, `ProviderConnection`, `hosts`, `CredentialsSection`, `InstanceSheet`, `mcpOAuth`, host-scope suites, Zoom.
- **Proof:** seed a wrong cwd and a dropped source in start params; send one remote write to the controller; omit the fingerprint per action.

### Step 17. Copy, class and DOM-shape oracles (-1,155)
Delete pure styling checks now. The rest waits on decisions 1 and 2.
- **Proof:** map `failed` to neutral in `stateFamily`; swap parent-scroll ownership; throw a plain `Error` from the stop fence.

### Step 18. File splits (+522)
`outlineCache`, `ProviderConnection`, `StackHost`, `DockHost`, `AppShell.routing`, `Rail`, `RailRow`, `CommandPalette`, `Spawn.drafts` shares, Find hydration. Whole-test moves, empty inventory diff. Splitting `ProviderConnection` also frees the lane from its longest file.

### Step 19. Labels (-400, no PR of its own)
Remove review rounds, issue ids and orphan comments whenever a step touches a file. Keep the invariant each comment states.

**Total: -29,401** including the optional S1-13 (-110) and excluding step 0. The biggest uncertainty is steps 9, 11 and 12, where helper size decides the saving.

## Decisions for Jesse

1. **State attributes in production.** About ten small ones would replace class and copy checks: usage meter tone, StatusDot family, DiffBlock line kind, streaming state, rail scroll owner, discarded-model reason, start reason, hosts retry outcome, retry-line fields. The Meter and Button ones are widget changes and need your approval. Recommendation: approve attributes for real states, and leave visual variants to review.
2. **Formatter text.** Watch summaries and two LivenessLine tests assert exact strings, the latter citing your ruling. Recommendation: record a narrow exception in `testing.md` for formatters.
3. **Editorial preview.** Is it still used? If not, more than its tests can go. (`PluginsMockups` was edited recently, so it stays.)
4. **Per-host registry (S1-13).** Three stores repeat it, but `launchConfig` has no disposal, so they do not share one lifecycle. Recommendation: skip it.
5. **`applyHubChange` fallback in `transcriptDisplay.ts`.** S2-11 suspects it is dead product code. Its test stays until that is settled.

## Leave alone

- The 13 Playwright tests. They are within the journey budget, and the helper extraction was refuted.
- CredentialsSection 2260. It is the only test that catches a dropped fingerprint (P1-14 refuted).
- Migration behavior tests in the IndexedDB suites, per the settled ruling. Only the four version-open copies fold.
- `testSetup.ts` guards, the hygiene scans and their detector self-tests, and `requireclass-contract`.
- The Stop, resume and fallback race tests. They look alike and pin different windows; share the staging, keep the tests.
- Menu's paired dismiss and re-anchor cases, and the expanded prepend tests in `transcriptAnchors`.
- `ConnectProviderDialog` and `InstanceSheet.models` builders, and Zoom's viewport stub. Their defaults differ on purpose.
- The mutation dispatcher and outbox test locations.
- `fixtureHub.ts` and the demo hub.

## Limits

Several files were seen only by title or grep, and no duplicate is claimed inside them. The largest are `ActivitySidebar`, `AboutTab`, `MobilePanel`, `queuedMessages`, `backgroundTranscripts`, `PluginsSection`, `modelCatalog`, `directorypicker`, `tree` and most of `markdown`. The real saving may be higher.

## Appendix: every finding

"Counted" is the net after dedup. "Reported" appears where the two differ.

| Id | Severity | Finding | Cause | Step | Counted | Reported |
| --- | --- | --- | ---: | ---: | ---: | ---: |
| T1-1 | high | useTranscriptScroll.test.ts is 6,556 lines, about a fifth of it mount boilerplate | 1 | 12 | -500 | -650 |
| T1-2 | medium | Reader-gesture tests are one matrix written long-hand | 3 | 12 | -200 |  |
| T1-3 | medium | useTranscriptScroll.edge.test.ts is a coverage-line file whose two tests exist elsewhere | 2 | 6 | -138 |  |
| T1-4 | medium | Full ThreadModel literals and the scroll harness are copied across files | 1 | 8 | -600 |  |
| T1-5 | medium | Error-anchor direction and failure-shape cases are two tables | 3 | 12 | -65 |  |
| T1-6 | low | Most error-anchor tests exercise the fake-list fallback instead of the real geometry path | 3 | 12 | -60 |  |
| T1-7 | low | Pure viewAnchor tests live in the scroll hook's file | 7 | 12 | -40 |  |
| T1-8 | medium | TranscriptBody.test.tsx clones its focus-transition harness six times | 1 | 12 | -130 |  |
| T1-9 | medium | Outline prefetch setup is copied three times | 1 | 12 | -75 |  |
| T1-10 | medium | The 'contiguous intentGroup' test never checks contiguity | 8 | 2 | +2 |  |
| T1-11 | low | Row-planner rules are tested by rendering at 4-5 presets | 3 | 12 | -30 |  |
| T1-12 | low | TranscriptBody tests spy on internal modules | 8 | 12 | -35 |  |
| T1-13 | medium | Six ToolCallItem tests vary an input production never reads | 2 | 6 | -115 |  |
| T1-14 | medium | ToolCallItem failure and exit marks are one table | 3 | 12 | -45 |  |
| T1-15 | medium | ToolCallItem open-beside cases are two tables | 3 | 12 | -120 |  |
| T1-16 | medium | ThinkBlock keeps tests and comments for removed designs | 3 | 12 | -120 |  |
| T1-17 | medium | Assertions on CSS class names | 6 | 17 | -50 |  |
| T1-18 | medium | LoadOlderRow repeats its JSX, and callback-capturing ResizeObserver stubs are redefined per file | 1 | 11 | -130 | -220 |
| T1-19 | medium | LivenessLine asserts whole sentences, and two checks pass when nothing renders | 6 | 17 | -110 |  |
| T1-20 | medium | NotificationCard props and entity fixtures are rebuilt by hand | 1 | 12 | -110 |  |
| T1-21 | medium | Hydration and delegate-authority tests repeat their client setup | 1 | 12 | -150 |  |
| T1-22 | low | Registration, memo and disclosure checks are repeated per component | 3 | 12 | -20 |  |
| T1-23 | low | Small pure-function files use one test per value | 3 | 12 | -90 |  |
| T1-24 | low | A coverage-labelled SelectionQuote file and review history in test names | 7 | 19 | -45 |  |
| T1-25 | low | A rejected loadOlder has no discriminating test | 8 | 2 | +10 |  |
| T2-1 | medium | transcriptAnchors.test.tsx repeats its mount scaffold and exceeds the topic-file size guide | 1 | 12 | -450 |  |
| T2-2 | medium | jobWatch.test.tsx is one long-hand test per review comment | 3 | 13 | -600 |  |
| T2-3 | medium | toolRowGrammar.test.tsx writes a small state table as about 20 separate tests | 3 | 13 | -300 |  |
| T2-4 | medium | Transcript.test.tsx repeats job-log tests that JobLog and jobLogReader already hold | 2 | 6 | -170 |  |
| T2-5 | medium | useTranscript retry tests sleep 1.5 s on the real clock to prove nothing happened | 9 | 1 | -50 |  |
| T2-6 | medium | useTranscript.test.ts repeats its setup and keeps contained tests | 1 | 12 | -200 |  |
| T2-7 | medium | subagentModule.test.tsx repeats its mount and splits classifyJobStatus across two files | 1 | 13 | -200 |  |
| T2-8 | medium | taskCard.test.tsx is five tables written out as 72 tests, with class-name checks | 3 | 13 | -330 |  |
| T2-9 | medium | jobTools has a coverage-named edge file and long-hand status cases | 7 | 13 | -220 |  |
| T2-10 | medium | Tool tests copy the same item factory and body render | 1 | 13 | -300 |  |
| T2-11 | low | shellTool.test.tsx retests toolExitCode, which appwire-client owns | 2 | 4 | -55 |  |
| T2-12 | low | A shellTool status-strip test depends on the wall clock | 9 | 1 | +2 |  |
| T2-13 | medium | Per-tool summary tests repeat the shared summary table | 2 | 4 | -190 |  |
| T2-14 | medium | The tools barrel registration tests pass for unregistered tools | 8 | 2 | -5 |  |
| T2-15 | low | toolFoldPolicy says it pins every registered tool but omits some | 8 | 2 | +5 |  |
| T2-16 | low | displayHtml.test.tsx hand-writes stubs its own helpers provide | 1 | 13 | -120 |  |
| T2-17 | low | sandboxEscalation.test.tsx repeats one mount and one scenario | 1 | 13 | -130 |  |
| T2-18 | medium | Thread and ThreadModel fixtures are copied despite a shared builder | 1 | 8 | -90 |  |
| T2-19 | low | UserMessageItem.test.tsx pins CSS classes and child order | 6 | 17 | -90 |  |
| T2-20 | low | Several single tests do not check what their names say, or are contained in a neighbor | 8 | 2 | -30 |  |
| T2-21 | low | taskCheck.test.tsx pins drawing details | 6 | 17 | -25 |  |
| T2-22 | low | transcriptRows.test.ts repeats its projection setup | 1 | 12 | -80 |  |
| T2-23 | low | compactContext, editTools and webTools hold small tables written long-hand | 3 | 13 | -120 |  |
| T2-24 | low | Review, kata and issue labels in test names and comments | 7 | 19 | -40 | -60 |
| C1-1 | medium | The 'strip drain' tests exercise the composer Steer button, and two of them are the same test | 2 | 6 | -80 |  |
| C1-2 | low | Five tests and eight assertions check that long-removed UI is absent and cannot fail | 8 | 2 | -85 |  |
| C1-3 | medium | ModelSwitch.test retests ModelSwitchTrigger's own contract | 2 | 6 | -165 |  |
| C1-4 | medium | The 37-line ThreadModel fixture is copied at least 12 times | 1 | 8 | 0 | -370 |
| C1-5 | medium | Composer.integration, liveCapabilities and both SessionChrome files redeclare fixtures their kits export | 1 | 9 | -200 |  |
| C1-6 | medium | Seven Session files and seven Composer files carry byte-identical lifecycle hooks, with drifted variants beside them | 1 | 9 | -420 |  |
| C1-7 | medium | The same five-line Session render block is written out 163 times | 1 | 9 | -400 | -430 |
| C1-8 | medium | Session.resume redeclares its routed session nine times and its scripted hub four times | 1 | 9 | -370 |  |
| C1-9 | medium | Resume retry-owner tests drive the store scheduler through a mounted pane | 7 | 10 | -60 |  |
| C1-10 | medium | Session.transcript live-edge families should be tables | 3 | 15 | -190 |  |
| C1-11 | low | Session.recovery force-stop and retained-child near-duplicates | 2 | 6 | -90 |  |
| C1-12 | medium | SessionChrome Overview tests are subsets of one another, with redundant viewport cleanup | 2 | 6 | -115 |  |
| C1-13 | low | TasksPanel has one duplicate test and overlapping touch-state cases | 2 | 6 | -50 |  |
| C1-14 | medium | Assertions on CSS classes, DOM shape and component source text | 6 | 17 | -140 |  |
| C1-15 | low | SessionAboutParts restates usage rows DetailsPanel already asserts through the same component | 2 | 6 | -45 |  |
| C1-16 | low | Composer.controls quote, exited-session and autofocus cases should be tables | 3 | 15 | -45 |  |
| C1-17 | medium | Composer.integration repeats its focus, queue-edit and mobile metadata journeys | 3 | 15 | -105 |  |
| C1-18 | medium | history/updated is written out 34 times beside emitHistoryUpdated, and a cold-start journey is replayed | 1 | 9 | -215 |  |
| C1-19 | medium | NotesPanel save-queue tests hand-roll the same gate and edit steps ten times | 1 | 15 | -125 |  |
| C1-20 | low | NextNeedsYou and ActivityWatchDetail repeat one fixture per case | 3 | 15 | -80 |  |
| C1-21 | medium | Real sleeps and multi-second waits in component tests | 9 | 1 | 0 |  |
| C1-22 | low | Composer.integration is a history-named grab bag over the size guide | 7 | 18 | +40 |  |
| C1-23 | low | The accepted turn/start handler is pasted 43 times across the composer suite | 1 | 9 | -120 |  |
| C2-1 | medium | Four v1 draft-key assertions cannot catch a leftover draft | 8 | 2 | 0 |  |
| C2-2 | medium | Assertions that cannot fail: absent copy no production file contains, and an expect with no matcher | 8 | 2 | -22 |  |
| C2-3 | medium | Absence proved by real sleeps, and three positive waits on fixed sleeps | 9 | 1 | 0 |  |
| C2-4 | medium | The real-renderer Find harness is copied into four files | 1 | 15 | -250 |  |
| C2-5 | medium | useFindInSession.test.tsx holds two subjects in 2,590 lines and hand-builds popouts a kit already provides | 7 | 18 | 0 |  |
| C2-6 | medium | IndexedDB read holds are hand-built eight times in pendingTurnsStore.test.ts | 1 | 10 | -110 |  |
| C2-7 | medium | Durable outbox and recovery row fixtures are written out about 29 times | 1 | 10 | -130 |  |
| C2-8 | medium | Composer lifecycle hooks are copied into seven files with a comment that is wrong in one | 1 | 9 | 0 |  |
| C2-9 | medium | iPhone share tests repeat an eight-times native-host setup inside Composer.test.tsx | 1 | 15 | -90 |  |
| C2-10 | medium | Resume-fence tests are two tables written longhand | 3 | 15 | -100 |  |
| C2-11 | low | Composer.submit and Composer.slash near-duplicates and repeated setup | 2 | 6 | -85 |  |
| C2-12 | low | An empty rejected drain is tested in two files | 2 | 6 | -20 |  |
| C2-13 | medium | AskDock duplicates, a remount test that never remounts, and negative-key tests that may check too early | 2 | 6 | -85 |  |
| C2-14 | medium | Ask-dock fixtures are copied between two files and one copy sends the wrong ref | 1 | 10 | -75 |  |
| C2-15 | medium | Local thread fixtures sit beside the shared testThread | 1 | 8 | -110 |  |
| C2-16 | medium | Image decode stubs exist in several variants, three of which are never restored | 1 | 10 | -130 |  |
| C2-17 | medium | useAttachments allocates about 130 MB of real bytes to test size limits | 9 | 1 | -16 |  |
| C2-18 | medium | Tests that pin exact copy against the repo's own rule | 6 | 17 | -40 |  |
| C2-19 | low | CSS class assertions and two overlapping minHeight tests | 6 | 17 | -30 |  |
| C2-20 | low | tokenFlood folds the same 10,000 deltas repeatedly and gates on wall clock | 9 | 1 | -45 |  |
| C2-21 | low | Tests whose subject is a test-only helper | 5 | 3 | -30 |  |
| C2-22 | low | Review rounds, issue ids and orphan comments in test names and bodies | 7 | 19 | -40 | -60 |
| P1-1 | medium | The hold-a-check preamble is pasted through ProviderConnection tests | 1 | 16 | -170 |  |
| P1-2 | medium | Five ProviderConnection tests duplicate or are contained in a neighbor | 2 | 7 | -190 |  |
| P1-3 | medium | ProviderConnection.test.tsx is one flat 5,094-line file | 7 | 18 | +40 |  |
| P1-4 | medium | An unsupported-Copilot test waits out a full lookup and branches on the result | 9 | 1 | -5 |  |
| P1-5 | medium | hosts.test.tsx repeats its render and dialog-opening steps | 1 | 16 | -200 |  |
| P1-6 | medium | Technical-details folding is spelled out about 14 times in hosts tests | 1 | 16 | -120 |  |
| P1-7 | low | Several hosts tests are contained in others | 2 | 7 | -67 |  |
| P1-8 | medium | hosts tests assert on message wording | 6 | 17 | 0 |  |
| P1-9 | low | A hosts test names two cases and a missing action, but checks one case and no absence | 8 | 2 | +12 |  |
| P1-10 | low | hosts toast state is reset by each test that needs it | 9 | 2 | -3 |  |
| P1-11 | medium | Request checks inside FakeClient handlers can be lost | 8 | 2 | 0 |  |
| P1-12 | medium | Three tests have the wrong oracle, and two absence checks depend on wording | 8 | 2 | -45 |  |
| P1-13 | medium | Credential confirm actions are cloned per action and per concern | 3 | 16 | -150 |  |
| P1-15 | medium | InstanceSheet repeats badge cases and a superseded-save preamble | 3 | 16 | -160 |  |
| P1-16 | low | Small fixture builders are copied between files | 1 | 16 | -55 |  |
| P1-17 | low | The settings navigation order is pinned several times | 3 | 16 | -55 |  |
| P1-18 | low | The agents-file host-switch race is tested through two entry points | 2 | 7 | -40 |  |
| P1-19 | low | LaunchConfigForm.edge.test.tsx is organized around uncovered line numbers | 7 | 7 | -105 |  |
| P1-20 | low | Keybindings tests repeat their failure staging | 1 | 16 | -25 |  |
| P1-21 | low | DocPane download tests should be a table | 3 | 16 | -12 |  |
| P1-22 | low | Review rounds and finding numbers appear in test names and comments | 7 | 19 | -20 |  |
| P2-1 | medium | The Spawn kit lacks the four steps its suites repeat most | 1 | 16 | -440 | -520 |
| P2-2 | low | The controller answer table is written out four times | 1 | 16 | -50 |  |
| P2-3 | medium | Image-decode stubs are copied between Spawn and Composer tests | 1 | 10 | -20 | -100 |
| P2-4 | medium | usePluginPreview and useSpawnSlashCatalog suites re-test one shared read hook | 2 | 7 | -380 |  |
| P2-5 | medium | 'Remote launch writes no controller defaults' is proved nine times | 2 | 7 | -130 |  |
| P2-6 | medium | Four hostSwitch and remoteHost tests repeat a sibling | 2 | 7 | -115 |  |
| P2-7 | medium | Same-shape Spawn tests should be tables | 3 | 16 | -330 |  |
| P2-8 | medium | Connection tests repeat one 14-line client 18 times | 1 | 16 | -175 |  |
| P2-9 | medium | MCP section tests replay their own add and remove flows | 2 | 7 | -165 |  |
| P2-10 | low | mcpOAuth needs a file-local dialog driver and four tables | 1 | 16 | -90 |  |
| P2-11 | medium | Host-scope settings tests each rebuild the same remote harness | 1 | 16 | -100 |  |
| P2-12 | medium | AdvancedOptions.edge.test.tsx is a coverage-filling file | 7 | 7 | -120 |  |
| P2-13 | medium | Tests assert styling, DOM shape and absent past UI | 6 | 17 | -210 |  |
| P2-14 | low | Comments claim layout coverage that was removed | 8 | 2 | -10 |  |
| P2-15 | medium | Product copy is used as a test oracle | 6 | 17 | 0 |  |
| P2-16 | low | Split and regroup the largest Spawn suites | 7 | 18 | -10 |  |
| P2-17 | low | History labels in test names and stale helper comments | 7 | 19 | -40 | -60 |
| P2-18 | low | welcome.overflow duplicates Welcome's fixtures | 2 | 7 | -75 |  |
| P2-19 | low | Marketplace removal tests ignore the helpers in their own file | 1 | 16 | -40 |  |
| P2-20 | low | Transcript settings overlap tests repeat a deferred-patch setup | 1 | 16 | -15 |  |
| P2-21 | low | Zoom fixtures overlap the cascade kit | 1 | 16 | -20 |  |
| S1-1 | medium | Six dispatcher edge-case tests pass even if nothing was sent | 8 | 2 | -55 |  |
| S1-2 | medium | The shared mutation dispatcher and outbox are tested only from the apps | 4 | 4 | +4 |  |
| S1-3 | medium | extensions.test.ts retests three package cores | 4 | 4 | -620 |  |
| S1-4 | medium | hubUpdate.test.ts retests the package controller | 4 | 4 | -340 |  |
| S1-5 | medium | Dispatcher rejection tests repeat one 25-line harness | 3 | 10 | -170 |  |
| S1-6 | medium | keybindings.test.ts is the only home for shared-core behavior | 4 | 4 | -100 |  |
| S1-7 | medium | credentials.test.ts mixes core races, host partitions and echo rules in 3,115 lines | 4 | 4 | -190 |  |
| S1-8 | medium | About 100 hand-rolled deferred promises where a kit exists | 1 | 10 | -300 | -380 |
| S1-9 | medium | Eight session-action files copy the same setup, and six collect retries nobody reads | 1 | 9 | 0 | -280 |
| S1-10 | medium | Outbox storage tests repeat the shared conformance suite | 4 | 4 | -180 |  |
| S1-11 | medium | Fixed sleeps in the background-thread tests | 9 | 2 | -5 |  |
| S1-12 | medium | hostOps.test.ts asserts user-facing sentences and is 2,866 lines | 6 | 17 | -90 |  |
| S1-13 | low | Three copies of the per-host instance registry, each with its own test file | 4 | optional | -110 |  |
| S1-14 | low | threads.connection.test.ts retests the package connection core | 4 | 4 | -115 |  |
| S1-15 | low | Unreachable generation guard in daemonResidents, held up by a test-only export | 5 | 3 | -60 |  |
| S1-16 | low | Four copies of the old-version-open test | 3 | 10 | -75 |  |
| S1-17 | low | Repeated outbox builders and a hand-copied row rewrite | 1 | 10 | -60 |  |
| S1-18 | low | prefs.test.ts writes the same four tests per preference | 3 | 10 | -120 |  |
| S1-19 | low | Review history in comments and test names | 7 | 19 | -30 | -60 |
| S2-1 | high | threads.outlineCache.test.ts is three times the file cap and mixes store and reader-UI tests | 7 | 18 | +200 |  |
| S2-2 | medium | The wedged-storage send ladder is pasted 36 times across stopRetry and stopDurability | 1 | 10 | -280 |  |
| S2-3 | medium | Resume-retry tests in stopRetry repeat their staging and deserve their own file | 1 | 10 | -180 |  |
| S2-4 | medium | The threads-store lifecycle harness is copied into nine test files | 1 | 9 | -320 |  |
| S2-5 | medium | threads.test.ts redeclares exported helpers, and flushUntil has three different meanings | 1 | 9 | -100 |  |
| S2-6 | medium | Negative assertions wait on fixed pumps instead of a signal | 9 | 2 | -20 |  |
| S2-7 | medium | Error copy is the oracle where typed errors exist | 6 | 17 | 0 |  |
| S2-8 | medium | Session-action wire-param tests should be tables, and one Conflict test is an exact duplicate | 2 | 6 | -160 |  |
| S2-9 | medium | promoteQueuedAsSteer attachment tests repeat one staging block | 3 | 6 | -85 |  |
| S2-10 | medium | Refused-promote settle tests in stopDurability overlap | 2 | 6 | -110 |  |
| S2-11 | medium | The web transcriptDisplay suite re-tests the package store it adapts | 4 | 4 | -150 |  |
| S2-12 | medium | sendResumes copies its identity-change fixture eight times | 1 | 10 | -140 |  |
| S2-13 | medium | resumeFences repeats its Stop-versus-refresh staging in five tests | 1 | 10 | -90 |  |
| S2-14 | low | Guard-registration tests in stopRetry share a pasted preamble | 1 | 10 | -90 |  |
| S2-15 | low | Read-action reconnect and no-client tests are copied per action, and two tests cover a test-only reset | 2 | 6 | -95 |  |
| S2-16 | low | Small folds: no-client force stops and unknown-ref routing | 2 | 6 | -45 |  |
| S2-17 | low | An outlineCache table computes its expectations with branches | 3 | 18 | +40 |  |
| S2-18 | low | outlineCache polls with real 5 ms timers | 9 | 18 | -8 |  |
| S2-19 | low | Hand-rolled deferreds and one-off gated ports where deferred() is already imported | 1 | 10 | -120 |  |
| S2-20 | low | Two unused helpers in threads.test.ts hide behind underscore names | 5 | 3 | -48 |  |
| S2-21 | low | Test comments and titles carry review rounds, issue IDs and spec sections | 7 | 19 | -50 | -90 |
| S2-22 | low | useThreadModel bundles several scenarios per test and is split across two files | 7 | 18 | +40 |  |
| H1-1 | medium | Live-navigation cancellation matrix runs at controller level and again through the full shell | 2 | 5 | -340 |  |
| H1-2 | medium | 'A live demand can be re-issued' can pass without the re-issue | 8 | 2 | -68 |  |
| H1-3 | medium | needsYouActions.test.ts re-scripts the navigation client 29 times and repeats held-Next cases | 1 | 14 | -480 |  |
| H1-4 | medium | AppShell.attentionNavigation repeats controller cases and itself | 2 | 5 | -215 |  |
| H1-5 | medium | A 215-line owner tracker counts the needs-you controller's internals from the shell | 5 | 5 | -140 |  |
| H1-6 | medium | 255 lines of dead helpers in AppShell.clientLifecycle, kept quiet by underscore names | 5 | 3 | -260 |  |
| H1-7 | medium | Coverage gap: nothing found proves a replaced client's background owner is retired | 8 | 2 | +12 |  |
| H1-8 | low | Background-owner lifetime tests overlap and hand-roll error aggregation | 2 | 5 | -65 |  |
| H1-9 | medium | Eight AppShell suites paste the same 62-line setup and warm four routes each | 1 | 9 | -360 |  |
| H1-10 | medium | keybindingsMigration.test.tsx is a drifted second copy of AppShell.shortcuts | 2 | 5 | -270 |  |
| H1-11 | medium | StackHost Back tests are nested subsets of one multi-level test | 2 | 5 | -105 |  |
| H1-12 | low | StackHost scroll, notes and iPhone host setup is pasted instead of shared | 1 | 9 | -190 |  |
| H1-13 | low | StackHost leftovers: one-row table with dead branches, test of a test reset, orphan and history comments | 5 | 3 | -55 |  |
| H1-14 | medium | Four files over the 2,500-line guide mix unrelated topics | 7 | 18 | +100 |  |
| H1-15 | medium | DockHost: basics covered elsewhere, reload and phone-first setup repeated | 2 | 5 | -150 |  |
| H1-16 | medium | AppShell.routing: one strict subset, one duplicated flow, three table candidates | 2 | 5 | -105 |  |
| H1-17 | medium | Needs-you pages and gone locations are hand-built although a kit exists | 1 | 9 | -130 |  |
| H1-18 | low | matchMedia stubs: one shared helper exists, about 25 other test files write their own | 1 | 9 | -110 |  |
| H1-19 | low | Keybinding store test helpers copied across five files | 1 | 8 | -40 |  |
| H1-20 | low | fixtureDescriptor copied seven times; thread fixtures repeated in DockHost and PaneTab | 1 | 8 | -60 | -140 |
| H1-21 | low | Copy used as oracle or landmark | 6 | 17 | -15 |  |
| H1-22 | low | Class-name, inline-style and DOM-order assertions in jsdom | 6 | 17 | -10 |  |
| H1-23 | low | Small table folds in PaneTab, activityRows and StackHost | 3 | 14 | -50 |  |
| H2-1 | medium | Rail.test.tsx is one 6,279-line file with seven topics; RailRow and CommandPalette tests are also past the size guide | 7 | 18 | +60 |  |
| H2-2 | medium | Rail tests hand-write navigation resource literals the file already has builders for | 1 | 14 | -320 |  |
| H2-3 | medium | The palette mount block is pasted 96 times across three files | 1 | 14 | -420 |  |
| H2-4 | medium | Three byte-identical ThreadModel builders in palette tests, nine across the frontend | 1 | 8 | -60 | -260 |
| H2-5 | medium | FakeDockviewApi, restorePanels and fixtureDescriptor are copied per workspace test file | 1 | 8 | -140 |  |
| H2-6 | medium | Two layout-restore cases are pinned twice, and restore fixtures are written out twice each | 2 | 5 | -130 |  |
| H2-7 | medium | Nine tests assert the absence of menu items that no longer exist | 8 | 2 | -70 |  |
| H2-8 | low | 'Delete project' is tested eight times over an item the row adds unconditionally | 2 | 5 | -65 |  |
| H2-9 | medium | Ten or so tests are strict subsets of a neighboring test | 2 | 5 | -165 |  |
| H2-10 | medium | Desktop/mobile, favorite/archive and grouping variants are cloned test bodies | 3 | 5 | -300 |  |
| H2-11 | low | .edge files are line-number coverage leftovers with copied harnesses | 7 | 5 | -50 | -100 |
| H2-12 | medium | CSS module classes and DOM order used as test oracles | 6 | 17 | -100 |  |
| H2-13 | medium | Assertions on toast sentences and watch wording | 6 | 17 | -45 |  |
| H2-14 | medium | Three titles promise behavior the test never checks, including list wraparound | 8 | 2 | 0 |  |
| H2-15 | low | Mobile-search palette journeys run on real timers and pack several tests into one | 9 | 18 | +20 |  |
| H2-16 | low | Key rebindings are undone in the test body, so one failure leaks into later tests | 9 | 2 | -8 |  |
| H2-17 | low | Eleven pure adapter tests sit in the Rail render suite | 7 | 18 | 0 |  |
| H2-18 | low | Functions from the shared client package are tested in the web shell | 4 | 4 | -5 |  |
| H2-19 | low | About fifteen default session-summary builders and five hand-written settled-resource wrappers | 1 | 14 | -90 | -120 |
| H2-20 | low | Local deferred, observer, scroll and matchMedia stubs where kits exist | 1 | 9 | -70 | -90 |
| H2-21 | low | routing and useIsMobile tests should be tables | 3 | 14 | -110 |  |
| H2-22 | low | Review-round labels, issue numbers and orphan comments | 7 | 19 | -55 |  |
| H2-23 | low | Unused fetch stub, doubled resets and a compatibility prop on SessionMenu | 5 | 3 | -35 |  |
| W-1 | high | Copied browser geometry makes menu.test.tsx 7,315 lines | 1 | 11 | -1900 |  |
| W-2 | high | hubEndpointConfig.test.ts spends 22 of its 25 seconds testing its own probe | 9 | 1 | -140 |  |
| W-3 | medium | The finished one-time import rewriter is still here with its tests | 5 | 3 | -931 |  |
| W-4 | medium | Seven virtual list tests rebuild the scene helper by hand | 1 | 11 | -420 |  |
| W-5 | medium | Navigation store tests live in the notifications test | 4 | 4 | -155 |  |
| W-6 | medium | HoverCard and Tooltip repeat scenes and hook timing | 2 | 7 | -150 |  |
| W-7 | medium | Sheet repeats the Dialog contract and hides scenarios inside large tests | 2 | 7 | -50 |  |
| W-8 | medium | Class-name checks stand in for behavior in about 30 widget tests | 6 | 17 | -200 |  |
| W-9 | medium | The setext performance test carries a wall-clock limit it does not need | 9 | 1 | -4 |  |
| W-10 | low | Copied layout stubs and hand-built popout frames | 1 | 11 | -85 |  |
| W-11 | low | Comments describe deleted tests, and names carry review history | 7 | 19 | -80 |  |
| W-12 | low | Dev page tests check page copy and counts | 6 | 3 | -185 |  |
| W-13 | low | The editorial preview tests mostly test the preview's own fixture | 5 | 3 | -145 |  |
| W-14 | low | Two pure functions are tested one input at a time | 3 | 11 | -120 |  |
| W-15 | low | Source-scan tests repeat a file walker and test their own detector | 5 | 11 | -20 |  |
| W-16 | low | A popout-move test waits on a real 40 ms timer | 9 | 1 | +2 |  |

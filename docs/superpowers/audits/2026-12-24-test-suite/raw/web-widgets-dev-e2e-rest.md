# web-widgets-dev-e2e-rest: widget, dev page, notification, script and browser tests

Scope: 184 files, 42,361 lines, all under `cmd/evener-hub/frontend/` at commit e07fce9ff7. Paths below are relative to that directory. `W/` means `src/widgets/`; `repo:` means the repository root.

## Health

Behavior coverage of the widgets is strong and the browser suite is small and well aimed. The problems are concentrated:

1. `menu.test.tsx` is 7,315 lines because 92 tests each write out the same fake browser geometry. It holds 17% of this slice.
2. One dev-config test file spends most of its time testing its own probe script. It is the second-slowest file in the web suite.
3. A finished one-time migration script still carries 931 lines of tool and tests.
4. Many widget tests assert CSS class names, which the web testing guide bans, and dozens of comments describe tests that have been deleted.

No product defects were found.

Nothing was run: no tests, builds or benchmarks. Durations come from a CI report already on disk (`web-vitest-report-51601585507-1`). They are test durations summed over parallel files, not wall time. Line changes are estimates.

### What was read

- **In full:** all five browser specs with their helpers and config, `useLongPress`, `editorial-preview.test.mjs`, `boundary.test.ts`, `TypeSpecimen`, `setextGate`, `hubEndpointConfig` and its probe, `measuredKeys`, `virtuallist.measurementLifetime`, most `testSetup*` and guard tests.
- **In part:** `menu` (about 2,900 of 7,315 lines), `virtuallist` (about 2,300 of 3,290), `hovercard`, `sheet`, `dialog`, `tooltip`, `useFloatingLabel`, `notifications/index`, `segmentedcontrol`, `package-test-files`, `streaming`, `App`, `button`, `iconbutton`, `card`, `statusdot`, `diffblock`.
- **Titles or grep only:** `modelCatalog`, `directorypicker`, `tree`, `focusscope`, `shellCommand`, `mermaid`, `collectioneditor`, `keybindings/*`, `transcriptDisplay/*`, `listrow`, `rehome`, `segments`, `toast`, most of `markdown`, `notifications/{title,favicon,leader,channels,attention}`, the smaller widget tests, and the remaining `scripts/*.test.mjs`. No finding claims a duplicate in these.

## Inventory

| Area | Largest files (lines) | State |
| --- | --- | --- |
| Overlay widgets | menu 7,315; hovercard 1,747; sheet 1,447; useFloatingLabel 539; tooltip 472; popover 467; dialog 461 | Good scenarios, heavy copied setup |
| Lists | virtuallist 3,290 plus prepend, lifetime, keys; tree 552; listrow 318 | Shared scene helpers exist; seven tests bypass them |
| Markdown and media | markdown 922; mermaid 424; segments 397; streaming 333; setextGate 133 | Good; streaming is a table written as tests |
| Form controls | textarea 515; segmentedcontrol 493; radiogroup 290; button 305; iconbutton 259; select 207; switch 187; input 179 | Good; some class-name checks |
| Notifications | index 1,023; attention 244; channels 212; title 134 | Some tests belong to the navigation store |
| Test setup and guards | about 1,100 lines plus requireclass-contract 397 | Protects the runner; some checks test the checkers |
| Dev pages | DevHarness 251; hubEndpointConfig 128; editorial preview 241; mockup and gallery tests | Mostly smoke tests plus copy checks |
| Build scripts | package-test-files 584; rewrite-package-imports 471; editorial-preview 229 | One dead tool |
| Browser specs | 13 tests, 516 lines with helpers | Healthy, inside the documented budget |

## Findings

### High

**1. Copied browser geometry makes `menu.test.tsx` 7,315 lines** (missing-kit, about -1,900)

- 92 tests stub `getBoundingClientRect`. Together they carry 2,243 setup code lines before `try` and 416 lines of `finally`.
- Counts: 90 copies of `Object.getOwnPropertyDescriptor(window, "innerHeight")`, 89 matching restores, 19 fake `visualViewport` blocks, 9 `FiringResizeObserver` classes, 8 `CapturingMutationObserver` classes, 62 calls to `stubPopupLayoutBox`.
- Examples opened: 403-458, 574-637, 645-727, 751-809, 827-860. The first 13 tests (7-908) sit above the import block, and `captureFrames` (3208) and `stubPopupLayoutBox` (7186) are defined mid-file.
- Fix: add `W/menu/menuTestHarness.tsx` with `stubMenuLayout({ trigger, rail, popup })`, `stubWindowSize`, `stubVisualViewport`, `captureResize`, `captureMutations` and `renderRailMenu`, all restored through `onTestFinished`. Convert in place first. Then move whole tests into rail and dismissal, viewport, popup layout, keyboard and items, and popout files, checked with `scripts/ops/test-inventory.sh`.
- Keep every scenario. Paired tests pin opposite branches: "a scroll correction after a resize clipped the trigger leaves the menu open" mirrors "a correction that clips the trigger dismisses...".
- Mutation proof: make a layout change never dismiss, then make every correction dismiss. The same named tests must fail before and after.

**2. `hubEndpointConfig.test.ts` spends 22 of its 25 seconds testing its own probe** (over-testing, about -145)

- The file takes 25.1 s of the web suite's 583.7 s total and is its second-slowest file. The rest of this slice's Vitest files total 39.4 s.
- Five results test only the harness in `hubEndpointConfigProbe.mjs`: "bounds a silent nested config loader" (6.1 s), "times out a silent WS backend" (2.6 s), "terminates a Vite child when graceful shutdown stalls" (2.6 s), and "bounds the outer probe..." at 0 ms and 3,500 ms (3.6 s and 7.2 s). They total 22.2 s. Each waits out a real timeout. None reaches `vite.config.ts` behavior that the other tests miss.
- `repo:docs/developing-evener/testing.md` bans tests of test-only helpers.
- Fix: delete the tests at 55-59 and 88-127 with `expectClosed`, and drop the probe's `outerStall`, `cleanup`, `EVENER_PROBE_STALL_CONFIG`, `proxy-stall`, `proxy-shutdown-stall` and `proxy-outer-stall` modes. Keep the probe's own timeouts and its forced kill, so a hung child still cannot leak. The four refused values can also drop to one, because `repo:testdata/hubendpoint/origins.json` already feeds the same cases to the parser's own test.
- Survivors: the default, the refused values, the retired setting, and "routes real HTTP and WS requests to the resolved origin and rewrites WS Origin".
- Mutation proof: drop the `Origin` header rewrite and change the default origin in `vite.config.ts`. The survivors must fail.

### Medium

**3. The one-time import rewriter is still here with its tests** (dead-code, -931)

- `scripts/rewrite-package-imports.test.mjs` (471) tests `repo:scripts/sdk/rewrite-package-imports.mjs` (460). The script's header (2-12) says it is "the one-time rewrite, not a gate" and names `make lint-package-imports` as the standing check.
- Outside old audit and handoff notes, only its own test refers to it. The 2026-10-25 debt audit also recommended deleting both (`build-gates-scripts-20`).
- Fix: delete both. Keep `package-import-paths-check.sh` and the module helpers that other tools import.

**4. Seven virtual list tests rebuild the scene helper by hand** (duplicate-helpers, about -500)

- `W/virtuallist/virtuallist.test.tsx` 1949, 2048, 2148, 2372, 2484, 2589 and 3048 inline the geometry, frame hold, reading point, render, `current` and `scroll` code that `renderCrossingRow` (1529) already provides. The file has 14 `let instance: Virtualizer` declarations and 9 `const scroll = async` copies.
- 1949 and 2048 differ only in entry boxes, scroll offsets and expected values. They pin different positions (the earlier leaf far away, and within one leaf height), so both rows stay in a table.
- 3048 has an `armed` estimator probe and should use the shared mount only.
- Fix: let `renderCrossingRow` take `entryBoxes`, `renderRow`, `readingPoint` and `ios`. Fold 1949 and 2048 into a two-row table and convert the rest.
- Mutation proof: remove the deferred-correction drop, then the leaf check for growth below the reading line. The table and the "leaves a forward reader where they are" tests must fail.

**5. Navigation store tests live in the notifications test** (duplicate-tests, about -150)

- `src/notifications/index.test.ts:261` and `:318` both assert the manifest read. `src/stores/navigation/binding.test.ts:44` asserts the same call exactly.
- `:558` (first half) matches `repo:appwire-client/typescript/state/navigation/store.test.ts:1679`. `:584` overlaps `store.test.ts:1222`, but also sends a stale notification.
- `:241` tests the file's own reset helper.
- Titles say "v2" while the assertions expect "v3". `:292` matches error copy, which the testing guide bans.
- Fix: delete `:241`, `:261` and `:318`. Move `:281` and `:292` to `binding.test.ts`, with `:292` checking `mode` and no calls. Move the new-generation "reloads exactly once" half of `:558`, and the stale notification part of `:584`, beside the store tests. Use the existing `navigationInitialize()` for the repeated handshake literal.
- Mutation proof: make the binding skip its first read (binding :44 fails); reload on equal sequence (store :1679 fails).

**6. HoverCard and Tooltip repeat scenes and hook timing** (duplicate-tests, about -230)

- About ten HoverCard tests (307, 329, 444, 469, 589, 691, 787 and others) write out the same bubbling wrapper, two lint suppressions and trigger.
- `hovercard.test.tsx:566` (a trigger's own click is swallowed) is the second half of `:388`.
- Tooltip `:72`, `:88`, `:242` and `:259` repeat `W/hovercard/useFloatingLabel.test.tsx` `:68`, `:84`, `:157` and `:174`.
- Fix: one `renderPressCard()` helper. Delete `:566` with `:388` as survivor. In Tooltip, delete `:72`, `:242` and `:259`, and keep one hover and one focus test.
- Keep `:418` (pointer cancel), `:787` (leave option wiring) and `:1278`, `:1404`, `:1428` (listener ownership). The hook tests do not cover those.
- Mutation proof: remove capture-phase click handling in HoverCard (`:388` fails); remove scroll dismissal in the hook (`useFloatingLabel` `:157` fails).

**7. Sheet repeats the Dialog contract and hides scenarios inside large tests** (duplicate-tests, about -120)

- Both widgets render `W/dialog/OverlayPanel.tsx`. Sheet 24, 79, 93, 102, 114, 128, 141 and 153 repeat Dialog 54, 63, 77, 93, 124, 173, 199 and 236.
- The swipe tests at 567, 625, 878, 977, 1053 and 1249 bundle several numbered scenarios each. The first failure hides the rest. 1053 runs for about 170 lines.
- `:33` "defaults to side=right" checks only that a class name is not empty, so a wrong default passes. `:471` claims header alignment and `:776` claims `touch-action: none`; neither checks it.
- Fix: keep one Sheet test for modal role, label and close wiring, and delete the other seven. Split the swipe tests with a `renderBottomSheet()` and `swipe()` pair. Compare the default panel's class with an explicit `side="right"` panel, and retitle the other two.
- Mutation proof: change the default side (the new `:33` fails); remove the scrim drag guard in OverlayPanel (Dialog :173 fails).

**8. Class-name checks stand in for behavior in about 30 widget tests** (weak-oracle, about -250, cross-cutting)

- `repo:docs/developing-evener/web-testing.md` bans asserting CSS class names. Styles are stubs here, so these tests restate a prop-to-class map.
- Files with the most class assertions: diffblock 21, segmentedcontrol 11, card 11, sheet 11, markdown 10, menu 9, meter 8, dialog 8, chip 7, button 7.
- Clear deletions: card 23-85, input 156 and 166, textarea 126-153, dialog 378 and 397, segmentedcontrol "wrap layout" and the class half of "stacked detail".
- StatusDot's family map is asserted in a loop at 34, again at 148, and in Cadence's own loop. Keep 148, the only check that the two widgets agree.
- DiffBlock classifies lines, which is behavior. Expose the kind as a data attribute and assert that.
- `src/styles/requireclass-contract.test.ts` still catches references to missing classes. A wrong prop-to-class mapping would then be caught only by visual review, which is where the guide puts it. That trade needs saying in the PR.

**9. The setext performance test carries a wall-clock limit it does not need** (flaky-risk, about -4)

- `W/markdown/setextGate.test.ts:28-39` asserts `elapsedMs < 5000`. The same test already asserts `pinnedProbes === 0` and more than 16,000 skipped probes, which prove the gate worked and do not depend on host load. It took 1.4 s in CI.
- Fix: delete the clock lines and lower the item to 2,000 lines with a matching probe count.
- Mutation proof: disable the gate. `pinnedProbes` must fail the test.

### Low

**10. Copied layout stubs and popout frames** (duplicate-helpers, about -100)

- `restoreOwnProperty` is defined identically at tooltip 351, popover 256 and hovercard 1191, with hand-saved `offsetWidth` and `offsetHeight` descriptors at each use. `vi.spyOn(HTMLElement.prototype, "offsetWidth", "get")`, as menu does, needs no restore helper.
- tooltip 447, focusscope 246 and 275, and clipboard 74 build an iframe that `appendPopout` (`W/internal/popoutTestUtils.ts`) already provides.

**11. Comments describe deleted tests, and names carry review history** (docs, about -90, cross-cutting)

- Orphaned stylesheet comments: sheet 207-210 and 266-276, dialog 370-373, disclosure 9-11, chevron 11-13, loader 82-92, button 55-65, 107-108 and 251-259, iconbutton 199-206, diffblock 62-65, and markdown 738-739 ("the rule itself is read off disk").
- About 60 comment lines cite review tools, fix waves or issue numbers. Five are test names: `W/markdown/streaming.test.ts` 207, 212, 217 and 222, and `W/modelCatalog/modelCatalog.test.tsx:102`. AGENTS.md puts that history in commit messages.
- Fix: delete the orphans, retitle the five tests, and keep only the invariant from each remaining comment.

**12. Dev page tests check page copy and counts** (over-testing, about -170)

- `src/dev/TypeSpecimen.test.tsx` (66) counts each label twice. "prose 16" is checked by both 28 and the table at 36.
- `src/dev/gallery-sections/segmentedcontrol.test.tsx` (90), `disclosure.test.tsx` (34) and `src/dev/surface-sections/transcript-disclosures.test.tsx` (41) pin what the demo pages contain.
- Fix: replace each with a mount check. Keep WidgetGallery's completeness test and SurfaceGallery's mount-each test.
- Ask Jesse: `src/dev/PluginsMockups.tsx` (1,650 lines) and its 72-line test mock up a feature that has shipped. The earlier ruling to delete finished mockup harnesses did not name this one. Retiring it would remove about 1,700 more lines.

**13. The editorial preview tests mostly test the preview's own fixture** (over-testing, about -145)

- `src/dev/editorial-preview/boundary.test.ts` (139) drives only the scripted fake client and asserts on its own data.
- `scripts/editorial-preview.test.mjs:227` checks a counter kept by the tests above it.
- Fix: delete both. `fixture.test.tsx` still opens the fixture through the real AppShell.
- Ask Jesse whether the preview as a whole is still used. `repo:docs/web-ui/editorial-preview.md` describes a one-off panel.

**14. Two pure functions are tested one input at a time** (organization, about -200)

- `W/markdown/streaming.test.ts` has 54 tests, nearly all a single `expect(closeOpenMarkdown(input)).toBe(output)`.
- `scripts/package-test-files.test.mjs:267-385` has ten `describeCwdRelativeReads` tests that differ only in source text and expected line.
- Fix: named rows in `test.each` for the first and a loop over cases for the second. Keep every input.

**15. Source-scan tests repeat a file walker and test their own detector** (over-testing, about -80)

- `src/testCleanupHygiene.test.ts:35`, `src/testFlushScopeHygiene.test.ts:49`, `src/motion/import-boundary.test.ts:31`, `scripts/connectDialogChunkGuard.test.mjs:30` and `src/styles/requireclass-contract.test.ts:33` each define a recursive walker.
- Fix: share one walker among the four TypeScript files. Keep all five gates. Trim detector self-tests only where a real violation would still show the detector works.

**16. A popout-move test waits on a real 40 ms timer** (flaky-risk, 0)

- `W/internal/useOwnedDocument.test.tsx:65` sleeps for 40 ms against the hook's own short timer. The next test in the file already uses fake timers for the same step. Use them here too.

**17. Small overlaps in the browser specs** (duplicate-helpers, about -40)

- Directory-picking steps in `e2e/provider-availability.spec.ts` repeat `startSession` in `e2e/helpers.ts`. The form-scroller probe is copied between `navigation-and-surfaces.spec.ts` and `responsive-smoke.spec.ts`. Extract both. Keep all 13 tests.

## Coverage notes

- Every widget directory has at least one test file.
- `useSheetSwipe` (481 lines), `OverlayPanel` (339), `floatingBubble` (258), `useDirectoryListing` (161), `pickerTrigger` (131), `rovingRadio` (123) and `useListbox` (89) are not imported by any test. They are exercised only through the widgets that use them. This is an import check, not a coverage measurement, and is not a finding.
- No coverage number was measured for this slice.

## Recommended sequence

1. Delete the probe self-tests (2) and the import rewriter (3). Both are small, independent changes, and the first gives the largest speed gain.
2. Remove the wall-clock limit (9) and the real timer (16).
3. Convert `menu.test.tsx` to a harness in place (1), then split it in a second PR.
4. Fold the virtual list copies (4).
5. Sheet, HoverCard and Tooltip together with the shared layout stubs (6, 7, 10).
6. Move the navigation tests (5).
7. Class-name checks and orphaned comments, by widget group (8, 11).
8. The remaining low findings as each area is touched. Put the mockup and editorial preview questions to Jesse first.

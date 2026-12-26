# Test audit slice: web-transcript-pane-2

72 files, about 26,600 lines, under `cmd/evener-hub/frontend/src/panes/`. `T/` below means `session/transcript/`.

## Health

The tests exercise real renderers, stores and a fake wire client, and they catch real behavior. The problem is accretion. Several files hold one long-hand test per review comment, with the same mount block pasted each time. Three checks cannot fail for the reason they claim. The largest file, `T/transcriptAnchors.test.tsx`, is 3,160 lines, over the 2,500-line topic-file guide. No product defect was found.

### What was read

- **Read in full:** all the large files (transcriptAnchors, jobWatch, toolRowGrammar, subagentModule, taskCard, useTranscript, jobTools, transcriptRows, shellTool, displayHtml, agentFileLinks, agentEntityLinks, JobLog, UserMessageItem, Transcript, sandboxEscalation, jobLogWindow, jobLogReader), the remaining tool and message tests, and the shared test utilities.
- **Read except for headers:** the opening imports and fixtures of editTools, webTools, useEntityView, transcriptStreamedVsFresh and WarningItem were only partly viewed; every test body was read. jobTools.edge was read nearly in full.
- **Outside the slice:** only the matching parts of the `appwire-client/typescript` tests, `threadTestUtils.ts` and the relevant production files.
- **Not done:** no tests were run. Line savings are estimates. No timing was measured.

## Inventory (files of 300 lines or more)

| File | Lines | Tests |
|---|---|---|
| T/transcriptAnchors.test.tsx | 3160 | 54 |
| T/tools/jobWatch.test.tsx | 1994 | 95 |
| T/toolRowGrammar.test.tsx | 1883 | 97 |
| T/tools/subagentModule.test.tsx | 1823 | 57 |
| T/useTranscript.test.ts | 1770 | 42 |
| T/tools/taskCard.test.tsx | 1553 | 72 |
| T/transcriptRows.test.ts | 1348 | 45 |
| T/tools/jobTools.test.tsx (+ .edge, 280/11) | 1250 | 74 |
| T/tools/shellTool.test.tsx | 1126 | 67 |
| T/tools/displayHtml.test.tsx | 969 | 30 |
| T/messages/agentFileLinks, agentEntityLinks | 906, 866 | 42, 35 |
| transcript/JobLog.test.tsx | 810 | 37 |
| T/messages/UserMessageItem.test.tsx | 702 | 37 |
| transcript/Transcript.test.tsx | 609 | 17 |
| T/tools/sandboxEscalation.test.tsx | 607 | 35 |
| transcript/jobLogWindow, jobLogReader | 514, 455 | 31, 20 |
| T/tools/editTools, compactContext | 456, 424 | 25, 21 |
| T/useEntityView.test.tsx | 418 | 9 |
| T/tools/linkTools, memoryTools, askUser, runCodeTool, worktreeTool | 393, 386, 366, 345, 313 | 22, 15, 18, 13, 30 |
| T/openTranscript.test.tsx | 340 | 13 |

The other files are under 300 lines each.

## Findings

### 1. transcriptAnchors.test.tsx repeats its mount scaffold and is over the size guide (high, missing-kit, about -750)

`installTranscriptGeometry(` appears 33 times and `resetTranscriptViewRegistryForTests()` 40 times. A typical test (778-848) builds a geometry literal, a list ref, a `<TranscriptBody ... surface="readOnly">` closure, a `renderMeasured` call, a port null check and a try/finally teardown around about ten lines of behavior. Fixtures are re-typed too: `notice(id)` at 947, 1046, 1140, 1409, 1508; `turnWith` at 796, 869, 954, 1053, 1246, 1416, 1515.

Plan: first split by topic, moves only: reader input (69-500), registry (502-613), prepend and regroup (778-2093), `readingPointOffset` (2095-2153), width reflow (2155 on). Then add `mountReadingBody({ geometry, turns, config })` to the existing `T/transcriptReaderTestUtils.tsx`, returning port, rerender, notify and dispose. Table the prepend tests: expanded (778, 928, 1024, 1228) and collapsed (1308, 1393, 1585).

Proof: every case stays as a row. Disable anchor correction for each group kind in turn and see that row fail.

### 2. jobWatch.test.tsx is one test per review comment (high, over-testing, about -900)

95 tests, 73 uses of `d.body!`, about 50 lines carrying review labels ("RoboRev PR #954", "finding M2", "8a56741 finding 4"). Most are (args, raw) to contains/excludes.

| Remove or fold | Survivor | Carry over |
|---|---|---|
| 1852 ended inspect, no condition | 1751, second half, same fixture and same two assertions | nothing |
| 860 ended rows not buttons | 315, same `LIST_RAW`, same summary checks | the "ended" text and the click on the ended row |
| 877 unparsable condition not a button | 902, same fixture | the `summary` null check |

Plan: tables for summary, create body, inspect body and list row, using one `watchBody(args, raw)` helper. Rename by behavior and drop the labels and the "TDD RED" header (line 4). Lines 135-137 assert card CSS classes; drop them.

Proof: for each removed test, break its branch (end-reason words, ended-row disclosure) and see the survivor fail.

### 3. toolRowGrammar.test.tsx writes a small state table long-hand (medium, over-testing, about -500)

The "two-level" block (1245-1636, about 20 tests) repeats the same nine-prop `<ToolRow>`. 1548 restates 1308's state and adds only the missing `aria-controls`; 1527 completes 1374.

Plan: `renderTwoLevel(overrides)` plus a table over `summaryOpen` x `expanded`; keep the click tests separate. Fold the four `trailingAfter` fallbacks (840, 866, 898, 924) into one table and keep all four rows. Fold 1171 and 1176 (null and false status).

Proof: change `startsWith` to `includes` in the anchor rule and see the 866, 898 and 924 rows fail; swap the two aria states and see the state table fail.

### 4. Transcript.test.tsx repeats the job-log tests (medium, duplicate-tests, about -230)

Lines 211-609 mount `<Transcript>` with a hand-typed output response to retest what `JobLog.test.tsx` and `jobLogReader.test.ts` cover.

| Transcript.test.tsx | Survivor | Carry over |
|---|---|---|
| 237 full command above output (same command string) | JobLog:104 | the `jobs/get` params check |
| 369 metadata read fails | JobLog:150 | nothing |
| 573 refresh refetches | JobLog:330 | nothing |
| 523 daemon ignores beforeBytes | jobLogReader:151 | the visible status and gap marker, as one JobLog test |
| 545 no output yet | JobLog:139 (asserts the `empty` row) | nothing |

Keep 211 (routing and no `thread/read`), 275 (result labels), 325 (another owner's equal job id; JobLog:169 changes the job, not the owner), 393, 417, 448, 560 and 598, moving the pure JobLog ones to JobLog.test.tsx. Keep the four legacy migration tests (89-150).

Proof: route `job:` refs to `thread/read` and see 211 fail; drop the refresh handler and see JobLog:330 fail.

### 5. useTranscript.test.ts sleeps on the real clock (medium, slow, about -90)

The two `test.each` blocks at 1586 and 1686 call `vi.useRealTimers()`. Their `withdrawSurvivor = true` rows each `setTimeout(resolve, 1500)` (1649, 1736) to prove no retry happens: 3,000 ms of fixed sleep. The other waits poll up to 100 x 25 ms for a paced retry (1650, 1656, 1737, 1743). Proving absence with a wall-clock window also passes if the retry is merely late. The two blocks share most of their scaffolding.

Plan: share one driver for the held first page, retry box and settle loop. Use `useTestDrivenFakeTimers`, already used at 299, and advance past the pacer. These tests also use the IndexedDB entry cache, so switch the clock after the cache work settles, or fake only the timers the pacer uses. Check this before committing to it.

Proof: leave the withdrawn demand registered and see the `true` rows fail.

### 6. useTranscript.test.ts repeats setup and four contained tests (medium, duplicate-helpers, about -280)

`connectReadyFakeClient()` appears 37 times and `nextCursor: undefined` 23 times, usually with the same thread/read and ensureThread block. `flushUntil` is copied, by its own comment (31-33), and `stores/threadsSessionActionsTestUtils.ts:42` already exports one.

- 851 "a successful fetch leaves olderError null" is contained in 874, which ends with a successful retry.
- 667 and 805 only assert initial values, which 694 and 874 pass through.
- 726 and 753 pin different guards (same tick, and already in flight). Keep both as rows.
- 824, 848 and 890 match exact error copy. Assert non-null, and for 832 that the message differs from the page-fetch one.

Plan: local `trackedThread({ olderCursor, turns })` and `heldPage()`. Proof: stop clearing `olderError` and see 874 fail.

### 7. subagentModule.test.tsx: repeated mounts and a split unit test (medium, duplicate-helpers, about -330)

About ten tests rebuild the client, `thread/read` handler, connect and render (645, 670, 693, 732, 1026, 1062, 1540, 1693 and others). `classifyJobStatus` is tested at 104-130 and again in `subagentModuleStore.edge.test.ts` 57-71. The edge copy adds `""`; this one adds `command_exited_nonzero`, `command_killed` and an unrecognized value.

Plan: `mountDelegateCard({ child, item })` in this file; one classification table in the store test with the union of both value lists. Move the `ToolCallItem` render tests out of `subagentModuleStore.test.ts` into this file, then fold `.edge` into the store test. Fold 214/222 (summary is the description, not the task).

Proof: map `command_killed` to `unknown`, then `""` to `running`, and see the table fail each time.

### 8. taskCard.test.tsx is five tables written out (medium, over-testing, about -450)

72 tests. Groups: folded line (469-690), settled-slot ordering (810, 849, 884, 1115, 1154), note position on raw and fallback paths (921-1090), omitted outlines (189-228), footer progress (1258-1302). Lines 734, 735, 805-807, 1219 and 1222 assert class substrings such as `descStruck`.

Plan: one table per group; every input stays as a row. Replace class checks with the existing `data-touch` value, or drop them. Keep 1202-1204, which pin visually hidden status text.

Proof: compare stamps as strings and see the 810 and 849 rows fail; drop the note carry and see the 946 and 1090 rows fail.

### 9. jobTools tests: coverage-named edge file and long-hand status cases (medium, organization, about -400)

`jobTools.edge.test.tsx` says it closes "remaining uncovered lines" and cites line numbers. Its behaviors are real (copy feedback, no clipboard, malformed lists, footer parsing). In `jobTools.test.tsx`, 226, 251 and 264 check pill tone that the table at 299 already covers by status, and 573, 588 and 603 are one diagnostic table.

Plan: move the edge tests into `jobTools.test.tsx` by feature and delete the file. Table the job_status and delegate_send response cases. The 299 table already has an idle lifecycle row with the danger tone, which is what 264 checks.

Proof: give idle the running tone and see the table fail; remove the clipboard guard and see the moved test fail.

### 10. Every tool test copies the same item factory and body render (medium, missing-kit, cross-cutting, about -350)

32 test files under `src/` declare `function item(overrides: Partial<ItemModel>)`; 17 are in `T/tools`, and 22 of the 32 have the identical `commandExecution` body. `body!` appears 280 times in `T/tools` tests. `runCodeTool.test.tsx` has no factory and types the literal 14 times. `notesTools.test.tsx` already has the right local shape (`renderBody`).

Plan: `T/tools/toolTestUtils.tsx` with `toolItem(overrides)` and `renderToolBody(name, overrides, props)`. Adopt it file by file with findings 2, 7, 9, 11 and 13. No coverage changes.

### 11. shellTool.test.tsx retests appwire-client (medium, duplicate-tests, about -170)

Seven `toolExitCode` tests (93, 97, 101, 110, 122, 187, 194) call the function imported from `@evener/appwire-client`. `appwire-client/typescript/toolSummaries.test.ts:350-366` covers typed first, footer, buffered trailer, clean, footer-less and non-shell. Carry one row over: typed nonzero with no footer (194).

Also: 557 repeats what 74 and 87 assert about the summary. The `stripRedundantCd` tests (564-590) test an appwire-client function and have no other home; move them to `toolSummaries.test.ts`. The ANSI edge cases (417-458) overlap `appwire-client/typescript/ansi.test.ts` in rules but go through the retained-tail boundary, so keep them unless that boundary is covered elsewhere.

Proof: make the footer win over the typed code and see the appwire test fail.

### 12. One shellTool test depends on the wall clock (low, flaky-risk, 0)

Test 913 computes `startedAt` from the real `Date.now()` and expects the rendered digits `[8, 0, 5]`, where 0 is seconds. If more than a second passes before the strip renders, it reads 1. Fix: `useTestDrivenFakeTimers()` with a fixed system time.

### 13. Per-tool summary tests repeat the shared summary table (medium, duplicate-tests, about -250)

The words live in `appwire-client/typescript/toolSummaries.ts`, whose test has recorded-call tables (25-75, 395-402) and worktree cases (234-265). `worktreeTool`, `fsTools`, `webTools` and `editTools` repeat exact English.

- `fsTools:75` is the same input and expectation as `fsTools:14`. Delete it.
- `fsTools:141` (autoExpand is defined) is contained in 146.
- "reads straight from a settled item's own argumentsJSON" appears in six files (fsTools:281, webTools:111, editTools:82, shellTool:200, jobTools:621, useSkillTool:53). Each is an ordinary summary call with an output set. Delete where another test already sets both arguments and output; fsTools:14 and webTools' first test do.

Plan: move cases the shared tests lack (`base_ref`, `force_dirty` on remove, plain `force`, clip lengths, `path` fallback) into `toolSummaries.test.ts`, then keep one wiring check per descriptor, as `memoryTools.test.tsx` does. Move first, delete second.

Proof: break each moved branch in `toolSummaries.ts` and see the moved row fail.

### 14. The barrel registration tests cannot fail (medium, weak-oracle, about -10)

`T/tools/index.test.ts` loops over 20 names and asserts `.body).not.toBe(RawToolOutput)`. The fallback body is `defaultToolBody` (`toolRenderers.ts:271`), so an unregistered tool passes too. The same file's later tests use the right comparison. `T/toolRenderers.test.ts` makes the same weak check for the fallback itself. `worktreeTool.test.tsx:307` imports the barrel after the module was already imported directly, so it passes with the barrel line removed.

Plan: compare with `defaultToolBody`, and add job_watch, run_code, display_html, manage_worktree, find_session_transcripts, urls_add, urls_remove and the memory tools. Delete worktreeTool:307. In `toolRenderers.test.ts` assert `toBe(defaultToolBody)`.

Proof: remove each import line from `tools/index.ts` in turn and see the loop fail. Some descriptors may not set `body`; check those by another field.

### 15. The fold-policy test claims completeness it does not check (low, coverage-gap, about +8)

`T/toolFoldPolicy.test.ts` says "Pin every registered tool's value here". It omits `run_code` and `display_html` (both `never`), which no other test in this directory pins. `job_watch` is only covered by the generic `job_anything_else` row, though it has its own descriptor. The memory tools are pinned in memoryTools:90. Add the three names and correct the comment.

### 16. displayHtml.test.tsx ignores its own helpers (medium, duplicate-helpers, about -200)

`stubAtomicMoves` (140) and `stubFallbackBrowser` (156) exist, but 421, 487 and 537 write the stubs inline. The inline versions at 487 and 537 omit the connected-node check the helper enforces, so they are looser than the browser. `fetch` is stubbed by hand 15 times beside a shared helper, and the wait-for-iframe block is repeated about nine times.

Plan: use the helpers everywhere. No test removed. Proof: move a detached frame and see 487 and 537 fail.

### 17. sandboxEscalation.test.tsx repeats one mount (medium, duplicate-helpers, about -200)

Most rail and hook tests repeat connect, `thread/read`, `ensureThread`, render and emit. 296 and 318 are the same rejected resolve with different assertions; merge them. The keydown negatives (534, 546, 558, 582, 590, 600) are one table; keep every row.

Plan: `mountRail(escalations)`. Proof: drop the `isComposing` check, then the 229 check, and see one row fail each time.

### 18. Wire Thread and ThreadModel fixtures are copied (medium, missing-kit, cross-cutting, about -170 in this slice)

`src/threadTestUtils.ts:39` exports `testThread`, yet 13 other files declare their own. In this slice: `useTranscript.test.ts:38`, `sandboxEscalation.test.tsx:42`, `Transcript.test.tsx:42` (the three are identical) and `heldSteerTestUtils.ts:38`, which also re-declares the capability set. The shared version adds `instanceId` and `mutationStateAuthoritative`, so check each file when switching, or use `wireThread`, which matches the three copies.

The full ThreadModel literal is copied in agentFileLinks, agentEntityLinks, agentMarkdownDiagramWalk and askUser. The web-transcript-pane-1 report proposes `testThreadModel(ref, overrides)`; adopt that here.

### 19. UserMessageItem.test.tsx pins markup and classes (medium, weak-oracle, about -130)

56, 58, 123-129 compare CSS module classes and child order. 104, 109, 118, 136 and 286 all render a plain message and check its text. 247, 252 and 263 are a 0/1/many gallery table. 602 is labelled "regression pin".

Plan: one render test for speaker, text and attachments; one gallery table; drop the class and order checks. The `$$typeof` checks here (47) and in WarningItem (24) belong in the shared registry table proposed in the pane-1 report.

Proof: drop the attachments and see the gallery table fail.

### 20. Weak or mislabelled single tests (low, weak-oracle, about -15)

- `memoryTools:267` says "flat and multi-edit diffs" but renders only the flat one. Add the multi-edit case, as `editTools` does, or rename it. `memoryTools:218` covers multi-edit in general.
- `toolRowGrammar:303` says the affordance renders after the summary but asserts only that it exists. Assert document order.
- `stableEntryKey.test.ts` "prepending an older reply..." calls the same pure function twice on the same entry and never prepends anything. Delete it; the settlement test "historical prepends never bind a stream alias" covers a real prepend.
- `linkTools:275` is contained in 314 (same fixture, superset). Delete 275.
- `types.test.ts` "no longer has a hideIntent field" tests a removed field. Delete it.
- `TurnSeparator` "each segment is gated by its own pref" is contained in "Token counts on alone", which pins the full text.

### 21. taskCheck.test.tsx tests drawing details (low, over-testing, about -30)

It pins icon class names, the 16px default, stroke width and `vector-effect`. Keep `data-touch`, `aria-hidden` and the per-touch glyph mapping, which is the only check that states are not transposed. Drop the size test. Before dropping the stroke test, note its comment: a source-level check cannot see this lookup table. Ask the design-system owner.

### 22. transcriptRows.test.ts repeats its projection setup (low, duplicate-helpers, about -150)

Many tests repeat `projectThread(threadWith([...]), preset("intent"))` plus the same group-kind narrowing, and re-type `thought` and `quiet` fixtures. Add local `intentRows(turns)` and `memberIds(row)`. The cases are good; keep them all.

### 23. compactContext, webTools and editTools: small tables (low, duplicate-tests, about -160)

- compactContext: five intent tests (match, absent, different, blank description, trimmed match) and three leftover-argument tests are two tables.
- editTools: four write_file cases that show no source (failed, interrupted, inProgress, pending) are one table; keep the pending-to-settled rerender.
- webTools: the web_fetch link cases are one table.

Every case stays as a row.

### 24. Review history in test names and comments (low, docs, about -60)

39 test files under `T/` and `transcript/` carry review, kata or issue labels. Names include "kata xw3t:", "3zf8:", "mhcf:", "(finding M1)". Comments cite waves, dates and PR numbers. AGENTS.md puts history in commit messages. Clean up while folding, not as its own PR.

## Checked and left alone

- `transcriptReadingGeometryTestUtils.test.ts` tests a test helper, which web-testing.md discourages. The fake models browser frame order that the reader tests depend on, so a wrong fake would make those tests pass wrongly. Keep it.
- `useEntityView`, `openTranscript`, `transcriptStreamedVsFresh`, `rowHeightEstimator`, `toolRuns`, `analysisCache`, `roundTimingsView`, `systemGrouping`, `transcriptVisibility`, `jobLogWindow` and `jobLogReader` are focused and behavior-level.
- `reasoningFormat.edge.test.ts` (13 lines, two tests) should move into `reasoningFormat.test.ts` when that file is next touched.

## Recommended sequence

1. Fix the checks that cannot fail and the clock-dependent test (14, 15, 20, 12).
2. Remove the real-clock sleeps (5).
3. Add `toolTestUtils.tsx` (10), then fold tool files one PR each: jobWatch (2), jobTools (9), shellTool (11), subagentModule (7), taskCard (8), small tables (23).
4. Move missing summary cases to appwire-client, then trim the per-tool summaries (13).
5. Split `transcriptAnchors.test.tsx`, moves only; then its mount helper and tables (1).
6. toolRowGrammar (3), Transcript and JobLog (4), useTranscript setup (6).
7. Fixtures and the remaining files (16, 17, 18, 19, 21, 22). Drop history labels along the way (24).

For every removal, compare `scripts/ops/test-inventory.sh` before and after, and run the named mutation against the survivor. The estimates sum to about -5,800 lines. Findings 10 and 13 overlap the per-file folds, so expect somewhat less.

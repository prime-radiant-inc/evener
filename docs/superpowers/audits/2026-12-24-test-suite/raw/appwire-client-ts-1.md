# appwire-client TypeScript tests, slice 1

Scope: 77 `*.test.ts` files (31,409 lines) in `appwire-client/typescript`. Paths below are relative to that directory unless they start with `cmd/` or `mobile-native/`.

## Health

The slice is in good behavioral shape: real code under fake sockets and in-memory storage, no `.skip`/`.only`, and strong cross-language bindings (Go error constants, boot-generation table, lifecycle, attention and hub-origin corpora). Every file ran in 0.7 s or less in the supplied timing table, so speed is not the lever here. The lever is size and clarity: repeated literals, near-clones left over from review rounds, a connection harness copied between files, and copy used as an oracle. One tested subsystem (the chunk view) has no production caller.

No product defect was found. No test was run and no mutation was executed; line counts are estimates and each removal below still needs its mutation proof.

## What was read

All 77 files were opened and read. The 35 largest were read in full in a first pass; the smaller ones were read in a second pass, some with lines clipped at 140 to 170 columns. Production sources were opened only where a finding depends on them. Files outside the slice were grepped, not read, except the parts of `reasoningFormat.test.ts`, `StreamingText.tsx`, `chunkview.ts` and `testing/reducerHooks.ts` cited in finding 1.

## Inventory

Lines / test declarations.

| Group | Files |
|---|---|
| Connection | client 2566/90, reconnect 1009/39, errors 603/56, lifecycle 97/8, bootGeneration 119/6, readyGenerationFence 113/8, hubOrigin 49/2, hostRouting 136/10, pairing 210/8 |
| Transcript | currentTranscript 2357/48, reducer.history 1811/85, historyPaging 441/19, outlineParity 134/9, chunkview 172/6, findInSession 75/8, ansi 487/52, documentReadDemand 379/13, docContent 430/42 |
| Activity and steps | activityData 1668/75, activityRows 541/22, delegateDetails 412/25, delegateSteps 194/8, memorySteps 215/9, memoryContext 81/7, jobOutput 211/12, jobWatchSteps 45/3, editDiff 156/7, itemFailure 167/24, entityView 649/28, entityLinks 137/12, entityIds 70/6, approvalDecision 44/3, railSessionState 101/11, archivedListStore 526/27, disclosure 240/17 |
| Ask | askShared 724/54, askDock 507/19, deriveAskQuestions 465/27, askAnswers 125/21, askUserCorpus 23/2, reconcileBatches 133/13 |
| Composer | composerRecovery 916/25, composerInput 396/34, fileMention 894/21, fileReferences 886/46, attachmentLimits 257/33, attachmentMarkers 124/16, commandCatalog 289/11, builtinInvocation 74/10, markdownFence 42/5 |
| Settings and hub | keybindingsStore 1899/68, keybindingValidation 307/25, keybindingChord 285/33, keybindingDefaults 201/9, keybindingRegistry 193/18, keybindingOverrides 191/19, draftCheckpointPort 443/33, checkpointedDraftEditor 238/13, launchSchema 559/55, launchConfig.editor 514/25, launchConfig 171/7, launchPathListAdd 83/9, launchInherited 38/7, pathRows 338/21, credentialLabels 657/52, hubUpdate 641/36, hubOverview 278/14, hostMutations 280/18, hostDiagnostic 331/25, modelCatalogPickerRows 131/14, modelCatalogView 131/19, reasoningEffort 111/17, marketplaceSourceLabel 70/10 |
| Shared | publicExports 366/12, displayFormat 302/27, plainObject 89/7, frameworkFreeStore 62/4 |

## Findings

### 1. The chunk view is tested machinery with no production caller (dead-code, medium, cross-cutting, about -420)

`chunkview.ts:200` `appendChunk` is called only by tests. A repo grep over `appwire-client`, the hub frontend and `mobile-native` finds callers in `chunkview.test.ts`, `currentTranscript.test.ts:1978-1979` and `cmd/evener-hub/frontend/src/panes/session/transcript/messages/reasoningFormat.test.ts:66`. The test header (`chunkview.test.ts:4-16`) and `testing/reducerHooks.ts:8-12` both say so. Production uses only `pendingTextJoined` (`transcriptItems.ts:103`, `AgentMessageItem.tsx:149`, `messageText.ts:104`, `mobile-native/src/projectedRows.ts:636`, `trayLine.ts:202`), and on a plain array that is `chunks.join("")`. The proxy, its traps, the brand cache and six tests guard a state no build can produce. AGENTS.md requires a production caller for every production symbol.

Plan: reduce `chunkview.ts` to `pendingTextJoined` as a plain join; delete `chunkview.test.ts`, `testing/reducerHooks.ts` and the live-view tests in `reasoningFormat.test.ts` that exist for the view; feed plain arrays to `currentTranscript.test.ts:1978-2049` and keep its round-trip assertions; correct the stale comment at `StreamingText.tsx:37`. The alternative is to wire the view back into streaming, which needs a measured need first. This is a production deletion, so confirm with Jesse. Behavior at risk: joined pending text. Mutation: make `pendingTextJoined` drop the last chunk; `trayLine.test.ts` or the `AgentMessageItem` tests must fail, otherwise add a one-line test.

### 2. client, reconnect and the web store tests each own a copy of the connection harness (duplicate-helpers, medium, cross-cutting, about -200)

`sentFrames` (`client.test.ts:38`, `reconnect.test.ts:19`), `connectReady` (`client.test.ts:51`, `reconnect.test.ts:128`) and `flushUntil` (`client.test.ts:64`, `reconnect.test.ts:27`) are duplicated, and the reconnect comment says it is because the files share no module. `reconnect.test.ts:34-58` has a good `dialer()`/`socketAt()`/`latestSocket()`; `client.test.ts` hand-writes the same socket list, factory and guard at 474, 522, 582, 608, 682, 721, 1056, 1102, 1138, 1363, 1402, 1435, 1470, 1500, 1551 and 1597.

More `flushUntil` copies in `cmd/evener-hub/frontend/src` (grepped, bodies not compared one by one): `threads.notificationRouting.test.ts:48`, `threads.test.ts:56`, `threads.readOnlyRequests.test.ts:32`, `useThreadModel.test.tsx:183`, `useThreadModel.test.ts:26`, `threads.clientSwap.test.ts:32`, `DevHarness.test.tsx:30`, `threads.frameTimes.test.ts:32`, `taskAggregateReconnect.test.tsx:33`, `threads.entryPostCut.test.ts:70`, `Session.states.test.tsx:60`, `useTranscript.test.ts:34`, `threadsSessionActionsTestUtils.ts:42`. `threads.outlineCache.test.ts:335` has another signature.

The two copies in this slice return silently when their bound runs out, so a broken wait shows up as a confusing later assertion.

Plan: extend `testing/fakeSocket.ts` with `dialer`, `socketAt`, `latestSocket`, `sentFrames`, `connectReady`; put one `flushUntil` beside `nextMacrotask` in `testing/macrotask.ts` that throws when the bound is hit. Convert these two files, then the frontend copies. Risk: a throwing helper may expose waits that never settled; each one is a real finding to fix.

### 3. client.test.ts repeats scenarios that differ by one input, and is past the size guide (duplicate-tests, medium, about -330)

- Optional feature flags: 114-135, 137-152, 154-169 and the table at 171-188 exercise one loop over `FEATURE_OPTIONAL_KEYS`. Use one table of all six keys; `transcriptDisplaySettings` has no such row today.
- Malformed initialize replies: 209-231 and 281-297 overlap. Keep the extra top-level key, incomplete navigation and malformed navigation version rows.
- Protocol mismatch: 364-384 and 386-406.
- Terminal handshake during reconnect: 473-507, 521-558, 720-749, 1101-1129, 1137-1168 become one table over the three replies.
- 1002-1016 repeats 751-762 plus 927-938. 1216-1239 repeats 1248-1314 except that it installs no `onSubscriberError`; keep it as the no-reporter row, without the shared assertions.
- Request budgets: 1723, 1789, 1828, 1873, 1980, 2051, 2075 become one table. Keep 1746, 1901, 1952 and 2013 as they are. `trackSettled` (1860) is hand-rolled again at 1623, 1749, 1792, 1832, 2078, 2116.
- `beforeRequest` throwing sync or async: 1499-1544 and 1550-1595 become two rows.

At 2,566 lines the file is over the guide of about 2,500. Move whole blocks out: initialize decoding, history methods (2163-2566), and request budgets with resume.

Mutations: skip one optional key; accept the wrong protocol version; keep redialing after a terminal handshake; drop the per-method budget. Each must fail its named row.

### 4. reconnect.test.ts proves backoff bounds and cancel three times (duplicate-tests, low, about -60)

554-566 (base delay) and 568-591 (cap) assert "no dial at delay minus one", which the sequence test at 392-415 lacks. Add that check inside its loop and both become redundant. 653-668 and 885-902 are the same close-cancels-backoff test with a different `random`; keep 885. Mutation: fire the timer 1 ms early, then make `close()` leave the timer armed.

### 5. currentTranscript.test.ts rewrites the checkpoint round trip about 25 times (over-testing, medium, about -320)

- The encode, JSON, decode, restore chain with two null guards is written out at 208, 236, 243, 290, 337, 374, 410, 478, 512, 605, 875, 1286, 1400, 1494, 1678, 1748, 1771, 1836, 1870, 1933, 2006, 2075, 2139 and 2208. A local `roundTrip` already exists at 183; widen it and use it.
- The table callback type `NonNullable<ReturnType<typeof currentTranscriptState>>` is spelled about 30 times in 679-778 and 916-1152, and the two tables have the same body. Use one `[name, corrupt]` table with one alias.
- The ended-delegate literal is copied seven times in 916-1067 and again at 1508, 1853, 2058.
- 1161-1180 is the same payload and assertion as the row at 1068-1085. Delete the standalone test.
- 2249-2356 test `applyReadModel` and `hydrateThread`; move them to the reducer history tests. The subject here is `transcriptCache.ts`, so rename the file to `transcriptCache.test.ts` in the same move.

Mutation: disable each rejection branch the tables name; run the duplicated one first.

### 6. A currentTranscript test passes when decoding fails (weak-oracle, medium, 0)

`currentTranscript.test.ts:894` is `if (!decoded) return;`. If the decoder starts rejecting this checkpoint, "does not leak unknown schema-owned fields from nested overlay items" passes with no assertion. Sibling tests throw (878). Decide which outcome is the contract: assert `toBeUndefined()` if rejection is right, or throw on undefined if stripping is right. Mutation: make the decoder return undefined for the fixture; the test must fail.

`activityData.test.ts` has similar-looking returns (1454, 1533, 1555, 1567, 1578, 1588, 1599, 1609, 1620, 1630). Those follow a failing `expect`, so they are only noise; `assertDefined` (51) replaces them.

### 7. activityData.test.ts has an exact duplicate and one-field clones under a coverage heading (duplicate-tests, medium, about -330)

- 555-565 and 567-577 are identical apart from the name. 628-640 covers the same drop-the-sibling branch with a fractional field; keep it as a rejection row.
- Depth 64/65 is tested at 590-604 and again at 1465-1500.
- 1179-1433 is about 20 one-field rejection tests. Fold into one accept table and one reject table.
- 1046-1176 usage tests inline the delegate literal at 1059 and 1149 although `delegateUsageTree` (1020) exists.
- Two describes are named for `activityNodeID` (658, 1503). 548-553 adds only `terminal` to 526-546.

Mutation: remove each field guard in turn; the matching reject row must fail. Then raise the depth cap to 65.

### 8. Copy is used as the test oracle (weak-oracle, medium, cross-cutting, about -300)

`testing.md` forbids matching labels, error text or imported copy constants. Sites:

- `credentialLabels`: 35-124, 129-135, 156-255, 532-558, 573-580, 612-631. Assert `source` and `effective` instead.
- `keybindingsStore`: 145, 667, 678, 682, 702, 711, 726, 753, 788, 792, 815, 1125, 1132, 1493, 1578.
- `hubUpdate`: 128, 134, 169, 172, 181, 192, 227, 253, 330, 611. The same file does it correctly at 360-388.
- `delegateDetails`: 298-327, 338-354, 372. The tests driven from Go source (359-374, 390-412) already prove every code has words.
- `hostMutations`: 201-218 repeats the inputs of the typed table at 220-240; move the one unique row (committed arm without its row) there. 254-262 and 272-281 compare exported copy tables with themselves.
- `launchSchema`: 33-40, 113-126, 197-203, 260-285, 516-528, 546-557. `launchConfig.editor`: 457, 471, 485. `launchPathListAdd`: 49, 61, 73.
- `errors`: 283, 288-302, 310, 410. `askDock`: 361, 375, 381. `pathRows`: 72, 190, 217, 222, 242, 260.
- `memoryContext`: 69-72, 76-79 (the scope test at 61-65 shows the right form: non-empty and distinct). `railSessionState`: 13-66, 98-101. `keybindingValidation`: 287. `keybindingOverrides`: 87, 102, 171, 181. `approvalDecision`: 36-43.

Keep exact strings where they are a wire or parsing contract: `askAnswers`, `attachmentMarkers`, `editDiff`, `hostDiagnostic`, `fileMention`. The step-summary sentences in `memorySteps`, `delegateSteps` and `jobWatchSteps` sit between the two (they carry counts, targets and status); Jesse should rule on those before anyone edits them.

`errors.test.ts:351-353` and `reasoningEffort.test.ts:29-54` are good in-house patterns: compare with the function's own output for another input. Where a message is the only signal, expose a code. Mutation: swap two outcomes; the behavior assertion must fail while a wording change passes.

### 9. Deferred promises and macrotask waits are rebuilt instead of imported (duplicate-helpers, low, cross-cutting, about -110)

`testing/deferred.ts` and `testing/macrotask.ts` exist. Private copies in the slice: `fileMention.test.ts:37`, `documentReadDemand.test.ts:10`, `hubOverview.test.ts:22`, `launchConfig.test.ts:79`, `launchConfig.editor.test.ts:134, 157, 251, 270, 302`, `commandCatalog.test.ts:119, 206, 225`, `historyPaging.test.ts:10, 183, 253, 354, 405` (it already imports `deferred`). Macrotask copies: `hubUpdate.test.ts:77`, `launchConfig.editor.test.ts:217, 413, 428, 432, 511`.

Outside the slice, by grep: `state/navigation/store.test.ts:73`; the frontend's `AppShell.clientLifecycle.test.tsx:519`, `Rail.test.tsx:191`, `ProviderConnection.test.tsx:1173`; and 12 sites in `mobile-native`. Plan: import the kit. No new helper.

### 10. keybindingsStore.test.ts re-proves the draft port and repeats setups (duplicate-tests, medium, about -230)

- 1120-1134 repeats 671-684; `checkpointedDraftEditor.test.ts:105` covers the same rule one layer down.
- 1325-1330 is contained in 258-304. 1387-1389 repeats an assertion line.
- Support-flap tests 1395-1418 and 1538-1557; replacement tests 406-436 with 882-917, and 442-470 with 610-645.
- 1136-1172 mostly re-proves `draftCheckpointPort.test.ts:207-349`. Keep 1160-1172 (the default `isReadable`).
- The wedged palette setup is copied at 494, 924, 1591 and 1717, and the replacement literal at 419, 454, 622, 805 and 895.

`transcriptDisplayStore.test.ts` (another slice) has similar lifecycle titles. That is a candidate only; its bodies were not read. Mutations: skip the replacement check in the store; drop the default `isReadable`; let a support flap keep the old generation.

### 11. draftCheckpointPort.test.ts tests the test helper (over-testing, low, -62)

351-411 is a describe of seven tests for `memoryDraftStorage`, a helper in `testing/draftStorage.ts`. `testing.md` says never to test test-only helpers. Delete it. The repository and discard tests (22-349) drive the helper on every case. Mutation: break the helper's compare-and-swap; those tests must fail.

### 12. Coverage headings, review rounds and issue numbers in test text (docs, low, about -60)

- Coverage residue: `ansi.test.ts:157-341` is headed "edge cases to close uncovered lines" with 13 stale line-number comments; `activityData.test.ts:1179`. The five C1 introducer clones at `ansi.test.ts:242-261` and the CAN/SUB pair at 220-226 become tables.
- Review rounds: `keybindingChord.test.ts:151, 187, 217, 227 (in the test name), 241, 251, 271`; `keybindingValidation.test.ts:170, 181, 245`; `reducer.history.test.ts:1652, 1674`; `chunkview.test.ts:10-13`; `askShared.test.ts:7, 226`; `displayFormat.test.ts:139`; `keybindingDefaults.test.ts:47, 100`.
- Source line reference in a test name: `keybindingDefaults.test.ts:148` cites `RailHost.tsx:59-66`.
- Issue numbers: `publicExports:225, 264`, `client:235, 242`, `historyPaging:307`, `delegateDetails:287, 332`, `hubOverview:203`, `draftCheckpointPort:105`, `railSessionState:23`, `reasoningEffort:43`, `attachmentLimits:75`, `delegateSteps:95`, `deriveAskQuestions:351`, `askShared:289, 412`.

Rewrite each comment to state the invariant; the reasons themselves are worth keeping.

### 13. Whole input literals are retyped in every case (over-testing, medium, about -800)

Each fix is a file-local builder or a table. No shared kit is needed.

| File | Repetition | Fix | Est. |
|---|---|---|---|
| fileReferences | full reference literal about 45 times | `ref(path, provenance)` | -170 |
| fileMention | about 45 parse assertions in four mega-tests (89-337), splice cases 360-557, one search argument object 14 times | row tables that report by name | -150 |
| askShared | ask item literal at 522, 546, 571, 596, 627, 654, 698, 710; answers message 18 times | `askCall`, `answered` | -110 |
| keybindingChord | `chordsOverlap(parseChord(parseKeybinding, a), parseChord(parseKeybinding, b))` throughout 137-285 | `[a, b, overlaps]` table | -90 |
| composerRecovery | mutation record and empty composition about 13 times | `draft(text, overrides)` | -90 |
| pathRows | about 20 calls retype the same six-field input, 16 of them with `showRecents: false` | `rowsFor(overrides)` | -80 |
| entityView | full `buildEntityView` input about 14 times although `liveView` (108) exists; 241-329 holds seven scenarios | `viewOf(overrides)`, split by scenario | -60 |
| launchConfig.editor | call-count filter nine times, edit preamble | `writes()` on the fixture | -30 |
| activityRows | field-by-field compares at 115-138, 140-167 | `toEqual` on the row | -20 |

Assertions stay the same, so each conversion is checked by an unchanged case list plus one mutation per file.

### 14. Small duplicates across the mid-size files (duplicate-tests, low, about -210)

- `reconcileBatches.test.ts:124-133` calls with the same inputs as 58-62, whose `toEqual` is stronger.
- `historyPaging.test.ts:383` is contained in 337 and 55.
- `documentReadDemand.test.ts:124-162` and 164-207 are two pairs of two-row tables.
- `docContent.test.ts` status tests (403, 404, 501, 500, instance) become one table.
- `attachmentLimits.test.ts:100-109` and 216-221 restate constants; the eight `fitImageDimensions` tests become a table.
- `deriveAskQuestions.test.ts:403` folds into 426 after adding its `multiSelect` assertion.
- `modelCatalogView.test.ts:128` builds an object literal and reads the same field back. It runs no production code; delete it.
- `keybindingDefaults.test.ts:18-42` lists every action again after the chord table at 53-79 names them. Make the editable and modal policies (90-129, 155-180) columns of that table; keep the "?" row and the completeness check.

### 15. publicExports.test.ts guards names that are already gone (over-testing, low, about -60)

235-260 asserts that 21 retired aliases are absent, 264-272 is its counterpart, and 351-353 pins three constants. Nothing but this test would bring an old alias back, and a stale import of one fails typecheck. Delete those. Keep the reducer export list (295-342): `scripts/qualify-package.mjs` treats the package as a packaged surface, and I did not establish whether anything outside this repo consumes it.

## Leave alone

- Same-named small builders (`row`, `turn`, `item`, `delegate`) across files. They are short and shaped to their subject; a shared kit would add options without deleting lines.
- Ask resolution boundaries in both `deriveAskQuestions` and `askDock`: different layers, and the dock case covers pruned models.
- `jobSteps.ts` and `quietYield.ts` have no test file of their own, but `toolSummaries` and the transcript projector import them and tests reach them there. Not reported as a gap; branch coverage was not measured here.
- `bootGeneration`, `disclosure`, `entityLinks`, `entityIds`, `hostRouting`, `jobOutput`, `pairing`, `lifecycle`, `plainObject`, `readyGenerationFence`, `frameworkFreeStore`: healthy.

## Recommended sequence

1. Fix the vacuous transcript test (finding 6).
2. Ask Jesse about removing the chunk view (1) and whether step-summary sentences count as copy (8).
3. Delete the proven duplicates (4, 7, 11, 14, 15), one mutation each.
4. Move the connection harness into `testing/` and adopt the deferred helpers (2, 9).
5. Fold and then split `client.test.ts`; fold and rename `currentTranscript.test.ts` (3, 5).
6. Convert copy assertions file by file (8), then the keybindings store (10).
7. Apply the local builders and comment cleanup when each file is next open (12, 13).

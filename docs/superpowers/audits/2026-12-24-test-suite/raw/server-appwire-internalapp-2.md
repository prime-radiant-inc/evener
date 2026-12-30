# server-appwire-internalapp-2: AppWire websocket, transcript projection, transcript index and daemon RPC tests

Scope: 129 files, 32,380 lines: 7 in `internal/appserver`, 51 in `internal/apptranscript`, 61 in `internal/transcriptindex`, 10 in `server`. Line numbers are at commit e07fce9ff7. File names without a directory belong to the package named in the finding.

## Health

The core design is strong. `transcriptindex` checks every window against an independent whole-file projection (`referenceCandidates`), and most tests assert typed errors, positions or stored records. The drag is size: hand-built entries and copied open/append/reopen blocks sit beside builders that already exist. A few tests cannot fail for what their name claims, and one 300-line group measures a function that exists only in a test file.

Total estimate if everything here lands: about 4,000 fewer lines, the sum of the estimates below.

**Read in full or nearly so.** All seven appserver files. All ten server files. In apptranscript: `apptranscript_test`, `outline_test`, `quiet_yield_test`, `new_format_projection_test`, the derived-totals family, `file_identity`, `user_facing_text`, `memory_context`, `communicate_decode`, `turnsfrom*`, `turn_cache`, `textless_echo_state`, `logical_turn_grouping`, `scan_limits` and the small one-topic files. In transcriptindex: `refusing`, `quiet_yield`, `outline_v9`, `new_format`, `snapshot`, `append`, `kill`, `cache`, `records_flush`, `catchup_leak`, `projection_dirs`, `indexreference`, `execution_anchor`, `sidecar_names`, `window`, `realdata`, `rebuild_bench`, `scan_buffer`, `updates`, `changes`, `sharing`, `serving_coverage`, the derived-totals and turn-window files, `schema_identity`, `pendingflush`, `multihandle`, `dir`, `cache_sidecars`, `oldbuild_sidecars`, `stale_spelling`, `turnslots_collision`, `prelude_scale`.
**Read in part.** `fixture_test`, `written_source_test`, `rebuild_alloc_test`, `stamped_delivery_fragment_test` (1-358), `outline_parity_fixture_test` (1-150), `hook_owner_agreement_test` (1-42).
**Not opened beyond their test names.** transcriptindex `reference`, `communicate_echo_observation`, `answer_continuation`, `code_calls`, `tool_authorship`, `pending_ask`, `trailing_zero_item_group`, `index_open_errors`, `key`, `record_width`, `past_thread_bench`, `launch_prompt`, `lockfault_unix`, `meta_fuzz`, `publish`; apptranscript `authorship`, `code_calls`, `session_observation`, `failed_turn`, `tool_result_output_images`, `launch_prompt_prelude`, `hook_turn`, `answer_link`, `approval_decision`, `project_turn_parts`. No finding rests on them, except where a history comment or a timeout line in one is listed from a grep.

No tests, builds or benchmarks were run, and I found no timing data for these packages. Speed claims are about work done, not measured time. Line changes are estimates.

## Inventory

| Package | Files | Lines | Largest files (lines, tests) |
|---|---:|---:|---|
| internal/appserver | 7 | 3,254 | worker_cap (1057, 18), trace (779, 12), worker_queue (737, 11), websocket (355, 5) |
| internal/apptranscript | 51 | 11,279 | apptranscript (2001, 60), outline (1647, 47), quiet_yield (723, 4), stamped_delivery_fragment (581, 5), failed_tool_calls (398, 16) |
| internal/transcriptindex | 61 | 15,979 | refusing (1302, 23), quiet_yield (1218, 11), outline_v9 (1026, 26), new_format (803, 29), snapshot (728, 11), append (683, 8), fixture (641, 0) |
| server | 10 | 1,868 | clear_exits (423, 9), cancel (266, 7), activity_meter (232, 13), askpending_status (228, 9) |

Opt-in only: `realdata_test.go` and `BenchmarkRealTranscriptRebuild` need `EVENER_TRANSCRIPT_INDEX_REAL`. That is deliberate and documented in the file.

## Findings

### High

**1. The write-timeout teardown test cannot fail when the write timeout is gone.** `internal/appserver/websocket_worker_queue_test.go:716`
It sets `sendWriteTimeout` to 150 ms, fills the outbound buffer, then sends a ping at :728. The test above it (:695) does the same with no timeout override and passes, because a ping refused by a full buffer ends the connection by itself. So the ping, not the timeout, satisfies :735. `sendWriteTimeout` (`server.go:46`) has no other override, so this seam currently buys no coverage.
Fix: delete the ping line. `gatedSendTransport.Send` (:660) returns on `ctx.Done()`, so only the write deadline can then end the connection. Rename to drop "WithPingParked".
Proof: with the per-write deadline removed in the send loop, the fixed test must fail; today's should pass. `TestWebSocketSendLoopBoundsEachWrite` (`websocket_send_test.go:72`) covers only the presence of a deadline, not teardown. Net about 0.

### Medium

**2. About 350 lines test a function that exists only in a test file.** `internal/apptranscript`
`itemTurnsFromEntries` is defined at `apptranscript_test.go:1085` and has no production caller. Its tests: `turnsfromentries_work_avoided_test.go:70` (whole file, 210 lines: 20,000 entries, allocation floors and ceilings per race lane), `turnsfromentries_parity_test.go:57` and `:81` (whole file, 99 lines, a second 20,000-entry fixture), `turnsfromfile_singlepass_test.go:65`. `race_enabled_test.go` and `race_disabled_test.go` serve only the first (:197, :206).
Fix: delete the first two files, both race files and singlepass :65-101. Keep the helper where it is a cheap driver of the production grouping code: `logical_turn_grouping_test.go:60`, `textless_echo_state_test.go:177`, `prelude_fragment_test.go:25`, `issue2432_projector_turnid_test.go:104/:126`. `docs/developing-evener/memory-efficiency.md:223` links to `allocsPerProjection` as a worked example; repoint it, for example to `transcriptindex/rebuild_alloc_test.go`.
`ScanPrelude` (`apptranscript_test.go:1078`) is also test-only: drop `TestScanPrelude` (:1094) and the two fuzz calls (`projectturn_fuzz_test.go:72/:83`).
Survivors: `TestItemTurnsFromFileSinglePassStillStampsUsageAndTimestamp` (:103), the logical grouping tests, `scan_limits_test.go:37-66`. Proof: drop usage or timestamp stamping in the file form; let grouping split a legacy turn. Net about -370.

**3. The advisory rate-limit test allows five extra advisories and sleeps for real.** `internal/appserver/websocket_worker_cap_test.go:499`
The comment says the stall timer fires exactly once. The assertion fails only above 6, and a timer re-armed every 100 ms logs about four in the 350 ms sleep at :510. Production uses a one-shot `time.NewTimer`.
Fix: assert exactly one under `synctest`, as :386 and :423 in this file already do. Proof: replace the timer with a ticker. Net about -5; removes a 350 ms sleep.

**4. Short real-time waits: some cannot catch a regression, others can flake.** `internal/appserver`, `server`, `transcriptindex`
Fixed negative waits, which pass when a wrong event is merely slow: `websocket_worker_cap_test.go:87` (150 ms), `websocket_worker_queue_test.go:170` (100 ms), `websocket_test.go:348` (50 ms), `websocket_worker_test.go:81` (50 ms, always spent; the sibling at :132 does it with a non-blocking `default`).
Tight positive deadlines on a loaded runner: `websocket_test.go:176, :219, :229, :245, :295`; `websocket_send_test.go:54, :62, :67, :90, :97`; `websocket_worker_test.go:74`; `websocket_worker_cap_test.go:1049` (2 s); `appwire_cancel_test.go:193, :263`; `cache_test.go:255` (500 ms around a real index build with file I/O); `answer_continuation_test.go:168`.
Fix: use the existing `waitFor` in appserver for the positive waits. For negative ones, wait for a later ordered event, or check with `default` where the handler is known to be parked. Net about -40.

**5. Two pairs of appserver tests cover the same scenario in two files.** Cross-cutting: `admission_uniform_test.go` is in another slice.
- Full outbound buffer plus ping ends the connection: `websocket_worker_queue_test.go:695` and `admission_uniform_test.go:311`. Same steps, same two final waits, different gate type. Keep the queue one; delete the other.
- One refusal advisory per connection: `admission_uniform_test.go:462` is the first half of `websocket_worker_queue_test.go:528`, which also drains and refills. Delete :462.
Proof: make a full-buffer enqueue drop silently instead of cancelling; reset the advisory flag per refusal. Net about -60.

**6. Two quadratic `ChangedSince` sweeps, one subsumed by the other.** `internal/transcriptindex`
`updates_test.go:23` and `changes_test.go:20` both cut the `everything()` corpus at every entry, build two references and an index per cut, and append the rest. `changes_test` requires the returned items and turns to equal the exact expected lists. `updates_test` requires only that returned entries are current and that changed ones were returned, and it exempts flushed items. The one extra check there is that the incarnation does not change without a rebuild (:47).
Fix: move that check into the survivor, delete :20-114. Keep `TestExtensionTruncatesTablesToTheirCounts` and `TestTheUpdateLogIsBounded`.
Proof: skip the updatedTurn log row; skip the updatedItem row; return a stale item form. Net about -90, and one whole sweep fewer.

**7. Tests that only need "the rebuilt index reads correctly" run the exhaustive window sweep.** `internal/transcriptindex`
`assertAllWindows` (`window_test.go:50`) reads the latest window at 40 limits, then every boundary at 5 limits. `assertSampledWindows` (:80) exists for this case and says so. Heavy callers that should switch:
- `append_test.go:584`: all 17 corruption rows over the `everything()` fixture.
- `rebuild_alloc_test.go:170`: 4,000 entries, about 20,000 window reads after an allocation check. Also :41, over the 400-turn fixture.
- `sharing_test.go:93, :94, :115, :151`: three handles in the last.
- `projection_dirs_test.go:242, :377, :396`, which test reclaiming, over `everything()`.
Keep the full sweep in `TestWindowsEqualTheReferenceOnEveryBoundary` (:141), `TestRebuildPastTheBufferLimitMatchesTheReference` and the append and replay tests.
Risk is low: sampled still pages through every item. Proof: an off-by-one in `Before` must still fail :141. Net 0.

**8. Fourteen copies of "relabel the projection, reopen, expect one rebuild".** `internal/transcriptindex`
Sites: `append_test.go:518, :524, :534, :541, :551` (table rows) and `:596`; `written_source_test.go:203, :322, :366, :419, :475`; `stale_spelling_test.go:18`; `indexreference_test.go:143, :340`. All reach one comparison of stored and current projection; the version number does not change the branch. Test names are also one version off their fixtures (`TestV24…` relabels v23).
Persisted-state behavior stays by ruling, so fold, do not delete. One table `{name, old projection, lines, check}` plus a helper `reopenStale(t, path, dir, projection)`. Keep a row for each different content change. Keep :596 and :203 separate: they plant stale content and prove it is not served.
Proof: make the projection check compare only the prefix before the colon; every row must fail. Net about -130.

**9. `transcriptindex/quiet_yield_test.go` rebuilds by hand what the fixture kit provides (1,218 lines).**
It writes `schema.Turn{Format: schema.TurnFormatIdentity, ...}` literals although `fixture_test.go` has `inTurn` (:434), `opens` (:441), `completion` (:451), `communicated`, `inRound`, `assistant`, `results`, `call`, `at`. It loops `appendBytes` instead of `joinLines`, and inlines the reference comparison instead of `assertAllCandidates` (`window_test.go:113`). The cold/split block is copied at :461, :829 and :902; the open/append/catch-up/LatestSince block in :85's subtests, :645 and :723.
Fix: use the builders, and turn the parity cases into one table run cold and split. Keep :988, :1051, :1109 and :1137 as named tests.
Proof: skip the quiet-yield demotion during extension only; drop authorship when arguments are `{}`. Net about -380.

**10. `apptranscript/quiet_yield_test.go` repeats its entry literals and partition loops (723 lines, 4 tests).**
The `if format == Identity { append completion }` step appears at :122, :189, :306, :526/:579 and :646. Loops that split items by type appear at :197, :254, :310, :346, :393, :465, :530, :583 and :650. `TestQuietYieldKeepsAuthorshipForEmptyCallArguments` (:622), legacy half, repeats the clean-yield case at :102; only its identity row is new.
Fix: one local `quietYieldTurns(format, parts...)` and one `itemsByType`; fold :622 into a row. These tests pin the rules and the index file pins parity, so keep both files. Net about -170.

**11. `refusing_test.go` repeats three setups (1,302 lines).** `internal/transcriptindex`
- Unreadable CURRENT with the same Windows and root skips: :580, :610, :1024. One helper; the Windows skip can go because the platform is not shipped.
- Stat, foreign `Rebuild`, then converge: :519, :737, :812, :854, :1149.
- Corrupt the first entry: :688 (twice), :854, :1055, :1149, :1188. The refusing half of :688 is a prefix of :854 except its stale-mark and error-leak checks; move those two into :854.
- Cache tests :1230, :1252, :1271 belong in `cache_test.go`. :1271 is `TestCacheConcurrentAcquireOfOnePathOpensOnce` (`cache_test.go:268`) with a counting opener; keep one. Neither forces the two acquires to overlap, so a cache that opens twice when they do can pass. Park the opener, as `cache_test.go:216` does.
Proof: remove the pending-entry wait in `Acquire`; the parked version must fail. Net about -190.

**12. Fourteen full-read tests repeat one shape.** `transcriptindex/new_format_test.go:395-776`
Sites :395, :420, :444, :467, :483, :503, :534, :563, :595, :620, :649, :677, :704, :733. They compare a turn's status, error, duration and completion time from the full read with the index. Most repeat an 11-line find-turn loop although `fullReadTurn` exists and :467 and :483 use it.
Fix: one table `{name, lines, turnID, wantStatus, wantError, wantDuration}` checking every fragment and the index. Keep :563, :677 and :733 separate; they check more than turn status. :467 and :534 are both "reopen means in progress"; merge.
Also fold :320 into :230 and :346 into :159: same fixtures, one more field each.
Proof: ignore reopen; drop the stamped error; report zero duration as absent. Net about -170.

**13. Tool-result and communicate projection tests are copied case by case.** `apptranscript/apptranscript_test.go`
- Tool results, one field each: :441, :470, :496, :523, :549, :578, :604. One table, about -110. Keep separate rows for an exit code of zero and an absent one.
- Healed and rejected communicate: :1532, :1593, :1646, :1713, :1776, :1823, :1901, about 400 lines, though `projectHealedCommunicateFallback` (:1685) exists. Let it take the result data, then table; about -200.
- Small overlaps: prelude :20/:68/:1117; steering kind :291/:312; markers :1305/:1335/:1349/:1379; web search :724/:749/:927/:998; :1465/:1497.
- `TestFirstNonEmpty` (:1023) tests package `envvars`, whose fuzz target already checks it (`envvars/envvars_fuzz_test.go:117`). Delete.
Proof: map a rejected call to completed; lose the exit code of a passing command. Net about -400.

**14. Three derived scans each test the same shared cache.** `internal/apptranscript`
Usage totals, failed calls and derived totals share one `memoizeScan`. `TestDerivedScansShareOneFileIdentityGate` (`derived_totals_test.go:198`) already proves a hit and an invalidation for each. Redundant: `usage_total_test.go:138, :162`; `failed_tool_calls_test.go:272, :288`; `derived_totals_test.go:167`. Keep `failed_tool_calls_test.go:314`, the only check that the divergence point is part of the key.
Fold the error tests (`usage_total_test.go:201, :213`; `failed_tool_calls_test.go:246, :257`; `derived_totals_test.go:247`) into one table, and the failure-rule tests :121-193 into another.
Transcript writers are copied at `usage_total_test.go:20`, `failed_tool_calls_test.go:29`, `derived_totals_test.go:25, :56`, `quiet_yield_test.go:44` and `turnsfromfile_singlepass_test.go:20` although `writeEntries` exists (`fixtures_test.go:54`). `failed_tool_calls_test.go:80` and `:385` hand-roll `itoa` and `splitLines`.
Proof: key the memo without file identity for one scan at a time; drop the ordinal from the key. Net about -310.

**15. `outline_test.go` clusters should be tables (1,647 lines, 47 tests).** `internal/apptranscript`
Ask-user :547, :578, :608, :640, :672, :700 repeat one marshal/strip/nil-check scaffold (about -90). Task summary :1081, :1110, :1133 join the existing table at :1179 (about -50). Watch :821, :894, :1265, :1311, :1528 rebuild the same items (about -60). The shell half of :1556 repeats :728. `TestStripToOutlineQuietYieldCommentary` (:270) calls the extract function, not strip: rename.
Proof: drop the multi-select flag; count ended watches as active. Net about -200.

**16. Daemon tests repeat one server setup per case.** `server`
- `appwire_askpending_status_test.go`: mirrored pairs :40/:137, :58/:152, :81/:172, :98/:186. The recorded-frame tests (:98, :186) drive set and clear through real events and cover the direct stamping tests. Table over the two fields; keep the frame tests and the pass-through. About -70.
- `appwire_cancel_test.go`: :32, :66, :89, :110, :130 repeat server, identity, stub and call. Table. :149 checks that a stub's error code comes back; the real-session mismatch at :235-241 covers it. About -70.
- `appwire_acp_capabilities_test.go`: :133 and :156 are the same resync count for two setters (about -18). :41, :53 and :68 are three rows (about -15).
Proof: skip clearing the flag; return the wrong conflict code; drop the resync from one setter. Net about -170.

**17. Weak or vacuous checks.**
- `turnsfromfile_singlepass_test.go:140` is named "SkipsOversizeLine", sets a limit smaller than the header and accepts any error. `scan_limits_test.go:49` checks `transcript.ErrLineTooLong`. Delete.
- `turn_cache_test.go:95` claims reuse but checks only that one turn came back. Assert one scan with the read observer.
- `apptranscript_test.go:1865` passes if projection returns no items. Require the item first.
- `projectturn_fuzz_test.go:69-132`: `exerciseTranscriptSurface` calls about 60 lines of functions and discards the results. Delete it; the fuzz target keeps its real checks.
- `records_flush_test.go:411` skips when the buffer reallocated, and `catchup_leak_test.go:70` when the fixture starts with a pending call. Both hide the test if a constant or fixture changes. Use `t.Fatal`.
- `outline_v9_test.go:72` asserts `formatVersion == 9`, which only forces an edit on each bump. Delete the line.
Net about -100.

**18. `snapshot_test.go` repeats the cut check and the second-handle setup.** `internal/transcriptindex`
The block "at the cut, Latest and ChangedSince equal the values saved earlier" is at :234, :425, :486 and :565. "Open a second handle and catch it up" is at :84, :216, :305, :364, :417, :478, :557 and :671. :462 and :523 differ only in the tail entries.
Fix: `advanceOther(t, path)` and `assertCut(t, x, window, changes)`; make :462 and :523 one table. Keep :581 (corrupt record) and :707 (every cut).
Proof: take a fold copy's call as the tail's own; reuse the committed pending state after a re-announcement. Net about -140.

**19. Near-identical index tests that should be one table or one test.** `internal/transcriptindex`
- `window_test.go:237` builds the fixture that `inheritedCommunicateFixture` (`indexreference_test.go:19`) builds and checks a subset of `assertInheritedCommunicate`. `indexreference_test.go:143` checks the same on a rebuilt index. Delete :237 (-22).
- `records_flush_test.go:57, :77, :97, :118`: one table `{in-place slots, want bytes}` (about -45).
- `multihandle_test.go:61` and `:95` differ in fixture only; `:17` and `pendingflush_test.go:24` differ in whether the second handle calls `CatchUp`. Two tables (about -70).
- `sidecar_names_test.go:63` and `:98`: same victim-file test for two metadata fields (about -28).
- `outline_v9_test.go:168, :197, :748` share the whole comparison with `StripToOutline`; :225 and :707 share a fixture and overlap on budget. One `assertStoredMatchesStrip` (about -70).
- `turn_window_reopen_test.go:17` and `reopen_non_adjacent_test.go:41` build the same nine-line reopen fixture. Merge the files (about -30).
- `prelude_scale_test.go:81` copies `writeTurnWindowSession` (`turn_window_scale_test.go:75`) plus a system prompt. Add a parameter (about -14).
Proof: flush from the last write rather than the lowest; accept a traversing `turn_slots_file`; rebuild on adopting a pending call. Net about -280.

**20. Seven kill tests rebuild a helper that exists.** `internal/transcriptindex`
Header, temp file and write by hand: `kill_test.go:108, :161, :254, :329`; `catchup_leak_test.go:189, :269, :371`. `writeHeaderOnly` (`append_test.go:175`) does this. Their identity turns are literals too, where `opens`, `inTurn` and `completion` fit.
Fourteen sites clear the kill hook by hand after `simulateKill` and its siblings: `catchup_leak_test.go:118, :215, :300, :390`; `kill_test.go:128, :182, :292, :411, :465`; `projection_dirs_test.go:365`; `refusing_test.go:366, :403, :539, :1137`. Let the simulate helpers return the clear function.
The usage closure is copied at `derived_totals_memo_test.go:28, :98, :155`, `derived_totals_replay_memo_test.go:30` and `derived_totals_bench_test.go:19`; `withUsage` is at `fixture_test.go:104`. The seven `derived_totals_*` files can be one behavior file and one benchmark file. Net about -150.

**21. The websocket tests rebuild the connection kit.** `internal/appserver`
`websocket_test.go:34-51, :142-167, :256-270, :310-324` hand-roll server, dial and initialize although `serveWebSocketHTTP` and `dialAppWireClient` exist. `websocket_trace_test.go` repeats trace, server, dial and raw initialize at :38, :77, :121, :149, :274, :506 and :598, and hardcodes `"evener-appwire-v7"` at :293, :294 and :530 where :440 and :679 use `appwire.ProtocolVersion`. The park/release handler is hand-built in `websocket_worker_queue_test.go:136, :186, :224, :275, :344, :394, :595`, although `parkThreadList` (`websocket_worker_test.go:17`) exists.
`websocket_worker_cap_test.go:147` and `:197` differ only in the method sent. `TestWebSocketReceiveCloseModes` (`websocket_trace_test.go:397`) only calls `exerciseReceiveLoops`, which `appstack_seqfuzz_test.go:100` already runs.
Fix: adopt the kit, add one traced-server helper, make :147/:197 a table, delete :397. Net about -200.

### Low

**22. `file_identity_test.go` spends about half its 278 lines on Windows shapes.** `internal/apptranscript`: :72, :85, :155, :169, :267. AGENTS.md rules out Windows coverage, and the matching branches in `file_identity.go` cannot run on shipped platforms. Remove both. Table the rest; :80, :93, :162 and :202 check only a prefix. Delete :23, which tests a test seam. Keep `GOOS=windows` compiling. Net about -140 in tests.

**23. Small clone groups in apptranscript.**
- `user_facing_text_test.go` :40/:66/:92/:110/:133 and :155/:170/:183: two tables (about -90).
- `issue2432_projector_turnid_test.go`: two near-identical fixtures (:40, :68) and tests (:101, :123), in a file named after an issue. Two rows in `logical_turn_grouping_test.go` (about -70).
- `textless_echo_state_test.go:96/:124`: one table (about -15). Keep :162.
Net about -175.

**24. History in comments and labels in names.**
74 comment lines in 32 files cite review rounds, PRs, issues, katas or Jesse. AGENTS.md puts those in commit messages. Sites:
- appserver: trace 502, 546; worker_cap 143, 193, 322, 524; worker 50, 89, 114, 148.
- apptranscript: answer_link 56; apptranscript 67, 197, 256, 325, 384, 492, 1389, 1462, 1580, 1893; derived_totals 88; failed_tool_calls 107, 133, 220; failed_turn 13; hook_owner_agreement 17, 104, 113, 197; hook_turn 11; issue2432 100, 122; notice 12; quiet_yield 402; stamped_delivery_fragment 225, 411; textless_echo_state 14, 87; tool_result_output_images 108.
- transcriptindex: append 498, 499, 507, 508, 526; cache 453; catchup_leak 156, 249; derived_totals_memo 17; fixture 284, 293, 294; lockfault_unix 12; multihandle 12, 13, 58, 59; pendingflush 20, 21, 72, 111; rebuild_bench 19; refusing 518, 933; schema_identity 23, 111; window 32.
- server: activity 32; askpending_status 35; cancel 3; capabilities_push 17, 19, 59, 108.
Names: `outline_v9_test.go` to `outline_test.go`; `newTask2SubscribedClient` and `awaitTask2Notification` (`server/appwire_server_test.go:799, :822`, another slice). Move the test-only wrappers `runWebSocketSendLoop` and `runWebSocketKeepalive` (`websocket_test.go:21, :25`) to a helpers file.
Do this only in files another finding already touches. Net about -90.

**25. Comments that contradict the test.**
`derived_totals_extension_test.go:21-24` says every shape probed rebuilds, so the guard is only defense in depth. The test requires the opposite: :80 fails unless a committed record is inexact, and :85 fails unless totals are unavailable. `appwire_cancel_test.go`'s header says a closed session answers Conflict, while :110 pins that a closed session delegates. Fix the comments. Net -4.

**26. A copy of retired code serves as the oracle for communicate arguments.** `apptranscript/communicate_decode_test.go:85, :137`, used by :113, :123 and :152 over 20,000 generated shapes each.
The copy is the current rule written a second time, so any intended change must be made twice. It does catch real drift between the direct reader and the normalize path. Replace it with wanted messages beside each row of `communicateCorpus` (:15), and let the generated shapes compare the two production paths. Do not delete without that. Net about -40.

## Checked and healthy

`appwire_clear_exits_test.go` (real journal faults), `admission_resolution_test.go`, `activity_meter_test.go`, `appwire_activity_test.go`, `memory_context_test.go`, `logical_turn_grouping_test.go`, `new_format_projection_test.go`, `stamped_delivery_fragment_test.go` (expected values come from the recording), `execution_anchor_test.go`, `schema_identity_test.go`, and the scale tests that count bytes read instead of time. No product defect was found.

## Recommended sequence

1. Findings 1 and 3: make the two websocket tests able to fail. Then 4 and 5.
2. Finding 2: delete the tests of test-only code, with the doc link.
3. Findings 6 and 7: fewer sweeps, with their mutations.
4. transcriptindex by file: 20 first because the helpers feed the rest, then 8, 11, 18, 19, 12, 9.
5. apptranscript by file: 14, 13, 15, 10, 17, 22, 23, 26.
6. Findings 16 and 21, one PR each.
7. Findings 24 and 25 inside the PRs above.

For each PR, record the seeded mutation and the surviving test that caught it, compare `go test -cover` for the package before and after, and diff `scripts/ops/test-inventory.sh`. The two fuzz targets in `scripts/fuzz/fuzz-targets.txt:215-216` stay.

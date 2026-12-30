# agent-session-model-skill-memory-2

Slice: 57 files, 26,473 lines, all in `agent/`. Paths below are relative to `agent/`. Nothing was executed: every count comes from grep or from reading, and every net-line figure is an estimate.

## Health

The oracles are mostly strong: typed outcomes, journal records, wire bodies and real files. The cost is repetition. Each regression brought its own fixture, so the same 20 to 60 lines of set-up recur across notes, skills, vision and continuation tests. Two tests cannot fail for the reason they claim, one asserts nothing outside `-race`, and one depends on private frame names. No product defect was found.

### Coverage of this audit

- Read in full or nearly so: 17 of the 21 `session_notes*` files (gaps in committed, framing, provenance; persisted_read benchmarks unread), skill reload (except about 1192-1312) and delivery, activation, reconcile, skill_compaction, session_skills, slash_command, namer, namer_quota, namer_temperature, singlecall, malformed_tool_call, phase0a/4d/5b/9/10, prompt_cache, vision_native, vision_model, chat_document.
- Sampled: skill_compaction_publication (to about line 1010 of 1355), compaction_restore (to about 330), collision_warning, preload_availability, directory_links (to about 254), prefix_replay_http (1-259 and 455-533), phase12_live (to about 120 plus function list), vision_effort (to about 689), vision_try_once (to about 727).
- Function list only or not opened: source_refresh, prefix_resume, skill_description, vision_google_pdf, vision_anthropic_pdf, namer_test_helpers.

### Inventory

| Group | Files | Lines | Notes |
|---|---:|---:|---|
| notes (`session_notes*`) | 21 | 5,990 | 9 files re-prove human-note recovery; review-round file names |
| skills (`session_skill*`, `session_skills`) | 14 | 10,939 | strong oracles, heavy fixture copying |
| vision (`session_vision*`) | 7 | 3,681 | scenario matrix written as separate functions |
| OpenAI (`session_openai*`, `prefix_replay_http`) | 9 | 3,373 | names carry project phases |
| namer, singlecall, slash command | 6 | 2,490 | polling in quota tests, cloned temperature tests |

## Findings

### 1. Human-note recovery is proved repeatedly across nine files (duplicate-tests, high, -205)

- Locations: `session_notes_k1_test.go:10,33`; `session_notes_l1_retry_test.go:12,44`; `session_notes_atomic_test.go:49,73`; `session_notes_adopt_spend_test.go:13`; `session_notes_roborev4_test.go:63,131`; `session_notes_refine_test.go:14,39`; `session_notes_tombstone_test.go:13`
- Evidence: `TestHumanNoteAtomicDurability` (atomic:73) drives reservation, before-effect and after-effect faults, reloads, replays, saves a newer value, replays again, and asserts disk, live, meta, steering count 3, journal count 3 and the steering kind. Both k1 tests and roborev4:131 repeat its after-effect row. l1_retry:44 is a prefix of adopt_spend:13. atomic:49 is a subset of refine:14. The interrupt-fence literal appears at 6 sites and the "lost response" fault at 7.
- Plan: delete the k1 file, l1_retry:44, atomic:49 and roborev4:131. Fold roborev4:63 into the before-effect row by adding its one `NOTES_UPDATED` check. Fold l1_retry:12 with refine:39. Add `fenceHumanNotes(t, s)` for the remaining fence sites.
- Behavior at risk: replay without a second steer, a newer note surviving a replay, a same-value fresh save not adopting. Mutations: enqueue steering on replay (atomic:73 fails); write the note on replay (atomic:73 fails); adopt the prior mutation on a same-value save (adopt_spend:13 fails); skip the fence check (refine:14 fails).

### 2. The same-ID concurrency test cannot fail on its ordering claim (weak-oracle, high, -45)

- Locations: `session_notes_refine_test.go:72`; `session_notes_roborev4_test.go:19`
- Evidence: all eight writers call `SetHumanNote("outer-conc", ...)` with different text and tolerate `isHumanNoteMismatch`. One save lands, so "last emission equals stored note" compares one value with itself. roborev4:19 runs the same body with eight distinct IDs.
- Plan: keep the distinct-ID test. Add a same-ID row that asserts exactly one success, seven mismatches and one steering entry, then delete refine:72.
- Behavior at risk: single winner under same-ID contention. Mutation: check the payload hash outside the store lock (the new row fails). Publishing outside the ordering lock must still fail roborev4:19.

### 3. The final-history snapshot test copies production logic into its body (weak-oracle, medium, -36)

- Locations: `session_notes_roborev4_test.go:160`; `session_fold_publication_test.go:353-428`
- Evidence: the test says it will "capture the pair the way the fixed final snapshot does", then takes the lock and pairs history with `inFlight` itself. Un-pairing them in the request path would leave it green. It is also unrelated to notes.
- Plan: before removal, un-pair the final copy and its boundary in the request path and see what fails. `TestPrepareModelRequest_BaselineAppliedAtomicallyWithPublication` drives the real path but covers the baseline write, so it may not catch this. If nothing fails, replace this test with one that interleaves a fold through `prepareModelRequestWithError`.
- Behavior at risk: the pairing of history and boundary in the final request copy. Mutation: read `inFlight` after releasing `s.mu`.

### 4. A notes test busy-polls goroutine dumps for private frame names (flaky-risk, medium, -30)

- Locations: `session_notes_adversarial_test.go:202-333`; `session_notes_committed_test.go:89,207`
- Evidence: it matches `mutateAgentNoteSerialized`, `mutateSessionURLAddSerialized` and others in `goroutineDump()` at a fixed offset, spinning on `runtime.Gosched`. A rename, wrapper or inlining change breaks it with no behavior change. committed:207 already covers rejection, rollback and silence.
- Plan: keep only the unique claim, that an autosave overlapping a failing mutation never persists tentative state. Park at the existing `notesAutoSaveFault` seam, which `parkNotesSave` already uses, run the autosave, release with an error, then read metadata from disk.
- Behavior at risk: tentative state escaping through autosave. Mutation: mutate the live note before taking `metaSaveMu`.
- Risk: the fault seam sits inside the serialized save. Confirm the seeded mutation fails the rewritten test before deleting the old one.

### 5. File and test names carry review rounds and project phases (organization, medium, 0)

- Locations: `session_notes_k1_test.go:1`; `session_notes_l1_retry_test.go:1`; `session_notes_roborev4_test.go:1`; `session_notes_refine_test.go:1`; `session_notes_committed_test.go:16-35`; `session_openai_continuation_phase9_test.go:19`; `session_namer_temperature_test.go:98,132`
- Evidence: AGENTS.md bars sprint, round and pass labels in test names, and review history in comments. The slice has `k1`, `l1`, `roborev4`, `refine` and `phase0a/4d/5b/9/10/12`. Comments cite G1-G4, "roborev on #835", "round-7" and a dated plan.
- Plan: after the deletions, regroup notes into urls, framing, human-note recovery, projection and provenance. Regroup continuation into anchor, fallback and estimate. Rename `phase4DI*` and `phase9MatchingAnchor`, which files outside the slice also use. Drop history from comments and keep the invariant.
- Risk: moves hide edits. Do them in a separate commit and diff `scripts/ops/test-inventory.sh`.

### 6. URL canonicalization is spread over many small loops (duplicate-tests, medium, -110)

- Locations: `session_notes_test.go:84,123,141,157,172,190,202,214,231,297,319,435,459`; `session_notes_adversarial_test.go:20,38,58,86`; `session_notes_controls_test.go:148`
- Evidence: about six of these loop over inputs, call the same function and assert an error. The escape cases at session_notes_test:319 overlap adversarial:86. The add/dedup tests at :84 and :435 share a journey.
- Plan: one accept table (input, canonical) and one reject table (name, input), keeping every distinct input. Merge the add/dedup pair.
- Behavior at risk: each rejected class (scheme, control rune, workspace escape). Mutation: remove each check in turn; its named row must fail.

### 7. Notes framing tests overlap the framing table (duplicate-tests, medium, -60)

- Locations: `session_notes_test.go:691,728,787`; `session_notes_framing_test.go:39,98,158`; `session_notes_controls_test.go:15,192`
- Evidence: session_notes_test:787 checks numeric and named references, which framing:39 tables and framing:98 drives end to end. The framing:158 rows overlap framing:39. The tail of controls:192 repeats controls:15.
- Plan: fold unique inputs into framing:39, delete :787, and merge :691 with :728 while keeping the `formatNotesLinkLine` check.
- Behavior at risk: a note closing its own frame through an encoded tag. Mutation: stop escaping numeric references (framing:39 and :98 fail).

### 8. Provenance tests rebuild the same restore fixture four times (missing-kit, medium, -170)

- Locations: `session_notes_provenance_test.go:148,215,299,335,380,457,543`; `session_notes_legacy_test.go:246,262`
- Evidence: 148, 380, 457 and 543 each build a store, one journal record, a transcript, metadata, a client and a `RestoreSessionFromMetaWithConfig` call. Two hand-roll the transcript writer although `seedTestTranscript` is used in the same file. 215, 299, 335 and legacy:246,262 all call the escape functions and check for `0x1b`.
- Plan: `restoreWithSteeringRecords(t, records, turns)` in `session_notes_helpers_test.go`, and one table of turn, origins, want-verbatim for the pure copy cases.
- Behavior at risk: record kind, method, turn kind and text-shape precedence. Mutation: swap each precedence step; the matching row must fail. Legacy rows stay, per the persisted-state ruling.

### 9. Notes helpers are copied rather than shared (duplicate-helpers, medium, -185)

- Locations: `session_notes_committed_test.go:89,127,177,344,372`; `session_notes_self_echo_test.go:262,312,359,417,463,515,587`; `session_notes_test.go:25`; `session_notes_mutations.go:402`; `session_openai_continuation_phase4d_test.go:375`
- Evidence: `parkNotesSave` and `parkHumanNoteSave` differ only in the fault field. self_echo builds the assistant call, tool execution and tool-result turn seven times. `sessionURLsForTest` duplicates the exported accessor, which `server/appwire_notes_k3_test.go:84` also needs.
- Plan: one park helper taking a fault setter; `recordAgentNoteRound(t, s, anchor, text)`; use `SessionURLsForTest` in the 12 local uses; one non-blocking event drain for the notes files.
- Behavior at risk: none removed, set-up only.

### 10. The opaque-skill fixture and two-step adapter are copied across the skill suites (missing-kit, high, -300)

- Locations: `session_skill_delivery_test.go:34,64,134,176,234,291,343,442,520,602,1097,1161,1219,1277`; `session_skill_activation_test.go:663,714,884,1000,1074,1107,1213,1245`; `session_skill_reload_test.go:197,212,264,372,439`
- Evidence: the `name: opaque` file literal appears 52 times in five files, `markGitRoot(t, root)` 70 times in six, and `useSkillCall("skill-1", "opaque")` 19 times in three. Most sit beside a hand-written `calls` counter that returns use_skill then communicate. `range state.Outcomes` scans appear 22 times although reload:197,212 already has lookups.
- Plan: in `session_skill_helpers_test.go`, add `newOpaqueSkill(t, controls, body)` returning root and source, and `useSkillThenDone(names...)` returning a `ScriptedAdapter`. Move the reload outcome lookups there and use them. Convert file by file.
- Behavior at risk: none removed. Keep literals where the frontmatter is the subject.

### 11. Changed-source delivery and reload failure tests are paired clones (duplicate-tests, medium, -110)

- Locations: `session_skill_delivery_test.go:442,520`; `session_skill_reload_test.go:372,439`
- Evidence: delivery:442 and :520 share set-up and drive line for line, including the `after_execute` source swap and fold. :520 lacks only the inventory-advanced check. The reload pair differ in mutation and error code.
- Plan: move the inventory and event-count checks into :520 and delete :442. Table the reload pair.
- Behavior at risk: inventory advancing to changed content, one event per new body. Mutation: keep the old identity when a corrected body is delivered (merged test fails).

### 12. Reload tests bypass their own receipt helper (duplicate-helpers, medium, -150)

- Locations: `session_skill_reload_test.go:853,941,1009,1109,1329,1430,1443,1506,1600,1656,1696,1730,1776,1809,1880,1949`
- Evidence: `plantReloadReceipt` (1949) seeds one delivered handoff, yet the file has 14 `PendingHandoffs = []schema...` assignments, most of the same shape. The "unused" responder appears 13 times. 1430 inlines what `failSessionTranscript` (1696) does.
- Plan: use the helper wherever one delivered receipt is seeded, make "unused" the default responder of `newReloadSession`, and call `failSessionTranscript`. Multi-receipt and phase-specific literals stay.
- Behavior at risk: none removed.

### 13. Skill restore set-up is repeated beside existing restore helpers (duplicate-helpers, medium, -90)

- Locations: `session_skill_compaction_restore_test.go:24,143,205`; `session_skill_compaction_publication_test.go:130`; `session_skill_activation_test.go:44,256,324,372,1480`; `session_skill_reconcile_test.go:57,151,215,274,429`
- Evidence: `RestoreSessionFromMeta(c, NewOpenAIProfile(...))` with its client set-up appears 14 times in four files. `restoreSkillCompactionSession` already does load, client, restore and cleanup.
- Plan: rename it `restoreSkillSession(t, stateDir, id, workDir)` and add a variant that takes metadata. reconcile:415-424 can break the path through `breakSessionMetaPath` if that takes a state dir and ID.
- Behavior at risk: none removed. Reconcile restores in the original root, so the work directory must stay a parameter.

### 14. One test exercises only a test adapter (over-testing, medium, -75)

- Locations: `session_skill_delivery_test.go:1350-1436`; `session_openai_continuation_phase9_test.go:394-458`
- Evidence: `TestSkillContinuationAdapterScriptingIsRaceFreeUnderConcurrentDrive` drives `skillContinuationAdapter` from two goroutines and has no assertion. testing.md bars tests of test-only helpers. The adapter near-clones `phase9RetryAdapter`; both wrap `agenttest.Script`.
- Plan: delete the test and use one continuation adapter for both suites.
- Behavior at risk: none in production.

### 15. Continuation tests inject a support table equal to the shipped default (duplicate-helpers, high, -230)

- Locations: `session_openai_continuation_phase4d_test.go:52,132,260,352`; `session_openai_continuation_phase5b_test.go:80`; `session_openai_continuation_phase9_test.go:19,45,147,219,245,535,574`; `session_openai_continuation_phase10_test.go:47,110,156`; `session_prefix_replay_http_test.go:461`; `session_skill_delivery_test.go:1448`; `session_model_call.go:1458`; `../llm/responses_continuation.go:226`
- Evidence: `phase4DIEnabledSupport` has the same family, proven flags, `Enabled` and 3600-second age as `DefaultResponsesContinuationSupportRegistry`. Only the proof IDs differ, and no production code reads them. The override therefore changes nothing in these tests. `newPhase9ContinuationSession` exists, but phase9 alone repeats its literal four more times. phase9:19 repeats the first stage of phase9:219, and prefix_replay:461 proves the same fallback over real HTTP.
- Plan: drop the override from the slice, use one `newContinuationSession(t, client, opts...)`, and delete phase9:19 after moving its marker checks into :219. Keep the production seam while the fuzz tests inject other tables.
- Behavior at risk: fallback resends full history. Mutation: send only the delta on fallback (prefix_replay:461 and phase9:90 fail).
- Risk: if the default is ever disabled these tests will fail, which is the right signal.
- Note outside the slice: `session_model_stream_fuzz_test.go:600` injects support only when `registryEnabled` is set, so its false case falls back to the enabled default. Check whether that dimension does anything.

### 16. Six tests hand-write the same scripted Responses server (missing-kit, medium, -110)

- Locations: `session_openai_continuation_phase0a_test.go:39`; `session_openai_continuation_phase4d_test.go:222`; `session_openai_continuation_phase5b_test.go:33`; `session_openai_continuation_phase9_test.go:97`; `session_openai_malformed_tool_call_test.go:37,407`; `session_prefix_replay_http_test.go:56`
- Evidence: each checks method and path, records the body under a mutex, counts requests and writes a communicate call built from the same argument map. `pxServe` already records bodies and answers by arrival index.
- Plan: generalize `pxServe` into a shared helper that also rejects unexpected paths, plus `writeCommunicateDone(...)`. Convert the six sites.
- Behavior at risk: none removed. Keep the unexpected-request failure in each script.

### 17. The live continuation proof has an undocumented gate (never-runs, medium, 0)

- Locations: `session_openai_continuation_phase12_live_test.go:27-33,68`; `../docs/developing-evener/testing.md:22,372`
- Evidence: `EVENER_OPENAI_RESPONSES_PHASE12_E2E` occurs only in this 462-line file and two June proof documents. No Makefile target, workflow or developer guide names it. It injects its own support table instead of testing the shipped default.
- Plan: Jesse decides. Keep it as the live check of the shipped default (rename, drop the override, document it beside the other live gates), or delete it (-462) because the rollout proof is recorded. I recommend keeping it: it is the only live check of continuation found in this slice.
- Behavior at risk: if deleted, detection of provider-side changes to `previous_response_id`.

### 18. The native-vision matrix is written as separate functions (duplicate-tests, high, -380)

- Locations: `session_vision_native_test.go:36,57,85,126,172,206,231,258,284,312,341,374,405,424,443,461,550,598,623,831,858,885,911,1025,1059,1094`
- Evidence: eight tests assert success, no description and zero calls after changing one input. Thirteen vary media, route error and session capability, then assert outcome and call counts. Three leak tests share a body.
- Plan: three tables: native skip, route and fallback, and error leakage. Keep every row, because each pins a different branch.
- Behavior at risk: every branch of the skip and fallback decision. Mutation: ignore fallback capability, media type or protocol in turn; the named row must fail.

### 19. Smaller vision suites repeat native coverage and servers (duplicate-tests, medium, -150)

- Locations: `session_vision_model_test.go:18,53,82,97,138,176,197`; `session_vision_native_test.go:145,689`; `session_vision_chat_document_test.go:41,95,117,171`; `session_vision_effort_test.go:30,63,100,178,574-628`
- Evidence: model:18 is covered by native:689 and model:53 by native:145. The two chat servers and part scanners differ only in part type. The effort pairs differ in one input. model:21,82 still use the coverage-wave helper `s3cov_visionSession`.
- Plan: delete model:18 and :53, parameterize the chat server by part type, fold the effort pairs, and merge model:197 into :97 while keeping its snapshot assertion.
- Behavior at risk: off makes no call; an explicit reference still routes. Mutation: ignore the off setting (native:689 fails); skip the explicit reference (native:145 fails).

### 20. Offline registry loading is copied at 13 sites (missing-kit, medium, -120, cross-cutting)

- Locations: `session_vision_native_test.go:507,553,626,723,784`; `session_vision_try_once_test.go:166,351,412,472,555,652`; `session_namer_temperature_test.go:42`; `session_singlecall_test.go:418`; `session_tools_hub_provider_schema_test.go:36`; `profile_testhelpers_test.go:93`
- Evidence: each passes the same offline, no-cache, no-user-layer, temp-root and empty-env options, then its own instances. `registry.WithNoUserLayer()` occurs 39 times in 22 agent test files. The existing `loadOfflineRegistry(t)` takes no instances.
- Plan: extend it to `loadOfflineRegistry(t, instances)` and move it to `profile_testhelpers_test.go`. Do not use `testRegistryWith` where a test calls `ApplyLive`, because that registry is memoized and shared.
- Behavior at risk: none removed.

### 21. Older skill and slash tests are covered by the typed journeys (duplicate-tests, medium, -190)

- Locations: `session_skills_test.go:83,215,263,424,520,555`; `session_skill_activation_test.go:663`; `session_slash_command_test.go:42,355,367,395,407,499`
- Evidence: `TestUseSkill_ReturnsBody` and `TestUseSkill_EmitsEvent` are subsets of the activation "tool" route, which checks the complete body, one event and the inventory. session_skills:215 repeats the "plugin qualified" row at slash:64. :520 and :555 differ only in the shadowing source. :424 builds a git root it never uses.
- Plan: delete session_skills:83, :263 and :215. Table the shadow pair, the three unhandled inputs, and the bare and qualified expansions.
- Behavior at risk: body delivery and a single activation event. Mutation: drop the event or truncate the body (activation:663 fails).

### 22. Namer tests poll and clone (slow, medium, -110)

- Locations: `session_namer_quota_test.go:149,232,265`; `session_namer_test.go:205`; `session_namer.go:370-395`; `session_namer_temperature_test.go:68,99,134,162,189`
- Evidence: `awaitSettledFailures` sleeps 5 ms in a loop and its comment records a past race. `finishSessionNamer` releases `sendersWG` only after the pending state is cleared, and session_namer_test:205 already waits on it. The five temperature tests differ in registry, reference and whether temperature is sent.
- Plan: replace the poll with `sendersWG.Wait()` plus count assertions. Table the temperature tests and the two model-switch tests.
- Behavior at risk: the quota latch and its reset. Mutation: remove the latch, then remove the reset on switch; the prompt, compaction and switch tests must fail.
- Runtime: removes the 5 ms polling. Not measured.

### 23. Copy oracles and subtests that return early (weak-oracle, medium, -25)

- Locations: `session_notes_controls_test.go:100,112,132,148`; `session_notes_outer_journal_test.go:150`; `session_notes_adversarial_test.go:76,170`; `session_notes_refine_test.go:241`; `session_notes_test.go:178,599,621,891`; `session_skill_delivery_test.go:725`; `session_openai_malformed_tool_call_test.go:174,180,329`; `session_namer_test.go:237`; `session_vision_native_test.go:1048,1082`
- Evidence: controls:100 and :112 return on error, and controls:148 proves those inputs are rejected, so their assertions never run. The other sites match phrases such as "no URL entry with id", "arguments were not valid JSON" and "source text is empty".
- Plan: delete the two subtests. Elsewhere assert wire codes, sentinel errors, or structured fields such as `IsError` and `PrevalOnly`. Where no typed error exists, assert the offending ID and the unchanged state.
- Behavior at risk: control bytes in stored URLs. Mutation: accept C1 controls (controls:148 fails).

### 24. About two dozen tests run serially without process state (slow, low, +25)

- Locations: `session_notes_test.go:629`; `session_notes_outer_journal_test.go:93,118`; `session_notes_committed_test.go:207`; `session_openai_continuation_phase5b_test.go:28`; `session_openai_continuation_phase9_test.go:90`; `session_skill_activation_test.go:130,1439`; `session_skill_compaction_test.go:457`; `session_skill_delivery_test.go:1726,1785,1855,1916`; `session_skill_reconcile_test.go:28,239,305,389`; `session_skill_reload_test.go:1430,1647,1721,1764,1974,2025`; `session_slash_command_test.go:42,124,148,190`
- Evidence: none calls `t.Setenv` in the text I read, and the save-failure ones break a file in their own temp directory. Agent tests are parallel by default.
- Plan: add `t.Parallel()` and check with the race lane in CI. Leave the environment-setting skill, collision, directory-link and evener-wide command tests serial, and also `session_singlecall_test.go:396`, which registers a process-global protocol.
- Risk: a hidden shared seam would appear as a race.
- Runtime: more overlap in the package. Not measured.

### 25. Persisted-read subtests repeat one body eight times (duplicate-tests, low, -60)

- Locations: `session_notes_persisted_read_test.go:16,101-174`; `session_notes_atomic_test.go:252`; `session_notes_legacy_test.go:54`
- Evidence: eight subtests change the stored bytes and the expected note or error. `strictSnapshotJSON` is also written out as a literal in two other files.
- Plan: table the subtests and share the literal.
- Behavior at risk: strict decoding and legacy fallback. Mutation: accept an unknown field (its row must fail). Every persisted-format row stays.

## Sequence

1. Fix the tests that prove nothing: findings 2, 3, 14 and 23.
2. Delete covered duplicates with redundancy proofs: 1, 7, 11, 21.
3. Fold tables: 6, 18, 19, 22, 25.
4. Add helpers, then convert callers: 20, 16, 15, 10, 12, 13, 8, 9.
5. Replace the goroutine-dump test (4), then add `t.Parallel()` (24).
6. Rename and regroup files last (5). Ask Jesse about the live proof (17).

Estimated total: about -2,900 lines, excluding the live proof. Each removal needs `dev test-redundancy` proof and a test-inventory diff.

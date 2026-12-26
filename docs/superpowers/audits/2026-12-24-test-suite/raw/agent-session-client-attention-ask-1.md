# Test audit: agent-session-client-attention-ask-1

Scope: 41 files under `agent/`, 496 top-level tests plus 2 fuzz targets and 1 benchmark. All paths below are relative to `agent/`. Net line figures are estimates.

Method: source reading, grep and one counting script. No tests, builds or mutations were run. Every "would survive" or "cannot fail" claim comes from reading the test beside its production code and needs the seeded mutation named in its plan at PR time.

## Health

The behavior coverage is strong: durable store crash seams, restore against live state, attention parking and ask fences all run through real paths with a scripted provider. The cost is repetition. The same scenario is often tested once per review round, setup is inlined where a helper exists in the same file, and three files hold most of the slice (5,844, 4,470 and 4,048 lines) while 8 fence files hold one topic each in under 160 lines. A few tests cannot fail for the reason they state.

## Reading record

- Read in full: queue_branches, persist, persist_covtest, attention_cov, attention_branches, client_mutation_cov, handlers, input, input_claim, input_recovery, mentions_recovery, daemon_steer, provenance, doctor_drift, all `ask_fence_*`, fence_carry, fence_receipt, answer_link, resolution_wire, durable_admission, turn_admission, interrupt_boundary, awaiting, livelock, paused, rearm_entries, fold_cursor, shared_writer.
- Read except for small gaps: `session_attention_test.go` (gaps near 420-460, 3800-4000), `session_ask_test.go` (gaps near 670-1040, 1960-2130), `session_client_mutation_queue_test.go`.
- Sampled: `session_attention_fuzz_test.go` (first 60 lines and the function list).

## Inventory

| File | Lines | Tests | Serial |
|---|---|---|---|
| session_attention_test.go | 5844 | 89 | 68 |
| session_ask_test.go | 4470 | 88 | 1 |
| session_client_mutation_queue_test.go | 4048 | 80 | 3 |
| session_client_mutation_queue_branches_test.go | 1346 | 36 | 0 |
| session_attention_livelock_test.go | 934 | 15 | 14 |
| session_ask_interrupt_boundary_test.go | 798 | 9 | 0 |
| session_client_mutation_persist_test.go | 755 | 10 | 0 |
| session_attention_branches_test.go | 626 | 20 | 2 |
| session_client_mutation_persist_covtest_test.go | 568 | 26 | 0 |
| session_awaiting_test.go | 460 | 15 | 0 |
| session_ask_turn_admission_test.go | 441 | 7 | 0 |
| session_attention_fold_cursor_test.go | 400 | 8 | 7 |
| session_client_mutation_input_claim_test.go | 394 | 4 | 0 |
| session_ask_durable_admission_test.go | 334 | 8 | 0 |
| session_client_mutation_mentions_recovery_test.go | 331 | 4 | 0 |
| session_attention_rearm_entries_test.go | 299 | 6 | 6 |
| session_ask_answer_link_test.go | 297 | 4 | 0 |
| session_attention_fuzz_test.go | 280 | 0 | 0 |
| session_attention_paused_test.go | 271 | 9 | 7 |
| session_client_mutation_handlers_test.go | 271 | 4 | 0 |
| session_client_mutation_input_recovery_test.go | 245 | 5 | 0 |
| session_client_mutation_input_test.go | 216 | 2 | 0 |
| session_attention_cov_test.go | 210 | 12 | 0 |
| session_ask_fence_consumption_test.go | 200 | 4 | 0 |
| session_ask_fence_restore_test.go | 154 | 2 | 0 |
| session_client_mutation_daemon_steer_test.go | 146 | 4 | 4 |
| session_ask_fence_journal_test.go | 136 | 4 | 0 |
| session_ask_fence_transform_test.go | 125 | 2 | 0 |
| session_client_mutation_cov_test.go | 118 | 3 | 0 |
| session_client_mutation_provenance_test.go | 118 | 3 | 0 |
| session_ask_fence_snapshot_test.go | 117 | 3 | 0 |
| session_ask_fence_clear_test.go | 113 | 1 | 0 |
| session_client_mutation_fence_carry_test.go | 111 | 1 | 0 |
| session_ask_resolution_wire_test.go | 101 | 1 | 0 |
| session_ask_fence_boot_test.go | 81 | 1 | 0 |
| session_client_mutation_fence_receipt_test.go | 74 | 1 | 0 |
| session_attention_shared_writer_test.go | 69 | 1 | 1 |
| session_ask_fence_admission_test.go | 68 | 1 | 0 |
| session_ask_fence_empty_set_test.go | 67 | 1 | 0 |
| session_ask_fence_legacy_test.go | 67 | 1 | 0 |
| session_client_mutation_doctor_drift_test.go | 63 | 1 | 0 |

## Findings

### 1. Tests that cannot fail for the reason they state (weak-oracle, high)

- `session_attention_branches_test.go:599-621`: all five cases pass a nil opener. Production (`session_attention.go:447-456`) rejects a nil opener after the identity and role/content checks, so removing either earlier check still returns an error. Cases 1-4 pass regardless.
- `session_awaiting_test.go:59-76` `InterruptStaysIdle`: the provider returns a plain `FinalResponse`. `armAwaitingAtSettle` (`session_state.go:813-819`) needs a pending ask or `awaitingAnswer`, so state could never be awaiting. `TestAskUser_InterruptedTurnEndsIdle` (`session_ask_test.go:599`) covers the claim with a posted ask.
- `session_awaiting_test.go:78-103` `NextInputClearsAwaiting`: both turns end on an ask, so the session is awaiting whether or not the second input cleared the first ask. Nothing observes the clear.
- `session_attention_test.go:3609-3678` `FailedEmptyCoverageTurnRefiresViaArmKick`: the second scripted step never runs, `wakes` is never read, and the second half sets the wake flag by hand and checks it stays set. The first half repeats 2941.
- `session_client_mutation_queue_branches_test.go:1263-1294`: asserts on its own literal and never calls the projection it names.

Plan: pass an opener that calls `t.Fatal` in the four validation rows. Delete `InterruptStaysIdle`. Assert `askPendingCount()==1` after the second input (a missed clear gives 2). Trim 3609 to the flag check and rename it. Delete 1263. Mutations: drop the identity check; drop the role check; skip the pending clear on user input; clear the wake flag on a failed empty turn.

### 2. Fence characterization tests describe a design that has since landed (docs/duplicate-tests, medium)

`session_ask_fence_empty_set_test.go:9-28` says "the pair parameters do not exist on TurnQueueParams/TurnSteerParams". They do (`appwire/types_turn.go:1130,1162,1185`), and `session_ask_fence_journal_test.go:26-37` proves the typed refusal. `session_client_mutation_fence_receipt_test.go:9-29` asks a later change to "flip" it. `session_client_mutation_fence_carry_test.go:73-101` asserts struct field names by reflection and looks for the text "preconditions" in JSON.

Survivors: empty set -> `TestAskFenceEmptyAndMalformedCaptureRefused` plus the plain queue and steer rows in `TestClientMutationHandlers_ReplayReturnsTheOriginalReceiptWithoutRepeatingTheEffect`; receipt replay -> the same handler table; journal carry -> `TestAskFenceSteerCaptureSurvivesJournalReopenAndCopy`. Add one assertion to `TestClientMutation_SteerPublicPathUsesDurableAuthority` that a steer creates no queue entry. Delete all three files. Mutations: accept a fenced input on an empty set; drop captures on store reopen; make steer append a queue entry.

### 3. Snapshot validator: 17 cloned tests matched on error text (duplicate-tests, medium)

`session_client_mutation_persist_covtest_test.go:43-309` repeats build, edit one field, `contains(err.Error(), ...)`; 21 text matches in the file. Comments cite old production lines ("line 298-300"; the validator is now at `session_client_mutation_persist.go:353`).

Fold to one table in `session_client_mutation_persist_test.go` that asserts an error, with a valid control row. Caution: some rows are isolated only by their text today. `InvalidPayload` (177) also has an empty hash and `EmptyPayloadNonTerminal` (131) also has no hash, so a later check would reject them. When the text oracle goes, give each row a correct value in every other field (hash of the invalid payload, a hash on the empty payload). Mutation proof: delete each validator check in turn; exactly its row must fail.

### 4. Three validator branches have no rejection test (coverage-gap, medium)

`validateClientMutationSnapshot` rejects bad command preparations (persist.go 399-414), incomplete or duplicate daemon steering (438-447) and incomplete recovery outcomes (448-452). Direct validator calls in tests occur only in persist_covtest, which has no case for these, and no agent test file references the `CommandPreparations` or `RecoveryOutcomes` fields or their JSON keys. Add about 8 rows to the table from finding 3.

### 5. `session_client_mutation_queue_branches_test.go` tests private helpers one by one (over-testing, medium)

1,346 lines, 36 tests. Constants compared to literals (19-36); seven `rejectClientMutation` tests (136, 161, 180, 196, 1249, 1332, plus queue_test 480); nil guards (1192-1238); long subtests for clone, ids, index, take, remove and combine (331-740, 984-1066); text oracles at 243, 321, 828, 836, 1137; unused-import anchors at 1345-1346.

Keep `RestoredManagerSteeringKeepsAuthor` (942), `ReturnClaimedQueuedMutation` (1072), `RejectClientMutationKeepsTheMarkOfWrappedData` (180) and `ClientMutationQueueEntryReserved` (567). Fold the rest into tables and delete constants, empty receipt, populated projection and duplicate reject tests. Public-path survivors: `TransformTakeoverTargetsReservedEntryIDs` (queue_test, take/reserve/remove), `DrainPreservesMessageBoundaries` and `TestClientMutationMentionsDrain` (combine), `RejectionCarriesJournaledRejectionCause` (reject). Mutations: ignore reservations in take; join drained text without a blank line; drop the cause stamp.

### 6. `session_attention_cov_test.go` repeats `session_attention_branches_test.go` (duplicate-tests, medium)

cov 104, 119 (first half), 147, 158 and 180 match cases in branches 237-275. One cov case is unique: a steering turn carrying an AttentionResolution and no AttentionID (133-142), which reaches the kind check. Nil-receiver tests (47-88) cover guards only. The `row`/`marker` closures are copied at branches 301-310, 347-356 and 413-422. Move the unique case into the branches table, delete the cov file, share one row builder, and drop the unused-import anchor at branches:626. Mutation: accept a resolution on a non-resolution turn.

### 7. Steering-carrier failure matrix tested twice (duplicate-tests, medium)

Four cells (answering steer or human note; append failure or selection failure) each have a tag test (`session_ask_test.go` 1299, 1410, 1456, 1502) and a restore test (2503, 2564, 2622, 2676). 1502 and 2676 have the same setup. 4004 adds live state for one cell.

One four-row table asserts live count, persisted `SteeringCarrier`, restored count and restored state. Drive `ProcessPendingUserInput` where reachable, since that runs the entry clear; the note plus selection-failure row must still call `recordFailedSteeringSelection` directly. Mutations: always tag, never tag, skip the entry clear for an answering steer.

### 8. "LiveState... MatchesRestore" clones, three of which never restore (weak-oracle, medium)

Eight tests at `session_ask_test.go` 4004, 4041, 4092, 4130, 4173, 4226, 4277, 4340. 4004, 4092 and 4130 check only live state. 4092 and 4130 also build the session with `SessionConfig{}`, so they have no explicit StateDir to restore from. Fold seven into a table over the terminal path with a shared close, restore and compare step; keep the observer-yield test (4340) separate. Mutation: settle idle after a provider error with a pending ask.

### 9. Queue tests superseded by later tables (duplicate-tests, medium)

- `CanonicalTextAndImagePayloadsArePreserved` (225-266): add image metadata to the mixed row of `InputShapesMatchDaemonBoundary` (56), which already DeepEquals start, steer, queue and drain.
- `QueueReplayDoesNotDuplicateEffect` (527-554): survivor is the queue row of the handlers replay table.
- `QueueRejectionIsRecordedDurably` (322-354): survivors are the queue row of `PendingInterruptRefusesExceptCancel` (queue unchanged, replayed after the fence clears) and `RejectionCarriesJournaledRejectionCause` (363, journal state).
- `QueuedFileProjectionCarriesStagedSize`: `FileProjectionCarriesAttachmentReferenceAndHash` asserts the same queued size with the same bytes.

Mutations: drop image metadata; re-apply a replayed queue; skip journaling a refusal; drop size from the queued projection.

### 10. Restored-boundary fork tests (duplicate-tests, medium)

`session_ask_interrupt_boundary_test.go:538-616` states that its assertions "are themselves invariant to the shift", checked by disabling the shift. `DivergenceShiftDecidesSteerProvenance` (635) pins the observable. Delete 538. The identical 17-line note-provenance seed is at 465, 538 and 635; after the deletion two copies remain, so leave them inline or use an existing seed helper. Mutation: disable the repair shift; 635 must fail.

### 11. Ask setup and restore are inlined beside existing helpers (duplicate-helpers, medium)

`runAskRound` and `driveAsk` (`session_ask_test.go:153-169`) exist, yet the literal `ProcessInput(..., "which db should we use?")` appears 44 times in that file. The `Meta(); Close(); restoreAskSession` sequence starts 29 times there and 49 times across the slice. Adopt `driveAsk`; add `closeAndRestoreAsk(t, sess)`. `session_ask_durable_admission_test.go:171-193` also inlines `assertDurableAdmissionAskRestoresAwaiting` from the same file.

### 12. Ask validation tests match copy (weak-oracle, medium)

`session_ask_test.go` 294, 309, 3804-3808, 3844-3848, 3875-3879, 3901-3905 match validation prose. 212 matches "unknown tool". 278, 333, 443, 1022, 3669, 3692 and 3774 compare imported copy constants. 1047-1112 and 3485 match the compact refusal. `session_attention_paused_test.go:59,110-123,156,162,176` match banner prose. The rule is in `docs/developing-evener/testing.md` (Copy Is Not a Test Oracle); decision Q12 also puts error text in the copy ratchet.

Fold the six validation tests into one table asserting IsError and nothing posted, each row one edit from valid arguments. 1112 is worse than a style issue: `CompactProceedsOnAwaitingProjectionWithoutPendingAsk` passes for any other Compact error and would pass if the refusal were reworded. Give the refusal a sentinel error and match with `errors.Is`. For the pause message, assert the warning code, count and absence of provider text; the per-kind wording needs a typed remedy if it is to be tested.

### 13. Shorthand equivalence compares too little (weak-oracle, low)

`session_ask_test.go:3660` claims the shorthand and batch forms are equivalent but compares counts and one question string. DeepEqual the two pending entries after clearing call identity. Mutation: drop option descriptions in shorthand decoding.

### 14. Redundant ask and rearm tests (duplicate-tests, low)

- `EarlyAskStillEndsTurn` (456) has the same script as `BoundaryEndsTurnAwaiting` (416). Its comment describes a scripted read_file call that is absent.
- `RestoreRederivesAwaiting` (1210) checks state only; 3368 and 3497 restore the same shape and check more.
- `RearmYieldsSamePendingIDsAsFileFold` (`session_attention_rearm_entries_test.go:166`) is implied by 79, which compares the folded entries with those on disk and checks the pending ids.
- `RejectsFollowUpWhileAnswerTurnClearsOldAsk` and `RejectsFollowUpWithCalllessRestoredAsk` (`session_ask_turn_admission_test.go`) differ in one TurnID field. Make two rows.

### 15. Root-attention coverage and prelaunch-stop clones (duplicate-tests, medium)

- The mid-turn append-and-arm step is copied at `session_attention_test.go` 2701, 2787, 2874, 2941, 3357, 3470, 3609. A table over the entry kind covers 2701, 2874 and 2941; the other tests share a small step builder. `CoverageCreditsOnlySettledRounds` (3285) rebuilds what `rootWithMidTurnAttention` (3192) returns.
- 4567 and 4596 differ only in `callerCommitted`. 4829 and 4866 share fixture and assertions apart from the arm fault.
- The receipt-count lock block repeats in about 8 prelaunch tests; put it on `strandedStopFixture`.

### 16. Attention-rail Stop and re-engage boilerplate (duplicate-helpers, medium)

`session_attention_livelock_test.go` has 13 `InterruptClientMutation` blocks, 5 `AcceptClientMutationStart` re-engagement blocks and 12 `drainSessionEvents` calls, in a repeated sequence of session, queue, arm, stop. Add `stopSession(t, s, id)` and `reEngage(t, s, id)`, and a `newParkedAttentionSession` for the tests that start parked. `session_attention_paused_test.go:249` uses the same sequence.

### 17. Transcript seeding and fault filesystems are hand-rolled (duplicate-helpers, medium, cross-cutting)

- `session_attention_test.go` calls `transcript.NewWriter` 28 times. `newAttentionFoldTranscript`, `attentionSteeringTurn`, `attentionCommitTurn` and `appendAttentionTurns` exist in `session_attention_fold_cursor_test.go:124-157`, and `writeEmptyAttentionTranscript` at 5746. The four fold-memo tests (42, 140, 218, 262) repeat both the seeding and the seam install.
- `openDelegateTreeController` with a fixed clock is written out at 1395, 1561, 1629 and 2150.
- Five fault filesystems (5149, 5254, 5303, 5412, 5788) repeat Create and, in three, OpenFile wrappers around one overridden file method. `environmentSyncFailureFS` and seven or more others in the package do the same. Replace the five with one wrapper taking onWrite, onSync and onTruncate hooks. Preserve one difference: `attentionSyncBarrierFS` and `attentionFailNextSyncFS` wrap Create only.
- This reuses the existing `transcript.OpenWriterForSessionWithFS` seam. Decision G7 phases afero out, so do the consolidation once, in whichever form the seam takes after that migration.

### 18. Wire-error and interrupt-fence helpers duplicated (duplicate-helpers, low)

`wireCode` (handlers_test 117), `requireWireCode` (input_test 15) and `assertClientMutationConflict` (queue_test 2145) all unwrap a WireError and check its code. `setInterruptFence` (handlers_test 126) repeats `armTestInterruptFence` and `disarmTestInterruptFence` (queue_test 291, 308). Keep `requireWireCode` and the arm/disarm pair in a `session_client_mutation_helpers_test.go`.

### 19. 113 serial tests, most without a stated reason (slow, medium)

113 of 496 tests lack `t.Parallel()`. Nine touch global state: the four fold-memo tests, the three `drainUntilParked` users (4435, 4461, 4484), 4668, and the slog test (`session_attention_paused_test.go:132`). My scan found no direct global write in the other 104. It does not see globals reached through helpers beyond those listed. By file: attention 60 of 68, livelock 14, fold_cursor 7, rearm_entries 6, paused 6, daemon_steer 4, queue 3, branches 2, ask 1, shared_writer 1.

`docs/developing-evener/testing.md` makes parallel the default. `docs/developing-evener/agent-test-serial-prefix.md` records that a 340-test sweep was not landed because it failed 2 of 12 stress runs. So convert file by file, starting with fold_cursor and daemon_steer (store and file only) and livelock (its `TestSteerReEngagesParkedRootAttention` already runs in parallel on the same helper), with a repeated CI race run per batch. Leave `TestRestoredSessionRetainsNoDecodedTranscript` serial because it depends on a GC. Fix finding 20 first.

### 20. Fixed sleeps and short hang ceilings (flaky-risk, medium)

- `session_awaiting_test.go:68,236`: `time.Sleep(50 * time.Millisecond)` guesses that the provider step has started before the cancel. In `RestoreUserLastTurn` an early cancel could land before the dangling input is recorded, which is the premise of the test. Signal from inside the provider step.
- `session_attention_test.go`: nine `f.drain(t, 2*time.Second)`, two at 3s, raw 2s ceilings at 490, 4217, 4224 and 4702, `awaitWithin` at 2s and 5s (4724, 4735), and a 5s context at 4694. These guard hangs in real goroutine work. The shared ceiling in testing.md is 30s. Use `tripwireCtx` and drop the duration argument from `drain`. These are hang guards, so no asserted budget is weakened.

### 21. File layout (organization, medium)

- Split `session_attention_test.go` by topic, moving tests whole: fold reads (42-329), recovery and durability (331-976), transcript reads (978-1264), cold replay (1300-2590), root coverage (2623-3790), prelaunch stop (4006-4940), owner transfer (5525-5845), fixtures into `session_attention_helpers_test.go`.
- Split `session_ask_test.go`: registration and validation, boundary and holds, restore derivation, steering carriers, interrupt markers, live-against-restore.
- Split `session_client_mutation_queue_test.go`: queue and crash seams, skill selections (2161-2985), files (2987-4048).
- Merge the fence files left after finding 2 into `session_ask_fence_test.go` (admission, journal, transform, snapshot, boot) and `session_ask_fence_restore_test.go` (restore, consumption, clear, legacy).
- Rename or empty `*_cov_test.go`, `*_covtest_test.go` and `*_branches_test.go`. `session_client_mutation_cov_test.go:24` asserts only a non-nil error for a mismatch; assert `CodeInvalidRequest` when moving it.
- `TestExecTool_HookContextFailureKeepsToolState` (`session_awaiting_test.go:331`) belongs with the tool hook tests.

Prove each split with `scripts/ops/test-inventory.sh`.

### 22. History and review rounds in comments (docs, low)

About 97 lines in the slice carry review rounds, issue numbers, spec sections or "Task N" (73 in `session_ask_test.go`). Two whole comment blocks narrate superseded behavior (`session_ask_fence_restore_test.go:101-113` says "This test passes today" and refers to a spike). A comment after the last function in `session_ask_test.go` (about 4465-4470) describes no test. AGENTS.md puts this in commit messages. Rewrite to the invariant while moving each file.

## Recommended sequence

1. Findings 1, 4, 8, 13: repair oracles and add the validator rows, so later deletions rest on tests that can fail.
2. Findings 2, 3, 5, 6, 9, 10, 14: deletions and tables, one PR per file pair, each with its seeded mutations and `dev test-redundancy` output.
3. Findings 7, 11, 12, 16, 18: ask and livelock helpers and tables.
4. Finding 20, then finding 19 in small batches.
5. Findings 15 and 17, coordinated with the owners of the other fault filesystems and G7.
6. Findings 21 and 22 last, so moves carry the reduced files.

No reachable product defect was found in this slice.

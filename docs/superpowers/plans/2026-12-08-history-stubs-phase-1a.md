# History Stubs Phase 1a Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Stop a session daemon from holding every retained turn body in RAM for its whole
life. Resident history keeps each turn's identity and size facts; payload bytes are re-read
from the transcript on demand.

**Architecture:** Every append already reports where its line landed
(`transcript.Record{Ordinal, Offset, Length}`, `agent/transcript/record.go:44`). Task 1
stamps that range onto the turn as it enters history, so a resident turn carries a pointer
to its own bytes. A stub then drops the payload strings and keeps everything else, and a
miss re-reads that one range and restores the missing payloads onto the resident turn.
There is no ordinal table and no identity matcher: the byte range is provenance, not a
guess.

```mermaid
flowchart LR
  Write["recordTurnOn / appendTurnWithTranscriptMessage"] --> Rec["transcript.Record ordinal, offset, length"]
  Rec --> Stamp["Turn.Stored stamped on the appended turn"]
  Stamp -->|"live.Message DeepEqual persisted"| Sweep["turn-end stub sweep"]
  Stamp -->|differs| Resident["stays resident forever"]
  Sweep --> Stub["stub: identity, part skeletons, TokenParts"]
  Stub --> Readers["body reader"]
  Readers --> Hydrate["hydrateTurn: read the recorded range, restore the payloads onto the resident turn"]
  Hydrate --> Readers
```

**Tech Stack:** Go stdlib, `agent/transcript` (line codec and `Record`), `agent/execenv`
(`OpenRegularBeneathRoot` behind `openTranscriptFile`), `llm` (`TokenPartEstimator`),
`agent/internal/contextmgr` (window and pressure).

**Prior art:** `agent/session_compaction.go:221` (`publishFoldTransaction`) already treats
the transcript as the authority for a turn's form. `persistedPairRef` (`agent/session.go:3817`)
names its entry by ordinal, the publication re-reads the form by ordinal
(`session_compaction.go:499-505`), and `retainedFoldReplayTail` (:612) re-matches turns by
`(Kind, ClientMutationID, Timestamp)` when it needs a turn it did not retain. Two facts from
that machinery shape this plan: a turn's persisted form is a *different value* from its live
form (the fold's own comment says the persisted projection replaces private tool results
with a placeholder), and a post-marker copy is a *different entry* from the one the live
turn was written as (`OriginalOrdinal`, stamped at `session_compaction.go:659-664`, and
skipped as a candidate at :624). Both mean a stub must re-read the entry it was actually
written as, never "an entry that matches".

## What a stub is

Only turns whose parts are target-independently priced are stubbable this phase:
`ContentText`, and `ContentToolResult` whose `ImageData` and `ImageMediaType` are both
empty. `estimateMessageInputParts` (`llm/token_count.go:437`) prices a text part by
`len(p.Text)` and a tool result by the lengths of `ToolCallID`, `Name` and `Content`, the
same under every resolved row. A tool call is not: its `Arguments` length becomes the
trimmed `WireArguments` under three protocols, `ItemID` counts only on Responses, and a
Google thought signature counts only on a matching instance (:459-470). Images price from
decoded dimensions (:1152), thinking branches on protocol and `stripOpaqueThinking`
(:495-520), and audio, documents and web search price by payload fields. A turn holding
any of those stays resident, and so does a tool result carrying media, which keeps
`orphanedToolResultMediaCount` (`agent/session.go:3092`) looking at real `ImageData`.

A stubbed turn keeps the whole `schema.Turn` except the payload sub-values of
`Message.Content`: each part keeps `Kind`, `Phase`, `GoogleStep` and `Machinery`, and a
tool result keeps `ToolCallID`, `Name`, `IsError`, `PrevalOnly` and `DurationMS`. It drops
`ContentPart.Text` and the tool result's `Content` and `ToolState`. It also keeps one
priced fact per turn, `BodyStub.Parts llm.TokenParts`, which is target-independent
precisely because of the eligibility rule above.

`Turn.Stored *TurnStored` and `Turn.BodyStub *TurnBodyStub` are `json:"-"`, so neither the
transcript format nor any appwire projection changes.

## Scope and bound

Resident history is bounded by the compaction window: a fold at `DefaultCompactAt` (0.90,
`agent/internal/contextmgr/manager.go:186`) keeps the artifact, `PreserveRecentTurns` (6,
:178), and the pending-ask and attention tails. What stubbing can reclaim is the turns that
accumulated since the last compaction marker, up to roughly 0.90 of the model's context
window. A round holds those bodies while it builds and sends its request, so the win is
steady-state RSS between rounds on an idle-but-live session, not the request peak.

The client already solves the same problem above the wire: outlines carry `bodyOmitted` and
`bodyBytes` and `thread/items/fetch` returns the bodies, with `BodyHydrator` pinned by
viewport, disclosure, and Find (see [history content](../../product/history-content.md)).
This plan is the daemon-side twin of that shape and does not change the wire projection.

## Global Constraints

1. **`Stored` is the only licence to stub.** A turn carries `Stored` only when its write
   reported a record, the live `Message` was `reflect.DeepEqual` to the persisted one
   written, and the turn is still the element that append produced. A turn without `Stored`
   — attention turns, repair synthetics, folded summaries and checkpoints, note turns, turns
   whose tool results were projected for the transcript, a held turn before
   `attachTranscript`, a resumed turn before Task 6 — is never stubbed and never read.
2. **No new on-disk state, no format change.** `Stored` and `BodyStub` are `json:"-"`;
   the durable file stays authoritative and readable by every older build.
3. **No I/O under `s.mu` or `attentionMu`.** A hydration runs with both released, over a
   captured slice, and re-verifies `historyRevision` and length afterwards.
4. **Hydration preserves resident metadata.** The written copy is not the live turn:
   `recordTranscriptLocked` stamps `Model` (`withEntryModel`, `agent/session.go:4025`) and
   placement stamps `Format`, `TurnID` and `TurnKind` (`agent/transcript/placement.go:83-86`),
   while the appended live turn keeps what it had. `hydrateTurn` therefore returns the
   **resident turn** with the dropped payload fields copied from the decoded entry, after
   checking that the entry's parts align one for one with the stub's. Returning the decoded
   turn would silently rewrite `TurnID` and `Model`.
5. **Stubs re-read their own entry.** Never a post-marker copy (`OriginalOrdinal != 0`,
   `session_compaction.go:624`) and never an identity match. A recorded line is immutable:
   the only truncation is a torn tail at open (`transcript.go:1083`, :1247), which is
   already outside every recorded range.
6. **Nothing target-dependent is stubbed, and there is no session-wide target.** Stored
   parts are the answer for every resolved row, so an estimate needs no equivalence check
   and a model switch changes nothing. A later milestone may stub tool calls and media by
   storing per-part length facts, and must then carry its own equality test across rows.
7. **Stateless sessions never stub.** No state directory means no transcript, matching
   `logPairPersistedLocked`'s own rule (`agent/session.go:3834`).
8. Tests are behavior tests; no test asserts on copy. Every test drives real appends, folds,
   and transcript reads through a temp state directory.

## Review focus

1. **A hydrated turn must equal the turn the request builder would have sent.** The live
   and persisted forms differ in two places today: note turns
   (`agent/session_notes_projection.go:201` passes an escaped `modelBody` and a raw `body`
   to `appendTurnWithTranscriptMessage`) and private tool results
   (`projectToolResultsForTranscript`, `agent/session_tools_transcript.go:149`, whose
   comment states that "the live history retains the complete output"). Minting from the
   transcript for those turns would put raw notes and placeholder output into the request.
   Global Constraint 1 excludes them by construction; Task 1 proves the exclusion with a
   test per site.
2. **The estimate must stay a pure count.** `ContextStatus` (`agent/context_metrics.go:29`)
   samples twice per round, and `estimateTokenPartsFor`
   (`agent/internal/contextmgr/pressure.go:437`) must not allocate per turn. Stored parts are
   target-independent, so the branch is one `if` (Task 3) and a stub costs zero reads under
   any resolved row, including right after a model switch on the `EstimateUsage` path
   (`agent/session.go:2830`).
3. **Hydration must never re-enter a lock.** `prepareModelRequestWithError`
   (`agent/session_model_call.go:285-304`) holds `attentionMu` and `s.mu` while it captures
   the snapshot, the anchor, the coverage and the baseline, and
   `delegateModelHistorySnapshotWithCoverageLocked` (`agent/delegate_tree_steer.go:489-505`)
   does the same. Both capture first, release, then hydrate the captured slice (Task 5). A
   hydration that took `s.mu` under either hold deadlocks.
4. **Provenance must survive a fold and a restart.** `publishFoldedHistory`
   (`session_compaction.go:120`) replaces history wholesale and merges `s.history[snapLen:]`
   back at :127; the retained turns keep their `Stored`. `ResumeHistory`
   (`agent/transcript_read.go:218`) rebuilds from the last marker over entries that
   `OpenWriterForSession` produced (`agent/session_init.go:1112`), and that scan decodes
   lines off a worker pool (`agent/transcript/transcript.go:1194-1240`) — the ranges have to
   be carried through it, and cleared again wherever restore rewrites a message
   (`escapeHistoryWithSessionProvenance`, `agent/session_init.go:1187`). Task 6 owns both.
5. **`PrefixAnchor`** (`agent/internal/contextmgr/anchor.go:16`) hashes the last measured
   turn on every request, so the measurement anchor stays resident (Task 2's sweep excludes
   it) rather than hydrating at `session_model_call.go:1929,1940,1958`.

---

### Task 1: Byte-range provenance, one-range read, and the request-path reader

This is phase 1a. Nothing is ever stubbed here; the task makes provenance exist and makes
the request path go through the reader that later tasks fill.

**Files:**
- Modify: `agent/transcript/transcript.go` (`Entry` gains `Offset`, `Length`)
- Modify: `agent/transcript/scan.go` (populate them from `ReadLine`'s `bytesRead`)
- Modify: `agent/schema/turn.go` (`Turn.Stored *TurnStored`, `json:"-"`)
- Modify: `agent/session.go`: `recordedOrdinal` (`session_execution.go:431`) gains
  `offset`/`length`; `appendTurnAfterTranscriptWriteLocked` (`:3781`) and `recordTurnOn`
  (`:3916`) stamp the appended turn. Those two are the only append doors: the ordinary
  user paths (`session_lifecycle.go:2269,2499`) and assistant replies (`session.go:4270`)
  all reach the first, and `recordTurn`/`recordTurnOn` routes through the second.
- Modify: `agent/transcript_read.go` (`readTranscriptEntryAt`)
- Create: `agent/history_stub.go`, `agent/history_stub_test.go`
- Modify: `agent/session_model_call.go:286-300` and `:530` (hydrate the captured snapshot)

**Interfaces:**
- Produces: `transcript.Entry{Offset, Length int64}` — `Offset` is the byte position of the
  entry's line and `Length` its byte count including the newline, set by `Scan`
  (`agent/transcript/scan.go:36`), which already receives `bytesRead` from
  `ReadLine` (`transcript.go:382`) per line. `DecodeEntry` leaves both zero.
- Produces: `type TurnStored struct { Ordinal uint64; Offset, Length int64 }` and
  `Turn.Stored *TurnStored`; `Turn.stored() bool`.
- Produces: `func readTranscriptEntryAt(ctx context.Context, path, root string, offset, length int64) (transcript.Entry, error)`
  — opens with `openTranscriptFile` (`transcript_read.go:15`), skips `offset` bytes, reads
  exactly `length`, trims the line, and decodes with `transcript.DecodeEntry`.
- Produces: `func (s *Session) hydrateTurn(ctx context.Context, t schema.Turn) (schema.Turn, error)`
  and `func (s *Session) hydrateCapturedTurns(ctx context.Context, turns []schema.Turn) ([]schema.Turn, error)`
  — the second copies only when the slice holds a stub, so the common path is one scan.
  `hydrateTurn` returns `t` with its payload fields restored from the decoded entry, never
  the decoded turn itself (Global Constraint 4).
- Produces: `func (s *Session) stampStoredLocked(index int, persistedMessage llm.Message)` —
  stamps `Stored` from `s.lastRecorded` at `index` only when the resident turn's `Message`
  is `DeepEqual` to `persistedMessage`.

**Semantics:** `Scan` sets `Offset` from a running cursor and `Length` from `bytesRead`.
`appendTurnAfterTranscriptWriteLocked` and `recordTurnOn` hold `attentionMu` for the whole
pair, so after the append callback returns, the turn it appended is the element at
`len(s.history)-1`; both stamp under `s.mu` immediately after `markLastPairOrdinalLocked`,
comparing that element's `Message` against the persisted form the write carried — which is
the form the helper already has in hand, so no signature changes. `hydrateTurn` returns
`errNoStoredBytes` for a turn without `Stored`, and refuses a turn whose decoded entry does
not align part for part with the stub's.

- [ ] **Step 1: Failing tests** in `agent/history_stub_test.go` and
  `agent/transcript/scan_offsets_test.go`:
  `TestScan_EntryOffsetsLocateEachLine` (scan a two-entry fixture, `ReadAt` each
  `(Offset, Length)`, `DecodeEntry`, `DeepEqual` the entry's turn);
  `TestStored_StampedFromTheWrittenRecord` (a user input through
  `acceptUserInputWithSkillSelection`, an assistant reply, and a tool-results turn through
  the real doors; assert each resident index carries a `Stored` whose range decodes to the
  persisted form of that turn);
  `TestStored_AbsentWhenLiveAndPersistedDiffer` (one case through
  `appendTurnWithTranscriptMessage` with distinct messages, one through
  `projectToolResultsForTranscript` with a private output: assert `Stored == nil`);
  `TestStored_SurvivesFoldPublication` (fold, assert the merged post-marker resident turns
  still carry the range they were written at, and that it decodes to the same turn);
  `TestHydrate_RestoresPayloadsOntoTheResidentTurn` (take a copy before the body was
  dropped in the fixture, hydrate, `DeepEqual`; a placement-stamped append proves
  `TurnID` and `Model` come from the resident turn, not the entry);
  `TestHydrate_RefusesATurnWithNoStored`.
- [ ] **Step 2:** `go test ./agent ./agent/transcript -run 'Stored|Hydrate|Scan_EntryOffsets' -count=1`
  → FAIL (undefined symbols).
- [ ] **Step 3: Implement.** Extend `Entry`, `Scan`, `recordedOrdinal`, and the two append
  doors; add `readTranscriptEntryAt`, `hydrateTurn`, `hydrateCapturedTurns`; call
  `hydrateCapturedTurns` on the snapshot after the unlocks at `session_model_call.go:300`
  and `:531`.
- [ ] **Step 4:** Same command → PASS. `go test ./agent -run 'Compaction|Replay' -count=1`
  → PASS. `go vet ./agent ./agent/transcript ./agent/schema` clean.
- [ ] **Step 5: Commit** `feat(agent): record each turn's transcript byte range`.

Nothing is stubbed in this task, so `hydrateCapturedTurns` is a single scan returning its
argument unchanged. The reader has a production caller from the first commit, which is what
keeps it from becoming dead code that only tests exercise.

### Task 2: Stub shape and the mint sweep

**Files:**
- Modify: `agent/schema/turn.go` (`TurnBodyStub`, `Turn.BodyStub`)
- Create: `agent/history_stub_mint.go`, `agent/history_stub_mint_test.go`
- Modify: `agent/session.go` (one field, `historyStubs bool`, default false, and the turn-end
  caller that invokes the sweep when it is set)

**Interfaces:**
- Produces: `type TurnBodyStub struct { Parts llm.TokenParts }`, `Turn.stubbed() bool`,
  and `func (t *Turn) stubPayloads()` — the payload drop described in *What a stub is*.
- Produces: `func (s *Session) stubResidentHistoryLocked(res registry.Resolved) int` — the
  sweep. It requires both locks, refuses while `s.holdTranscriptPublications` is set,
  returns the count stubbed, and never reads. `res` prices the stored parts and is not
  retained, because no eligible part is target-dependent.
- Produces: `contextmgr.EstimateTokenPartsFor(res, turns) llm.TokenParts`, the export of
  `estimateTokenPartsFor` (`pressure.go:437`) with no stub branch yet, so this task and its
  test can price one turn through the estimator's own arithmetic.

**Semantics:** the sweep walks history backwards, skipping, in order: a turn without
`Stored`; a turn with any part outside the eligible kinds of *What a stub is*; a turn at or
after `turnHistoryBaseline`; the last `PreserveRecentTurns` (6) turn-bearing entries,
counted as `attentionTransparentTurnCount` counts them (`pressure.go:462`); the measurement
anchor (`requestMeasurement.length-1`); any `TurnEnvironment` turn; the newest
`TurnCheckpoint`/`TurnSummary`; and any turn already stubbed. Every other turn is priced
with `contextmgr.EstimateTokenPartsFor` and then reduced by `stubPayloads`.

- [ ] **Step 1: Failing tests:** `TestStubSweep_LeavesPreserveRecentResident` (12 turns, 6
  kept). `TestStubSweep_PinsTheMeasurementAnchor`. `TestStubSweep_SkipsAttentionEnvironmentAndFoldTurns`.
  `TestStubSweep_KeepsIdentityAndSkeletons` (assert `Kind`, `TurnID`, `ClientMutationID`,
  `Timestamp`, `ConversationInputIDs`, tool-call IDs and part kinds survive while every
  payload field is empty). `TestStubSweep_SkipsTargetDependentParts` (an image part, a PDF
  tool result, a document, a thinking part, and a tool-call part each stay resident).
  `TestStubSweep_RefusesWhileAFoldHoldsTheDoor`.
  `TestStubSweep_StoresTheProjectsAnswer` (assert `BodyStub.Parts` equals
  `estimateTokenPartsFor`'s answer for that one turn, which needs it exported as
  `contextmgr.EstimateTokenPartsFor`).
- [ ] **Step 2:** `go test ./agent -run 'StubSweep' -count=1` → FAIL.
- [ ] **Step 3: Implement** the sweep, the payload drop, and the gated caller.
- [ ] **Step 4:** → PASS, `-race` clean.
- [ ] **Step 5: Commit** `feat(agent): stub resident turn bodies behind a disabled sweep`.

`historyStubs` is false in this change, so no session stubs. Its removal condition is
Task 5, which deletes it and makes the sweep unconditional.

### Task 3: The estimator prices stubbed turns without reading

**Files:**
- Modify: `agent/internal/contextmgr/pressure.go` (`estimateTokenPartsFor` gains the stub
  branch; the export landed in Task 2)
- Test only: `agent/session.go:2830` (`EstimateUsage` on a model switch),
  `agent/session_self_compact.go:223`, `agent/session.go:2844`
  (`orphanedToolResultMediaCount`, `agent/session.go:3092`), and
  `agent/session_set_model.go:43` (`unrepresentableHistoryKinds`) need no change: no
  stubbed turn holds a media part or a tool-call part, so those readers never see one.
  They earn a regression test, not an edit.

**Interfaces:**
- Consumes: `Turn.BodyStub.Parts`.
- Produces: `EstimateTokenPartsFor(res registry.Resolved, turns []schema.Turn) llm.TokenParts`
  — the exported spelling of `estimateTokenPartsFor`, whose stub branch is
  `if t.BodyStub != nil { parts = parts.Add(t.BodyStub.Parts); continue }` before the
  projection. The branch reads no target: eligibility makes the stored answer row-invariant.

**Semantics:** because a stub only holds text and media-free tool-result parts, its `Chars`
are the same under every resolved row, and `Counted` is zero. A model switch therefore
prices stubbed turns exactly as it would price the hydrated history, with no hydration, no
re-mint, and no target bookkeeping.

- [ ] **Step 1: Failing tests:** `TestEstimate_StubbedEqualsHydrated` (table over text and
  tool-result parts; assert equal `TokenParts`).
  `TestEstimate_StubbedEqualsHydratedAcrossTargets` (the same stubbed history estimated
  under a Responses row and an OpenAI Chat row equals the hydrated answer for each, which is
  the proof that no stored part is target-dependent).
  `TestContextStatus_StubbedHistoryOpensNoTranscript` (count opens through the
  `openTranscriptFile` seam). `TestModelSwitchWarning_MediaToolResultStaysResident` (a PDF
  tool result: assert it is never stubbed and `orphanedToolResultMediaCount` still counts it
  after a switch). `TestUnrepresentableHistoryKinds_ToolCallTurnStaysResident`.
- [ ] **Step 2:** `go test ./agent ./agent/internal/contextmgr -run 'Stubbed' -count=1` → FAIL.
- [ ] **Step 3: Implement** the branch; keep the per-message arithmetic in `llm` alone.
- [ ] **Step 4:** → PASS. `go test ./agent/internal/contextmgr -count=1` → PASS.
- [ ] **Step 5: Commit** `perf(contextmgr): price stubbed turns from resident facts`.

### Task 4: Fold and compaction readers

**Files:**
- Modify: `agent/session_compaction.go:312,321-323,338`
- Test: `agent/history_stub_fold_test.go`

**Interfaces:**
- Consumes: `hydrateCapturedTurns`, `Turn.BodyStub`.
- Produces: `publishFoldTransaction` keeps seeing the pre-publish facts it reads today:
  `attentionTurns` (`session_attention.go:1083`) and `environmentTurnIDs`
  (`session_compaction.go:956`) answer from identity fields a stub keeps;
  `latestVoicePresentationTurn` (`session_voice_presentation.go:20`) and
  `conversationInputsLocked` answer from `VoicePresentation*` and
  `ConversationInputIDs`/`ConversationCoverageRef`; the fallback that re-inserts
  attention turns hydrates the kept turns before it writes them. The fold snapshot itself
  (`foldWithForceCompact`, `:750`) hydrates its copy, because the summary summarizes the
  turns it is handed.

**Semantics:** `publishFoldedHistory` (:120) keeps replacing the slice wholesale and merging
`s.history[snapLen:]` back (:127); retained elements keep their `Stored`, and the folded
turns it publishes never have one, so they are never stubbed. A withheld-marker rollback
leaves the pre-fold slice intact, ranges included.

- [ ] **Step 1: Failing tests:** `TestFold_StubbedHistoryPublishesIdenticalResult` (same
  `folded` turns, same replay tail, same `restoredAt`), `TestFoldAttentionFallback_HydratesKeptTurns`,
  `TestFoldEnvironmentRestatement_StubbedHistoryStillReplaysTheBlock`,
  `TestFoldWithheldMarker_StubbedHistoryStaysHydratable`.
- [ ] **Step 2:** `go test ./agent -run 'Fold.*Stub' -count=1` → FAIL.
- [ ] **Step 3: Implement** the reads; do not change the merge-back.
- [ ] **Step 4:** → PASS. `go test ./agent -run 'Compaction|Fold|Replay' -count=1` → PASS.
- [ ] **Step 5: Commit** `perf(agent): publish folds against stubbed history`.

### Task 5: Body readers hydrate, capture first, and the sweep is enabled

**Files:**
- Modify: `agent/session_model_call.go:287,530,685`, `agent/session_tool_round.go:488`,
  `agent/delegate_tree_steer.go:500`, `agent/session_self_compact.go:223`,
  `agent/session_skill_reload.go:77,731`
- Modify the single-turn readers: `agent/session.go:3437` (`extractOriginalPrompt`),
  `agent/session_notifications.go:478`, `agent/subagents.go:2510,3703`,
  `agent/jobs_activity.go:778`, `agent/session_guide_disclosures.go:97`,
  `agent/session_skill_reload.go:615`, `agent/history_repair.go:166`
- Modify: `agent/session.go` (delete `historyStubs` and make the sweep unconditional)
- Test: `agent/history_stub_readers_test.go`

**Interfaces:**
- Consumes: `hydrateTurn`, `hydrateCapturedTurns`.
- Produces: every full-body copy site takes hydrated turns; `delegateModelHistorySnapshotWithCoverageLocked`
  and the request snapshot hydrate *after* releasing `attentionMu` and `s.mu`, over the
  slice they captured, and re-verify `historyRevision` and length before the caller uses the
  result. A single-turn content reader hydrates the one turn (or the whole history, for the
  helpers that take `[]schema.Turn`) before taking either lock. `retainDelegateAttentionTurn`
  (`session_attention.go:2333`, `DeepEqual` on `Message` at :2344) and
  `removeUnverifiedDelegateAttentionTurn` (:2363, whole-turn `DeepEqual` at :2367) are not
  changed: their turns have no `Stored`.

**Semantics:** a round on a stubbed session sends the same `req.Messages` as the same round
on a hydrated one, because the request is built from the hydrated snapshot. Petitions that
take loose turns (`completeSkillContentInTurns`, `session_skill_delivery.go:71`) are inside
the hydration boundary, so they never see a stub.

- [ ] **Step 1: Failing tests:** `TestRound_StubbedHistorySendsIdenticalRequest` (compare
  `req.Messages` against the hydrated round), `TestAfterAction_StubbedHistoryReceivesFullTurns`,
  `TestSingleTurnReaders_HydrateThemselves` (table over the seven cold readers),
  `TestHydration_DoesNotTakeTheSessionLock` (a transcript read blocked on a channel while a
  concurrent append completes under `attentionMu`; the test fails with a lock order that
  hydrates inside either hold), `TestIdentityReaders_NeedNoBodies` (table over
  `residentAttentionTurnIDsLocked` :908, `historyTurnFailure` :170, `conversationSignals`
  `session_init.go:2731`, `clientMutationTranscriptItems`, `environmentTurnIDs`,
  `skillReloadOutcomeRecorded`, `hasFoldableHistory`, `snapshotConversationCoverageLocked`:
  assert no transcript open and an unchanged answer).
- [ ] **Step 2:** `go test ./agent -run 'StubbedHistory|IdentityReaders|Hydration_DoesNotTake' -count=1`
  → FAIL.
- [ ] **Step 3: Implement** the conversions, delete the flag, and remove the gate.
- [ ] **Step 4:** → PASS, `-race` clean. `go test ./agent -count=1` → PASS.
- [ ] **Step 5: Commit** `perf(agent): hydrate stubbed turns for body readers`.

### Task 6: Resume provenance, refusal, and footprint

**Files:**
- Modify: `agent/transcript/transcript.go:1171` (`scanForResumeCounting` carries each
  submitted line's `(offset, length)` through the decode pool and attaches them to the
  entries it returns; `ReadLine` already yields `bytesRead` and the loop already tracks
  `validLen`)
- Modify: `agent/transcript_read.go:218` (`ResumeHistory` stamps `Stored` where each retained
  entry becomes a resident turn, before the repair splices shift indices)
- Modify: `agent/session_init.go:1187`: after `escapeHistoryWithSessionProvenance`, clear
  `Stored` on every turn whose `Message` the projection rewrote (notes context and
  steering, `agent/session_notes_selfecho.go:352-357`), because that turn's model form is no
  longer the entry's form
- Modify: `agent/history_stub.go` (the refusal path)
- Test: `agent/history_stub_resume_test.go`, `agent/history_stub_footprint_test.go`

**Interfaces:**
- Consumes: `Entry.Offset`/`Length` from Task 1.
- Produces: resumed turns carry `Stored` except where restore rewrites their message, so the
  first turn end after a restart can reclaim the retained window. `hydrateTurn` reports a
  damaged entry (a torn or missing line, a shape that no longer aligns) as an error rather
  than a zero turn.

**Semantics:** the production resume path does not use `transcript.Scan`: `OpenWriterForSession`
(`transcript.go:1092`) runs `scanForResumeCounting` (:1171), which submits trimmed lines to a
worker pool and receives decoded entries from `finish()`. Each submission carries its
line's byte range, and the decoder returns ranges in submit order, so the entries come back
with `Offset`/`Length` set. The escape pass at restore is the only later rewrite of a
resumed message, and it copies the turn, so the range has to be dropped there explicitly.
`resumeHistoryIndexed` keeps its repairs and coordinate mapping unchanged.

- [ ] **Step 1: Failing tests:** `TestResumeScan_ReportsEntryRanges` (open a real writer,
  append two entries, reopen, assert each entry's range decodes to that entry),
  `TestResume_StampsStoredOnRetainedTurns`, `TestResume_SweepThenHydrateIsDeepEqual`,
  `TestResume_NotesProjectionStaysResident` (a notes context turn survives the escape pass
  with `Stored == nil` and the model request keeps the escaped text),
  `TestHydrate_ReportsATornEntry` (truncate the file inside a stub's range),
  `TestStubSweep_StatelessSessionNeverStubs`,
  `TestStubSweep_DropsExactlyThePayloadBytes` (a 4 MiB tool result; assert the resident
  tool result's `Content` is nil and the stub's `Parts.Chars` matches the pre-sweep answer).
- [ ] **Step 2:** → FAIL. **Step 3: Implement.**
- [ ] **Step 4:** → PASS; `go test ./agent ./agent/transcript -count=1`. `MemStats` is a
  diagnostic in the test log, never an assertion.
- [ ] **Step 5: Commit** `perf(agent): resume with transcript-backed turn references`.

---

## What phase 1a delivers first, and why it is safe alone

Task 1. It makes a turn's transcript byte range part of the resident turn at the moment the
write reports it, adds one function that decodes a recorded range, and routes the request
snapshot through a reader that returns its input unchanged while no turn is stubbed. No
`Stored` is ever nil-tolerated by a later layer yet, no payload is dropped, no fold writer is
touched, and every existing behavior test keeps its answer.

It is the load-bearing unknown, and the only one that can be settled without shipping a
stub: whether the range a write reports still identifies the same turn after a fold, a
repair splice, and an attention insertion. That question has to be answered once for the
whole design, and `TestStored_*` answers it with the folds and doors already in the tree.
The restart half of the same question belongs to the scan that restore uses, and Task 6
answers it there. Everything after Task 1 assumes the answer is yes.

The first task that reclaims memory is Task 2 plus Task 3: a stub without a pre-priced
`Parts` would make each `ContextStatus` sample read the transcript, twice per round.

## Appendix: reader inventory

`rg -n 's\.history' agent --glob '!*_test.go'` (2026-12-08, `origin/main`) returns 132 lines
across 26 files: 23 write-bearing lines, 24 comment lines, and **85 read-bearing lines** in
21 files. Every read-bearing line is listed below with the reader that encloses it and what
it needs:

- **BODY** — payload text, arguments, results, thinking, or media bytes.
- **IDS** — kind, turn/mutation/attention/coverage identity, timestamp, part kind, or media
  presence.
- **COUNT** — length, revision, or token/byte counts only.
- **MUTATE** — replaces, inserts, or removes a resident element.

| Sites | Reader | Needs |
| --- | --- | --- |
| `context_metrics.go:39,41,42,44,45,54,55,56` | `ContextStatus` | COUNT copy of the unwalked tail, stub `Parts` for the stubbed prefix |
| `delegate_tree_steer.go:500` | `delegateModelHistorySnapshotWithCoverageLocked` | BODY (hydrate after the unlock) |
| `history_repair.go:166` | `repairOrphanedToolResults` | BODY |
| `jobs_activity.go:778` | `liveActivitySessionLabel` | BODY (first user input) |
| `session_attention.go:911,912` | `residentAttentionTurnIDsLocked` | IDS |
| `session_attention.go:1935` | `settleFoldedCoveredAttention` | IDS |
| `session_attention.go:2339,2340,2350,2355,2357` | `retainDelegateAttentionTurn` | MUTATE + BODY (`DeepEqual` Message; turns never stubbed) |
| `session_attention.go:2366,2367,2371` | `removeUnverifiedDelegateAttentionTurn` | MUTATE + BODY (`DeepEqual` turn; turns never stubbed) |
| `session_client_mutation_queue.go:1719` | `restoreDurableClientMutationQueues` | IDS |
| `session_client_mutation_queue.go:2081` | `clientMutationTranscriptItems` | IDS |
| `session_compaction.go:121,124,125,127,149` | `publishFoldedHistory`, `bumpHistoryRevisionLocked` | MUTATE + COUNT |
| `session_compaction.go:312` | `publishFoldTransaction` (attention) | IDS; BODY only on the kept-attention fallback |
| `session_compaction.go:321` | `publishFoldTransaction` (`environmentTurnIDs`) | IDS |
| `session_compaction.go:322` | `publishFoldTransaction` (`latestVoicePresentationTurn`) | IDS |
| `session_compaction.go:323` | `publishFoldTransaction` (`conversationInputsLocked`) | IDS |
| `session_compaction.go:338,395` | `publishFoldTransaction` (publish, revision) | MUTATE, COUNT |
| `session_compaction.go:750,751,752` | `foldWithForceCompact` | BODY (hydrate the snapshot) |
| `session_conversation_provenance.go:61` | `restoreConversation` → `stageConversationInputs` | IDS |
| `session_conversation_provenance.go:140,141,142` | `replaceRetractedFrontierLocked` | MUTATE (identity match + field write) |
| `session.go:2726` | `applyModelSwitch` → `unrepresentableHistoryKinds` | IDS (part kinds; tool-call turns never stubbed) |
| `session.go:2830` | `applyModelSwitch` → `EstimateUsage` | COUNT (stub `Parts`) |
| `session.go:2844` | `applyModelSwitch` → `orphanedToolResultMediaCount` | IDS (media presence; media tool results never stubbed) |
| `session.go:3437` | `extractOriginalPrompt` | BODY |
| `session.go:3643,3649` | `appendEnvironmentContextWithPlacement` | MUTATE |
| `session.go:3723` | `resetEnvContextTrackerLocked` | BODY (environment text) |
| `session.go:3887,3921,4274` | `appendPairedTurnVia`, `recordTurnOn`, `appendAssistantTurnWithAcceptance` | writes |
| `session_guide_disclosures.go:97` | `skillAlreadyDisclosedInLiveHistoryLocked` | BODY (skill content) |
| `session_init.go:573,574,576` | `NewSession` (inherited context) | writes |
| `session_init.go:1457` | `RestoreSessionFromMetaWithConfig` → `restoreMemoryProjection` | BODY |
| `session_init.go:1577` | `RestoreSessionFromMetaWithConfig` → `RestoreInputMeasurement` | BODY (anchor) |
| `session_init.go:1710` | `RestoreSessionFromMetaWithConfig` → `deriveRestoredState` | BODY (ask arguments) |
| `session_init.go:2731` | `conversationSignals` | IDS |
| `session_lifecycle.go:2274,2502` | `appendUserInputTurnRefusingPoison`, `acceptUserInputWithSkillSelection` | writes |
| `session_lifecycle.go:2412,2414,2522` | `acceptUserInputWithSkillSelection`, turn start | COUNT |
| `session_model_call.go:239,297` | `prepareModelRequestWithError` (baseline, revision) | COUNT |
| `session_model_call.go:287,518,530,685` | `prepareModelRequestWithError`, `foldHistoryBeforeRequest` | BODY (hydrate after the unlock) |
| `session_model_call.go:517,522` | `prepareModelRequestWithError` (appended tail bounds) | COUNT |
| `session_model_call.go:1925,1929,1937,1940,1957,1958` | `advanceRequestMeasurementLocked`, `measurementHoldsLocked`, `settleRequestMeasurementLocked` | BODY (one pinned anchor turn) |
| `session_model_call.go:2441,2452,2453` | `callModelWithFallback` | BODY |
| `session_notifications.go:478` | `jobNotificationAlreadyInjected` | BODY (steering text) |
| `session_quota_wait.go:271` | `applyModelSwitchPickedDuringWait` | COUNT |
| `session_self_compact.go:117` | `hasFoldableHistory` | IDS + COUNT |
| `session_self_compact.go:223` | `maybeNudgeSelfCompact` | BODY (estimate) |
| `session_skill_activation.go:326,340` | `reconcilePendingSkillSelections` | COUNT |
| `session_skill_reload.go:77,731` | `skillInventorySummary`, `skillReloadReminderFits` | BODY |
| `session_skill_reload.go:615` | `skillContentInLiveHistory` | BODY |
| `session_skill_reload.go:660` | `skillReloadOutcomeRecorded` | IDS (`SkillState`) |
| `session_state.go:157` | `restingFailureLocked` → `historyTurnFailure` | IDS |
| `session_tool_round.go:488` | `notifyStrategyAfterAction` | BODY |
| `subagents.go:2510` | `hookContextAlreadyPresent` | BODY (steering text) |
| `subagents.go:3703` | `lastAssistantText` | BODY |

Thirty-one of the 85 read-bearing lines need payloads. The rest answer from fields a stub
keeps. Turns passed by value outside the slice — fold markers through
`handleCompactionTurnEffects` (`session_namer.go:565`) and the compaction namer, event
payloads, and the child-transcript read-back at `delegate_create.go:721` — are freshly
minted or just decoded, so they carry no `Stored` and are never stubs. Helpers reached from these sites take `[]schema.Turn` and are counted with their
caller: `attentionTurns` (`session_attention.go:1083`, IDS), `insertAttentionTurn` (:1096,
IDS), `historyTurnFailure` (`session_state.go:170`, IDS), `environmentTurnIDs`
(`session_compaction.go:956`, IDS), `retainedFoldReplayTail` (:612, IDS),
`completeSkillContentInTurns` (`session_skill_delivery.go:71`, BODY),
`latestVoicePresentationTurn` (`session_voice_presentation.go:20`, IDS),
`conversationInputsWithCoverageLocked` (`session_conversation_provenance.go:322`, IDS),
`PrefixAnchor` (`contextmgr/anchor.go:16`, BODY, one pinned turn),
`preservePendingAskTail` (`contextmgr/summarize_fold.go:24`, IDS),
`foldCutoff` (`:17`, COUNT), `orphanedToolResultMediaCount` (`session.go:3092`, IDS).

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

A third condition is not about pricing: a payload is stubbable only when its bytes survive
the transcript's JSON encoding unchanged. `json.Encoder` replaces invalid UTF-8 with U+FFFD
as it writes an entry (`agent/transcript/transcript.go:745-747`; `agent/execenv/control_path.go:18-22`
states the same property while explaining why it quotes such names instead), while the file
reader hands a tool result its raw bytes (`clampLineBytes`, `agent/execenv/read_window.go:117-121`,
documented not to modify invalid sequences under the cap). A stub built from such a payload
would hydrate different bytes than it stored, and its `Parts` would price the pre-encoding
text. So `utf8.ValidString` over every string the drop would remove — a text part's `Text`,
a tool result's `Content` — is part of the predicate: a turn holding an invalid-UTF-8
payload stays resident, and eligible valid-UTF-8 payloads stub as before. The DeepEqual
licence of Constraint 1 does not catch this, because the live and persisted messages match
before encoding.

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
   `attachTranscript`, a resumed turn before Task 3 — is never stubbed and never read.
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
   turn would silently rewrite `TurnID` and `Model`. A hydrated turn also clears
   `BodyStub` and keeps `Stored`, so it is a full turn that the next sweep may reduce again.
   Both directions build a fresh `Message.Content` slice with fresh part values before they
   write: `append([]schema.Turn{}, s.history...)` copies the structs, not the part slice or
   the `ToolResult` pointers, so restoring a field through a shared part would refill the
   resident stub's bodies while its `BodyStub` stayed set, and the sweep would then skip it.
5. **A stub re-reads the exact line it was built from.** For a live turn that is the line
   its append wrote, never a later post-marker copy (the copies carry `OriginalOrdinal`,
   `session_compaction.go:659-664`, and `retainedFoldReplayTail` skips them at :624). For a
   restored turn there is no live append: the resident message came from the post-marker
   retained line that `resumeHistoryIndexedWithSuperseded` read
   (`transcript_read.go:152-157`), so that exact line is its source. A message the restore
   projection rewrites keeps no range at all. A recorded line is immutable: the only
   truncation is a torn tail at open (`transcript.go:1083`, :1247), which is already outside
   every recorded range.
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
   target-independent, so the branch is one `if` (Task 2) and a stub costs zero reads under
   any resolved row, including right after a model switch on the `EstimateUsage` path
   (`agent/session.go:2830`).
3. **Hydration must never re-enter a lock.** `prepareModelRequestWithError`
   (`agent/session_model_call.go:285-304`) holds `attentionMu` and `s.mu` while it captures
   the snapshot, the anchor, the coverage and the baseline, and
   `delegateModelHistorySnapshotWithCoverageLocked` (`agent/delegate_tree_steer.go:489-505`)
   does the same. The delegate projection has two capture paths — the ordinary one at
   `session_model_call.go:386` and the automatic attention drive at :378, which reaches the
   locked helper directly through `delegateAutomaticAttentionHistorySnapshotWithCoverage`
   (`session_attention.go:1016`, call at :1023) — so hydration belongs at the one place both
   converge: on `projection.turns` in `prepareModelRequestWithError`, after the branch and
   before `presentedBoundary` and `CompleteModelRequest`, which preserves the drive's
   held-row filtering and the coverage and boundary captured with its turns. The own-history
   path hydrates its snapshot after the same unlock (:300). A hydration that took `s.mu`
   under either hold deadlocks.
4. **Provenance must survive a fold and a restart.** `publishFoldedHistory`
   (`session_compaction.go:120`) replaces history wholesale and merges `s.history[snapLen:]`
   back at :127; the retained turns keep their `Stored`. `ResumeHistory`
   (`agent/transcript_read.go:218`) rebuilds from the last marker over entries that
   `OpenWriterForSession` produced (`agent/session_init.go:1112`), and that scan decodes
   lines off a worker pool (`agent/transcript/transcript.go:1194-1240`) — the ranges have to
   be carried through it, and cleared again wherever restore rewrites a message
   (`escapeHistoryWithSessionProvenance`, `agent/session_init.go:1187`). Task 3 owns both.
5. **`PrefixAnchor`** (`agent/internal/contextmgr/anchor.go:16`) hashes the last measured
   turn on every request, so the measurement anchor stays resident (Task 2's sweep excludes
   it) rather than hydrating at `session_model_call.go:1929,1940,1958`.

---

### Task 1: Byte-range provenance, one-range read, and the request-path reader

This is phase 1a. Nothing is ever stubbed here; the task makes provenance exist and makes
the request path go through the reader later tasks fill.

**Files:**
- Modify: `agent/schema/turn.go` — `type TurnStored struct { Offset, Length int64 }`,
  `Turn.Stored *TurnStored`, `type TurnBodyStub struct { Parts llm.TokenParts }`,
  `Turn.BodyStub *TurnBodyStub`; both fields are `json:"-"`. The reader and the sweep test
  the fields directly rather than through accessors, so package `schema` declares no helper
  without a `schema` caller. The stub type and field land here so the reader below compiles
  and its round-trip test can stand up a stub by hand; nothing mints one yet.
- Modify: `agent/session.go`: `recordedOrdinal` (`session_execution.go:431`) gains
  `offset`/`length`; `appendTurnAfterTranscriptWriteLocked` (`:3781`) and `recordTurnOn`
  (`:3916`) stamp the appended turn. The ordinary user paths (`session_lifecycle.go:2269,2499`)
  and assistant replies (`session.go:4270`) reach the first, and `recordTurn`/`recordTurnOn`
  routes through the second; every one of them reports the range its write produced.
- Modify: `agent/transcript_read.go` (`readTranscriptEntryAt`)
- Create: `agent/history_stub.go`, `agent/history_stub_test.go`
- Modify: `agent/session_model_call.go:286-300` and `:530` (hydrate the captured snapshot)

**Interfaces:**
- Produces: `type TurnStored struct { Offset, Length int64 }` and `Turn.Stored *TurnStored`
  — the byte range `transcript.Record` already reported for the line this turn was written
  as (`agent/transcript/record.go:44`); no ordinal, because nothing reads one.
- Produces: `func readTranscriptEntryAt(ctx context.Context, path, root string, offset, length int64) (transcript.Entry, error)`
  — opens with `openTranscriptFile` (`transcript_read.go:15`), skips `offset` bytes, reads
  exactly `length`, trims the line, and decodes with `transcript.DecodeEntry`.
- Produces: `func (s *Session) hydrateTurn(ctx context.Context, t schema.Turn) (schema.Turn, error)`
  and `func (s *Session) hydrateCapturedTurns(ctx context.Context, turns []schema.Turn) ([]schema.Turn, error)`
  — the second copies only when the slice holds a stub, so the common path is one scan.
  `hydrateTurn` returns `t` with `Message.Content` rebuilt as a fresh slice of fresh parts
  carrying the decoded payloads, clears `t.BodyStub`, keeps `t.Stored`, and refuses when the
  entry's parts do not align one for one with the stub's. The source stub is never mutated.
- Produces: `func (s *Session) stampStoredLocked(index int, persistedMessage llm.Message)` —
  stamps `Stored` from `s.lastRecorded` at `index` only when the resident turn's `Message`
  is `DeepEqual` to `persistedMessage`.

**Semantics:** `appendTurnAfterTranscriptWriteLocked` and `recordTurnOn` hold `attentionMu`
for the whole pair, so after the append callback returns, the turn it appended is the
element at `len(s.history)-1`; both stamp under `s.mu` immediately after
`markLastPairOrdinalLocked`, comparing that element's `Message` against the persisted form
the write carried — which is the form the helper already has in hand, so no signature
changes. `hydrateTurn` returns `errNoStoredBytes` for a turn without `Stored`.

- [ ] **Step 1: Failing tests** in `agent/history_stub_test.go`:
  `TestStored_StampedFromTheWrittenRecord` (a user input through
  `acceptUserInputWithSkillSelection`, an assistant reply, and a tool-results turn through
  the real doors; assert each resident index carries a `Stored` whose range decodes to the
  persisted form of that turn);
  `TestStored_AbsentWhenLiveAndPersistedDiffer` (one case through
  `appendTurnWithTranscriptMessage` with distinct messages, one through
  `projectToolResultsForTranscript` with a private output: assert `Stored == nil`);
  `TestStored_SurvivesFoldPublication` (fold, assert the merged post-marker resident turns
  still carry the range they were written at, and that it decodes to the same turn);
  `TestHydrate_RestoresPayloadsOntoTheResidentTurn` (fill a stub by hand, hydrate,
  `DeepEqual`; a placement-stamped append proves `TurnID` and `Model` come from the
  resident turn, not the entry; assert the source stub's parts are still empty, which fails
  if the copy shares the part slice or a `ToolResult` pointer);
  `TestHydrate_RefusesATurnWithNoStored`.
- [ ] **Step 2:** `go test ./agent -run 'Stored|Hydrate' -count=1` → FAIL (undefined
  symbols).
- [ ] **Step 3: Implement** the fields, the two append doors, `readTranscriptEntryAt`,
  `hydrateTurn`, `hydrateCapturedTurns`; call `hydrateCapturedTurns` on the snapshot after
  the unlocks at `session_model_call.go:300` and `:531`.
- [ ] **Step 4:** Same command → PASS. `go test ./agent -run 'Compaction|Replay' -count=1`
  → PASS. `go vet ./agent ./agent/schema` clean.
- [ ] **Step 5: Commit** `feat(agent): record each turn's transcript byte range`.

Nothing is stubbed in this task, so `hydrateCapturedTurns` is a single scan returning its
argument unchanged. The reader has a production caller from the first commit, which is what
keeps it from becoming dead code that only tests exercise.

### Task 2: Arm the stub

One pull request, because a stub without its readers is a memory bug rather than a phase:
between minting a stub and converting the last body reader, some path gets an empty payload.
The estimator branch, the fold readers, the body readers, and the settlement sweep therefore
land together. There is no enable flag and no inert production symbol: the sweep's caller is
in the same change.

**Files:**
- Create: `agent/history_stub_mint.go`, `agent/history_stub_mint_test.go` — the sweep, the
  eligibility predicate, and the drop itself as a package-level
  `stubPayloads(t *schema.Turn)`. `Turn` is declared in package `schema`, so the drop is a
  function in `agent` that takes the turn and writes the `Stored` and `BodyStub` fields
  Task 1 declares on the type in `agent/schema/turn.go`; an unexported method written there
  could not be called from `agent`, and would have no caller in its own package
- Modify: `agent/internal/contextmgr/pressure.go` (`estimateTokenPartsFor` gains the stub
  branch; export `EstimateTokenPartsFor`)
- Modify: `agent/session_state.go:564` (`finishProcessingAtBoundary` calls the sweep after
  its locked transition releases `s.mu`; not from inside `endTurnLocked` at :719, which
  requires `s.mu` and so cannot take `attentionMu` in the ordinary order)
- Modify: `agent/session_compaction.go:312,321-323` (fold readers)
- Modify the body readers: `agent/session_model_call.go:287,378,386,530` (hydrate the own
  snapshot at :300 and the selected delegate projection after the :378/:386 branch, before
  `presentedBoundary` and `CompleteModelRequest`), `agent/session_tool_round.go:488`,
  `agent/session.go:3437` (`extractOriginalPrompt`), `agent/session_notifications.go:478`,
  `agent/subagents.go:2510,3703`, `agent/jobs_activity.go:778`,
  `agent/session_guide_disclosures.go:97`, `agent/session_skill_reload.go:615`
- Not modified, with the reason: `maybeNudgeSelfCompact` (`session_self_compact.go:223`) and
  `skillReloadReminderFits` (`session_skill_reload.go:731`) only estimate, and the
  estimator branch covers them; `repairOrphanedToolResults` (`history_repair.go:166`) reads
  tool-call and result IDs, which a stub keeps; `unrepresentableHistoryKinds`
  (`session_set_model.go:43`) and `orphanedToolResultMediaCount` (`session.go:3092`) never
  see a stubbed turn because their parts are never stubbed.

**Append-site inventory.** `rg -n '\.Record\(' agent --glob '!*_test.go'`, read against the
funnel definitions (`recordTranscriptLocked` `session.go:3995` over the `writer.Record` at
`:4008`, `recordTranscriptOnlyThrough` `session_execution.go:449`,
`appendTurnAfterTranscriptWriteLocked` `:3781`, `recordTurn` `:3901`, `recordTurnOn` `:3916`),
enumerates every write to a session transcript:

| Site | Enclosing path | Route | Range at write |
|---|---|---|---|
| `session.go:4008` | `recordTranscriptLocked` | the funnel | returned |
| `session_execution.go:134,376,502` | direct `recordTranscriptLocked` callers | the funnel | returned |
| `session_execution.go:441,449` | `recordTranscriptOnlyAt` → `recordTranscriptOnlyThrough` | the funnel | returned |
| `session_compaction.go:459,512` | fold writers | the funnel | returned |
| `delegate_tree_steer.go:461` | steer writer | the funnel | returned |
| `session_init.go:703-715` | `NewSession`, delegate fork-context seeding | **outside** | discarded (`_`) |
| `fork.go:401,418` | `writeForkChildWithConfig` | outside | discarded; the child's own resume read supplies it |
| `session.go:4157` | `attachTranscript`, draining `pendingTranscriptTurns` | outside | taken by `noteRecordedLocked`, never stamped |
| `session_attention.go:468` | `appendColdDelegateAttentionMessageDurablyWithOpen` | outside | no session object in this process |
| `session_attention.go:628` | `appendDelegateAttentionMessageDurably` | outside | `rec.Turn` retained, never stamped |
| `session_attention.go:2661,2708` | attention resolution writers | outside | no resident turn |

The delegate fork-context seeding at `session_init.go:703-715` is the one bypass that leaves
a turn this session holds as resident history with no other source for its range:
`NewSession` seeds history from `inheritedContext` through `escapeInheritedHistory` at
`:573`, the resume scan has already finished by then, and the loop discards the
`transcript.Record` each `tw.Record` returns. Task 3 stamps those. Every other outside site
either runs with no session object (`fork.go`, `:468`), retains a turn the sweep never stubs
because it carries no `Stored` (`session.go:4157`, `:628`), or writes entries that never
become resident turns (`:2661`, `:2708`).

**Interfaces:**
- Produces: `func stubPayloads(t *schema.Turn)` in `agent/history_stub_mint.go` — the drop
  described in *What a stub is*, run in package `agent` on a `schema.Turn` and written as a
  fresh `Message.Content` slice with fresh tool-result copies, so any earlier copy of the
  turn keeps its own bodies.
- Produces: `func (s *Session) stubResidentHistoryLocked(res registry.Resolved) int`
  — the sweep, called by `finishProcessingAtBoundary` (`session_state.go:564`) after its
  unlock under both locks. `res` prices the stored parts and is not retained, because no
  eligible part is target-dependent.
- Produces: `contextmgr.EstimateTokenPartsFor(res, turns) llm.TokenParts`, whose stub branch
  is `if t.BodyStub != nil { parts = parts.Add(t.BodyStub.Parts); continue }` before the
  projection.

**Semantics:** the sweep runs at the processed boundary alone, where the turn that just
finished is no longer in flight, so it needs no floor argument: in-flight turns stay resident
by construction. It walks history backwards, skipping, in order: a turn without `Stored`; a
turn with any part outside the eligible kinds of *What a stub is*; the last
`PreserveRecentTurns` (6) turn-bearing entries, counted as `attentionTransparentTurnCount`
counts them (`pressure.go:462`); the measured anchor turn; any `TurnEnvironment` turn; the
newest `TurnCheckpoint`/`TurnSummary`; and any turn already stubbed. The anchor comes from
`(*Manager).LastInputMeasurement(configured)` (`pressure.go:138`), which answers
`historyLenAtMeasure` and `measuredAnchor`; the sweep pins the turn at
`historyLenAtMeasure-1` only when
`contextmgr.PrefixAnchor(s.history, historyLenAtMeasure) == measuredAnchor`, and pins nothing
when that call answers zeros. It reads no `requestMeasurement`: that field is zeroed by
`settleRequestMeasurementLocked` (`session_model_call.go:1954-1955`) once the response's
count settles, so it names no anchor at settlement. Every other turn is priced with
`EstimateTokenPartsFor` and then reduced by `stubPayloads`.
A hydration clears `BodyStub` and keeps `Stored`, so a full turn a fold installs from a
hydrated request snapshot (`session_compaction.go:127`, fed by the copy at
`session_model_call.go:685`) is eligible at the next settle and gets stubbed again.

- [ ] **Step 1: Failing tests** in `agent/history_stub_mint_test.go` and
  `agent/history_stub_readers_test.go`:
  sweep: `TestStubSweep_LeavesPreserveRecentResident` (12 turns, 6 kept),
  `TestStubSweep_PinsTheMeasurementAnchor`,
  `TestStubSweep_SkipsAttentionEnvironmentAndFoldTurns`,
  `TestStubSweep_KeepsIdentityAndSkeletons`,
  `TestStubSweep_SkipsTargetDependentParts` (an image part, a PDF tool result, a document,
  a thinking part, and a tool-call part each stay resident),
  `TestStubSweep_InvalidUTF8StaysResident` (a text part and a string tool result carrying
  invalid UTF-8 stay resident because hydration could not reproduce their bytes; a sibling
  valid-UTF-8 tool result in the same history still stubs),
  `TestStubSweep_StoresTheProjectsAnswer`,
  `TestStubSweep_ReclaimsTheCompletedTurnAtSettlement` (a task whose early tool results
  fall outside the recent tail is swept at the processed boundary, with the anchor and the
  tail still resident),
  `TestStubSweep_RestubsAHydratedFullTurn` (a hydrated slice published as the next history
  is stubbed again at the following settle).
  estimate: `TestEstimate_StubbedEqualsHydrated`,
  `TestEstimate_StubbedEqualsHydratedAcrossTargets` (a Responses row and an OpenAI Chat row
  give the hydrated answer for each, the proof that no stored part is target-dependent),
  `TestContextStatus_StubbedHistoryOpensNoTranscript` (count opens through the
  `openTranscriptFile` seam), `TestModelSwitchWarning_MediaToolResultStaysResident`.
  rounds and readers: `TestRound_StubbedHistorySendsIdenticalRequest`,
  `TestAfterAction_StubbedHistoryReceivesFullTurns`,
  `TestSingleTurnReaders_HydrateThemselves` (table over the seven cold readers),
  `TestDelegateAutomaticAttention_HydratesTheProjection` (a stubbed delegate history through
  `delegateAutomaticAttentionHistorySnapshotWithCoverage`, assert the request carries full
  older turns and the held-row filter still applies),
  `TestHydration_DoesNotTakeTheSessionLock` (a transcript read blocked on a channel while a
  concurrent append completes under `attentionMu`),
  `TestIdentityReaders_NeedNoBodies` (table over `residentAttentionTurnIDsLocked` :908,
  `historyTurnFailure` :170, `conversationSignals` `session_init.go:2731`,
  `clientMutationTranscriptItems`, `environmentTurnIDs`, `skillReloadOutcomeRecorded`,
  `hasFoldableHistory`, `snapshotConversationCoverageLocked`).
  folds: `TestFold_StubbedHistoryPublishesIdenticalResult`,
  `TestFoldEnvironmentRestatement_StubbedHistoryStillReplaysTheBlock`,
  `TestFoldWithheldMarker_StubbedHistoryStaysHydratable`.
- [ ] **Step 2:** `go test ./agent ./agent/internal/contextmgr -run 'Stubbed|StubSweep|IdentityReaders|Hydration_DoesNotTake' -count=1`
  → FAIL.
- [ ] **Step 3: Implement** the sweep, the estimator branch, the fold reads, and the reader
  conversions; wire the sweep to the turn end.
- [ ] **Step 4:** → PASS, `-race` clean. `go test ./agent ./agent/internal/contextmgr -count=1`
  → PASS. `go test ./agent -run 'Compaction|Fold|Replay' -count=1` → PASS.
- [ ] **Step 5: Commit** `perf(agent): stub retained turn bodies between turns`.

### Task 3: Resume and seeding provenance, refusal, and footprint

**Files:**
- Modify: `agent/transcript/transcript.go:1171` (`scanForResumeCounting` reports each
  entry's `(offset, length)` alongside it; `ReadLine` already yields `bytesRead` and the loop
  already tracks `validLen`, so the ranges travel with each submitted line through the
  decode pool)
- Modify: `agent/transcript_read.go` (`resumeHistoryIndexedWithSuperseded` stamps `Stored`
  where each retained entry becomes a resident turn, before repair splices synthetic turns;
  `ResumeHistory` is only a wrapper and is not the stamping site)
- Modify: `agent/session_init.go` (thread the ranges from `OpenWriterForSession` at :1112
  into the resume build, and clear `Stored` after
  `escapeHistoryWithSessionProvenance` at :1187 for every turn whose `Message` the
  projection rewrote — notes context and steering,
  `agent/session_notes_selfecho.go:352-357`; also stamp the inherited fork-context turns:
  `inheritedContext` arrives at `:511`, history is seeded from it through
  `escapeInheritedHistory` at `:573`, and the `:703-715` loop writes the raw entries, keeping
  each `tw.Record`'s range against the entry it wrote so the copy loop attaches it)
- Modify: `agent/history_stub.go` (the refusal path)
- Test: `agent/history_stub_resume_test.go`, `agent/history_stub_footprint_test.go`

**Interfaces:**
- Consumes: `Turn.Stored`, `hydrateTurn`, the sweep.
- Produces: resumed turns carry `Stored` except where restore rewrites their message, so the
  first turn end after a restart can reclaim the retained window. `hydrateTurn` reports a
  damaged entry (a torn or missing line, a shape that no longer aligns) as an error rather
  than a zero turn.

**Semantics:** the production resume path does not use `transcript.Scan`. `OpenWriterForSession`
(`transcript.go:1092`) runs `scanForResumeCounting` (:1171), which submits trimmed lines to a
worker pool and receives decoded entries from `finish()`. Each submission carries its line's
byte range and the decoder returns them in submit order, so the entries arrive with ranges
without changing `transcript.Entry`. Ordinary restore calls
`resumeHistoryIndexedWithSuperseded` directly (`session_init.go:1162-1165`), which is why
the stamp lives there rather than in the `ResumeHistory` wrapper. The escape pass is the only
later rewrite of a resumed message, and it copies the turn, so the range is dropped there
explicitly. A restored turn therefore names the post-marker retained line it was read from —
the one line whose message the resident turn is, which is what Constraint 5 allows for a
restored turn; live turns keep the line their own append wrote.

Delegate fork-context seeding runs the same conversion one level removed, and it neither
pairs the two lists by position nor leans on a helper's second return for source mapping:
the `[]int` that `resumeHistoryIndexedWithSuperseded` returns is the synthetic repair
insertion positions (`agent/history_repair.go:28-33`), nil on an ordinary history. The loop
at `session_init.go:703-715` writes the raw `inheritedContext` entries in order and each
`tw.Record` answers the `transcript.Record` for the line it wrote, so the loop keeps one
range per entry, keyed by the entry. The resident turns are not one for one with those
writes: the escape pass at `:573` builds them from `escapeInheritedHistory`, which is
`escapeNotesHistoryTurns(ResumeHistory(inherited), nil)` (`:223-224`), and `ResumeHistory`
keeps only `entries[retainedFrom(entries):]` (`transcript_read.go:152`) — a suffix whenever
the parent compacted. The range therefore attaches inside the copy loop at
`transcript_read.go:152-157`, where each source entry becomes a retained turn, before
`dropSupersededDelegateAttentionTurns` and the repair splice move positions; that turn keeps
the range of the entry it was copied from, and the helper keeps its repair-index return
unchanged. `escapeNotesHistoryTurns` then clears the range on a turn whose message it
rewrote, and the synthetic steering boundary turn appended at `:575` has none. An unstamped
turn is never stubbed, so a rewritten note and the boundary stay resident.

- [ ] **Step 1: Failing tests:** `TestResumeScan_ReportsEntryRanges` (open a real writer,
  append two entries, reopen, assert each reported range decodes to that entry),
  `TestRestore_StampsStoredOnRetainedTurns` (through the session restore entry point, not
  the wrapper), `TestResume_SweepThenHydrateIsDeepEqual`,
  `TestResume_NotesProjectionStaysResident` (a notes context turn survives the escape pass
  with `Stored == nil` and the model request keeps the escaped text),
  `TestHydrate_ReportsATornEntry` (truncate the file inside a stub's range),
  `TestStubSweep_StatelessSessionNeverStubs`,
  `TestForkContext_SeedingStampsUnchangedInheritedTurns` (a delegate started with
  `fork_context: true`; the inherited text turns carry `Stored`, an entry the notes escape
  rewrote and the synthetic steering boundary turn do not),
  `TestForkContext_SweepThenHydrateIsDeepEqual` (that delegate settles one turn below the
  threshold, its older inherited messages are stubbed, and hydrating them reproduces the
  inherited text),
  `TestForkContext_CompactedParentHydratesFromItsSeedLine` (the parent compacted first, so
  `retainedFrom` is above zero; each retained inherited turn hydrates from the line its own
  seed write produced, not from the entry at its position in the seeded prefix),
  `TestStubSweep_DropsExactlyThePayloadBytes` (a 4 MiB tool result; assert the resident
  tool result's `Content` is nil and the stub's `Parts.Chars` matches the pre-sweep answer).
- [ ] **Step 2:** → FAIL. **Step 3: Implement.**
- [ ] **Step 4:** → PASS; `go test ./agent ./agent/transcript -count=1`. `MemStats` is a
  diagnostic in the test log, never an assertion.
- [ ] **Step 5: Commit** `perf(agent): resume with transcript-backed turn references`.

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
The restart half of the same question belongs to the scan that restore uses, and Task 3
answers it there. Everything after Task 1 assumes the answer is yes.

Task 2 is the one change that reclaims memory, and it lands whole: a stub without its
estimator branch would undercount every `ContextStatus` sample, and a stub without its body
readers would send empty turns. Task 3 only widens what can be reclaimed to include turns
restored from the transcript.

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
| `delegate_tree_steer.go:500` | `delegateModelHistorySnapshotWithCoverageLocked` | BODY (hydrated at the `prepareModelRequestWithError` convergence, after both locks) |
| `history_repair.go:166` | `repairOrphanedToolResults` | IDS (tool-call and result IDs, which a stub keeps) |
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
| `session_self_compact.go:223` | `maybeNudgeSelfCompact` | COUNT (estimate through the stub branch) |
| `session_skill_activation.go:326,340` | `reconcilePendingSkillSelections` | COUNT |
| `session_skill_reload.go:77,731` | `skillInventorySummary`, `skillReloadReminderFits` | BODY (skill text), COUNT (estimate) |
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

## Known gaps (deferred to implementation)

Landing this plan accepts one ordering gap in the fork-context seeding path, recorded here
rather than solved in prose. RoboRev's finding, verbatim:

> `docs/superpowers/plans/2026-12-08-history-stubs-phase-1a.md:439-448`: Trigger:
> 1. Compact a saved parent session that still has several retained text turns.
> 2. Start a delegate with `fork_context: true` and let its first task settle below the compaction threshold.
> The plan attaches each seed range while copying the source entry into resident history. That copy runs at `agent/session_init.go:573`, before the seed writes return the ranges at lines 703–715. Following the stated order leaves eligible inherited turns without `Stored`, so the sweep keeps their bodies in memory.
>
> **Fix:** After the seed writes complete, use their ranges in the existing source-entry conversion and replace only the inherited prefix before `attachTranscript`. Preserve the synthetic steering boundary and any startup hook turns already appended to history.

What that means in the code: `NewSession` builds `s.history` from `inheritedContext` at
`agent/session_init.go:573`, writes the raw entries at `:703-713`, and calls
`attachTranscript` at `:717`. Task 3's seeding stamp therefore belongs after the writes: it
rebuilds the inherited prefix only, leaving the steering boundary appended at `:575` and any
startup hook turns in place. Until it does, an inherited turn carries no `Stored` and the
sweep leaves its body resident, so the memory win is lost for forked delegates and nothing
else changes. `TestForkContext_CompactedParentHydratesFromItsSeedLine` already states the
observable it must produce.

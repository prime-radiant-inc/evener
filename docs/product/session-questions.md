# Session questions

The session owns unanswered `ask_user` calls. Text and voice clients present the
same questions and send ordinary free-text input. They do not own a second
questionnaire or a conditional-answer API.

```mermaid
flowchart LR
    Execution[Validated ask_user execution] --> Result[Versioned public tool state]
    Execution --> Pending[Live pending call references]
    Result --> Item[Matched transcript item with recorded origin]
    Pending --> Client[Client presents still-pending items]
    Item --> Client
    Client --> Input[Free-text input, optional expected ask pair]
    Input --> Admission[Session admits or refuses against the observed set]
    Admission --> Capture[Durable captured calls and legacy question count]
    Capture --> Session[Consumption resolves only the captured questions]
```

## Canonical content and origin

Successful execution stores `schema.AskUserState`, version 1, in the existing
result's `ToolState`. Its ordered questions retain the public header, question,
options, descriptions, recommendation details, fallback and multi-select flag.
The matched transcript item's `raw` contains that versioned state. Original
arguments are evidence of what the model supplied, not what ran: argument repair
or a pretool hook may replace them. Invalid or denied calls have no successful
canonical question state.

The item's `conversationProvenance` comes from the recorded originating assistant
turn, including its request and frontier. Matching the result preserves this
origin and assigns the final item ID as `sourceItemId`. Legacy records without
that evidence do not acquire a synthesized origin or canonical content.

## Live ownership

`Thread.evener.pendingAsk` is an optional `PendingAskState` with `version: 1`,
`instanceId`, `bootGeneration`, `revision`, and ordered `calls` containing
`turnId` and `callId`. Identity is the pair of call and execution turn, since
call IDs can repeat in different turns. The state contains references, not full
question text. `calllessCount` counts legacy questions without both identities;
an empty calls array alone does not prove that no question waits.

The session samples the bounded `pendingQuestion` and full pending-call state
together under one lock. The server commits them together, fences older samples
and replaced sources, and clamps only the wire row to ten composites.
`compositeTotal` counts the full composite set; `callsTruncated` identifies the
clamped list. A missing state means unknown. A new daemon boot changes
`bootGeneration` even when restoring the same revision and pending calls.

Roster frames also retain the received list length as a lower bound on the
composite total. When an older daemon omits the total, clamping still sets
`truncatedList` and `listReason:"unavailable"` for the omitted calls.

Roster, discovery and spawn share one workspace-reference builder. An explicit
`WorkspaceRef` remains authoritative; without it, the reference uses the projected
thread ID. Spawn trims its thread ID and falls back to the trimmed session ID
when no thread ID exists, keeping an unconfirmed session-only claim scoped to its
owner. The pending set carries its own `instanceId` independently of that workspace
reference.

The excerpt carries its displayed question's `turnId` and `callId` when known.
Live append also supplies explicit `complete` and `truncated` flags; restore
leaves these flags absent rather than claiming to have measured the original
question. A Manager may answer from an excerpt only when it is explicitly
complete, untruncated, and the only question in the observed set. Otherwise it
reads every named ask's canonical content before answering.

`thread/status/changed` carries `askPending` and `awaitingAnswer` with each
status, so an open client shows and clears a wait without a read. An older
daemon omits them, which means "no update", never "no question". The browser
takes such a frame as a reason for one read of the session when the status
changes to `awaiting`, or changes while the page still shows a wait and the
session has not shut down. The read brings the question, or takes away one
answered on another device. A restated status, and a frame that carries
`askPending`, cause no read. The native clients read again when a turn settles:
that read brings the question the turn asked, and takes away an answered one
when the turn that took the answer settles.

A new connection reads the session before the iPhone app takes anything in it as
current. Until that read lands, the question card stays with the choices already
made, and goes when a status frame says that no question waits. The app adds no
question to the card in that time, since an answer given on another device may
not show yet, and the card's Send reports that the answer did not go out.

## An answer that is taken back

A client stops offering a question once its answer is in the outbox, before
the session has it. In the browser and on Android, Edit or Remove on an answer
that provably never left the client offers the question again on the same
screen, with the choices it carried, while the session still waits for it.
After Edit on Android the text stays in the composer below the question, and
Send answers with it. The browser hides its composer while a question waits and
keeps the text in the draft.

The iPhone app shows each question in one place. The question card has it while
this phone offers it; otherwise its `ask_user` call is an ordinary row of the
conversation. A question whose answer waits to reach the session can therefore
be read there, however long the phone is offline, and the row makes way when the
card offers the question again.

A taken-back answer in the Android composer is the whole reply. Send replaces
every choice in the dock with that text, however the person changed it. Text
typed there otherwise answers only the question in front, beside the choices for
the others.

An answer that the hub refuses for good offers its question again in the same
way on the web, Android and iPhone. The refusal is final when the daemon
recorded it, or when the refused attempt is the only one the answer ever had.
The live list of pending questions decides here too: a question that somebody
answered on another device does not return.

- The refused text stays where refused messages stay, and goes out again only
  when the person sends it from there. The composer takes it without its
  `[answers]` line, so it goes out as an ordinary message. While the question is
  open on Android the text keeps that line, and the composer sends it as the
  whole reply, like an answer taken back. A new answer is a message of its own.
- A refusal the hub asks to retry, an unknown outcome, and a refusal while
  another attempt may still land all keep the message as the answer.
- The browser page that gave an answer offers its question again only for what
  happens in that page. When another open tab takes the answer back or meets the
  refusal, the first page shows the question after it is loaded again.
- The iPhone app offers Remove and Edit on an unsent message only when a Stop
  holds it or the history cannot be read; the same rule applies there.
- An answer that was attempted, or whose delivery is uncertain, stays the
  answer when its row goes away: it may already have settled the question.
- An answer a Stop holds is still the person's to send, so its question returns
  only when the held row is taken back. The browser's Retry keeps it the answer.
- While Android still shows a question whose answer went out, Send waits: a
  connected session takes no other message until the answer lands.

## Fenced answers and complete pending-call reads

`AskFence` advertises both conditional answer admission and pending-call pages.
Hub projections retain it from the original daemon's advertisement. Cold and
unprobed rows omit it until a probe supplies that evidence, so a fenced answer
cannot reach an older daemon that might silently ignore the fence.
Start, queue and steer accept optional `expectedAskRevision` and
`expectedAskBootGeneration` together. Revision zero is meaningful. The session
compares the supplied pair during admission, before writing an accepted input.
A mismatch returns a durable typed refusal receipt and leaves every question
pending. Retry with the same mutation ID replays that refusal; the caller must
read and evaluate the new set before composing a new answer.

Manager `delegate_send` and pending-page `job_status` opt into
`RegisteredTool.UnmarshalArgs` for their fence revision and page bounds.
Preparation and dispatch use the same decoder, preserving the full uint64
revision range, including zero and MaxUint64, through JSON repair and pre-tool
hook updates. Hook input and numeric replacements use that per-call decoder;
the callback is not part of the hook protocol. Overflow and non-integer revisions
retain the typed refusal. Other arguments and tools keep their existing float64
decoding. An unrelated decode failure retains the existing whole-hook fallback:
no partial update applies, and the original call remains the execution input.

The same two registrations compose the existing `PreValidate` hook, preserving
any prior validator first. Selected numeric tokens must pass the wire's uint64
revision or native-int page decoder before generic schema validation. This check
does not change other fields or numeric-string repair.

An admitted input captures the exact composites and the legacy-question count
present at admission. Consumption and restore resolve only that capture, so a
question appended later survives both. `schema.Turn.AskResolution` retains this
evidence separately from execution-level `AnswerToTurnIDs`; steering omits its
active execution from answer links without discarding the resolution evidence.
A start whose text a question form composed captures without a fence too: the
questions open at admission or, when a message ahead of it has closed them, the
newest one. It runs behind that message, and a question the message's turn asks
stays open and takes its own reply. Other unfenced input, legacy records and
sessions of an external harness retain whole-set behavior. An accepted
interrupt and session close also retain their explicit whole-set clear behavior.

An answer's observation carries that capture to clients as two fields:
`resolvedAskCalls:[{turnId,callId}]` and `resolvedAskLegacyCount`. The turn
link alone cannot say which of several calls in one execution a reply answered,
so `resolvedAskCalls` names the calls admission captured, each identified by the
ask row's own `(turnId, callId)`. It is the captured set,
not a record of what this reply cleared: two fenced replies admitted against the
same pending revision can carry the same capture, and the first to settle clears
those calls. Using that identity to choose which recap a settled ask displays is
a client display decision and is not settled here; until it is, clients keep
selecting recaps from the turn link and the reply text as they do today.
`resolvedAskLegacyCount` names the captured questions admission
could not attribute to a call at all: they are
restored from records that predate call ids, so their headers never reach the
wire and no client can tell whether one of them shares a header an answer line
names. `answerToTurnIds` and the composed `[answers]` text shape remain the
turn-granular fallback for unfenced whole-set answers and for records stamped
before the call list existed.

A bounded read may omit `resolvedAskCalls` as a unit while keeping
`answerToTurnIds` and `resolvedAskLegacyCount`, so a large capture cannot
displace the reply it belongs to. Omitting the call list leaves the reply and
the other observation fields intact; the usual preview and paging limits still
apply to bodies, so a bounded read may shorten them for its own reasons.

The projection emits both fields only when the answer has a recorded turn link.
An inline steer answering only its own still-running execution and a fenced
answer consuming only legacy questions keep their evidence in the transcript
and project no stamp, so a client that finds none reads the reply the way it
did before these fields existed.

How a client renders a recap from this evidence is a separate decision, tracked
in #6765. This guide states the contract only.

A [message from another session](session-input.md#messages-from-other-sessions)
never settles a question. It waits for the turn that carries the answer.

A Stop that ends an answer does not reopen the question, however soon after the
session accepted the answer it comes. The answer stands in the conversation as a
stopped turn, the question is closed, and the agent reads the question, the
answer and the interruption with the person's next message.

Only the person answering settles a pending `ask_user` boundary. A
`TurnUserInput` recorded as written by an agent — a delegate's first assignment,
a fork's carried input, an input relayed from an agent session — is not a reply
the ask was waiting for, so it does not resolve one. The same predicate decides
that question and the request-only frame escape that keeps model prose from
reaching the model as the person's words, so the two surfaces agree: a turn kept
verbatim on replay is a turn that can settle the ask. Input with no recorded
authorship, and a fork's inherited copy of an unstamped input, counts as the
person's reply on both, because inheritance proves the copy rather than an agent
author.

A ref-addressed `thread/read` carrying the expected pair, `offset` and `limit`
returns `pendingAskPage:{composites,total,nextOffset,calllessCount}`. Any page
key selects this grammar, which requires the pair and refuses subscriptions,
held snapshots and answer-continuation queries. Pages sample the full live set;
they never recover from saved history. A changed pair refuses the page typed.
Follow `nextOffset` until absent. Question count and composite count are
different units; mixed sets also require locating the reported number of
call-less questions in history. The hub checks the live daemon's `AskFence`
before forwarding a page or fenced answer to it.

The normalized maximum is 3,139 composites per page. The
[hub measurement](../../cmd/evener-hub/pending_ask_page_measurement_test.go)
shares the [daemon fixture](../../server/pending_ask_page_measurement_test.go)
with 4,000 backing composites, the ten-call row and maximal escaped excerpt.
It measures the complete final Manager response, including serving facts,
project identity, capabilities, directories, actor and follow-up metadata.
The finite fixture covers fresh and mutation turn IDs, maximal uint64 counters
and fixed-width paths. Its widest response measures 262,106 bytes at 3,139
composites; one more measures 262,187, above the 262,144-byte cap.
Larger ordinary metadata can still cause a typed whole-read refusal; the page
never silently truncates JSON.

Voice resolves beyond-prefix membership through these same pair-fenced pages
in its network-work stage, before selecting speech. A clamped row cannot turn a
still-pending canonical question into empty spoken text. Canonical successful
result state and recorded origin remain required for voice eligibility.

The shared TypeScript client retains these fields through its existing JSON
transport. Generated AppWire types describe them; persisted transcript-model
validators do not decode question or attention payloads. Transport tests cover
their response, notification and outgoing-page forms without adding a separate
runtime validation layer.

## Compaction and recovery

Explicit `Compact` still refuses while a question is pending. Automatic
compaction may fold older history while keeping the unresolved execution tail.
The context manager keeps history from the earliest pending execution onward.
The existing fold transaction replays that exact persisted tail after its
summary/checkpoint marker, with original ordinals and turn identities. This
preserves canonical content and recorded origin through restart without a
second pending-question store. Non-resolving human notes leave the question
pending. An ordinary answer clears it and permits later explicit compaction.

The durable tail is read only for an actual fold with pending questions. If a
required pending execution cannot be found or the transcript cannot be read,
publication refuses that fold and emits a warning rather than fabricating a
source. This may prevent compaction until the underlying source problem is
resolved. Legacy inputs with no recorded execution identity retain their
preexisting restoration behavior.

## Owners and checks

- `agent/session_tools_ask.go`: execution state, pending references and restore.
- `agent/session_client_mutation_ask.go`: admission capture and durable evidence.
- `agent/session_compaction_ask.go`: existing transcript tail replay.
- `agent/internal/contextmgr`: pending-tail retention during folding.
- `server/thread_envelope.go`: atomic, generation-fenced ask projection.
- `server/appwire_thread_projection.go`: bounded row references.
- `cmd/evener-hub/session_input.go`: all-mode capability prepare gate.
- `cmd/evener-hub/voice_speech.go`: paged speech membership recovery.
- `appwire-client/typescript/client.test.ts`: additive-field transport retention.
- `internal/apptranscript` and `internal/transcriptindex`: matched item origin.
- `TestVoicePendingAsk_*`: real tool execution, hook replacement, restore,
  durable answer retry, rejection, compaction and projection checks.
- `TestE2E_ManagerPagesPendingCallsAndQueuesOneAnswer`: real Manager tool route,
  bounded paging and fenced queue consumption.
- `TestE2E_VoicePendingQuestionBeyondRowPrefixIsSpoken`: canonical question
  selection beyond the bounded row.

These checks do not qualify physical device audio.

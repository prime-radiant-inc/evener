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
takes such a frame as a reason for one read of an open or watched session when
the status changes to `awaiting`, or changes while the page still shows a wait
and the session has not shut down. The read brings the question, or takes away
one answered on another device. A restated status, and a frame that carries
`askPending`, cause no read. The iPhone reads again when a turn settles: that
read brings the question the turn asked, and takes away an answered one
when the turn that took the answer settles.

## An answer that is taken back

A client stops offering a question once its answer is in the outbox, before
the session has it. In the browser, Edit or Remove on an answer
that provably never left the client offers the question again on the same
screen, with the choices it carried, while the session still waits for it.
The browser hides its composer while a question waits and keeps the text in the
draft.

An answer that the hub refuses for good offers its question again in the same
way on the web and the iPhone. The refusal is final when the daemon
recorded it, or when the refused attempt is the only one the answer ever had.
The live list of pending questions decides here too: a question that somebody
answered on another device does not return.

- The refused text stays where refused messages stay, and goes out again only
  when the person sends it from there. A new answer is a message of its own.
- A refusal the hub asks to retry, an unknown outcome, and a refusal while
  another attempt may still land all keep the message as the answer.
- The browser page that gave an answer offers its question again only for what
  happens in that page. When another open tab takes the answer back or meets the
  refusal, the first page shows the question after it is loaded again.
- The iPhone app lets a person drop an unsent message only when a Stop holds it;
  the same rule applies there.
- An answer that was attempted, or whose delivery is uncertain, stays the
  answer when its row goes away: it may already have settled the question.
- An answer a Stop holds is still the person's to send, so its question returns
  only when the held row is taken back. The browser's Retry keeps it the answer.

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
Unfenced input and legacy records retain whole-set behavior. An accepted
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

For the client recap, see [`findAnswerReply`](../../appwire-client/typescript/askShared.ts).
The recap uses turn links and headers, even when the wire supplies
`resolvedAskCalls`. A linked reply can answer the turn's only
successful `ask_user` call in prose. Other tools and rejected calls
don't count as siblings. With several successful `ask_user` calls,
the linked reply must start with `[answers]` and answer at least
one header from this call. If a sibling shares any answered header
from this call, the client keeps looking.

The search remembers the first unlinked user message that starts
with `[answers]`. A matching linked reply takes precedence. If
the search reaches a reply linked only to other turns or runs out
of items, it falls back to the remembered message. Read the full
reply for notes that the recap can omit.

A [message from another session](session-input.md#messages-from-other-sessions)
never settles a question. It waits for the turn that carries the answer.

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

## Posting structured questions

Use a form for a decision with distinct choices. The [agent guide](../../internal/bundled/skills/operating-evener/references/questions.md)
shows a complete request and reply. The user can answer in prose as
well. A question belongs in the transcript with the work it concerns.
A successful call records the question immediately. The answer arrives
as input on its own path, so the model can yield without keeping a tool
execution or a browser connection open.

### Who can ask

[Registration](../../agent/session_tool_registry.go) and
[execution](../../agent/session_tools_ask.go) both check
`hasHumanPartnerToAsk`. An interactive root can ask, including an
interactive [full-mode ACP root](acp-harnesses.md) through MCP.
[An ACP harness](../../agent/tools_only.go) can emit text or call
more tools after asking. It controls when to yield and handles
its own replies. The result tool name
`ask_user` is reserved even when nobody can answer.

A one-shot run normally omits the tool. For a fresh run,
[`--ask-responder`](../cli.md) attaches a command for this process.
The saved session remains non-interactive. The [responder loop](../../cmd/evener/run_ask_responder.go)
reads all pending calls, flattens their questions into one JSON array
under `questions`, and passes the object to `sh -c` on stdin. It
submits trimmed stdout as the next user input. Allow up to three
invocations and two minutes per invocation. A failed command, empty
reply, or exhausted limit can leave the question unanswered without
failing the run. Check stderr. Cancellation of the run itself propagates.

Children never register `ask_user`. Check live spawn state, restored
subagent metadata, and the tools-only child flag. Fork ancestry alone
does not identify a delegate. A coordinator's delegation allowance
does not lift this restriction. [Child tool policy](../../agent/subagents.go)
rejects explicit grants of `ask_user`. The `delegate` schema offers
no `grant_tools` argument.

### What reaches the session

The [tool schema](../../agent/internal/tool/definitions.go) takes one
to four questions in `questions`. Each needs `question` and two to
five options with `label` and `description`. Prefer this batch shape.
The [registry](../../agent/internal/tool/registry.go) also normalizes
a single top-level `question` and `options` before validation. Supply
one form per call. The native provider schema asks for `intent`.
The registry tolerates its omission at dispatch.

- `header` labels the question. The session can retain an empty header.
  Clients can supply a numbered label. Distinct headers help clients
  match a composed answer to its question.
- `why` states the consequence. `multi_select` allows several choices.
  `if_unanswered` describes a fallback. It starts no timer.
- Duplicate labels or multiple recommendations within one question
  reject that entire call. Other valid calls in the round can succeed.
  New calls use `description`. When reading old options, the projection
  also understands `detail`.

### What ends the turn

An accepted call appends questions in order and returns an
acknowledgment. Several calls can share a round. In a native session,
a result message in the same round still goes out. With questions
pending, the agent ends its turn at the round boundary and rests in
`awaiting`. A denied or invalid call posts nothing. A hook matcher
uses `AskUserQuestion`. Pre- and post-tool hooks apply. A Stop hook
cannot force another round at this boundary.

Hold automatic goal continuation and job notification turns while
a question waits. Keep the wait visible even with a live child.
Queued user input or an accepted user steer can answer the question
before the user sees the form. A human note cannot. Check
`askPending` before acting on an `awaiting` status, which can also
reflect a request for a free-form answer.

Use [the session's restore logic](../../agent/session_tools_ask.go)
to reconstruct pending calls from durable evidence. A request alone
cannot prove success. An interrupted asking round can leave the
session idle. An old acknowledgment with unreadable arguments can
restore the wait without a usable question. The wake guard counts
pending questions.

The server [checks Clear](../../server/appwire_thread_clear.go)
before it replaces a thread. A pending question in the envelope
blocks the request as unresolved approval work. Constructing a fresh
session with empty history tests the replacement alone. It cannot
establish that the server would allow Clear.

### Changing the question workflow

Preserve the boundaries that keep an answer attributable. If work
must continue while a decision waits, define how to identify, withdraw,
and supersede the question before adding concurrent answering. Check
membership again when answering from navigation. A session summary
can omit options or entire calls.

Keep evidence links and attachments tied to the decision they explain.
Check the transcript for earlier answers before asking again. For
irreversible choices, keep explicit consent separate from suggestions.
Any future automatic fallback would need an explicit user or project
setting, off by default. The model cannot authorize one. Route
credentials through sign-in so they stay out of transcript history.

## Owners and checks

- `agent/session_tools_ask.go`: execution state, pending references and restore.
- `agent/session_client_mutation_ask.go`: admission capture and durable evidence.
- `agent/session_compaction_ask.go`: existing transcript tail replay.
- `agent/internal/contextmgr`: pending-tail retention during folding.
- `server/thread_envelope.go`: atomic, generation-fenced ask projection.
- `server/appwire_thread_projection.go`: bounded row references.
- `cmd/evener-hub/session_input.go`: all-mode capability prepare gate.
- `cmd/evener-hub/voice_speech.go`: paged speech membership recovery.
- `appwire-client/typescript/client.test.ts` and
  `appwire-client/typescript/initializeDecoding.test.ts`: additive-field transport retention.
- `internal/apptranscript` and `internal/transcriptindex`: matched item origin.
- `TestVoicePendingAsk_*`: real tool execution, hook replacement, restore,
  durable answer retry, rejection, compaction and projection checks.
- `TestE2E_ManagerPagesPendingCallsAndQueuesOneAnswer`: real Manager tool route,
  bounded paging and fenced queue consumption.
- `TestE2E_VoicePendingQuestionBeyondRowPrefixIsSpoken`: canonical question
  selection beyond the bounded row.

These checks do not qualify physical device audio.

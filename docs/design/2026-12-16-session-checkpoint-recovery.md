# Session checkpoint recovery

**Status:** Design proposal for owner review (prime-radiant-inc/evener#8653).
This is a historical design record, not a description of shipped behavior.
Source references describe the tree when the record was written (main at
`2938a50dc9`).

## Problem

An image sent to a session whose active model accepted only text left the
session stranded in the middle of useful work. The model rejected the image,
the turn failed, and the only fork point the product offered was an earlier
user instruction, far behind the state immediately before the bad turn.

Two gaps produced that outcome:

1. **Forking admits only a user prompt.** `agent/fork.go` (`divergenceEntryAt`,
   used by `ForkSession` and `ForkSessionAtUserTurn`) refuses any divergence
   entry that is not `USER_INPUT`. `thread/fork` reaches that check through
   `cmd/evener-hub/app_threadlifecycle.go` (`validateThreadForkParams`,
   `parseSourceItemKey`). Assistant messages, tool results and turn failures
   have no checkpoint a person can return to. The web per-message action
   (`UserMessageItem.tsx`) and the native timeline action (`TimelineItem.tsx`)
   exist only on user messages; the native `ForkScreen` records a pending fork
   for one entry.
2. **An unsupported attachment is discovered by burning the turn.** The
   session engine deliberately sends a newly submitted user image to a target
   whose resolved row declares no image input so the provider can issue its
   actionable refusal (`projectUserImagesForTarget` in
   `agent/session_model_call.go`; pinned by `TestImageBlindTargetKeepsNewUserImage`
   and the steering-image tests in `agent/session_model_switch_images_test.go`).
   The failed turn stays in the transcript with its image. On later requests,
   `projectUserImagesForTarget` removes older user images only when the target
   row positively declares image-free `InputModalities`
   (`llm.RowRulesOutImages`). A row that declares no modalities, such as an
   unmanaged gateway model, keeps carrying the historical image, and a provider
   rejection of a user image does not latch image-blindness (only the
   tool-result image path calls `latchNativeImageUnsupported`). Every later
   turn on such a target can fail the same way. Generic failed-turn Retry
   submits a continuation message (`docs/product/attention-navigation.md`), so
   it neither removes the image nor retries the prompt.

The transcript and its bytes already survive. The design adds recovery around
the existing transcript, fork writer, capability facts and mutation rejection
contract rather than a new checkpoint store.

## Constraints applied

- **Preserve work and the original branch.** Recovery actions branch; they do
  not rewrite or delete recorded source entries. The failed turn and its
  attachment remain inspectable on the source branch.
- **Prefer automatic recovery.** A rejection that proves a target cannot accept
  images teaches that fact to the session, and only older history images are
  projected out automatically. The person's current input is never silently
  dropped or rewritten.
- **Missing capability facts are not proof of incapability.** Pre-dispatch
  refusal requires a positively declared image-free modality list or the
  session's own provider-observed latch. An unknown row still dispatches.
- **Make restrictions earn their cost.** A refusal names the target model and
  the exact incompatible attachment, leaves the transcript and draft intact,
  and points at actions that restore the person's work.
- **Keep navigation shallow.** A recovery branch is an ordinary fork session.
  Existing `ForkLabel` nesting and fork-excluded activity scope carry the
  lineage; no new tree or nav entity is introduced.
- **Model-switch artifact suppression is out of scope**, as the issue states.
  The narrower request or retirement behavior here is the existing
  request-projection contract plus explicit branch actions.

## 1. Checkpoints

### Intended behavior

A checkpoint is a position in the durable session transcript, not a stored
object: the boundary after the first `k` recorded entries (`transcript.Entry`,
`agent/transcript/record.go`). The transcript already persists every user
message, assistant message, tool call, tool result, attachment metadata, model
switch marker and failure diagnostic with stable entry ordinals; fork already
replays an entry prefix through `writeForkChildWithConfig` in `agent/fork.go`.
No checkpoint files, journals or new persisted records are added.

**Boundaries.** A checkpoint boundary sits between completed model rounds, so
the inherited prefix is valid conversation history:

- before a user input (the existing `USER_INPUT` fork point) or a steering
  entry;
- after an assistant entry whose message has no tool calls (a final reply);
- after a `TOOL_RESULTS` entry that answers every tool call in the assistant
  entry that opened the round;
- at the transcript tip (an `aside`-style branch of current state).

Transcript-only or presentational entries (`TURN_COMPLETION`, `TURN_FAILURE`,
`MODEL_SWITCH`, `HOOK_COMPLETED`, `NOTICE`, `TURN_REOPEN`, `COMMUNICATE`) do
not create or remove a model boundary. They travel with the prefix as recorded.

**Tool-call boundaries are round boundaries.** One assistant entry carries all
tool calls of a round, and one following `TOOL_RESULTS` entry aggregates their
results (`agent/session_tool_round.go`). The two sides the issue asks for exist
at the two adjacent boundaries: before the assistant entry for "before this
call", and after the `TOOL_RESULTS` entry for "after this result". A boundary
that would split a round (after an assistant call entry without its results,
or between parallel results in an aggregated entry) is refused with the same
typed invalid-position error family as an out-of-range fork position.

**What a checkpoint carries.** Forking at a boundary inherits, through the
existing fork writer:

- every prefix entry verbatim, keeping authorship, provenance and turn
  identity, including inline user image bytes held in transcript entries;
- the model history derived from those entries;
- the prefix's committed `code_workspace` generation (the existing fork copy);
- attachment records as recorded in the copied entries. Inline image bytes
  travel inside the transcript entries themselves, so a branch inherits and
  can still serve them by their content address. Materialized uploads named by
  inherited `schema.AttachedFile` records remain files in the source session's
  scratch at their recorded paths; this design neither duplicates those blobs
  nor rewrites inherited manifest text, matching today's fork behavior.
  Whether materialized uploads should become self-contained per branch is an
  open question below;
- existing child metadata: profile/model/config, launch prompt eligibility,
  lineage, `ParentSessionID` and `DivergenceTurn`.

**What a checkpoint does not carry.** A source branch's live state stays with
the source branch: running execution, delegates and their child sessions,
background jobs, armed watches, queued or pending input, client mutation
outbox entries, pending questions, approvals and awaited answers. The
recovery branch starts idle with the inherited prefix as completed history.
When a checkpoint falls inside an execution turn (after a tool result, before
the turn completed or failed), the fork closes the inherited open execution as
interrupted with the existing completion-marker shape rather than letting
restore classify a deliberate branch as a crashed session. Restored pending
question and awaited-answer state is derived from the child's own turns only;
an inherited prefix never makes the child wait on the parent's question. The
working directory itself is shared exactly as it is for today's forks; this is
a conversation branch, not a filesystem or git worktree snapshot.

### Out of scope

- Checkpoints inside a single model round, including per-call checkpoints for
  parallel tool calls and splitting an aggregated `TOOL_RESULTS` entry.
- An explicit checkpoint record, checkpoint-list RPC, retention policy or
  garbage collection. Clients select positions from existing transcript items;
  the server validates boundaries from the transcript.
- Hard deletion of source transcript entries, attachments or branches.
- Filesystem snapshots, new worktrees per branch, or restoring running
  delegates, jobs, watches and pending questions onto a branch.

### Verification

Behavior tests drive real session/transcript code with a scripted provider at
the LLM boundary and assert state and structure rather than error copy:

- Enumerate a fixture transcript containing user input, assistant text, an
  assistant tool-call round with parallel calls, its aggregated results, a
  final reply and transcript-only markers. Fork at each reported checkpoint
  and assert the child transcript is exactly the prefix, `DivergenceTurn` names
  the first child-owned turn, and model history matches the prefix.
- Attempt cuts inside a tool round and on an assistant call entry without its
  result. Assert a typed refusal, no child created, no source bytes changed.
- Fork after a tool result that sits inside an unfinished execution turn.
  Restore the child and assert it is idle, its inherited execution is closed,
  no pending question or awaited answer is resurrected from the inherited
  prefix, and its next user turn executes once.
- Fork a prefix carrying an inline image and a materialized file attachment.
  Assert the child's copied transcript carries the image bytes, its content
  address resolves through the child, and the inherited file record keeps its
  recorded attachment metadata; assert the materialized upload behavior
  matches the owner's answer below and that no source entry changes.
- Extend `agent/fork_at_test.go`, `agent/fork_test.go`,
  `agent/fork_turn_sequence_test.go`, `agent/attachment_persist_test.go` and
  `agent/session_model_switch_images_test.go`, keeping the existing
  prefix-copy and workspace-copy contracts.

## 2. Fork from any checkpoint

### Intended behavior

Manual branching reuses `thread/fork`. Its position validation is generalized
from "must name a `USER_INPUT` entry" to "must name a valid checkpoint
boundary" as defined above. Existing user-message behavior is unchanged: a key
naming a user entry cuts before it, `deferInput` returns the removed prompt
text for editing, and `editedInput` still appends a replacement input without
running it. For any other eligible item, the server maps the item to its
adjacent round boundary (after a final assistant reply, or after the tool
round whose result the item shows), copies the prefix and returns the child;
no replacement input is required.

A small ordered addition to `ThreadForkParams` lets a branch carry structured
replacement input instead of the text-only `editedInput`: input items keep
text, images, files and their order (see `appwire.InputItem`), and the existing
`model` / `modelProvider` override and `label` stay. The fork writer never
runs replacement input. Where a cut removes a user input, the response also
makes that input's full composition available to the client (attachments by
recorded reference or bounded content), so the child composer can restore
text, images and file attachments rather than text alone. Older clients keep
reading `originalInput` as today.

The server computes the boundary and refuses anything that does not resolve to
a completed round; clients do not guess entry arithmetic. New capabilities
(`forkFromCheckpoint` on `FeatureSet` and `ThreadCapabilities`, following
`ForkFromTurn`) gate the new affordances. An older hub or remote host that does
not advertise it keeps today's user-message-only fork and generic Retry; the
remote capability mask in `docs/product/remote-sessions.md` continues to
combine peer claims with controller forwarding.

Because every checkpoint is derived from the durable transcript and fork never
modifies it, a provider failure of any cause leaves every earlier checkpoint
resumable; a failed turn adds entries and cannot consume a preceding position.

**Branch lineage and session activity.** A recovery branch replaces the
source as the active continuation, so the source receives the existing
`ForkLabel` and nests under its continuation as attention navigation already
specifies. Manual "fork from here" leaves the source where it is unless the
person asks to supersede it. The fork writer preserves the existing fences
(deleted target, recovery fence, live delegate inside a live daemon); a fork
never stops, pauses or rebinds the source branch's running work. The child's
activity reads cover its own resources; the source branch's delegates, jobs
and watches remain outside the child's `session` and `subtree` scopes, and the
source stays excluded from the child's activity as a fork original. The child
header names its parent through the existing parent-identity projection.

**Client surfaces.** The web user-message Fork action stays. Assistant final
replies and tool results gain the same action mapped to their completed round
boundary; a tool round presents "before this call" on its call group and
"after this result" on its results. On the phone, `TimelineItem` offers Fork
from here where a valid checkpoint exists, and `ForkScreen` (which already
keys its durable pending request by entry index and source instance) accepts
these checkpoint targets. The existing native pending-fork journal keeps a
reconnect or screen loss from creating a second branch; the web recovery
action path adopts the same durable pending-intent behavior for one-press
recovery.

### Out of scope

- Rebinding or migrating live jobs, watches, delegates, queued messages or
  pending questions onto the new branch.
- Stopping or retiring the source branch automatically when a branch is
  created.
- Re-running a tool call when forking before it; the new branch starts with
  the prefix up to that call and the model decides the next step.
- Changing `aside` semantics or the existing fork fences.

### Verification

- Extend `cmd/evener-hub/app_threadlifecycle_fork_key_test.go`,
  `cmd/evener-hub/app_rpc_fork_test.go`, `cmd/evener-hub/app_aside_test.go`
  and `cmd/evener-hub/app_fork_capabilities_test.go`: user-entry forks keep
  their exact cut, deferred text and replacement-input behavior; assistant
  final and tool-result items fork at the expected boundary; invalid round
  splits return the typed position error and create no child; a structured
  replacement input survives into the child transcript without auto-running;
  model override still sets the child model; source `ForkLabel` nests the
  source under a recovery branch; fences still refuse.
- Capability tests: old hub/daemon responses without `forkFromCheckpoint`
  hide new affordances and keep existing fork behavior; remote forwarding and
  capability masking cover the new bit without advertising an unforwardable
  action.
- Session-activity tests over real hub/session stores: child activity excludes
  the source's jobs, watches, delegates and source transcript; the rail and
  session list show the recovery branch nesting within the existing depth,
  and the source remains openable with its failed turn intact.
- Client tests in `cmd/evener-hub/frontend/src/panes/session/transcript/messages/UserMessageItem.test.tsx`,
  a new assistant/tool checkpoint action test, `mobile-native/src/TimelineItem.test.tsx`,
  `mobile-native/src/forkActions.test.ts`, `mobile-native/src/forkCheckpointRepository.test.ts`
  and a Playwright journey under `cmd/evener-hub/frontend/e2e` that forks from a
  tool round in the built UI against a scripted provider. Assertions check
  action availability, requested boundaries, created child and restored draft
  content rather than label or message text.

## 3. Recovery after a failed dispatch

### Intended behavior

This section covers a turn that was accepted and then failed because the
target could not process a user attachment, including the motivating incident
and the follow-up-turns-stuck variant.

**Classify the failure from structure.** A provider 4xx recognized by the
existing `isUnsupportedImageRejection` classifier records an attachment
incompatibility cause on the failed turn, naming the target provider/model and
the offending attachment records (marker, name, media type). The classifier
stays the provider-evidence gate; clients read the typed cause instead of
matching provider wording. A failed request re-establishes facts the same way,
so older turns already in the transcript become recoverable without migration.

**Learn the target's capability from a provider refusal.** Any unsupported
image rejection latches the session's `(provider, model)` image-blind state,
using the existing `nativeImageUnsupported` latch, whether the offending image
came from a tool result or a user turn. The latch joins the declared
`RowRulesOutImages` fact in request shaping. If the rejected request carried
older history images and the in-flight input itself carried none, the session
re-projects that same round with the older images removed (with the existing
omitted-attachment machinery note) and retries the request once inside the
turn. The person's new text completes, the transcript keeps every image, and
the session does not fail every later turn because of an unknown model row.
When the in-flight input itself carries the image, the session does not drop
the person's current content: it fails the turn with the typed cause below.

**Recovery actions on the failed turn.** The failure end-cap offers the
following, gated by the same latest-canonical-turn and pending-outbox
eligibility that `retryEligibility` already enforces for generic Retry, and
rechecked synchronously at activation. Generic continuation Retry stays for
other failure causes; an attachment-incompatibility failure leads with the
actions that address the cause:

- **Retry with another model.** Branch at the checkpoint before the failed
  input with a model override to a chosen image-capable model and submit the
  original input unchanged, attachments included. The child's model is
  visible in the session chrome and a model-switch marker records the change
  from the source branch's model. The source branch keeps the failed turn.
- **Continue without the attachment.** Branch at the same checkpoint, derive
  the replacement input from the failed turn by removing the incompatible
  attachment payload(s), keep the user's text verbatim and all compatible
  attachments in order, and run that input as the child's first turn. The
  child records a transcript-only parked-attachment notice naming the omitted
  attachment(s) and the source branch; the bytes remain only on the source
  branch. The child's model sees clean text and compatible content.
- **Edit and retry / delete and retry.** Branch at the checkpoint before the
  failed turn with the full original composition restored to the child's
  composer and no failed turn in the child. "Delete and retry" is this branch
  operation; the source branch retains the failed turn for audit. Removing
  just the attachment is Continue without the attachment; editing text or
  attachment choice is the restored-composer path.

The same actions are available through one hub recovery mutation,
`thread/checkpoint/recover`, so UI and RPC expose the same operations. Its
request names the source ref, the failed turn's checkpoint position, a mode
(`retry`, `continue_without_attachment`), an optional model override, and a
`clientMutationId`. It creates the child through the existing fork writer,
derives the replacement input on the server where the mode calls for it, and
submits exactly one child turn under the existing retry-safe turn-start
contract. A repeated request with the same identity returns the same child and
turn receipt; an uncertain outcome reconciles the child and its recorded input
rather than creating a second branch or submitting twice. A recovery action
that derives nothing new (manual fork from here with editing) uses the
extended `thread/fork` and normal send path.

**Older failed turns.** Continue/retry actions stay on the latest canonical
failed turn, matching generic Retry's eligibility. Any older checkpoint remains
reachable through fork-from-any-checkpoint, so a person can still branch from
the state before an earlier failure.

### Out of scope

- Re-running the same incompatible request against the same target and hoping
  for a different result, or automatic provider retry of the incompatible
  content.
- Model-switch artifact suppression as a branch policy.
- Hard deletion of the failed turn or of its attachment from the source
  branch; both remain recorded there.
- New attachment re-encoding or downscaling to fit provider media limits
  (that is the existing image-cap/normalization work, e.g. #8569).
- Dragging the source branch's running delegates, jobs or watches into the
  recovery branch.

### Verification

All provider behavior is scripted at the LLM boundary; no live model is called.

- **Incident journey (unknown-capability row).** Scripted provider rejects the
  first request in `isUnsupportedImageRejection` terms. Assert: the failed turn
  records the typed attachment cause naming the image and model; the latch is
  set; a subsequent text turn on the same session succeeds without sending the
  historical image, while the transcript still contains it. Assert a
  `thread/checkpoint/recover` continue-without-attachment call creates one
  child whose prefix ends at the pre-turn checkpoint, whose first turn carries
  the original text and no incompatible image, whose transcript records the
  parked attachment notice, and whose scripted provider receives a clean
  request. Assert the source transcript still has the failed turn and its
  image bytes, and any materialized upload.
- **Retry with another model.** Recover in retry mode with a model override
  selecting a scripted image-capable model; assert the child's meta/header
  model is the chosen one, the provider receives the original text and image,
  a model-switch marker is recorded, and the source is unchanged.
- **Historical-image rejection on a text turn.** Scripted provider rejects a
  text turn whose history carries an older image. Assert the session latches,
  re-projects the same round without that image, retries once, completes the
  turn, and makes no second rejection; the failed-turn transcript keeps the
  image. Assert no retry occurs for a rejection that carries only the
  in-flight input's image.
- **Idempotency and uncertain outcomes.** Repeat the same recovery request
  across a lost reply and across a reload; assert one child session, one first
  turn and one mutation receipt. Simulate failure between child creation and
  first-turn dispatch; assert reconciliation submits once and never creates a
  second branch.
- **Eligibility and clients.** Extend `TurnFailureEndCap.test.tsx` and
  shared retry eligibility tests so the attachment cause offers the three
  actions on the latest canonical turn, offers none on a stale or running
  turn, and never submits from a stale press. Cover the draft/composition
  retention on refusal in web composer tests and native mutation recovery
  tests (`MutationRecoveryPanel.test.tsx`, `useNativeMutationRecovery.test.ts`);
  native image-bearing rejected-input restoration is the behavior recorded in
  friction case C06 and is a prerequisite for native "edit and retry".
- **Queue and steer.** Cover input queued or steered before a switch to an
  image-blind model: it is refused before dispatch, the queued entry and its
  attachments stay recoverable, and no failed turn is recorded.
- Update the existing image-capability tests that currently assert a newly
  submitted image reaches a positively image-free target for provider refusal
  (`TestImageBlindTargetKeepsNewUserImage`,
  `TestImageBlindTargetKeepsSteeringImageAdmittedAfterTurnStart`,
  `TestImageBlindTargetKeepsOpeningPromptAndSteeringImages` and siblings) to
  the new contract: declared image-free targets refuse before dispatch, while
  unknown-capability targets still dispatch and recover through the latch.

## 4. Pre-dispatch attachment capability validation

### Intended behavior

Every input-bearing mutation (`turn/start`, `turn/queue`, `turn/steer`) has
the session owner validate native media in the submitted input against the
model the request will target before accepting the input and before reserving
a turn or recording a transcript entry. Validation uses the resolved target's
declared input modalities (`InputModalities`, exposed by model catalog/live
facts and instance overrides) and the session's provider-observed
`nativeImageUnsupported` latch:

- When the target positively declares an input modality list that excludes the
  attachment's modality (today images, through the same rule as
  `RowRulesOutImages`), refuse the input.
- When the target is known image-blind from its own earlier provider
  rejection, refuse image inputs on that target.
- When capability facts are absent or do not state image support either way,
  allow dispatch and rely on the provider-rejection latch and recovery
  actions. Missing metadata never becomes a refusal.

Native validation applies to media actually sent as model content parts.
Materialized `{type:"file"}` inputs are recorded as a manifest and read later
through tools; they are not rejected on model input-modality grounds. The same
media-to-capability mapping is used for any future natively sent media type.

Queue and steer validate at admission and again when the input is delivered,
because the model can change while input waits. An incompatible delivery is
not dispatched and not discarded: a refused steer returns the typed refusal to
its sender and leaves the composer/outbox intent intact; a queued entry that
became incompatible stays visible and pending with its attachments until the
person removes the attachment, switches to a capable model, or cancels.

**Refusal shape.** The refusal is a typed AppWire error on the normal mutation
rejection contract (`appwire` typed error data carrying
`MutationOutcomeNotAccepted` and `RetryDispositionNone`), not a provider error
and not a recorded failed turn. Its structured data names the target model and
each incompatible attachment (marker, name, media type, reason) and lists the
available actions (`changeModel`, `removeAttachment`, `cancel`). It never
switches the model or drops an attachment by itself. The client keeps the
exact draft and outbox composition, including text, images, file attachments,
order and inline markers; the session transcript, active turn state and last
good checkpoint are unchanged. Resubmitting after a model change is a new
  mutation with a new identity; the preserved draft stays exactly as typed.

On the client, when the session's positively known model row declares no image
input, the composer can indicate the incompatibility as soon as an image is
staged, using existing catalog facts. That hint is advisory; the server
admission check remains authoritative because catalog rows can lag, a remote
host owns its model facts, and a session latch may add evidence the catalog
does not carry. The pre-dispatch choices in place are:

- choose an image-capable model through the existing model chooser /
  `thread/model/set` (a visible session change, recorded by the existing
  model-switch marker), then resend the preserved input;
- remove the incompatible attachment in the composer and send the remaining
  input;
- cancel, with the full composition still in the draft.

A pre-dispatch refusal has no failed turn to park and no branch to create
because the session did not advance. Parked-attachment branches belong to the
post-dispatch flow in section 3, where the failed turn remains on a source
branch to retain the attachment.

### Out of scope

- A transient per-turn model override distinct from the session model. This
  design uses the existing visible session model change before dispatch and a
  branch model override for post-dispatch retry.
- Guaranteeing provider behavior from partial catalog facts; unknown rows still
  dispatch and learn from the provider.
- Validation during New Session launch forms (the adjacent #8138 gap) and
  session-start model-catalog warming.
- Provider fallback selection policy. Validation targets the model the request
  will use; a configured fallback does not silently replace a refused model.

### Verification

- Agent/session and server behavior tests (extending
  `server/appwire_turns_images_test.go`, `agent/session_client_mutation*_test.go`
  and `agent/session_model_switch_images_test.go`): a declared image-free
  target refuses `turn/start`, `turn/queue` and `turn/steer` carrying an image
  before any transcript entry, turn ID or failure record exists; the rejected
  mutation carries the typed info, not-accepted outcome, retry disposition and
  attachment/model facts; no provider call is made. A declared image-capable
  target and an unknown-capability target both accept the image and reach the
  scripted provider. A prose-only or file-only input on an image-free target is
  accepted. A mixed input names every incompatible attachment and keeps
  compatible text and files.
- Model-change races: queue or steer an image while the target is capable,
  switch to an image-free model before delivery, and assert the delivery is
  refused without a recorded turn while the queued entry and its attachments
  remain recoverable; assert a later model switch lets it dispatch unchanged.
- Latch: after a scripted unsupported-image rejection on an unknown row, a new
  image input on that same provider/model is refused before dispatch; a
  different provider/model without the latch still dispatches.
- Hub forwarding and compatibility: the typed refusal reaches the caller
  through the hub for local and remote sessions; an older daemon/hub without
  the capability leaves today's dispatch-and-provider-refusal path intact.
  Assert structured error fields and resulting state, not message strings.
- Client behavior tests (browser composer and native composer/recovery tests):
  a refusal preserves draft text, staged images, files and markers; each
  offered action produces its effect (model change and resend with new
  mutation identity, remove-attachment edit and send, cancel leaving draft);
  stale answers do not act; an image-bearing rejected input can be restored as
  an editable composition on native once C06's restoration is implemented.
  Extend the Playwright session journey to send an image on a scripted
  image-free session, observe the refusal, switch models and complete the turn
  without re-entering the message.

## Protocol and compatibility

No transcript, meta or attachment format changes. Checkpoints use existing
entry ordinals, `transcriptindex.ItemKey` positions, `DivergenceTurn` and
`ForkLabel`; the replacement input field and typed refusal/cause fields are
optional additions that older readers ignore. New capabilities advertise the
generalized checkpoint fork, recovery operation and typed refusal; per the
compatibility policy an older daemon, hub or remote peer does not advertise
them and clients degrade to existing user-turn fork, generic Retry and
provider-rejection behavior. A lost recovery response is reconciled by the
existing mutation identity and receipt rules; a forwarded remote mutation
whose outcome is unknown stays outcome-unknown rather than retrying blindly.

## Open questions for the owner

1. **Model choice for "that turn".** Should a pre-dispatch refusal choose a
   capable model by changing the session model visibly (the proposal, reusing
   `thread/model/set` and the existing model-switch marker), or do you want a
   transient per-turn model override?
2. **Recovery action shape.** Should one-press retry/continue-without-
   attachment be a single retry-safe hub operation that creates the branch and
   dispatches its first turn under one identity (the proposal), or two
   separately reconciled steps (branch creation plus existing client send
   pipeline)?
3. **Tool-round granularity.** Is round-level checkpointing sufficient (two
   sides of a tool round: before the assistant call entry and after the
   aggregated results entry), leaving per-call splits inside a parallel batch
   out of scope?
4. **Source branch during a recovery fork.** The proposal leaves the source
   branch running with its background work untouched and keeps the existing
   live-delegate fence. Do you want recovery to stop or pause the source
   branch's work instead?
5. **Hard delete.** The proposal never deletes source entries: "delete and
   retry" and "delete the attachment and retry" are branch operations that
   retain the source failed turn. Do you want a true destructive delete path
   as well?
6. **Materialized uploads on a branch.** Inline images are already inherited
   with the copied transcript. Should materialized upload files also be copied
   (and their inherited manifest paths made to resolve in the child), or is
   inheriting the source's recorded paths enough, as today's fork does?
7. **Parked attachment restoration.** On a recovery branch, incompatible
   attachments stay on the source branch and appear as a transcript-only parked
   notice. Is that enough, or should a parked attachment be restorable into a
   later capable branch with a dedicated action?
8. **Automatic history-image degradation.** After a provider establishes that
   a target is image-blind, the proposal strips older history images from
   outbound requests (leaving them in the transcript with the existing omitted
   note) and retries a text turn once. Confirm that this automatic behavior is
   preferred over failing the turn so the person can choose a branch action.

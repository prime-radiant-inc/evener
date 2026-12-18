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

1. **Forking admits only a user prompt, addressed by one item key.** `agent/fork.go`
   (`divergenceEntryAt`, used by `ForkSession` and `ForkSessionAtUserTurn`)
   refuses any divergence entry that is not `USER_INPUT`. `thread/fork` reaches
   that check through `cmd/evener-hub/app_threadlifecycle.go`
   (`validateThreadForkParams`, `parseSourceItemKey`). Assistant messages, tool
   rounds and turn failures have no checkpoint a person can return to. The web
   per-message action (`UserMessageItem.tsx`) and native timeline action exist
   only on user messages.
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
   rejection of a user image does not latch image-blindness: only the
   tool-result image path calls `latchNativeImageUnsupported`. The latch is
   in-memory only. Every later turn on such a target can fail the same way.
   Generic failed-turn Retry submits a continuation message
   (`docs/product/attention-navigation.md`), so it neither removes the image nor
   retries the prompt.

The transcript and its bytes already survive. This design adds recovery around
the existing transcript, fork writer, capability facts, mutation admission and
retry-safe creation contracts rather than a new checkpoint or recovery store.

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
  session's own persisted provider-observed latch. An unknown row still
  dispatches and learns from the provider.
- **Restrictions happen at the earliest honest point.** When the target and
  input are both known at admission, a refusal is synchronous and preserves the
  exact composition; turn-mutation refusals are journaled under the existing
  client-mutation identity (section 4) so outboxes treat them as certain
  not-accepted and a delayed duplicate cannot apply. When a model changes after
  an input was accepted, delivery cannot answer an RPC; the input is not
  discarded and no provider call is made. It becomes a typed failed turn with
  the same recovery actions.
- **Make restrictions earn their cost.** A refusal names the target model and
  the exact incompatible attachment, leaves the transcript and draft intact,
  and points at actions that restore the person's work. A persisted latch can
  be invalidated automatically or probed explicitly so a changed provider is
  not a dead end.
- **Keep navigation shallow.** A checkpoint branch is an ordinary fork session
  with `ParentSessionID` lineage. Recovery forks do not write `ForkLabel` to a
  live source and do not hide the source's running work from attention.
- **Client scope.** The surfaces are specified for the web client
  (`cmd/evener-hub/frontend`) and the shipping Swift iPhone client (`ios/`).
  The Expo-based Android development client (`mobile-native/`) receives only
  additive wire fields and keeps its existing user-message fork and Retry.
- **ACP stays on its existing contract.** ACP threads refuse fork already
  (`hubThreadFork`); `thread/start` rejects non-text harness input
  (`checkHarnessInput`). Checkpoint fork and checkpoint recovery stay false or
  hidden for ACP threads.
- **Model-switch artifact suppression is out of scope**, as the issue states.

## 1. Checkpoints

### Intended behavior

A checkpoint is a position in the durable session transcript, not a stored
object: the boundary after the first `k` recorded entries (`transcript.Entry`,
`agent/transcript/record.go`). The transcript already persists every user
message, assistant message, tool call, tool result, attachment metadata, model
switch marker and failure diagnostic with stable entry ordinals; fork already
replays an entry prefix through `writeForkChildWithConfig` in `agent/fork.go`.
No checkpoint files, checkpoint journals or new checkpoint records are added.
The existing client-mutation journal records section 4 refusals as ordinary
journaled rejections.

**Boundaries.** A checkpoint boundary sits between completed model rounds, so
the inherited prefix is valid conversation history:

- before a user input (`USER_INPUT`) or a steering entry (`STEERING`);
- after an assistant entry whose message has no tool calls (a final reply);
- after a `TOOL_RESULTS` entry that answers every tool call in the assistant
  entry that opened the round;
- at the transcript tip (an `aside`-style branch of current state).

Non-round entries and markers (`TURN_COMPLETION`, `TURN_FAILURE`,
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

**`communicate` replies need forward resolution.** User-facing final replies
usually go through `communicate`. `deliverCommunicate` writes
`TurnCommunicate` during tool execution (`agent/session_execution.go`), before
`persistToolResults` writes `TurnToolResults` (`agent/session_tool_round.go`).
The visible reply item's `TranscriptKey` points at `TurnCommunicate`, except
that an echo of assistant text anchors the visible `agentMessage` item on the
`ASSISTANT` entry carrying the `communicate` tool call
(`internal/apptranscript/apptranscript.go`, `internal/transcriptindex/build.go:532-556`).
Cutting at either entry would leave an `ASSISTANT` tool call with no
`TOOL_RESULTS`. A reply checkpoint therefore resolves forward, past the round's
paired `TOOL_RESULTS` and any immediately following `TurnCompletion`, to the
first completed-round boundary after the reply. The resolver stops before the
next input, steering entry, assistant entry or unrelated failure. If the
paired results are absent (the round never completed), the "after" side is
invalid and only the earlier valid boundary is offered.

**Addressing a checkpoint.** Client transcript items are projections, not raw
entries. `internal/transcriptindex/build.go` (`applyResults`) merges a
`TOOL_RESULTS` entry into the `commandExecution` item opened by the awaiting
`ASSISTANT` entry, anchored at `summary.AwaitingOrdinal + 1`; clients never
receive a distinct key for the aggregated results entry. `ThreadForkParams`
also accepts one `SourceItemKey` and no side. One key alone therefore cannot
name both sides of a tool round, and a `TurnCommunicate` item key is not a
valid cut.

Add an optional `checkpointSide` (`before` or `after`) beside `sourceItemKey`
on `ThreadForkParams`. Existing side-less `sourceItemKey` requests keep today's
exact user-message behavior. In checkpoint mode the server resolves the item
key and side against transcript entries; clients never compute entry
arithmetic:

- a tool-round item (the merged call/result item anchored at its awaiting
  `ASSISTANT` entry): `before` resolves to the boundary before that assistant
  entry; `after` resolves forward to the boundary after the paired aggregated
  `TOOL_RESULTS` entry (plus its turn completion when one immediately follows);
- a final assistant reply item (assistant entry with no tool calls, or a
  visible `COMMUNICATE` item): `after` resolves to the completed round
  boundary after the reply, with the forward rule above; other sides that do
  not resolve to a completed boundary are refused;
- a user or steering input item: `before` resolves to the boundary before it;
  the legacy side-less request is the existing user-input cut without running
  a replacement.

The forward rule applies equally to `after` on an `ASSISTANT` item that echoes
a `communicate` reply: the resolver advances past its paired `TurnToolResults`
(and immediate `TurnCompletion`) instead of cutting at the echo anchor.

A side that does not resolve to a completed round returns the typed
invalid-position error and creates no child.

**What a checkpoint carries.** Forking at a boundary inherits, through the
existing fork writer:

- every prefix entry with its authorship, provenance and turn identity,
  including inline user image bytes held in transcript entries, except for the
  child-local upload path rewrite below;
- the model history derived from those entries;
- the prefix's committed `code_workspace` generation (the existing fork copy);
- attachment records as recorded in the copied entries. Inline image bytes
  travel inside the transcript entries themselves and remain servable by their
  content address. Materialized uploads are copied or hard-linked from the
  parent session's scratch uploads into the child's own scratch uploads:
  inherited `schema.AttachedFile` records and inline images persisted by
  `persistInputImages` (`agent/attachment_persist.go:89-134`), whose stored
  message content carries a generated path note (`persistedAttachmentNote`,
  `agent/input_message.go:139-172`). The child scratch directory is allocated
  through `agentsandbox.SessionScratchDirPath` and its base persisted in
  `childMeta.ScratchTempDir` (`agent/schema/snapshot.go:294-301`), which
  `/doc/file` (`cmd/evener-hub/scratch_serve.go:70-86`) and a resumed child
  daemon under a different `TMPDIR` resolve instead of their own temp dir. The
  copied prefix's attachment paths, `schema.AttachedFile` manifest references
  and inline-image path notes in stored message content are rewritten to the
  child paths. The source entries are never modified. This makes the child
  self-contained for hub `/doc/file` reads (`cmd/evener-hub/doc_serve.go`,
  `scratch_serve.go`) and sandboxed `fileToolsCanRead`
  (`agent/attachment_persist.go`), which otherwise allow only the child's own
  scratch. If a referenced upload no longer exists, its metadata is preserved
  and the attachment is reported unavailable in the child rather than silently
  dropped;
- existing child metadata: profile/model/config, launch prompt eligibility,
  lineage, `ParentSessionID` and `DivergenceTurn`. A fork model override records
  the model-switch marker described in section 2.

**Working directory and managed worktrees.** A fork is a conversation branch
that shares the parent's working directory, not a filesystem snapshot. When
the parent occupies a managed `manage_worktree` lane, the child is rooted in
the parent's active working directory (its persisted `WorktreePath`, otherwise
`EnvInfo.WorkingDir`) and is recorded as a non-owning, path-entered occupant:
its own `WorktreePath` names that directory, `WorktreeManaged` is false, and it
retains the parent's restore root as its own leave-worktree target. The child
never inherits or acquires the parent's managed-lane lock, never rewrites the
parent's lane metadata, and cannot release or rename that lane. A
`manage_worktree remove` issued from a non-owning occupant seated in the target
is refused before directory removal even after the parent exits cleanly and
unlocks the lane: the existing lock guard
(`agent/session_tools_worktree_remove.go:159-189`) checks only the lock, so
ownership is an explicit gate. The refusal preserves the parent's shared
directory and lane metadata and points to the owning session, which can remove
through the existing path; a session outside the unlocked lane can also remove
it once the owner releases it. Resuming the child while the directory exists
keeps that working directory; if the lane is removed from outside or by its
owner, the existing missing-worktree resume path returns the child to its
restore root with a notice. If the directory is already missing at fork time,
the child starts at the restore root or launch directory with a notice.

**What a checkpoint does not carry.** A source branch's live state stays with
the source branch: running execution, delegates and their child sessions,
background jobs, armed watches, queued or pending input, client mutation
outbox entries, pending questions, approvals and awaited answers. The recovery
branch starts idle with the inherited prefix as completed history. When a
checkpoint falls inside an execution turn (after a tool result, before the
turn completed or failed), the fork closes the inherited open execution as
interrupted with the existing completion-marker shape rather than letting
restore classify a deliberate branch as a crashed session.

**Restore isolation.** Restored pending questions and awaited answers derive
only from the child's own entries. Today `deriveRestoredAskPending` and
`deriveRestoredAwaitingAnswer` (`agent/session_tools_ask.go`) zero inherited
steering origins but still scan inherited history, so forking after an
`ask_user` round or `send_and_await_answer` can restore the child into
`SessionAwaiting`. Both derivations (and any sibling transcript-derived wait
state) must stop before the divergence boundary and consider only child-owned
entries at or after it. This applies to every fork child, including existing
`aside` forks whose `DivergenceTurn = len(entries)+1`: a newly created aside
has no child-owned entries and starts idle instead of resurrecting the
parent's wait. Sessions with no divergence keep their current full-history
restore.

### Out of scope

- Checkpoints inside a single model round, including per-call checkpoints for
  parallel tool calls and splitting an aggregated `TOOL_RESULTS` entry.
- An explicit checkpoint record, checkpoint-list RPC, retention policy or
  garbage collection. Clients select positions from existing transcript items;
  the server validates boundaries from the transcript.
- Hard deletion of source transcript entries, attachments or branches.
- Filesystem snapshots or new worktrees per branch, and restoring running
  delegates, jobs, watches and pending questions onto a branch.
- A dedicated action for restoring a parked omitted attachment onto a later
  capable branch. The source branch retains the bytes; ordinary fork remains
  available if the person wants that history.

### Verification

Behavior tests drive real session/transcript code with a scripted provider at
the LLM boundary and assert state and structure rather than error copy:

- Enumerate a fixture transcript containing user input, assistant text, an
  assistant tool-call round with parallel calls, its aggregated results, a
  `communicate` final reply, a final assistant reply without tools and
  transcript-only markers. Fork at each reported checkpoint and assert the
  child transcript is the completed-round prefix, `DivergenceTurn` names the
  first child-owned turn, and model history matches the prefix.
- Tool-round item: assert `before` cuts before the assistant call entry and
  `after` cuts after the paired aggregated `TOOL_RESULTS`, even though the
  client item key is only anchored at the assistant entry. Assert `after` is
  refused when results are missing and that no split is possible between
  parallel results.
- `communicate` reply: assert `after` advances past its paired
  `TurnToolResults` and immediate `TurnCompletion`; cutting at the
  `TurnCommunicate` entry itself never happens. Cover both a standalone
  `TurnCommunicate` item and an echoed reply anchored on its `ASSISTANT` entry
  (`internal/transcriptindex/build.go:532-556`).
- Attempt invalid sides and cuts inside a tool round. Assert typed refusals,
  no child created, no source bytes changed.
- Fork after a tool result that sits inside an unfinished execution turn, and
  after a parent `ask_user`/`send_and_await_answer`. Restore the child and
  assert it is idle, its inherited execution is closed, no pending question or
  awaited answer is resurrected, and its next user turn executes once. Include
  an `aside` fork at the same prefix and assert it also starts idle; a normal
  resumed session without divergence keeps its prior restore behavior.
- Fork a prefix carrying an inline image and a materialized file attachment,
  including an inline image persisted with a scratch path note. Assert the
  child's copied transcript carries the image bytes, its content address
  resolves through the child, the upload is copied into the child's scratch,
  `childMeta.ScratchTempDir` records the child scratch base, `/doc/file` and a
  sandboxed `read_file` can read the rewritten child path and manifest note
  under a different `TMPDIR`, and the source path and source entries are
  unchanged. Remove the source upload before forking and assert the child
  preserves the attachment record as unavailable rather than dropping it.
- Managed-worktree parent: fork while the parent is in a managed lane and
  assert the child starts in the parent's active directory, records
  `WorktreeManaged=false`, has its own restore root, does not hold or disturb
  the parent's lock/meta, resumes in that directory while it exists, and
  refuses `manage_worktree remove` from the child even after the parent exits
  and unlocks the lane; assert an outside session can remove the unlocked lane
  and the child then falls back to its restore root with a notice.
- Extend `agent/fork_at_test.go`, `agent/fork_test.go`,
  `agent/fork_turn_sequence_test.go`, `agent/attachment_persist_test.go`,
  `agent/session_tools_ask_covtest_test.go` and
  `agent/session_model_switch_images_test.go`, keeping the existing prefix-copy
  and workspace-copy contracts.

## 2. Fork from any checkpoint

### Intended behavior

Manual branching reuses `thread/fork`. Its position validation is generalized
from "must name a `USER_INPUT` entry" to "must name a valid checkpoint
boundary" as defined above. Existing user-message behavior is unchanged: a
legacy key naming a user entry cuts before it, `deferInput` returns the removed
prompt text for editing, and `editedInput` still appends a replacement input
without running it. In checkpoint mode (`checkpointSide` present), the fork
never appends replacement input or runs anything: a child opened from a final
reply or tool round starts idle on its inherited prefix, ready for the person's
next turn.

`deferInput` on a checkpoint that cuts before an input returns the full input
composition in the response, not text alone:

- text and ordered image/file items are returned as descriptors carrying their
  original order, inline marker numbers, name, media type, size and content
  hash or source attachment reference;
- `originalInput` continues to carry the text for older clients;
- the client fetches the retained bytes from the source session's existing
  image and document reads when it needs to stage or resend them, and never
  relies on parent scratch paths being readable by the child;
- the fork request may set `omitIncompatibleAttachments` alongside
  `deferInput` to ask the server to omit incompatible native media for
  continue-without-attachment (section 3); the server derives the compatible
  subset and records the omission as a child-owned transcript-only notice.

A fork with a model override (`model` / `modelProvider`) writes an explicit
`TurnModelSwitch` entry into the child transcript using the existing
`ModelSwitchInfo` shape (`agent/schema/turn.go`) when the override changes the
provider or model from the parent's. This is done by the fork writer; today
`WithForkModel` changes child header/meta fields without writing a marker. The
marker makes the child's model change visible and keeps model-bound history
projection accurate. No marker is written when the effective model is
unchanged.

A fork may carry an optional `clientMutationId`. With it, the hub records the
fork creation in its keyed creation store (the same state machine as
`thread/start` creation, extended to snapshot a fork response's child identity
and receipt): a repeated request with the same ID and payload hash returns the
same child and receipt, and a different payload conflicts. Per the creation
store's existing prompt hygiene
(`cmd/evener-hub/internal/hubcore/creation_store.go:41-42`), the snapshot stores
no prompt text or image bytes; on a replay the hub re-derives the deferred
composition descriptors from the immutable source transcript using the stored
child ID and checkpoint. The hub persists the child identity before returning
so an uncertain reply can be reconciled without creating a second child.
Without an ID, the request keeps today's non-keyed behavior.

**Capabilities.** A new `forkFromCheckpoint` bit on `FeatureSet` and
`ThreadCapabilities` advertises checkpoint positions, structured deferred input,
server-derived omission, the fork model-switch marker and keyed fork creation.
An older hub, daemon or remote source that does not advertise it keeps today's
user-message-only fork and generic Retry; the remote capability mask
(`docs/product/remote-sessions.md`) continues to combine peer claims with
controller forwarding. ACP threads advertise it false and keep fork refused.

**Branch lineage and attention.** A recovery branch does not write `ForkLabel`
to the source. The existing labeled-fork path (`agent/fork.go`) writes parent
meta directly to disk, which is unsafe for a live parent: the live daemon
holds `s.fork.label` in memory, its autosave rewrites collection-owned meta
fields from memory, and a disk-only label can be erased or diverge from the
daemon. Recovery forks do not use that path. Instead:

- leaving the source live keeps the source visible in top-level navigation and
  in Needs-you/Live with its running delegates, jobs, watches and pending
  approvals still raising attention;
- the recovery child is an ordinary fork sibling linked through
  `ParentSessionID`; its activity reads still exclude the source as a fork
  original, and the source remains openable with its failed turn intact;
- multiple recovery forks from one source are independent siblings and do not
  compete for one `ForkLabel`/`forkChildren` slot or overwrite each other.

The owner chooses between this leave-live behavior and stopping/superseding
the source in question 2 below. If stop/supersede is chosen, the stop happens
through the owning daemon and any label update is written by that daemon (not
by a hub disk write), so the autosave race remains closed; the proposal does
not need that machinery.

**Client surfaces.**

- **Web.** The existing user-message Fork action stays. Assistant final
  replies and merged tool-round items gain checkpoint actions mapped to
  `before`/`after`; the transcript never offers a side the server cannot
  resolve. A failed turn with a typed attachment cause offers the section 3
  actions. A pre-dispatch refusal preserves the current draft and staged
  composition in the composer. For "edit and retry", the child opens with the
  restored composition in its composer:
  - staged images remain ephemeral in general web drafts, as friction C14
    records; this design does not change ordinary draft persistence;
  - a **recovery-restored** draft persists text, markers and source-backed
    attachment descriptors (not bytes) in the draft record. On reload or a
    new mount, the composer fetches those bytes from the source session's
    image/document reads into staged attachments; if a source is gone or an
    attachment is unavailable, it keeps the marker and shows the existing
    missing-attachment notice with replace/remove instead of dropping it.
    This is the recovery path's C06 contract and stays scoped to
    recovery-restored drafts.
  - one-press retry/continue recovery uses a durable pending intent in the
    client's existing mutation outbox, holding the fork identity, the child
    ref once known, the first-turn identity and the composition descriptors;
    reconnect resumes the same intent rather than creating another branch.
- **Swift iPhone (`ios/`).** This is the shipping native client and is
  included, not replaced by `mobile-native/`:
  - `PersonBubble` keeps the existing user-message fork; assistant final
    replies and tool-round rows add checkpoint fork actions, gated on
    `forkFromCheckpoint`. `SessionCommands.fork` and the generated AppWire
    types carry `checkpointSide`, deferred structured input and
    `clientMutationId`; conformance tests cover them.
  - `TurnFailure` in `TranscriptBlockView` receives the typed attachment cause
    from `TurnError` and offers the recovery actions under the same
    latest-turn eligibility rules as `RetryEligibility`.
  - edit-and-retry opens the child with the restored composition in
    `ComposerStore`, which already persists attachment bytes and anchors;
    unavailable attachments follow the C06 placeholder rule. One-press actions
    use the existing `MutationRuntime`/outbox recovery store so a reconnect
    resumes the same fork or turn identity.
  - the existing model chooser and mutation runtime are reused; no new
    transient model override is introduced by this design.
- **Android development client (`mobile-native/`).** Out of scope for new
  actions. Its existing user-message fork and generic Retry keep working; new
  server fields are additive and ignored where unsupported. It can adopt the
  same RPCs later.

### Out of scope

- Rebinding or migrating live jobs, watches, delegates, queued messages or
  pending questions onto the new branch.
- Stopping or retiring the source branch automatically unless the owner picks
  the stop/supersede option in question 2.
- Re-running a tool call when forking before it; the new branch starts with
  the prefix up to that call and the model decides the next step.
- Changing `aside` semantics or the existing fork fences.
- New checkpoint/recovery surfaces in the Android development client.
- Persisting general web staged-image bytes across reloads (friction C14's
  broader open question); only recovery-restored drafts get source-backed
  restoration.

### Verification

- Extend `cmd/evener-hub/app_threadlifecycle_fork_key_test.go`,
  `cmd/evener-hub/app_rpc_fork_test.go`, `cmd/evener-hub/app_aside_test.go`,
  `cmd/evener-hub/app_fork_capabilities_test.go` and
  `cmd/evener-hub/app_fork_recovery_test.go`: user-entry forks keep their exact
  cut, deferred text and replacement-input behavior; final replies and tool
  rounds fork at the expected server-resolved boundary through
  `checkpointSide`; `communicate` replies include their paired tool results;
  invalid sides and incomplete rounds return the typed position error and
  create no child; structured deferred input preserves text, image/file order
  and markers without auto-running; model override writes a `MODEL_SWITCH`
  marker; the same `clientMutationId` returns the same child, receipt and
  re-derived composition descriptors without storing prompt text or image bytes
  in the creation snapshot; a changed payload conflicts; existing fences still
  refuse.
- Capability tests: old hub/daemon responses without `forkFromCheckpoint` hide
  new affordances and keep existing fork behavior; capability parity tests
  include the new bit; remote forwarding and capability masking cover it
  without advertising an unforwardable action; ACP threads advertise it false
  and hide checkpoint recovery.
- Session-activity and attention tests over real hub/session stores: a
  recovery child excludes the source's jobs, watches, delegates and transcript
  from its own activity; the live source keeps ForkLabel empty and remains in
  top-level Live/Needs-you with its pending asks/approvals; multiple children
  remain siblings; the source stays openable with its failed turn.
- Web tests: extend `UserMessageItem.test.tsx`, add final-reply/tool checkpoint
  action coverage, extend `Composer.recovery.test.tsx`, `draft.test.ts`,
  `Composer.attachments.test.tsx` and `TurnFailureEndCap.test.tsx`. Assert
  action availability, requested side, restored draft content including
  source-backed image/file hydration and the missing-attachment notice after
  reload. Keep ordinary C14 behavior unchanged.
- Swift tests: extend `SessionCommandsTests`, `ComposerStoreTests`,
  `RetryEligibility` coverage and transcript view tests; assert checkpoint
  actions, typed-error action gating, restored composer attachments, and
  retry-safe continuation without asserting copy.
- Add a Playwright journey under `cmd/evener-hub/frontend/e2e` that forks from
  a tool round and from a failed image turn in the built UI against a scripted
  provider, asserting requested boundary, created child and restored draft
  composition.

## 3. Recovery after a failed dispatch

### Intended behavior

This section covers a turn that was accepted and then failed because the
target could not process a user attachment, including the motivating incident
and the follow-up-turns-stuck variant.

**Classify the failure from structure.** A provider 4xx recognized by the
existing `isUnsupportedImageRejection` classifier records a typed
attachment-incompatibility cause on the failed turn. Extend the persisted
`TurnFailureCause` (`agent/schema/turn.go`) and wire `DiagnosticCause`
(`appwire/types_turn.go`) with optional fields naming the target provider/model
and each incompatible attachment (marker, name, media type, reason). The
classifier stays the provider-evidence gate; the failure record and live error
event carry the same typed shape, and clients branch on it instead of provider
wording. Failures recorded before this change have no typed cause and no
attachment list; they remain generic failed turns. They are still recoverable
through fork-from-any-checkpoint and generic Retry, but no attachment-specific
actions are inferred from prose and no migration reclassifies them.

**Learn the target's capability from a provider refusal.** Every unsupported
image rejection, whether the image came from a tool result, an opening input,
a queued message or a steering entry, latches the target's
`(provider, model)` image-blindness before any fallback consideration. The
existing in-memory `nativeImageUnsupported` map becomes durable evidence
stored with the session meta when observed, so it survives daemon restart and
idle retirement and is visible to the hub when deriving a recovery branch. A
child inherits the evidence only for the same provider/model target; a model
override starts without another target's evidence. The latch is per-session
evidence, not a global provider cache.

The latch joins the declared `RowRulesOutImages` fact in request shaping and
admission checks. If a rejected request carried older history images and the
in-flight input itself carried none, the session re-projects that same round
with the older images removed (using the existing omitted-attachment
machinery note) and retries the request once inside the turn. The person's new
text completes, the transcript keeps every image, and the session does not
fail every later turn because of an unknown model row. When the in-flight input
itself carries the image, the session does not drop the person's current
content: it fails the turn with the typed cause below.

`model_fallbacks` interaction is explicit: an unsupported-image rejection
settles the primary attempt before the fallback chain, for both tool-result
and user images. The primary latches, the history-image retry rule runs once,
and an in-flight image rejection fails with the typed cause instead of silently
walking fallbacks with the image. Fallbacks continue to apply to their existing
non-image permanent-error cases. Today only `hasToolResultImage(req)` takes
this bypass.

**Latch clearing and invalidation.** The persisted evidence is not permanent:

- a successful image-bearing request on that target clears the latch;
- when the resolved model row positively declares image input, that declared
  fact supersedes the provider-observed latch;
- a change to the resolved provider instance's configuration/endpoint identity
  invalidates evidence gathered from the previous target;
- when a refusal rests only on the provider-observed latch (never on a
  positively declared image-free modality list), the pre-dispatch refusal
  includes an explicit "Send anyway" probe. It is a fresh mutation carrying the
  optional one-shot `probeImageSupport` flag on that admission request; it
  bypasses the latch for that request only and either succeeds (clearing the
  latch) or is rejected by the provider (keeping it). A target whose row
  positively declares image-free modalities never offers this bypass, and the
  flag does not override a declared image-free list.

Switching away from and back to a model keeps its recorded evidence until one
of those events occurs.

**Recovery actions on the failed turn.** The failure end-cap offers the
following on the latest canonical failed turn, using the same pending-outbox
and latest-turn eligibility that `retryEligibility` already enforces and
rechecking synchronously at activation. Generic continuation Retry stays for
other failure causes; an attachment-incompatibility failure leads with the
actions that address the cause:

- **Retry with another model.** Create a branch at the checkpoint before the
  offending input with a model override to a chosen image-capable model,
  returning the original input composition. The child's model is visible in
  the session chrome and a `MODEL_SWITCH` entry records the change from the
  source branch's model. Submit the original input unchanged, attachments
  included, as the child's first turn. The source failed turn remains.
- **Continue without the attachment.** Create a branch at the same checkpoint
  with the server deriving the replacement input: remove incompatible native
  media and their inline marker references, keep the user's text verbatim and
  every compatible attachment in order. The child records a child-owned
  transcript-only parked-attachment notice naming the omitted attachment(s)
  and the source branch; the bytes remain only on the source branch. The
  child's model sees clean text and compatible content. If removing the
  incompatible attachments leaves no non-whitespace text and no compatible
  sendable attachment (an image-only turn), this action is unavailable and the
  server refuses a request that asks for it; "Edit and retry" remains
  available.
- **Edit and retry / delete and retry.** Create a branch at the checkpoint
  before the offending input and return the full original composition (text,
  images, compatible files, order, markers) for the child's composer; no turn
  is appended or auto-run. The source branch retains the failed turn for
  audit. "Delete and retry" is this branch operation; removing just the
  incompatible attachment is Continue without the attachment, and editing text
  or attachment choice is the restored-composer path.

**Where the offending input is.** Recovery branches from the completed-round
boundary immediately before the input whose content caused the failure:

- an opening prompt or a queued message delivered as its own turn: before that
  `USER_INPUT` entry;
- a steering image that fails after earlier tool rounds in the same turn
  already succeeded: before the offending `STEERING` entry. This preserves the
  earlier completed rounds in the branch instead of discarding them by cutting
  at the turn's opening input. The prefix ends at a completed round and the
  inherited open execution is closed as interrupted; the replacement input
  runs as the child's first turn.
- if the offending steering entry was recorded before any model round in the
  turn completed (for example while the opening input's submit hook was still
  running), branching before it would leave an unanswered opening input in the
  prefix. The action then uses the boundary before the turn's opening input
  and derives the replacement from the opening and steering inputs together,
  removing incompatible media while keeping the person's text and compatible
  attachments in order.

**Recovery lifecycle.** There is no new `thread/checkpoint/recover` hub RPC
and no hub-side multi-stage recovery record. A server-side composite would
have to duplicate `CreationStore`'s spawn/reconcile state machine across fork
creation and first-turn dispatch while also carrying remote forwarding and
partial-error translation. Instead the existing retry-safe primitives compose:

1. **Create the child.** The client calls extended `thread/fork` at the chosen
   checkpoint with an optional model override, deferred structured input
   (`deferInput`) and a `clientMutationId`. For continue-without-attachment it
   sets `omitIncompatibleAttachments` for server derivation of the compatible
   input and omission notice. The hub commits
   the child through its keyed creation store; repeated requests with the same
   identity return the same child. The response carries the child ref, the
   receipt and the structured composition descriptors.
2. **Send the first child turn.** For retry/continue modes, the client takes
   the returned child ref and submits exactly one child turn through the
   existing retry-safe `turn/start` with `InputItem`s and a second
   `clientMutationId`. The first turn starts the cold child through the normal
   send path; no separate recovery state is stored on the hub. For edit mode,
   no turn is submitted; the client opens the child composer with the restored
   composition.

The client keeps a durable recovery intent in its existing pending-mutation
store (web outbox; Swift `MutationRuntime`/outbox) containing the source ref,
checkpoint position/side, mode, chosen model, fork mutation identity, child
ref once known, turn mutation identity and composition descriptors. On a lost
reply or reconnect it repeats step 1 with the same fork identity when no child
ref is known, or step 2 with the same turn identity when the child ref is
known. A repeated `turn/start` returns the same turn receipt rather than
starting twice; a repeated fork returns the same child rather than branching
twice. Cancelling the intent before step 2 leaves the already-created idle
child (which follows ordinary session deletion rules); it never deletes or
alters the source. If a retained attachment's bytes cannot be fetched from
the source for a one-press action, the client does not send an incomplete
input: it opens the edit path with available content and an explicit
missing-attachment placeholder.

For remote sources, `thread/fork` forwarding carries the same
`clientMutationId` so the source hub owns idempotency; the controller hub
translates the returned child ref and attachment source refs through the
existing remote ref translation (`cmd/evener-hub/internal/appsource/remote_hub_refs.go`).
A partial or uncertain remote outcome never reports the child as not created
and never causes a blind second fork; retry with the same identity reconciles
it. Capability masking hides the recovery flow when the remote source does not
advertise `forkFromCheckpoint`.

**Older failed turns.** Continue/retry actions stay on the latest canonical
failed turn, matching generic Retry's eligibility. Any older checkpoint remains
reachable through fork-from-any-checkpoint, so a person can still branch from
the state before an earlier failure. Pre-feature failures without a typed
cause keep generic Retry and manual checkpoint fork only.

### Out of scope

- Re-running the same incompatible request against the same target and hoping
  for a different result, or automatic provider retry of the incompatible
  content.
- Model-switch artifact suppression as a branch policy.
- Hard deletion of the failed turn or of its attachment from the source
  branch; both remain recorded there.
- A new dedicated restore action for parked attachments. The source retains
  the bytes and ordinary fork reaches that history.
- New attachment re-encoding or downscaling to fit provider media limits
  (that is the existing image-cap/normalization work, e.g. #8569).
- Dragging the source branch's running delegates, jobs or watches into the
  recovery branch.

### Verification

All provider behavior is scripted at the LLM boundary; no live model is called.

- **Incident journey (unknown-capability row).** Scripted provider rejects the
  first request in `isUnsupportedImageRejection` terms. Assert: the failed turn
  records the typed attachment cause naming the image and target; the latch is
  set and persisted; a subsequent text turn on the same session succeeds
  without sending the historical image, while the transcript still contains
  it. Assert the recovery action creates one child through extended
  `thread/fork`, whose prefix ends at the pre-turn checkpoint, and its first
  turn through `turn/start` carries the original text and no incompatible
  image; its transcript records the parked notice and its scripted provider
  receives a clean request. Assert the source transcript still has the failed
  turn, its image bytes and any materialized upload.
- **Retry with another model.** Recover with a model override selecting a
  scripted image-capable model; assert the child's meta/header model is the
  chosen one, the provider receives the original text and image, a
  `MODEL_SWITCH` marker is recorded in the child transcript, and the source is
  unchanged.
- **Historical-image rejection on a text turn.** Scripted provider rejects a
  text turn whose history carries an older image. Assert the session latches,
  re-projects the same round without that image, retries once, completes the
  turn, and makes no second rejection; the transcript keeps the image. Assert
  no retry occurs for a rejection that carries only the in-flight input's
  image, and assert a configured fallback model is not called for either
  image rejection.
- **Latch lifecycle.** Assert the latch survives daemon restart/idle
  retirement and is copied only to a fork with the same target; assert it is
  cleared by a successful image-bearing probe, a declared image-capable row,
  and a target configuration change; assert declared image-free targets offer
  no probe bypass.
- **Mid-turn steering failure.** On an unknown-capability target, complete a
  tool round, then steer an image that the provider rejects. Assert the typed
  cause names the steering input; recovery branches before the offending
  `STEERING` entry, keeps the earlier tool round in the child prefix, closes
  the inherited execution as interrupted, and Continue without attachment sends
  its replacement as the child's first turn.
- **Image-only turn.** Recover an image-only failed input with no text and no
  compatible attachment; assert Continue without attachment is unavailable and
  a direct request is refused, while Edit and retry restores the composition
  and the child is created without an empty first turn.
- **Two-step idempotency and uncertain outcomes.** Repeat the same recovery
  intent across a lost fork reply, a lost first-turn reply and a reload;
  assert one child session, one first turn and stable receipts. Simulate a
  failure after fork creation but before first-turn dispatch; assert retry
  starts one turn and never creates a second branch. Assert a changed fork
  payload under an existing identity conflicts. Cover remote forwarding of the
  identity, returned child-ref translation and uncertain outcomes without a
  duplicate child.
- **Legacy failures.** An existing failed turn without a typed cause offers
  generic Retry and manual checkpoint fork only; no attachment list is
  inferred from prose.
- **Eligibility and clients.** Extend `TurnFailureEndCap.test.tsx` and Swift
  retry eligibility tests so the typed cause offers the three attachment
  actions on the latest canonical turn, offers none on a stale or running
  turn, and never submits from a stale press. Cover restored drafts including
  image/file hydration and missing-attachment placeholders in web composer
  tests and Swift `ComposerStoreTests`/mutation recovery tests.

## 4. Pre-dispatch attachment capability validation and refusal

### Intended behavior

Native media is validated against the target model at the earliest point where
the target is known and at every input-bearing admission. File items remain
materialized manifests read later through tools; they are not refused on model
input-modality grounds. The same media-to-capability mapping is used for any
future natively sent media type.

**Native session launch (`thread/start`).** Input attached to a native session
launch is validated against the resolved launch model after the launch plan
resolves that model and before creation or spawn. If the resolved row
positively declares an input modality list excluding a native media item,
`thread/start` refuses with the typed refusal below, creates no session and
records no creation. This creation-time refusal is non-journaled: `CreationStore`
rolls back pre-spawn refusals as `notAccepted`. Unknown capability still
launches and learns from the provider. The ACP harness gate continues to reject
non-text input before launch (`checkHarnessInput`); its broader launch
validation is not expanded here. A forwarded remote launch is validated by the
owning hub with the same rule.

**Turn admissions.** `turn/start`, `turn/queue`, `turn/steer`,
`turn/drainAsSteer` and `turn/promoteQueuedAsSteer` validate native media
against the model that will actually process the input inside their atomic
mutation acceptance, before accepting it and before reserving a turn, queue
entry or live execution. An incompatible input is refused through
`rejectClientMutation` (below), which journals the rejection and leaves no turn
or queue entry and no transcript entry. Validation uses the resolved target's
declared input modalities (`InputModalities`, exposed by model catalog/live
facts and instance overrides) and the session's persisted provider-observed
latch:

- when the target positively declares an input modality list that excludes the
  attachment's modality (today images, through the same rule as
  `RowRulesOutImages`), refuse the input;
- when the target is image-blind from its own recorded provider rejection,
  refuse image inputs on that target unless the person explicitly chooses the
  latch-only probe, carried as the optional `probeImageSupport` flag on that
  admission request;
- when capability facts are absent or do not state support either way, allow
  dispatch and rely on the provider-rejection latch and recovery actions.
  Missing metadata never becomes a refusal.

**Target model resolution.** One shared resolver names the model the input will
first run on; admission must not check only `s.profile`:

- while a turn is in flight, `Session.SetModel` queues a switch in
  `pendingModels` and announces the next model immediately, applying it only at
  the input/turn boundary (`queueModelSwitch`, `applyPendingModelSwitch`);
- a `turn/start` or `turn/queue` input runs after that boundary, so it targets
  the announced pending model when a switch is queued ahead of it, otherwise
  the active profile;
- a `turn/steer` delivered into an active turn targets that turn's active
  model (a pending switch waits for the boundary); a steer admitted when no
  turn is active starts its own carrier input and uses the next-input target;
- `turn/drainAsSteer` and `turn/promoteQueuedAsSteer` apply the steer target
  rule to every input they move into steering.

**Refusal shape and transport.** A refusal is a typed AppWire error whose data
is a struct embedding standard `ErrorData` (a new `ErrorInfo`,
`MutationOutcomeNotAccepted`, `RetryDispositionNone`) plus the target
provider/model, each incompatible attachment (marker, name, media type, reason)
and available actions (`changeModel`, `removeAttachment`, `cancel`, plus
`tryAnyway` only for a latch-only refusal). It is not a provider error and not
a recorded failed turn.

Turn-mutation refusals are journaled. Validation runs in the atomic admission's
`prepare` step (`agent/session_client_mutation.go:446-467`) and refuses by
calling `rejectClientMutation(record, refusal)`
(`agent/session_client_mutation_queue.go:584-641`) rather than returning a
transient `RequireIdle` error. That helper marks the mutation rejected, stamps
`Cause: appwire.JournaledRejectionCause`, and clears the accepted payload as it
records the rejection. Extend `clientMutationRejection`
(`agent/session_client_mutation.go:122-126`) with an optional structured detail
payload retaining the attachment/model/action fields alongside `ErrorData`
(today `rejectClientMutation` keeps only the standard fields extracted by
`ErrorDataOf`), persist it through the rejection JSON codec
(`agent/session_client_mutation_persist.go:241-291`), and have
`clientMutationRejectionError` (`agent/session_client_mutation_queue.go:611-641`)
render it alongside `ErrorData` for both the in-band response and every journal
replay. The rejected record creates no turn ID, queue entry, live execution
reservation, transcript entry or provider call, but it durably fences that
`clientMutationId`.

Both shipping outboxes treat a `notAccepted` error lacking
`cause == "journaledRejection"` as delivery-uncertain
(`appwire-client/typescript/state/mutation/dispatcher.ts:643-658`;
`ios/Packages/EvenerKit/Sources/EvenerCore/Mutation/MutationDispatcher.swift:151-162`).
With the journaled stamp they classify this refusal as certainly not accepted,
preserve its structured attachment/model/action fields and the exact draft, and
do not enter the delivery-uncertain recovery flow. Resubmitting after
`thread/model/set` uses a fresh mutation identity; a delayed duplicate of the
rejected identity replays the stored refusal and cannot apply after the model
switch.

The existing `RequireIdle` transient busy returns
(`agent/session_client_mutation.go:455-464, 774-778`; pinned non-journaled by
`TestAcceptClientMutationStart_RequireIdleRefusalsAreNotJournaled`) stay
unchanged for automated callers; capability refusal never uses that path.
`thread/start` stays pre-creation and non-journaled because `CreationStore`
rolls back pre-spawn refusals as `notAccepted`.

The client keeps the exact draft and outbox composition, including text,
images, file attachments, order and inline markers; the session transcript,
active turn state and last good checkpoint are unchanged. The pre-dispatch
choices are choose a capable model through the existing model chooser /
`thread/model/set` (a visible session model change recorded by the existing
model-switch marker) and resubmit with a fresh mutation identity, remove the
incompatible attachment in the composer, or cancel with the composition still
in the draft. A latch-only refusal also offers the explicit probe described in
section 3. On the client, a positively known image-free model row can show an
advisory hint as soon as an image is staged, using existing catalog facts;
server admission remains authoritative because catalog rows can lag, a remote
host owns its model facts, and a latch may add evidence the catalog does not
carry.

**After acceptance: model divergence at delivery.** A queued, steered, drained
or promoted input accepted while its target was capable can later reach a
different model. The async contracts are fixed:

- `turn/steer` returns an applied receipt at acceptance; delivery happens
  asynchronously inside the session's steering drain, and there is no open RPC
  to answer at delivery;
- queue claims pop directly into pending/active execution and `QueueState` has
  no blocked/incompatible status or notification; web queued-entry editing
  also drops images (friction C14), so "remove the attachment" on a queued item
  has no existing path;
- `turn/drainAsSteer` and `turn/promoteQueuedAsSteer` move queued input into
  steering under the same asynchronous delivery contract.

This design does not add a delivery-time RPC refusal, a blocked queue status
or a new queued-image editor. Instead, when accepted input is actually claimed
or consumed, the session re-evaluates it against the resolved target that will
run it. If it is incompatible, the session records the input and fails that
turn with the typed attachment-incompatibility cause before any provider
dispatch, consuming the queue or steering entry into the recorded turn instead
of discarding it. No provider call is made. The input's acceptance receipt
remains Applied (it was accepted); the failed turn and typed cause appear in
the transcript and events, and the section 3 recovery actions create a branch
from the checkpoint before that input (before the queued input's `USER_INPUT`,
or before the offending `STEERING` entry). Work is never lost and no provider
turn burns, without new queue state or queue-editing UI.

### Out of scope

- A transient per-turn model override distinct from the session model. The
  proposal uses the existing visible session model change before dispatch and a
  branch model override for post-dispatch retry; question 1 below keeps the
  choice with the owner.
- Guaranteeing provider behavior from partial catalog facts; unknown rows still
  dispatch and learn from the provider.
- A blocked or incompatible queue-entry state, delivery-time steer refusal
  RPCs, or queued-entry image editing.
- Provider fallback selection policy. Validation targets the model the request
  will use; a configured fallback does not silently replace a refused model,
  and secures no image-rejection bypass.
- Broader ACP launch validation beyond the existing non-text input gate.

### Verification

- Agent/session and server behavior tests (extending
  `server/appwire_turns_images_test.go`, `agent/session_client_mutation*_test.go`
  and `agent/session_model_switch_images_test.go`): a declared image-free target
  refuses `turn/start`, `turn/queue`, `turn/steer`, `turn/drainAsSteer` and
  `turn/promoteQueuedAsSteer` carrying an image with a journaled rejection:
  assert no transcript entry, turn ID, queue entry or live execution exists, no
  provider call is made, the rejected record carries the journaled-rejection
  cause, and the refusal retains intact extended data, not-accepted outcome,
  retry disposition and attachment/model facts. Replaying the same identity
  returns the same structured refusal; a delayed duplicate remains fenced after
  `thread/model/set` makes the target capable, while a fresh identity succeeds.
  A declared image-capable target and an unknown-capability target both accept
  the image and reach the scripted provider. A prose-only or file-only input on
  an image-free target is accepted. A mixed input names every incompatible
  attachment and keeps compatible text and files.
- Target-resolution and mid-turn switch tests: announce an image-blind next
  model with `thread/model/set` while a turn runs, then queue an image; assert
  admission validates against the announced next model, not the outgoing
  profile. Assert a steer accepted into the active capable turn uses that
  turn's model, while a steer carrier after the boundary uses the next model.
- Post-acceptance divergence: queue or steer an image while capable, switch to
  an image-free model before delivery, and assert delivery makes no provider
  call, records one failed turn with the typed cause and exact input, consumes
  the queue/steer entry once, and offers recovery from the pre-input
  checkpoint. Assert no blocked queue state or queued-edit dependency is
  introduced, and that the sender observes the accepted receipt plus the
  recorded failure.
- Latch: after a scripted unsupported-image rejection on an unknown row, a new
  image input on that same provider/model is refused before dispatch; a
  different provider/model without the latch still dispatches; a request
  carrying `probeImageSupport` bypasses, succeeds and clears it, while a
  declared image-free target offers no probe and refuses the flag.
- Native session launch: `thread/start` with an initial image against a
  positively declared text-only model refuses before creation, non-journaled,
  with the typed refusal and preserves the launch draft; an unknown row launches
  and learns from the provider; a text/file launch still succeeds; ACP harness
  non-text refusal is unchanged. Forwarding preserves the typed refusal from
  the owning hub.
- Hub forwarding and compatibility: typed refusal reaches the caller through
  the hub for local and remote sessions with journaled cause and structured
  fields intact; older daemon/hub/remote without the new fields leaves today's
  dispatch-and-provider-refusal path intact. Assert structured error fields and
  resulting state, not message strings.
- Client behavior tests (web composer and Swift composer/mutation recovery
  tests): a refusal preserves draft text, staged images, files, markers and
  structured fields across replay; both outboxes classify the journaled refusal
  as certainly not accepted rather than delivery-uncertain; each offered action
  produces its effect (model change and resend with a fresh mutation identity,
  remove-attachment edit and send, cancel leaving draft, latch-only probe with
  a fresh identity); stale answers do not act; restored image-bearing
  compositions are editable and survive reload as described.
- Update the existing image-capability tests that currently assert a newly
  submitted image reaches a positively image-free target for provider refusal
  (`TestImageBlindTargetKeepsNewUserImage`,
  `TestImageBlindTargetKeepsSteeringImageAdmittedAfterTurnStart`,
  `TestImageBlindTargetKeepsOpeningPromptAndSteeringImages` and siblings):
  declared image-free targets now refuse at admission, while an
  unknown-capability target still dispatches the image and recovers through the
  persisted latch. Keep the provider-refusal path pinned for unknown rows.

## Protocol and compatibility

No breaking transcript, meta or attachment format change is required.
Additions are optional wire/schema fields: `ThreadForkParams` `checkpointSide`,
`clientMutationId`, structured deferred input and
`omitIncompatibleAttachments`; `ThreadForkResponse` structured composition and
receipt fields; optional one-shot `probeImageSupport` on `TurnStartParams`,
`TurnQueueParams`, `TurnSteerParams`, `TurnDrainAsSteerParams` and
`TurnPromoteQueuedAsSteerParams`; extended
`TurnFailureCause`/`DiagnosticCause` attachment fields; the typed refusal
`ErrorInfo`/data shape and its retained structured detail in
`clientMutationRejection` (optional in the client-mutation journal); and
optional persisted session-meta capability evidence. Fork still uses existing
entry ordinals, `transcriptindex` positions, `DivergenceTurn` and
`ParentSessionID` lineage. Materialized upload copies are child-local files,
not a format change. A model override on fork uses the existing
`TurnModelSwitch` entry shape.

`thread/start` creation and extended `thread/fork` creation share the hub's
keyed creation store; no new recovery RPC or recovery record is added. New
capabilities are `forkFromCheckpoint` on `FeatureSet` and
`ThreadCapabilities`; ACP reports false. Older daemons, hubs, remote peers and
clients ignore the additions: they keep existing user-turn fork, generic Retry
and provider-rejection behavior. Per the compatibility policy the capability
mask combines remote peer claims with controller forwarding and never
advertises an unforwardable checkpoint or recovery action. A keyed fork or
turn whose outcome is unknown stays uncertain and is retried under the same
identity; a forwarded remote mutation whose outcome is unknown is never
reported as not created. The current authoring clients (web and Swift iPhone)
regenerate their shared/generated wire types; the Android development client
keeps working without the new surfaces.

## Settled choices

- **Recovery orchestration:** extended `thread/fork` with keyed creation
  followed by the existing retry-safe `turn/start` with `InputItem`s; no
  `thread/checkpoint/recover` RPC. Client-side durable intent reconciles the
  two steps and guarantees one child and one first turn on reconnect.
- **Tool-round granularity:** round-level only, two sides per tool round;
  per-call splits inside a parallel batch are structurally invalid and out of
  scope.
- **Materialized uploads on a branch:** copy or hard-link referenced uploads
  into the child's scratch and rewrite copied paths/manifests so branches are
  self-contained; preserve unavailable records instead of silently dropping.
- **Parked attachment restoration:** no dedicated restore action now (YAGNI);
  the source retains the bytes and ordinary fork reaches the history.
- **Automatic history-image degradation:** after a provider proves a target
  image-blind, re-project older history images and retry the round once; never
  drop the current input.
- **Client scope:** web and Swift iPhone (`ios/`); Android development client
  (`mobile-native/`) is out of scope for new surfaces and keeps existing
  behavior.
- **Mid-turn steered-image failure checkpoint:** branch before the offending
  `STEERING` entry, preserving earlier completed tool rounds in the same turn.
- **Latch persistence and clearing:** persist provider-observed evidence in
  session meta, inherit only for the same target, invalidate on declared
  capability/configuration change or successful probe, and offer a latch-only
  probe carried by the optional `probeImageSupport` flag to avoid a dead end.
- **Session launch validation:** native `thread/start` validates initial native
  media against the resolved launch model before creation; ACP keeps its
  existing non-text gate and no checkpoint recovery.

## Open questions for the owner

1. **Pre-dispatch model choice.** Should a pre-dispatch refusal choose a
   capable model by changing the session model visibly (the proposal, reusing
   `thread/model/set` and the existing model-switch marker), or do you want a
   transient per-turn model override that leaves the session model unchanged?
   Recommendation: the visible session switch; it reuses shipped machinery and
   makes the change (and switching back) explicit.
2. **Source branch during a recovery fork.** The proposal leaves the source
   branch live without setting `ForkLabel`: it stays visible in Live/Needs-you
   with its delegates, jobs, watches and approvals still raising attention, and
   both branches share the working directory. The alternative is to stop or
   supersede the source (stop its active turn and background work through its
   owning daemon and let the daemon save the label) before nesting it under the
   continuation. Recommendation: leave it live; stopping could destroy healthy
   background work, and the live source must not lose its attention.
3. **Hard delete.** The proposal never deletes source entries: "delete and
   retry" and "delete the attachment and retry" are branch operations that
   retain the source failed turn. Do you want a true destructive delete path as
   well? Recommendation: no; retaining the source is the safe default and the
   failed turn and attachment remain inspectable.

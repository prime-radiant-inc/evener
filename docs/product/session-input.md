# Session input

Ordinary user text and its optional voice presentation evidence are one durable
input. The daemon's existing mutation journal owns acceptance, replay and
recovery. Text remains byte-identical; evidence is never concatenated into it.
After a daemon died, recovery runs an accepted message again unless the
transcript already holds its final answer: that message is settled and its
[turn finished](lifecycles.md#turn) instead of answered a second time. Input
accepted after the answer keeps its own turn.

An answer that says a mutation is applied, a replayed one included, follows a
journal write that survives a power cut: the new contents are synced, renamed
into place, and the directory that holds the name is synced too, as is the
state directory that holds a newly created `mutations/`. A filesystem that
cannot sync directories is accepted as it is. When a sync fails after the
rename, the change has taken effect but may still be lost, so the sender of
input learns that the outcome is unknown and keeps its copy. The daemon keeps
the input too and runs it, and a retry of the same mutation is answered
only after a sync succeeds. A daemon's own transition, such as a claim, and a
Stop that has already ended its turn carry on.

The iPhone conversation composer keeps selected slash references in the draft
text beside the exact UTF-16 locations and kinds selected by the user. An
identically spelled occurrence typed as prose carries no selection. The
outgoing text item keeps those locations after attachment marker translation,
and the separate skill or command item determines activation. Deleting a pill
clears that occurrence and keeps any other explicitly selected occurrences.

## File attachments

A `{type:"file"}` input item carries bytes the client selected and a name; the
daemon stages those bytes in the session's scratch directory under
`$EVENER_SCRATCH_DIR/uploads/`. The mutation journal keeps the file's canonical
content hash, media type and size rather than the bytes, so a replay is
recognised by the content the user sent and a reconnect can settle the mutation
without retransmitting it. The committed turn projects the attachments as
`ThreadItem.Files`; the model sees a bounded system-notification manifest that
names each file and its scratch path beside the user text. The staged path
belongs to that session's scratch, so a transcript row a fork inherited from an
ancestor names the ancestor's scratch: the descendant's session-scoped document
read cannot serve it, and the row shows the file as a non-opening marker rather
than a control that would open an unreadable document.

Hub ingress enforces the shared attachment caps before anything is forwarded or
spawned: at most 8 attachment items, 8 MiB per image, 20 MiB per file and
cumulatively across files, and 64 MiB across all attachments. File input is a
capability, so a target must advertise it: the hub advertises
`FeatureSet.FileInput` and `ThreadCapabilities.FileInput`, the Evener harness
descriptor sets `FileInput`, and a remote host's capability is masked unless the
peer hub's handshake and the remote daemon's own projection both claim it. A
file-bearing `thread/start` aimed at a non-Evener harness or an attached remote
hub without file input is refused before any session exists. A forwarded turn
re-verifies the target daemon's capability on the same connection that carries
the mutation, so an older auto-resumed daemon refuses the file item instead of
silently dropping it.

`evener/mutation/status` settles a reconnecting client's journaled mutations by
id, and a cold history read answers a retired session from its saved
transcript. The live daemon or owning remote hub answers from its journal; a
retired local session answers from its persisted journal (for status, its
`mutations/<sessionID>.json`) without launching a daemon. When either query
names a replacement `threadId` beside a ref, that thread's journal is the one
read and the ref only decides whether this hub's own saved index answers: Clear
keeps the client's workspace ref while the replacement session gets a new ID,
so the ref's own thread ID is the session the replacement superseded. A query
with no `threadId` reads the journal the ref names. Unknown status ids are
omitted, so a client resends only what the target does not already know.

## Queue, steering and Stop holds

Native sessions and ACP roots share one durable input journal for `turn/start`,
`turn/queue`, `turn/steer`, `turn/drainAsSteer`, `turn/promoteQueuedAsSteer` and
`turn/cancelQueued`. The queue head opens the next turn; pending steering rides in
that same prompt after the queued text, and when no queue head exists the
steering batch becomes its own carrier turn. Multiple steering rows stay
separate transcript turns but reach the model as one prompt. ACP steering
arrives at the turn boundary instead of interrupting the current step, so both
clients describe the timing as sending when the turn ends.

Messages run in the order the daemon accepted them, whether they arrived as
`turn/start` or `turn/queue`. Each acceptance reserves the next turn number, so
the order also holds after a restart. A start accepted while another turn runs,
ends or is being recovered waits for that turn, runs after the messages queued
before it and ahead of those queued after it, and no goal continuation or
notification turn goes in between. A Stop's hold is the one exception: the start
that releases it runs first, and the parked messages follow in their own order.

A Stop parks the durable queue and pending steering with `QueueHeld` and
`SteeringHeld`. A fresh start, queue, steer, drain or promote clears both holds;
removing one queued entry does not. Holds survive worker exit, Stop timeout and
harness failure. An admitted Stop keeps durable ownership until it completes even
if the requesting client disconnects, so a retry reports the recorded receipt as
replayed. A harness failure retires the generation without setting a
hold, so after a successful resume unparked input runs again; the uncertain
prompt of a failed turn is never replayed automatically. ACP task reminders and
human-note edits use the same steering rail, with daemon-sourced task steering
rows carrying their `steeringKind` and user-sourced note steering carrying
`source: user`.

Every client shows the same waiting inputs, whether it was open when they
changed or opens later. The daemon keeps the accepted inputs no turn has
recorded, a steer a Stop parked among them, in the thread's
`pendingMutations`. A read returns that set, and
`thread/pending-mutations/changed` gives subscribers the whole new set each
time it moves, with the same content a read carries. An input a turn took
leaves the set only after `history/updated` has shown it in the transcript, so
it is never missing from both. An ordinary send or steer costs two such frames:
one when the daemon accepts it and one when a turn takes it. An accepted steer
with no turn to join, a parked one included, reads on every client as delivering
with the next turn, not as still being sent.

## Inline images

An accepted inline image rides the turn as an image content part, and its bytes
are also materialized under `$EVENER_SCRATCH_DIR/uploads/` so the session's file
tools can read them again later. The stored name is the client's original name,
sanitized, except that its extension follows the media type the bytes were
actually encoded as: the browser composer downsizes and re-encodes an oversized
image, so a `.png` whose bytes arrive as `image/jpeg` is stored at `<stem>.jpg`.
A generic file attachment is never re-encoded and keeps its original extension.

## Voice presentation evidence

`appwire.InputItem.VoicePresentation` is supported only on one nonblank ordinary
text item submitted through `turn/start` or `turn/steer`. The trusted local-owner
daemon boundary accepts only human-authored evidence for its exact instance.
Manager-authored evidence and evidence on other input methods are rejected,
not silently discarded. Public hub ingress and the journal-backed voice producer
have separate trust checks owned by [voice conversations](voice.md).

The daemon advertises `voicePresentationContextV1` in both initialize features
and thread capabilities. A producer must require the original daemon capability
before sending evidence, since older decoders can ignore unknown fields.

[`VoicePresentationContext`](../../appwire/voice_presentation.go) records the
source, originating request and frontier, binding and generation identities,
generated wording, ordered audio items, cumulative generated/queued/played
samples, explicit output/device completion reports, and interruption. False
completion flags mean completion is not established. Rendering is not attention,
and sample positions cannot establish which words were heard.

Version 1 requires 24 kHz samples, valid UTF-8, at most 64 KiB serialized evidence,
a 16 KiB transcript, 32 ordered items, and 512 bytes per identity. Item identities
are unique and counters satisfy `0 <= played <= queued <= generated`. Producers
may truncate the transcript with `transcriptTruncated=true`, but never silently
remove items. Shared validation rejects invalid evidence atomically with its text.

```mermaid
flowchart LR
    Intent[Text and frozen presentation] --> Journal[Existing mutation journal]
    Journal --> Turn[Original user or steering transcript turn]
    Turn --> Request[User-role text plus separate quoted JSON data]
    Turn --> Fold[Final compaction marker, original input association]
    Fold --> Request
```

Normalization clones evidence before hashing the full mutation. Reusing a
mutation ID with changed evidence conflicts. Accepted-start restoration, steering
restoration and failed-start recovery retain the same payload. Start and steer
records do not enter the exposed input queue, so existing queue promotion and
drain operations keep their ordinary behavior.

## Redelivery

The journal owns accepted input, so delivery cannot depend on the process-local
wake that normally runs it. `SubmitPendingUserInput` is the fast path; the serve
loop's queued-input probe is the backstop, taken beside its durable-start probe
before it blocks on the wake channel. An accepted message or steer whose wake
never arrived therefore runs on the next loop iteration instead of waiting for
the next attach, which is a restart away. The probe asks the same questions the
wake's claim asks — a claimable queue head, or user steering that is neither
parked nor held and has a carrier turn to claim — so a Stop's parking still
holds, and an idle iteration that finds nothing runs no turn.

A claim that cannot be saved, for example on a full disk, leaves the start or
queued message accepted and announces no turn. The session then wakes the loop
again by itself: one timer, with a pause that doubles from a quarter of a second
to five seconds, tries the claim until it is saved. The pause holds nothing, so a
Stop or a cancel acts at once, and any other wake may claim the input earlier.
Trying ends when the input ran, was cancelled or was parked by a Stop, and when
the session closes. A claim that reached storage is never made again, even when
its write reported an error. Pending input keeps the daemon from retiring
throughout. Steering whose carrier turn could not be claimed is not retried on a
timer.

`schema.Turn` retains the typed payload and daemon-stamped
`voice_presentation_input_id` (`client:<clientMutationId>`). Provider projection
appends a separate JSON-escaped data content part on a message copy. It changes
neither stored text, role, actor nor authorship. Generated wording has no
instructional authority and supplies neither approval nor an action receipt.
Ambiguous or interrupted references require named clarification before acting.

Compaction carries only the latest consumed presentation association onto its
existing final marker when the owning input has folded away. If the association
survives in the retained tail, no marker copy is added. Publication selects from
the committed history including concurrent appends, and writes the association
in the same fold transaction. Repeated folds and restart retain the original
causal input ID. The marker's evidence is historical, not replayed input or a
correction of later user text. Earlier evidence remains in the full transcript.

## Verification boundary

`TestVoicePresentation*` exercises normalization bounds, actual start and steer
model requests, admission and capability reads, replay and restart, failed-start
reconstruction, actual repeated folds and restored model projection, and a typed
or voice correction appended during summarization. Scripted providers verify
custody and request shape, not model decisions about spoken references. Those
require the opt-in live voice journeys.

`TestProcessNextServeInputClaimsDurablePendingInputAfterLostWake` covers the
redelivery backstop with the wake channel already closed, so it fails if the
loop stops asking and would otherwise pass only by receiving a kick.

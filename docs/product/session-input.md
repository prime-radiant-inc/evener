# Session input

Ordinary user text and its optional voice presentation evidence are one durable
input. The daemon's existing mutation journal owns acceptance, replay and
recovery. Text remains byte-identical; evidence is never concatenated into it.
After a daemon died, recovery runs an accepted message again unless the
transcript already holds its final answer: that message is settled and its
[turn finished](lifecycles.md#turn) instead of answered a second time. Input
accepted after the answer keeps its own turn. A disk that refuses to save the
settlement of a turn that ended does not reopen it either.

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

A stored file and the folders made for it are on the disk before the message
that names it is recorded. A power cut cannot keep the message and lose the
file, unless the system empties its temporary folder at boot.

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
so the ref's own thread ID is the session the replacement superseded. A status
query for that ID reads the superseded session's journal, which holds the
receipts of the messages it accepted, while a history read of it follows the
ref to the replacement. A query with no `threadId` reads the journal the ref
names. Unknown status ids are omitted, so a client resends only what the target
does not already know.

The journal keeps every record that live work still names (a pending
execution, a queue entry, pending steering, the Stop fence). It also keeps the
newest 1,000 settled records and every record settled within the last 30 days,
so a client that was away for weeks can retry an unconfirmed send without
running it twice. A record is dropped only when it is past both limits, and a
retry of a dropped id runs as a new mutation. A settled record keeps its
answer, payload hash and `settled_at` time but not the request payload or
prepared command output; 10,000 settled `turn/start` records take about 8 MB.
The answer to `turn/cancelQueued` is the exception to that size: it carries the
full text of the removed message, so a client that lost the first reply can
still recover the user's words from a retry. Its record is as large as that
message. A settled record with no `settled_at` counts as settled when the
daemon next writes the journal. Mutation ids are 1 to 128 bytes everywhere the
daemon journals them.

The journal decodes strictly. An Evener version that does not know a field in
it, such as `settled_at`, refuses to open that session and leaves the file
unchanged; a version that knows the field opens it normally. A hub that does
not know the field also cannot read that journal from disk once the session has
exited, so `evener/mutation/status` returns an error instead of receipts. The
client's unconfirmed sends stay unresolved until the hub restarts on a version
that knows the field.

## Queue, steering and Stop holds

Native sessions and ACP roots share one durable input journal for `turn/start`,
`turn/queue`, `turn/steer`, `turn/drainAsSteer`, `turn/promoteQueuedAsSteer` and
`turn/cancelQueued`. A steer goes to the turn that runs. Steering no turn took,
such as a queue drained after the turn's last model call, runs in a turn of its
own when it was accepted before everything else that waits; otherwise it rides
in the prompt of the message accepted before it, after that message's text.
Either way that turn takes all the steering there is. Multiple steering rows stay
separate transcript turns but reach the model as one prompt. ACP steering
arrives at the turn boundary instead of interrupting the current step, so both
clients describe the timing as sending when the turn ends.

What people send runs in the order the daemon accepted it, whether it arrived as
`turn/start`, `turn/queue` or steering. Each acceptance reserves the next turn
number, so the order also holds after a restart. A start that meets another
turn, because a second client, a timer or a job notice began one at that moment,
is accepted all the same. It waits for the turn that runs, ends or is being
recovered, runs after the messages queued before it and ahead of those queued
after it, and no goal continuation or notification turn goes in between. A
Stop's hold is the one
exception: the start that releases it runs first, and the parked messages, steers
and starts follow in their own order. Another session's message, a human-note edit
and the daemon's own steering have no place in this order: they ride in
whichever turn runs next and get their own only when nothing else waits. The
same goes for steering when the journal, written by an older version, does not
say whether it or the waiting message came first.

A start is refused as not accepted only when a later turn cannot give what it
asked for. One that needs a session at rest (`requireIdle`, which scheduled runs
send) is told that the session is busy, and its sender decides when to ask
again. A question takes one reply: of two clients that answer it, the first
answers, and the reply of the other goes back to its composer instead of running
as a second message. A reply is a start whose text a question form composed (its
first line is `[answers]`) or that names the revision of the open questions. It
is refused while the start of another reply to the same question waits, and once
that reply has run until the session asks again; the second kind also when the
open questions are no longer the ones it names. A reply that the model never got
to, because its turn failed or was stopped, does not count: the same answer can
be given again. A turn that goes on by itself, after a crash or once a full disk
has room, still holds its reply. Any other text is an ordinary message and runs
next. It is no answer, whether it was sent before the question or after it: a
reply that meets it, waiting or running, is accepted and runs behind it,
although the clients stop showing the question once the message runs. The words
of a refused reply wait with the refused messages. The composer takes them
without the `[answers]` line, so sent from there they are an ordinary message;
[while its question is open on Android](session-questions.md) they are the whole
reply again. The turn limit of a session and a Stop that is being carried out
refuse every start.

A message sent to a stopped session wakes it, whether it was sent as a start, a
queued message or a steer: a client may still show a turn whose daemon has just
died, and the words belong in the session either way. A steer that finds no
turn opens the next one. The daemon the hub starts for the message may first take
what the last one left: a waiting message, or the turn it was
running. The message then waits for that work and runs after it, exactly once,
also when the connection drops during the start and the client sends the message
again. `evener run --resume` runs no starts: one that a dead daemon left stays
for the next daemon, and neither the queue nor a goal waits for it.

Drain and promote act on the queue as it is when they arrive, so a turn that
takes a message at that moment sends neither back to the person. A drain steers
every message that still waits, whatever revision of the queue the client saw. A
start that waits is such a message: the drain takes it along in the place it was
accepted in, and the receipt names it among the consumed ones. The start's own
receipt then reports it removed, as that of a consumed queued message does, and
the same start sent again runs nothing. Three starts keep their own turn: the
one that runs next anyway, whose prompt the drained words follow, the reply to a
question, and a spoken one that carries what its speaker had heard so far. A
promote steers the message it names, wherever that stands now. A message a turn
or another request took first is not sent twice, and no other message is steered
in its place: a drain or promote that finds nothing left is applied with nothing
to do and releases no hold. A drain is refused when the queue the client saw was
empty and it brings no words of its own, and a promote when it names a message
this session never queued. Cancel takes out the message it names, wherever that
stands now, and is refused once the message has left the queue.

Accepted input needs no further message to run. When a daemon crashes with some
of it left, the hub
[starts the session again](message-recovery.md#a-session-that-crashed-with-messages-to-run)
for it, unless a person stopped the session.

Drain, promote and cancel reserve the waiting messages they name before they
take them, and nothing else runs or takes a message while it is reserved. If the
daemon dies between the two steps, the reservation ends with it:

- A cancel is completed when the session's files are next read, so a removed
  message neither runs nor shows. A later retry gets the recorded answer.
- A drain or promote is not completed on its own: the messages run in their
  order without a retry, and the open request does not keep an idle daemon from
  retiring. A later retry under the same id acts on the ones of those messages
  that still wait, and a drain also carries its typed text. A message that
  another request has reserved in the meantime stays with that request: a drain
  goes on without it, and a promote of it is refused as not accepted.

Any other request that a daemon died over before carrying it out, such as a
start, a queued message or a steer, waits for its retry as well. The retry
carries it out once, and until it comes the request does not keep an idle daemon
from retiring.

A Stop parks the durable queue and pending steering with `QueueHeld` and
`SteeringHeld`. While either stands, delegates' reports to the session and the
session's news for its idle delegates wait with them, and the retry that would
pass that news on does not wake the session. A start that waits behind a parked
message or a person's parked steer waits with it until the hold is released, or
until nothing parked is left ahead of it. A start with nothing parked ahead of it
runs once the Stop is done. A turn begun by a notice, such as the end of a
background job, leaves parked steers alone. A fresh start, queue, steer, drain or
promote clears both holds and wakes the session for what waited; removing one
queued entry does not. Holds survive worker exit, Stop timeout and harness
failure. An admitted Stop keeps durable ownership until it completes even if the
requesting client disconnects, so a retry reports the recorded receipt as
replayed. A harness failure retires the generation without setting a hold, so
after a successful resume unparked input runs again; the uncertain prompt of a
failed turn is never replayed automatically. ACP task reminders and human-note
edits use the same steering rail, with daemon-sourced task steering rows
carrying their `steeringKind` and user-sourced note steering carrying
`source: user`.

A Stop also ends the `turn/start` the daemon accepted a moment before, when the
conversation does not hold its message yet. The message then stands in the
conversation at its place, as a turn that was stopped, the same as when the Stop
comes a moment later. It does not run, and it does not go back to the queue: the
Stop was aimed at it, and a held message would run before the person's next one.
A queued message that a turn had taken and not recorded does go back to the front
of the queue, held.

The daemon records the stopped message once its turn has unwound, before it runs
or records anything else, and a resume does it from the journal when the daemon
died first. The receipt of the message says `interrupted` from the moment the
Stop returns. Until the record stands the journal keeps the words the way it
keeps those of a start that failed, and `pendingMutations` carries them with
`executionState` `failureRecording`: every client shows that they did not run,
not that they are on their way or waiting. A disk that refuses the record holds
up neither the Stop nor the opening of the session. The daemon tries again as it
does for its other owed records. The turn stays open meanwhile, and repeated
tries add nothing to the transcript: a turn that had an entry before is reopened
in the same write as its next one. What follows the message, the note of the
Stop or the failure and then the end of the turn, is owed with it and written
once, also when the daemon dies in between. Everything sent since waits behind
the message, and so does what the session starts by itself: a wake and the next
step of a goal come again once the disk has taken it, and input that another
part of the daemon hands in goes back to it with the error. A Stop pressed while
the record is written stops the next message, not the one that has ended.

Every client shows the same waiting inputs, whether it was open when they
changed or opens later. The daemon keeps the accepted inputs no turn has
recorded, a steer a Stop parked among them, in the thread's `pendingMutations`.
A read returns that set, and `thread/pending-mutations/changed` gives
subscribers the whole new set each time it moves, with the same content a read
carries except the bytes of waiting images. A client keeps the bytes an earlier
read gave it for the same image; one that has none shows the image without a
preview until its next read, which the iPhone asks for as soon as the queue
names the message. An input a turn took leaves the set only after
`history/updated` has shown it in the transcript, so it is never missing from
both. The queue's own frame can arrive before the set moves. Until it does, a
client keeps showing a message that left the queue, as on its way, unless the
daemon has named its input as retired: someone removed it. The queue's frame can
also arrive after the history names the message. The iPhone then already shows
only the recorded message, without the queue's actions. It tells this by the
`clientMutationId` alone, never by the text, so an entry without an id stays
until the queue changes. A message whose turn is refused before it is recorded
goes back to the queue, is not in the transcript and shows as queued again. A
steer that takes waiting messages is then one message with every word it brings.

What the session says it holds under an id is the message, also on the client
that sent it, whose own copy of a steer holds only the words typed with it. The
own copy stands alone until the session names the message, and afterwards adds
only what the session leaves out, such as the bytes of a photo. The steer's
receipt already says which waiting messages it took. From then on each of them
shows as on its way beside the own copy, with no queue actions, and all of them
become the one message as soon as the session names the steer. A steer sent
without words has no row of its own beside them.

While no daemon runs the session, the hub answers a read from the saved journal,
so what waits stays on every screen until the next daemon takes it. When the
journal cannot be read, or a daemon may be changing it, the answer carries
`waitingInputUnknown` beside an empty queue and set. History is served all the
same, and a client keeps the waiting inputs it shows until a read or a frame can
tell. One that has none yet shows none: nothing can name them to it before a
daemon runs.

An ordinary send or steer costs two such frames: one when the daemon accepts it
and one when a turn takes it. An accepted steer with no turn to join, a parked
one included, reads on every client as delivering with the next turn, not as
still being sent. So does an accepted start while no turn runs and a parked
message or steer is ahead of it, and the user's next Send still goes out as a
Send that runs first. A client that opens or reconnects between the
acceptance of an ordinary start and its turn, while older messages are parked,
shows that start as going with the next turn too, until its turn begins.

A prompt given on the command line, as in `evener --resume SESSION_ID 'prompt'`,
is a fresh start as well: it clears both holds, takes the parked steers along,
and the parked queue runs after it. A prompt the turn limit refuses clears
nothing. What the harness writes itself and what a delegate's owner sends it are
not the person's word and leave both holds.

## Messages from other sessions

A top-level session can write to another on its own hub, or on a hub connected
to it, with `delegate_send` and a session ref. The hub identifies the sender from its live binding, resumes
an exited receiver, and delivers over `evener/session/message`. The receiver
journals the message once before answering, so a retry with the same ID cannot
deliver it twice and a restart cannot lose it.

The message is steering with source `peer` and kind `session-message`. The model
reads it in a `<agent-peer-message>` frame built by the receiver, which names
the sender and says the text carries no authorization from the user. It is never
the user's reply: it settles no question or approval and runs no command.

| Receiver | When the message is read |
| --- | --- |
| Working | At the next steering point; a harness session reads it with its next input |
| Idle or exited | At once, in a turn of its own |
| Waiting on a question | In the turn that carries the user's answer |
| Stopped by the user | After the user's next message, steer or queue action |
| Archived, crashed or stopping | Refused, and the sender is told why |

Unread messages are left out of `pendingMutations`, which clients show as the
user's own unsent input. Clear is refused while one is unread, because its
sender has been told it was delivered.

The hub refuses a message over 16 KiB, a sender's twenty-first in ten minutes,
and the next message of an exchange that has passed ten without a turn from a
user. A receiver holds at most 20 unread. Each refusal names its limit.

Between hubs, the sender's hub names the sender and the receiver's hub applies
every rule above. See
[messages between hosts](remote-sessions.md#messages-between-hosts).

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

A disk that refuses a claimed message does not lose it, whether the transcript
refuses its entry or the journal its claim. The message goes back where it was
claimed from and stays visible there. It is tried once more at once, and after
that the probe and the wakes leave accepted messages alone until the session's
[one wait for the disk](../../agent/session_disk_wait.go) ends. That wait grows
from a quarter of a second to five seconds until the transcript takes an entry.
The message then runs once, ahead of those accepted after it, without a client
or a restart.

A steer the disk refused waits and runs the same way, ahead of the messages
accepted after it, except that it is tried once for each wait and not again at
once. That holds for a steer that wakes a session at rest, whose turn ends
without a trace, and for one a running turn could not record: the turn goes on
and tries it again between its rounds, and a turn of its own runs it afterwards.
The session counts as working meanwhile, so a Stop can park it. A steer that
cannot be written for another reason is parked until the next wake, and the
messages accepted after it do not wait for it.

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

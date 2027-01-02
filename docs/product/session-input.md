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
execution, a queue entry, pending steering, the Stop fence) whole, and keeps
every settled receipt for the lifetime of the session so a reconnecting client
can retry an unconfirmed send at any later time without running it twice. Once
a record has settled, the journal sheds its request payload and prepared
command output while retaining its receipt and payload hash. The answer to
`turn/cancelQueued` retains the removed message text so a client that lost the
first reply recovers the user's words from a retry. The snapshot decoder
decodes strictly while keeping `settled_at` readable on version 1 (new writes
omit it) so journals written by versions that persisted settlement timestamps
continue opening cleanly.

## Queue, steering and Stop holds

The [live inbox](../../agent/internal/admission/inbox.go) tracks queued messages and steering,
including steers a turn has taken but has yet to record. The session keeps its
locks and live publication and decides when a turn can take that work. Native
and headless sessions use the same
[queue and steering commands](../../agent/internal/admission/commands.go)
and [claims](../../agent/internal/admission/claims.go).
[Admission](../../agent/internal/admission/carrier.go) owns the open steering
rail, carrier priority and whether waiting steering precedes a start or queued
message. The [mutation journal](../../agent/internal/mutationstore/store.go)
owns accepted input records, pending-turn settlement, persisted recovery
outcomes and selected command preparation evidence across restarts.
Recovery matches both the mutation ID and the reserved turn ID before treating
claimed input as delivered. [Admission](../../agent/internal/admission/stop.go)
applies recovered steering evidence, while
[mutationstore](../../agent/internal/mutationstore/transitions.go) settles
pending turns and acknowledges recovery outcomes. A stopped session shows the
same waiting input without writing the recovery result to disk.
Command selection resolves catalog keys and expands bodies in
[session command selection](../../agent/session_command_selection.go), records
preparation evidence in [mutationstore](../../agent/internal/mutationstore/store.go),
and [admission](../../agent/internal/admission/commands.go) appends selected
bodies beside the original input. The
[attachment store](../../agent/internal/attachments/uploads.go) stages and
publishes input files, and [formats their model manifest and summaries](../../agent/internal/attachments/presentation.go);
Session keeps locks, persistence order and live publication.
[Admission](../../agent/internal/admission/user_input_turn.go) builds the
recorded user-input turn from prose, images, materialized files and typed skill
or command selections, and
[validates staged attachment paths](../../agent/internal/admission/input.go)
before the session appends the turn.

A steer that reaches a session whose daemon has died wakes it, as a sent or
queued message does: a client may still show a turn whose daemon has just died,
and the words belong in the session either way. A steer that finds no turn opens
the next one.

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
Stop's hold is the one exception: the start that releases it runs first, and the
parked messages, steers and starts follow in their own order. Another session's
message, a human-note edit and the daemon's own steering have no place in this
order: they ride in whichever turn runs next and get their own only when nothing
else waits. The same goes for steering when the journal, written by an older
version, does not say whether it or the waiting message came first.

A start is refused as not accepted only when a later turn cannot give what it
asked for. One that needs a session at rest (`requireIdle`, which scheduled runs
send) is told that the session is busy, and its sender decides when to ask
again. A question takes one reply: of two clients that answer it, the first
answers, and the reply of the other goes back to its composer instead of running
as a second message. A reply is a start whose text a question form composed (its
first line is `[answers]`) or that names the revision of the open questions; it
is refused while another start waits to answer or runs with the answer, and the
second kind also when the open questions are no longer the ones it names. Any
other text sent at that moment is an ordinary message and runs next. The turn
limit of a session and a Stop that is being carried out refuse every start.

The daemon that a message to a stopped session starts may first take what the
last one left: a waiting message, or the turn it was running. The message then
waits for that work and runs after it, exactly once, also when the connection
drops during the start and the client sends the message again. `evener run
--resume` runs no starts: one that a dead daemon left stays for the next daemon,
and neither the queue nor a goal waits for it.

Drain checks `expectedQueueRevision` against the durable queue revision when it
arrives and refuses with `conflict` when the queue has moved since the client's
snapshot, so a stale client refreshes the queue instead of steering messages it
never saw. When the revision matches, drain steers every message that waits,
including a start that waits: the drain takes it along in the place it was
accepted in, and the receipt names it among the consumed ones. The start's own
receipt then reports it removed, as that of a consumed queued message does, and
the same start sent again runs nothing. Three starts keep their own turn: the
one that runs next anyway, whose prompt the drained words follow, the reply to a
question, and a spoken one that carries what its speaker had heard so far.
Promote acts on the queue as it is when it arrives: it steers the message it
names, wherever that stands now. A message a turn or another request took first
is not sent twice, and no other message is steered in its place: a promote (or a
retried in-flight drain) that finds nothing left is applied with nothing to do
and releases no hold. A drain is also refused when the queue is empty and it
brings no words of its own, and a promote when it names a message this session
never queued. Cancel takes out the message it names, wherever that stands now,
and is refused once the message has left the queue.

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
session's news for its idle delegates wait with them. A start that waits behind a
parked message or a person's parked steer waits with it until the hold is
released, or until nothing parked is left ahead of it. A start with nothing parked
ahead of it runs once the Stop is done. A turn begun by a notice, such as the end
of a background job, leaves parked steers alone. A fresh start, queue, steer, drain or
promote clears both holds and wakes the session for what waited;
removing one queued entry does not. Holds survive worker exit, Stop timeout and
harness failure. An admitted Stop keeps durable ownership until it completes
even if the requesting client disconnects, so a retry reports the recorded
receipt as replayed. A harness failure retires the generation without setting a
hold, so after a successful resume unparked input runs again; the uncertain
prompt of a failed turn is never replayed automatically. A helper that still has
news to take waits for the person too: while a hold stands, the retry that would
bring it the news does not wake the session. ACP task
reminders and human-note edits use the same steering rail, with daemon-sourced
task steering rows carrying their `steeringKind` and user-sourced note steering
carrying `source: user`.

A prompt given on the command line, as in `evener --resume SESSION_ID 'prompt'`,
is a fresh start as well: it clears both holds, takes the parked steers along,
and the parked queue runs after it. A prompt the turn limit refuses clears
nothing. What the harness writes itself and what a delegate's owner sends it are
not the person's word and leave both holds.

While no daemon runs the session, the hub answers a read from the saved journal,
so what waits stays on every screen until the next daemon takes it. When the
journal cannot be read, or a daemon may be changing it, the answer carries
`waitingInputUnknown` beside an empty queue and set. History is served all the
same, and a client keeps the waiting inputs it shows until a read or a frame can
tell. One that has none yet shows none: nothing can name them to it before a
daemon runs.

Every client holds the same set of waiting inputs, whether it was open when they
changed or opens later. In the browser or on iPhone, click or tap a Manager's
sender label to open the session that sent the message, even while it waits.
The hub supplies the Manager's ref and scope from the authenticated session.
Waiting and recorded messages distinguish Global Managers from Project
Managers without looking up the sender or interpreting the message text.
For a Manager local to a remote hub, the controller uses that host's name in
place of `local`. When a turn takes a queued message, it keeps the original
sender and link.
The daemon keeps the accepted inputs no turn has recorded, a steer a Stop parked
among them, in the thread's `pendingMutations`. A read returns that set, and
`thread/pending-mutations/changed` gives subscribers the whole new set after it
moves, one frame for moves that follow each other closely, with the same content
a read carries except the bytes of waiting images. A client keeps the bytes an
earlier read gave it for the same image; one that has none shows the image
without a preview until its next read, which the iPhone asks for as soon as the
queue names the message. An input a turn took leaves the set only after
`history/updated` has shown it in the transcript, so it is never missing from
both. The queue's own frame can arrive first, so a queue that includes Manager
input names the sender at each position. Until the set moves, a client keeps
showing a message that left the queue, as on its way, unless the
daemon has named its input as retired: someone removed it. A steer that takes
waiting messages is then one message with every word it brings.

What the session says it holds under an id is the message, also on the client
that sent it, whose own copy of a steer holds only the words typed with it. The
own copy stands alone until the session names the message, and afterwards adds
only what the session leaves out, such as the bytes of a photo. The steer's
receipt already says which waiting messages it took. From then on the browser
and the iPhone app show each of them as on its way beside the own copy, with no
queue actions, until all of them become the one message when the session names
the steer. There a steer sent without words or attachments has no row of its own
beside them.

An ordinary send or steer costs two such frames: one when the daemon accepts it
and one when a turn takes it. An accepted steer with no turn to join, one that a
Stop parked included, reads on the web and the iPhone as delivering with the next
turn, not as still being sent.
An accepted start reads the same way on every client while no turn runs and a
parked message or steer is ahead of it, and the user's next Send still goes out
as a Send that runs first. A client that opens or reconnects between the
acceptance of an ordinary start and its turn, while older messages are parked,
shows that start as going with the next turn too, until its turn begins.

## Tasks from starting sessions

When an agent calls [`start_session`](../automation.md#sessions-that-start-sessions),
the hub identifies the sender from its live binding. The new session records
the opening task verbatim, even if it starts with a slash command or skill name.
The web and iOS transcripts show the sender separately from the task. Only
model input uses an `<agent-session-task>` frame naming the sender. It wraps
the escaped task for the conversation and an escaped excerpt for automatic
session naming. Session-log and OODA checkpoints keep the task as an agent
message and reserve the original prompt for the person's input. The task
conveys no human approval or permission. `SessionStart` hooks still run.
The agent's assignment skips `UserPromptSubmit`; later prompts from the
person run it as usual.

## Messages from other sessions

With [peer tools](subsystems.md#capabilities-and-configuration), pass the
recipient's session ref in `delegate_send`'s `to` field. To send an
[ACP child](acp-harnesses.md#delegate-to-another-harness) its one
follow-up, pass `child_id`, `after_run`, `brief`, and `request_id`.
Use the latest settled run for `after_run`. Leave out `input_mode`:
in a Manager, a session ref with `input_mode` is input the hub applies to
that session, and the same ref with only `content` or `retryMessageId` is a
message that session answers as its own notification. A Project Manager can
apply input only to ordinary sessions in its current Evener project. Sending
a peer message gives no authority to steer the recipient or answer a pending
question. A Manager with peer tools reaches its own children by delegate ID.

A native top-level session, including a Manager, can receive a message without
peer tools. An ACP session needs a live full-mode host to receive messages.
Traditional ACP sessions can appear in the peer list. Even with `tools = true`,
they lack the authenticated binding the hub checks before delivery, so a
message to one is refused as not delivered, with that reason, before anything
is sent to its daemon.

The hub identifies the sender from its live binding, resumes an exited receiver,
and delivers over `evener/session/message` once the receiver has a live binding.
The receiver journals the message once before answering, so a retry with the
same ID cannot deliver it twice and a restart cannot lose it. A retry with
the same ID, sender and receiver that carries the same text, or no text, is
answered with the first receipt; the same ID carrying different text is
refused, and the new text needs a new ID. A retry that omits the text is sent
again as the message was first sent, to a session on this hub or on another.

The message is steering with source `peer` and kind `session-message`. The model
reads it in a `<agent-peer-message>` frame built by the receiver, which names
the sender and says the text carries no authorization from the user. It is never
the user's reply: it settles no question or approval and runs no command.

A message that crossed hubs also names the hub that delivered it (`from_hub`):
a host names the hub that dialed it by the name it identified with, and a
controller names a configured host by its configured name. The name is set at
delivery and the stored frame keeps it. A client opens the sender when the
sender's ref names the hub serving the client (its session opens as a local
one), the source of the session being read, or, for a session on the client's
own hub, a host the client's hub lists among its navigation sources. A host
name recorded in another hub's session is that hub's name for a machine, which
the client's hub may spell differently, so it opens nothing there. Any other
ref, such as a hub's ID that is no listed host, shows the sender's name and the
hub's as text with no link.

| Receiver | When the message is read |
| --- | --- |
| Working | At the next steering point; a harness session reads it with its next input |
| Idle or exited | At once, in a turn of its own |
| Waiting on a question | In the turn that carries the user's answer |
| Stopped by the user | After the user's next message, steer or queue action |
| Archived, crashed or stopping | Refused, and the sender is told why |

Unread peer messages stay out of `pendingMutations`, which tracks input from
the user and Managers. Clear is refused while one is unread, because its
sender has been told it was delivered.

The hub refuses a message over 16 KiB and a sender's twenty-first in ten
minutes. A receiver holds at most 20 unread. Each refusal names its limit.
No other limit applies to a conversation between sessions.

Between hubs, the sender's hub names the sender and checks message bounds and
the sender's ten-minute rate window before forwarding, and the receiver's hub
applies every rule above. See
[messages between hosts](remote-sessions.md#messages-between-hosts).

### Sending to a project

A session can message every other running session of its project in one send
by passing `toProject` instead of a recipient ref. The project is the
session's git repository when git names one, and otherwise the directory its
working directory resolves to on its own host, as the
[Navigation boundary](session-activity.md#navigation-boundary) defines it.
Two clones of one repository on the same host are one project for a send,
however the rail groups their rows. Evener takes the origin a session's
checkout records and does not check that the checkout belongs to the
repository that origin names. A checkout that names another repository as
its origin joins that repository's sessions. A directory whose sessions
record different repositories has none, and its sends stay in that directory. The sender's hub charges the send once, as one
message in the sender's ten-minute window, before it lists any receiver, and
a receiving hub charges nothing. A send has no cap on receivers and no per-hub
limit. A send refused outright leaves the window:
no other session of the project runs, the hub cannot read the tree that names
the caller's project, or the caller has neither a directory nor a repository
to name a project.

Each receiver gets a peer message whose delivery ID is derived from the
message ID, the receiver's ref as its own hub spells it, and that hub's ID,
so a resend after a lost answer is answered from the receiving hub's record
and delivers nothing twice. A delivery names the session instance the
listing showed: a session cleared after the listing is reported not
delivered with that reason and its replacement receives nothing, an archived
session is refused as archived, an exited session is never resumed, and a
session a host lists without an instance is reported not delivered with that
reason and nothing is sent to it.

The receipt's `messageId` names the send. A retry by that message ID is
answered from the sender's hub's record of the send, which lives in memory
and is forgotten when the hub restarts: receivers recorded as delivered or
not delivered receive nothing again, receivers whose delivery's outcome was
unknown and receivers the send ran out of time before trying are attempted
once more, and each host recorded unreachable is asked again; a host no
longer connected is still named unreachable. A retry sends the message as it
was first sent, whichever turn asks for it. A receiver whose new attempt is
refused stays unknown, because the first attempt may have delivered. A retry
with no text sends the recorded text, and one with different text is refused.
When the hub no longer holds the record, a retry that carries the original
text is a first attempt: it lists the sessions running then, a receiver that
accepted before sees nothing twice because its own journal already holds the
message, and a session that started since may receive it. A retry with no text
and no record is refused, because the first attempt's outcome is unresolved
and there is nothing to send.

A repository send lists its receivers from the sender's hub's own roster and
from every connected hub, which answers with its own sessions of that
repository; the hubs are asked in parallel and each roster is read to the
end of its cursor. Two routes that prove the same hub, by a shared ID and a
verified instance key, are asked once; two hubs reporting one ID are each
asked. Each delivery waits no longer than a roster page: a receiver that has
not answered by then is reported unknown and the send continues with the
receivers after it. A host that cannot be reached or refuses the roster read
is named in `unreachable` with the reason, and a host running an Evener too
old to answer it is named as such in place of the error it answered; the send
continues to the other hosts. A host whose hub answers the roster but predates
project deliveries has its sessions reported not delivered with a reason that
the hub needs an update, and nothing is sent to it again for that send. A directory send ends at the sender's hub: no
other hub is asked and nothing is reported unreachable.

The receipt lists `delivered` receivers with their delivery kind,
`notDelivered` receivers with a reason, `unknown` receivers whose delivery
was sent and whose answer was lost, and `unreachable` hosts, then `counts`,
`scope` and `messageId`, so a result cut at its end keeps exact counts. A
send is refused as empty only when the sender's hub and every connected hub
answered and none listed a receiver; when the caller is alone and a host did
not answer, the send is accepted and names that host, because an unreachable
host is never an empty project.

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
or a restart. A steer the disk refused is parked instead and waits for the next
wake.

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

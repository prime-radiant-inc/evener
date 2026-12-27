# Message recovery and queue ownership

Client storage owns unsent messages. The daemon owns accepted queue entries.
Controls follow that ownership, not the preview text or connection status.

## Browser controls

- A local, unattempted message offers **Edit message** and **Remove from queue**,
  including while offline. Stop-canceled messages keep **Retry** as well.
- Edit moves the exact durable identity into recovery before opening it in the
  composer. Remove deletes only that identity. Identical previews remain distinct.
- Accepted daemon queue actions and delivery-uncertain Retry keep their existing
  rules. A local message stays editable and removable while it remains in the
  outbox. The exceptions are a submitting row the client has already attempted
  and is waiting on, whose edit would race that send; a legacy row with no
  attempt metadata at all; and the non-composer verbs (interrupt, clear, note
  saves), which keep their own controls.
- A daemon queue row that also has a local display copy routes Edit and Remove
  through the queue entry id, then retires the display copy. It never deletes
  only the local copy and leaves the daemon message queued. A refused queue
  cancellation stays visible as a dismissible control-failure row carrying the
  daemon's reason.
- Stop, queue cancellation and Clear retain **Retry** when canceled locally or
  delivery-uncertain. A definitive rejection replaces Retry with **Dismiss**;
  these controls have no composition to edit.
- A Stop that got no answer settles by itself once its turn is over, or once a
  message waits behind it and the hub establishes that no daemon runs its
  session; see [A Stop with no answer](#a-stop-with-no-answer) and
  [A Stop whose session has no daemon](#a-stop-whose-session-has-no-daemon).
- A repeated Clear gets the receipt of the first, also after its daemon
  restarted, and never clears twice. The receipts are in
  `thread-clear-journal.json`, which the daemons of a project share: each
  changes only the records of the ref it serves, under a file lock.
- Once a Clear has settled, the iPhone offers a message that a Stop held before it
  with Edit instead of **Send now**, because its conversation is gone.
- A delivery-uncertain message is otherwise one local message like any other:
  **Edit message** and **Remove from queue** reach it, and its row carries
  "Delivery uncertain" as a subtitle. That row is the browser's own
  `blockedUnknown` record in its IndexedDB mutation outbox — the browser's
  durable recovery copy of the composition. The daemon never acknowledged the
  send on a connection the browser could see, but a send that was accepted
  durably by the daemon can lose its response and land here too, so the row
  means acceptance is unknown, not that the daemon never received it;
  reconciliation with authority is what settles the question, and until then no
  server-side state the browser can read describes the message. Editing it
  carries the row's inherited wire identity into the recovery: an unchanged
  resend replays the existing mutation under that identity - the daemon's
  journal deduplicates it, so work that already delivered cannot apply twice -
  while changed content sends as a new message under a fresh identity. The row
  still closes its ref's FIFO - the daemon may already hold it, so nothing
  behind it may go - and when the hub cannot answer, Remove is the exit that
  lets later messages move: it ends the wire, retiring the row's remaining
  durable siblings in the same write, though an attempt already in flight may
  still land and appear in the conversation.
- Local promotion and input-empty drain commands offer **Remove from queue**
  instead of Edit. Canceled or delivery-uncertain commands also keep **Retry**.
  Removing a local promotion leaves its original daemon queue entry intact.
  Editing a content-bearing drain restores its composer input, not the daemon
  queue preview.
- Unattempted rows appear once as the transcript's pending row in the
  live-edge trailing region, never twice. In-flight and remote rows remain. A
  move back to the local queue after an explicit refusal is not announced as
  delivery or failure.
- An independently edited recovery keeps its own row after the attempt it was
  edited from delivers. Mentions travel through the pending row, so editing
  preserves literal `/name` references instead of turning them into selections.

The browser checks a newly uncertain send against session history. While it
waits for proof, one IndexedDB transaction every two seconds checks for changes
another tab may have made without announcing them. An unchanged, parked queue
gets another history check after a minute, or sooner when the pause of
[a message whose session has no daemon](#a-message-whose-session-has-no-daemon)
ends. A new send, a peer notification,
reconnect or renewed focus wakes recovery immediately. A failed check stays
eligible for the next scan. Waiting never authorizes a resend.

A message that the browser reopens by itself after a history check keeps its
place among the messages of its session. The messages behind it wait, however
often the check repeats. A **Retry** that a person presses moves the message to
the end.

On connection or reconnect, the browser runs at most two offscreen history
recovery reads at once. Open panes and independent watches read immediately.
Opening a retained conversation starts its queued read or reuses the read
already in flight. Once the pane reconciles with the current connection,
its durable queue can drain even if messages arrived during that read or
another session is still recovering. Recovery of previously accepted copies
still waits for the connection-wide check. An accepted copy's check that fails
while the connection stays up is asked again on the next recovery scan or
resync, at first at once and then up to a minute apart, also after the session
has ended. A saved session's copy is only asked about, never sent again; a hub
that cannot answer such a question leaves the check to be repeated. For a live
session the first resync after each reconnect repeats an answered check, and
later resyncs do not.

The shared pending-message projection owns row membership and ordering. The
browser's pending stack adds the controls for the message's current owner.
A queue source and its promotion command share a row through their queue-entry
lineage, even though they have different mutation IDs. The row keeps the source's
rendering identity when the receipt settles its local copy, so the bubble stays
mounted until the recorded message replaces it. A message consumed on another
client follows the same rule; identical text alone never joins distinct identities.
The consuming command owns the row's actions. A retained source recovery or
blocked outbox copy cannot make an executing promotion or drain editable.

The browser remembers recorded client mutation IDs for the life of the page,
even while the session's pane is closed. A pending row with a matching ID stays
hidden after the recorded item leaves the live transcript window.

A **Retry** of a canceled or delivery-uncertain row mints a fresh row at the
queue's tail and settles the predecessor terminal. The predecessor keeps its
identity and attempt evidence as the wire's one retained evidence row, so a
late receipt or refusal still reconciles through it, whichever generation the
authoritative feed names; repeated requeues bound retention to that one
evidence row beside the live successor, and the wire's settlement or removal
retires it with the rest. The live successor always owns the row and its
controls, whether a press or an automatic history check requeued the message
and wherever the evidence row sorts. When a daemon stops before it settles such
a message, its saved session cannot prove the outcome. Retry stays disabled: the
browser [sends the original again by itself](#a-message-whose-session-has-no-daemon).
**Edit message** and **Remove from queue** stay available while the message is
uncertain, and let later messages move.

The pending row offers that **Retry** only when the press could act:
`retryBlockedForTarget` (`cmd/evener-hub/frontend/src/stores/threads.ts`)
reads the row's own target — the snapshot flags a press consults, plus the
target's storage-blocked fence — so a fenced target keeps Retry disabled
exactly as its press would refuse.

Every resume trigger — a composer, palette or ask-dock send on a fenced
session, a message the composer queues behind waiting ones there, a recovery
resend, the session notice's own Resume button — runs the
store's one resume sequence (`resumeSession`, whose `runResumeFencedForSend`
in `cmd/evener-hub/frontend/src/stores/threads.ts` is the only production
`resumeThread` caller), with one in-flight drive per ref: a press that
arrives while a drive is running parks its row and joins the drive instead of
issuing a second resume.

The Swift iPhone composer persists an explicit-resume send in the hub's
mutation journal. The runtime reconnects, reads the session, resumes it if
still required, and reconciles its receipts before sending. A replacement
ref inherits the message ID and unsent draft, including attachment anchors
and catalog selections. A Stop at the destination during the resume holds
the message. Parent-retained and restart-required sessions keep their
recovery fences.

```mermaid
flowchart LR
  Local[Local unsent identity] -->|Edit transaction| Recovery[Durable editing recovery]
  Local -->|Remove transaction| Removed[Removed identity]
  Local -->|Transport attempt| Flight[In flight, local controls once uncertain]
  Recovery -->|Merge into occupied draft| Owner[One durable recovery owner]
  Owner -->|Send transaction| Fresh[Fresh identity, or the inherited identity replayed]
  Fresh -->|Newer Stop| Held[Canceled, explicit Retry required]
  Fresh -->|No newer Stop| Dispatch[Normal dispatch]
```

Edit preserves the current draft and appends recovered content. A second edit
atomically folds both recoveries into one owner before deleting the secondary
record. A failed consolidation leaves both original records recoverable. Editing
recovery is discoverable after reload and is not labeled as a rejection.

New structured browser drafts carry a local revision ID. Recovery consolidation
records the exact incorporated ID in the same IndexedDB transaction as its
merged composition; reopening skips only that matching snapshot and clears it
only while the stored ID still matches. Newer edits in a replacement composer
remain separate. Older recovery rows without an ID keep the existing manual
merge behavior. This is local ownership metadata, not an RPC field or a
cross-process writer guarantee.

Text, image bytes and selection metadata travel together. Image markers are
remapped without colliding with staged images or literal marker references.
Skill and command selections are restored with their text-owned mentions.
Deleting or editing the last recorded `/skill` or `/command` label also removes
that canonical selection, including in older records whose selection may once
have been independent. A selection with no recorded label remains selected, and
another surviving label of the same kind and name keeps its selection. Literal
slash prose does not create or restore a selection.
Encoding blocks the Edit claim before it can move a row. Typing during a storage
wait survives, and a completion cannot replace a disposed pane or a newer goal
draft. Send stays disabled while recovery ownership is being consolidated.

Every client shows the session's queue in the session's order, whichever client
wrote each message. In the browser, a message the session has already taken from
the queue or started stands ahead of it. On the iPhone, a message that left the
queue stands ahead of the rest of it at once, at rest too, before the session
says which turn took it. In the browser, a message of this client that is not in
the queue, such as one still being sent, uncertain or refused, stands before the
first message this client wrote after it, and behind the whole queue when there
is none.

## The New session form

The browser saves the New session form while the person fills it in. The text, its
skill and command selections, the attachments, the host, the folder, the model and
the other launch choices survive a reload, a crash, a closed tab and leaving the
form. Environment values and inline MCP server definitions do not, because they can
hold credentials. Nothing starts by itself: the form opens again and the person presses Start.

- Each form is one [record](../../cmd/evener-hub/frontend/src/panes/spawn/spawnDraftStorage.ts)
  in local storage, written with each change like a composer draft. Attachment
  bytes are in IndexedDB, under the outbox's size limits. A form without text and
  attachments has no record.
- Environment values and inline MCP server definitions are written neither with the
  form nor with the launch an unanswered Start keeps. The record says that they were
  left out, and the reopened form shows a notice that they must be entered again. It
  goes when one is entered or the person dismisses it.
- Start saves its `clientMutationId`, the launch it asked for and a digest of the
  form before the request leaves. Start on the unchanged form repeats that request
  under that id, also in a later page, so the hub returns the session the first
  press made. The digest is a SHA-512 hash over the whole form, with the settings the
  record leaves out. Entering the same ones again after a reload therefore makes the
  form match, and the request goes out complete under its id. With other settings, or
  without them, it is a changed form and Start gives it a new id. The order of the
  environment variables does not matter; the order of the servers does, as it is part
  of the request. A page that ended without an answer leaves the outcome unknown, and
  a [refusal that speaks only for its own press](friction.md#c02-uncertain-session-creation)
  keeps the id. An id is not given up because the hub or the list of hosts has not
  yet said whether it is supported.
- A session that was made removes the record and its attachments, also when the
  answer comes after the person left the form. The answer then opens nothing.
  Emptying the form removes them too. What the person typed while Start was
  waiting stays.
- **New session** without a folder opens the form this tab had open, else the one
  edited last. With a folder it opens that folder's form.
- A link that brings its own text replaces the text on screen. The saved form it
  replaces keeps its record and opens in a later page.
- A form whose Start has no answer yet keeps the host and the folder of that start
  while the host is away, on an open page and after a reload. Start waits for the
  host to come back and then repeats the same request under its id. The form does
  not go to another host by itself, because the host may have made the session. When
  the person chooses another host or folder, Start makes a new session.
- For any other form, a host that is offline sends the form back to this hub, as on
  an open page. The record keeps the chosen host until the person changes the text,
  the model or the host, or presses Start.
- Tabs do not follow each other's typing. When two tabs change the same form, each
  message keeps a record of its own. An open tab whose form another tab writes
  over saves its message again under a new id. A closed tab leaves only the changed
  form, and so does a tab that the browser suspended before the change and then
  threw away. A tab with an untouched copy of a form that another tab starts takes
  over the id, so Start there opens the same session. It does not save its copy
  again once the other tab started or emptied the form.
- Storage that refuses costs only the saving: the form works from memory, and the
  next change tries again. When the bytes of an attachment were not saved, the
  form opens with its reference, and Start waits until the person takes the
  reference out. While storage cannot be read, the attachment's tile stays and the
  read is repeated.
- Signing the browser out keeps the record, as it keeps composer drafts. Records
  belong to the page's origin, so a hub at another address does not see them.

## One message in several tabs

The tabs of a browser share the outbox but not their connections. The tab that
sees a message recorded removes its row for all of them, while another tab, on
a slow or silent connection, may not have the message in its history yet. That
tab keeps showing the message as on its way until it has it.

- The tab that removes a row because its history names the message tells the
  others which message it was. It names no other row. A message the person
  removes, edits or cancels is not named, and goes or changes in every tab.
- The other tab keeps a copy of a row it showed. It does so also when it found
  the row gone before the word arrived; between the two the message is not
  shown. When the word is lost, or comes from a tab that does not send it, the
  message returns with the tab's next history.
- The copy ends as soon as the tab's own history names the message, on its own or
  as part of the message that steered or drained it. It also ends with a read of
  the session that the tab asked for after it learned that the row was gone, from
  the word or by finding it gone: a message that still waits is then in the
  session's own queue. A page without any rows, or saved history that stands in
  for a live read that failed, does not end it.
- The copy ends with its conversation, when a Clear replaces it or the tab leaves
  the session. It is in memory only: a reloaded tab reads the session anew.
- The tab that removed the row does the same for itself while a read of the
  session is out: the conversation it draws takes the update that names the
  message only with the answer. The message stays on its way until then, also
  when the read fails and is repeated or the connection is lost. A message that
  was canceled is not named, and goes with the answer.

## Editing a message in the daemon's queue

The daemon decides whether an edit comes in time. A message that has begun runs,
and a copy of it in the composer would run a second time. In the browser:

- Edit asks for the message by its entry id, wherever it now stands in the
  queue. Its text comes into the composer, after the current draft, once the
  daemon has confirmed that the message left the queue. If the message has begun,
  the composer stays as it is and the client says that the message could not be
  taken out.
- The text is saved as a recovery row together with the request, so it outlives
  a reload. No tab offers the row while the request is open. A refusal removes
  it, and with an acceptance it is an editable row like any other.
- Only a daemon can say what became of a request that got no answer: it repeats
  its first answer from the session's journal. The request stays open and goes
  again under its own id until then. The hub's refusal for want of a daemon
  settles only a request that never went out before, and a read settles none: the
  message may still wait, and its text would run a second time.
- An open request that waits for a daemon holds no later message back, since such
  a message is what starts one. Its row shows the words to copy, not to edit.
- With its conversation cleared, no queue holds the message any more and no
  daemon can answer, so the open request ends. Whether the message ran is not
  known: its row says that delivery is uncertain and offers Copy and Dismiss.
- A Stop holds only a request that never went out. One that did goes again after
  the Stop, since it starts no turn, and the Stop does not wait for its answer.

## Input a stopped session still holds

A daemon can stop after it accepted a message and before it recorded it. The
message then exists only in the session's mutation journal, and a client's own
copy is already settled by the acceptance. The hub's saved read reports it: when
no daemon runs the session, `pendingMutations` and `queue` carry what the
journal holds and the transcript does not.

- The answer is the one a resume would give. The hub and the restoring daemon
  settle the journal against the transcript with the same code, so recorded,
  failed and Stop-ended input is not reported, and a claim that never ran waits
  again. Reading saves nothing and starts nothing.
- A running daemon is the only authority over its input. The hub reports the
  journal only while its roster establishes that no daemon owns the session.
- A journal that is missing, torn or from another version reports no input. The
  read still serves the history.
- The browser's rows show this input as waiting for the next turn,
  whichever client sent it, once per mutation ID. The recorded message replaces
  the row after a resume. Queue rows offer no Edit, Remove or Steer now until
  then, because changing the queue takes the daemon.
- The iPhone shows such a queue in the transcript as going with the next turn,
  and offers no action on it.
- The composer stays usable. A client whose own message is held queues the next
  one, which resumes the session and keeps their order. Where a face offers an
  explicit resume, held input never blocks it: the hub may have
  [stopped trying](#a-session-that-crashed-with-messages-to-run).

## A session that crashed with messages to run

The sender of an accepted message holds a receipt and does not send it again.
When the session's daemon dies with waiting messages and no interrupted turn, the hub
[starts the session again](../../cmd/evener-hub/crash_restart.go) without anyone
acting, and the new daemon runs the messages in their order, each once. A session
with a turn cut off mid-run is re-executed unattended only when
`resume_killed_sessions_on_boot = true`, because continuing an interrupted turn
can repeat a command whose external effect had already happened.

- Only a crash counts: the daemon's process is gone and its rendezvous file is
  still there. A daemon that shuts down removes the file, whatever made it shut
  down: idle retirement, an update, a person, or a service manager's `SIGTERM`.
- Only input that would run counts, by the
  [journal](../../agent/session_client_mutation_persist.go) alone. An idle
  session stays stopped, and so does one whose waiting messages a Stop parked,
  one whose journal makes no sense, and one with nothing but a goal to continue.
- A session that a person force-stopped, shut down, archived, cleared or deleted
  stays stopped. So does one whose Stop found no daemon. The hub remembers that
  Stop, and a shutdown the daemon died in, until the session is resumed, a
  daemon of it takes a later message from a person, or the hub itself restarts.
  An ACP session waits for a person's resume.
- The start is the resume a message uses, under the same locks and
  [pauses](#while-a-stopped-session-cannot-start). A message, a resume and the
  hub's own start give the session one daemon between them.
- The first try comes at once. A try that fails, or whose daemon dies again
  before it finished a message, begins that pause, so the next ones follow after
  1, 2, 4, 8, 16 and then every 30 seconds.
- A try that fails ran nothing, so the hub goes on until one works or a failure
  shows that no later one can. A disk that refuses to read the journal is such a
  failed try.
- A daemon that comes up and dies may repeat a command, so a session gets seven
  of them. After that it stays stopped, and its messages stay visible. A message
  that finishes, a message that arrives, or a resume a person asks for gives the
  session all seven again. That a daemon started does not.
- The hub starts at most four such sessions at the same time. One that waited
  for its turn is started only if it still has input to run and nobody stopped
  or archived it meanwhile.
- A hub that starts looks at the rendezvous files it finds, and at the sessions
  of the dead daemons among them. It opens no other session for this. What it
  counts is in its memory and begins again with it. The file of a daemon that
  ran for more than a day goes as soon as the hub has seen the crash, so a hub
  that ends during its tries leaves that session to a person.
- Each hub answers for the daemons of its own machine.
- Clients learn of the start as of any resume: the session's status changes and
  its subscribers read it again.

## The order of a client's own messages

Messages go out in the order they were written, and the session starts a turn
only when none runs. A message the client still holds opens a turn when it
arrives, whether it was written as a send, a queued message or a steer. The next
message is therefore queued behind it even when the session reads idle. This
covers messages written while the hub or the session's machine was away,
including one pressed after the reconnect and before the session has been read.
The tabs of a browser share one outbox and send it in one order, so a message
that waits there counts in every tab, whichever tab wrote it.

- In the browser, a Send, Queue or Steer pressed while the connection to the hub
  is away goes into the outbox at once and leaves the box. Its row offers Edit
  and Remove like any unsent message, and it goes out after the reconnect, also
  when the page was reloaded meanwhile. A session that needs a resume is resumed
  once the hub is back; after a reload it keeps the message until a person
  resumes it.
- The browser refuses such a press, and the words stay in the box, when the
  connection has ended and does not redial, or when its storage cannot keep the
  message. Actions that depend on what the session is doing now, such as Stop,
  Clear, the queue actions and Retry of a failed turn, are refused while the
  connection is away.
- Once the session has accepted a queued message, the session orders it. A
  queue a Stop parked does not hold back a plain Send, which runs first and
  releases it. In the browser, a queued message that the session accepted and
  does not show yet still counts as waiting.
- A message that Stop held before it left never counts: no turn can come of it.
- A Send on a session that needs a resume still resumes it when it is queued
  behind waiting messages.

## A Clear among a client's messages

The browser and the iPhone send a Clear from the same durable line as the
messages, so the messages behind it wait for its outcome.

- A session that runs a turn, holds a queue or waits for an answer does not
  offer Clear. The hub and the daemon refuse such a Clear by name: not accepted,
  not to be retried. It leaves the line as a refused control and the messages
  behind it go out, also the answer that the session waits for. The refusal
  carries the daemon's reason, whether the hub or the daemon meets the work, and
  every client shows it. The person presses Clear again when it is offered.
- While the session is still being resumed there is no refusal: the Clear is
  offered until a daemon answers it. A session whose daemon is on its way out
  refuses it to be retried automatically.
- A hub that refuses with `actionUnavailable` and names neither the mutation nor
  an outcome ends the Clear as well, because a hub checks the action before it
  does anything. For another mutation such an answer settles nothing: a hub also
  withholds a note save from a session that is closing.
- A Clear that went out and got no answer is offered again under its own id while
  its session is live, and the daemon's journal answers for the first one. When
  a read shows that the session is `notLoaded`, only a message behind the Clear
  would start it, so the Clear leaves the line and the messages go out. It
  stays as a row marked as not confirmed, and nothing sends it again by itself.
  The person retries it, under the same id, or discards it.
- Such a Clear keeps its place while a read cannot tell that the session has
  stopped: a failed one, saved history that stands in for a failed live read, or
  a session whose daemon must be restarted.
- A message pressed after the Clear belongs to the new conversation. It waits in
  the line, and the client gives it that conversation's instance when the Clear
  settles. A refused Clear moves nothing. When a stopped session shows that the
  conversation was replaced, the messages behind an unanswered Clear go to the
  new one as well.
- A message pressed before the Clear never moves, also when it reaches the line
  behind it. Neither does one that went out, a resend that repeats an earlier
  attempt under its id, or a control of the old conversation's queue. The old
  conversation's instance refuses them, and they wait for the person.
- A Clear of unknown outcome keeps its place when it is offered again, so it
  never erases a message written after it.
- A Clear offered again after its answer was lost finds another instance behind
  the ref than the one it names. The hub then leaves the answer to the daemon's
  journal, whatever the new conversation offers.
- When the answer to a Clear is lost behind the send, the hub offers that Clear
  once more itself. If that fails too, it reports the outcome as unknown, to be
  retried automatically, whatever stopped the second offer. The browser and the
  iPhone keep the Clear in line and offer it again.
- A Clear whose session the hub cannot read is refused too, because the person
  may have gone on by the time a retry would empty the session. A daemon on its
  way out refuses the read only until the next offer resumes the session, so
  that Clear is to be retried automatically.

## When the hub checks a request before it sends it

The hub reads the session before it forwards a note save, a link removal or a
message whose input needs a capability. What this check stops was sent to no
daemon:

- When the check decides against the request, the hub refuses it by name: not
  accepted, not to be retried.
- When the session was resumed for the request and then cannot be read, nothing
  is decided. The hub answers not accepted, to be retried automatically, unless
  the read itself got a definite refusal. A message, and the browser's note
  save, stay in the outbox and go out again. The iPhone saves notes and
  removes links directly: it shows the failure and keeps the note as a draft.

## Transactions and races

The press captures the durable row and Stop epoch together. Storage revalidates
both in the write transaction. Another tab's Remove, Retry, dispatch admission
or Stop can win, in which case the losing action refreshes without activating a
stale edit. Matching thread/session identity is required even offline.

When another pane consumes or advances the recovery a browser pane owns, the
refused save preserves the complete local composition as a fresh recovery row
before retiring the stale lease. The new row carries the local text, skill and
command selections, payload input and attachment bytes, and the peer's row is
left untouched. If the stale row still holds the identical composition, no
duplicate row is created. The pane then owns the fresh row, so later edits
update it, Send consumes it, and a reload restores the local composition
including its images. Two bounds match the platform's existing behavior:
rows recorded before a resume rewrote the conversation ref do not follow the
resumed conversation, and keystrokes typed inside a crash window are
best-effort.

What the browser's storage refuses in this outbox, such as a send behind a waiting
message, a Stop, a Clear or a queue action, is reported in the app's words, never
the browser's (`MutationStorageError` in
[mutationOutboxIndexedDB.ts](../../cmd/evener-hub/frontend/src/stores/mutationOutboxIndexedDB.ts)
keeps the browser's error as its cause). A refused send keeps its draft. A hub's
refusal keeps the hub's own text.

### Browser seat and selection ownership

A conversation seat exists as pane identity: placement mints a fresh seat for
every new pane, and a pane keeps its seat for its whole lifetime - through
parking, retyping to a transcript and back, and resume round trips on the
live pane. The seat is stored per tab under the pane id only, and a restored
layout validates a saved pane's seat against the conversation it names before
reusing it, so a restarted id cannot lend another conversation's seat; every
other restored pane mints fresh. There is no maintained conversation
mapping: a mobile route reconstruction after a reload mints a fresh seat as
well, so restoring the previous pane's work there takes one tap. Seats do
not scope user selections; they keep pane identity stable and scope automatic
restoration: a recovery row records the composer seat that last wrote it as
its composition owner, and an empty composer at mount restores only the
newest rejected row its own seat owns - the pane's own bounced work, one tap
back. Every row stays reachable through the pending rows' explicit Edit, Remove, and Retry
regardless of owner. A pane's own send carries its seat, so the row
a refusal bounces from it restores to that pane's next mount under the same
seat. A resumed nested session carries the authoring pane's seat to its
replacement pane, so the resumed composer can restore its own work again.
Rows written before composition owners existed carry no seat and are never
restored automatically; the explicit actions reach them. A fresh pane holds a
fresh seat, so it never injects another (or a closed) pane's row at mount.

Sending recovery consumes its durable source and creates one fresh outbox
identity atomically. It never falls back to an ordinary enqueue when the source
is missing. The Send press captures its Stop barrier before asynchronous draft
persistence, so a newer Stop leaves the fresh row canceled rather than dispatching
it. Storage failure retains recoverable content and reports the failure.

One rule settles a receipt in the outboxes of the browser and the iPhone
(`retainsAcceptedCopy` and `settlementRetiresRecovery` in the AppWire package).
A `pending` receipt keeps an accepted copy of an input-bearing turn and of a note
save until authoritative state describes it, a receipt-only control keeps none,
and a recovery row a composer has edited outlives settlement. A session that a
Clear replaced will never describe a turn it accepted, so the copy retires once
an authoritative read names the replacement. On the iPhone the receipt of its own
Clear and a saved read without a daemon retire it too, and the iPhone settles
again on a resync while it holds accepted copies, because another client's Clear
reaches it that way.

A Stop that is refused because no turn runs (`turnNotRunning`) or because no
daemon serves the session (`sessionUnavailable`, not to be retried) has nothing
left to do, so every client settles it and shows nothing. A Stop refused for any
other reason stays visible as a refused Stop.

## While a stopped session cannot start

A message for a stopped session resumes it. The resume can fail for a reason
that passes, for example when one of the session's files cannot be read for some
seconds and the new daemon exits before it is ready. No daemon took the message,
so nothing about it is unknown. The hub refuses it by name: not accepted, to be
retried automatically. The message stays an ordinary unsent one, and the client
offers it again, in order with the messages behind it, until the session starts.

- The hub paces the attempts, because every client offers its own messages every
  few seconds and each attempt starts a process. After a failure it answers the
  session's messages with that failure for 1 second, doubling to 30 seconds. The
  next message then tries again.
- A message that a daemon takes ends the pause, and so does a Resume that a
  person presses. That a daemon started does not: one that is gone again before
  it takes the message counts as one more failure. A Resume that a person presses
  does not wait for the pause, and neither does a scheduled start.
- Messages that come while a resume runs for another one share its outcome. They
  start no daemon of their own when it fails.
- Every client that has the session open is asked to read it again once a daemon
  serves it. After a forced stop, reading that session gives a client that stayed
  connected all along its controls back for that session alone; reads of other
  sessions neither send a ping nor lift the fence. What the client sent before
  the stop is still refused: the hub first [waits for the client to answer a ping](../../cmd/evener-hub/app_sources.go),
  and only what comes after the answer counts as sent since.
- The cause may never pass, for example when the session's working directory is
  gone. The person can take the message back between two attempts: the browser
  keeps its Edit and Remove, and the iPhone offers Discard on touch and hold.
- A session that waits for a person keeps its fence, and the hub reports its
  messages as blocked: it was force-stopped, its daemon must be restarted, it
  runs an [ACP harness](acp-harnesses.md) that is disconnected, it is a delegate
  of such a session, or the session it moved to was stopped.

## iPhone workspace

The Swift client persists the draft for each hub and conversation on the phone.
Its mutation outbox records the identity of submitted input. On reconnect,
the app reconciles an uncertain send against the hub before dispatching more
work. Reopening a conversation restores its draft and reading position.
If the phone cannot read a saved draft or queue, the app preserves the
original record and retries when it returns to the foreground or reconnects.
The composer resumes editing once the draft is readable. The app acknowledges
a new queued send only after it can save it alongside the existing queue.
When submitting a draft, the Swift composer saves a submission identifier with
its contents. The outbox records that identifier in the same write as the
message. If clearing the draft fails, reopening recognizes the handoff even
after the row settles. Typing the same message again starts a new submission.

The Swift composer takes a message before the app has read the session on
the current connection: on first open, and after a reconnect, a resync or a
return from the background. Send records it at once as a provisional outbox
row against the identity the phone shows (a held thread, else the saved
checkpoint, else the bare ref) and the transcript shows it as sending. It
holds every later message on its session until the mutation runtime's own
settle read binds it: the read's identity, and the verb the composer's send
gate chooses from the read's status and capabilities (send, queue behind the
working agent, or resume). A message written against an instance that has
since restarted, or that the session cannot take, never leaves the phone; it
waits with the refused messages, saying why, for the person to edit or
discard. A Stop holds provisional rows exactly as it holds other unsent ones.

Each authoritative read of an open conversation on the iPhone also retires the
copies accepted before that read started which it does not name. A read of only
the changed rows counts the rows the phone holds as named.

When the settle read finds that the session was deleted, no later read can send
or settle what the phone still has for it. Every such message then waits with
the refused ones, whether it was unsent, sent without an answer, or accepted and
not yet recorded. One that had gone out keeps its uncertain delivery.

When the hub cannot read the session's history, the app reads again by itself
and the messages keep waiting. The first read that lands sends what was unsent
and settles what had gone out. Until then the row of an unsent message says that
the conversation couldn't load, and one that had gone out keeps its uncertain
delivery. Each offers Edit and Discard the whole time, so a history that stays
damaged holds nobody's text. A message in the session's own queue remains the
daemon's.

The share extension saves text, links, photos and files to the App Group.
If another sheet is open, the destination chooser waits until the reader
closes it. Choosing Later keeps the items available from the Board.
The reader chooses a destination hub and a new or existing draft. The app
appends the share to that draft and persists the result before clearing the
inbox item. If the write fails, the share remains available for another attempt.
An interrupted delivery resumes with its original draft. If that pairing was
removed, the reader can choose another destination after the saved hub list loads.

The update from the WebKit-based iPhone app starts with fresh Swift stores for
pairings, drafts, pending input and incoming shares. It leaves the previous
client’s local records in place. Before updating, reconnect the previous app
and confirm queued messages in the hub transcript or daemon queue. A
delivery-uncertain message may have reached the hub. Check there before
resending. Copy remaining draft text and finish pending shares. The New Session
prompt and ordinary unsent attachments are held in memory, so copy the prompt
and keep the original files before closing the previous app. Attachments in a
persisted outbox record stay with that record. After updating, pair the same
hub in the Swift app to access its recorded sessions.

After an automatic update, testers who need the previous app’s local queue can
open Evener in TestFlight and use **Previous Builds** to install the WebKit
build over the Swift build while it remains available. Keep Evener installed
through both updates so its app container stays on the phone. If the previous
build opens to a blank screen, dismiss Evener in the App Switcher and reopen it.
Open the same hub to inspect the messages and attachments, then return to the
current build. [Apple’s TestFlight guide](https://testflight.apple.com/)

## While the session's machine is away

A hub that has no channel to the session's machine refuses a message by name:
not accepted, to be retried automatically. It answers the same when the channel
goes while it is still preparing the request. Nothing went to the machine, so
the client keeps no evidence of a delivery. The message stays an ordinary
unsent one with its Edit and Remove, and the client offers it again, in order
with the messages behind it, until the machine answers. If the session has
stopped by then, the message resumes it like any other.

A message is delivery-uncertain only once its request was on the way to that
machine and no answer came back.

## A Stop with no answer

Stop ends whatever its session runs; its request names no turn. A Stop that goes
out again therefore must not reach a turn that began after the press. The
browser and the iPhone app keep in memory which turn ran when the
person pressed Stop, and compare it with the next live read:

- The same turn runs: the Stop goes out again under its own id.
- No turn runs, but the read shows the stopped turn unfinished in the history or
  as pending input: the daemon has just started and is about to run it again, so
  the Stop goes out and ends it.
- Another turn runs, or the stopped turn is over: the Stop settles and nothing
  goes out.
- The client does not know the turn: the Stop settles, unless the person pressed
  its **Retry** in the browser. That is a new press, so the Stop goes out at the
  next live read whatever runs then, and is meant for the turn the page showed at
  the Retry from there on. Otherwise the person sees whether a turn still runs
  and can press Stop again.

The turn is not saved, so a Stop with no answer does not outlive the app: after a
restart of the app or a reload of the page its turn is unknown. It is also
unknown when the client had not seen a turn at the press, and to another page of
the same browser: when that page reads the session first, it settles the Stop. A
Stop that never went out, such as one pressed offline, goes out at the next live
read whatever runs then. While the connection stays up, a Stop whose request
timed out goes out again under its own id without a read before it.

## A Stop whose session has no daemon

A Stop that went out and got no answer keeps its place in front of the
client's later messages until its outcome is known. When its session's daemon
has died, no daemon can answer, and only one of those messages would start one.

- The browser and the iPhone settle a Stop that has an unsent message behind it
  when a read establishes that no daemon runs the session: its
  status is `notLoaded` and its
  [serving facts](history-content.md#serving-facts-and-status-comparison) name
  the saved index without a fallback reason. The messages behind the Stop go out
  as they would after its answer.
- A Stop with nothing behind it stays while the client knows its turn, and is
  not sent to the stopped session: there is no turn to end, and a Stop must not
  start a daemon. By itself it also causes no further reads. The session's
  unfinished turn runs again when the session next runs, and the client sends
  the Stop once on its next live read, which ends that turn. A client makes that
  read when the hub asks for one, when it opens the conversation and when it
  reconnects. A message written in the meantime makes the client read the
  session again and settles the Stop as above.
- A Stop whose turn the client [does not know](#a-stop-with-no-answer) settles.
- What the Stop held stays held, and the Stop epoch stays where the press put it.
  A held message that the person sends counts as a message behind the Stop.
- Any other read leaves the Stop in its place, because the daemon may still run:
  one that failed, such as for a machine that is away; saved history that stands
  in for a failed live read; a session whose daemon must be restarted; and a hub
  that sends no serving facts.
- Settling the Stop resumes nothing and passes no resume fence. A session that a
  person must resume keeps its messages waiting for that.
- The daemon may have died before it recorded a Stop that settles this way. Its
  unfinished turn then runs again ahead of the message, and a new Stop ends it.
- Only a Stop settles this way. A message or a note save asks for something that
  is still to be done; see the next section. A Clear leaves the line; see
  [A Clear among a client's messages](#a-clear-among-a-clients-messages).

## A message whose session has no daemon

A message can be on its way when the hub or the session's daemon goes. Its
outcome is then unknown, and while no daemon runs the session no later read can
tell: only a request starts one. The browser and the iPhone
therefore send the original again when a read establishes, as for a Stop, that no
daemon runs the session. A note save goes the same way. A Stop does not: it waits
as [described above](#a-stop-whose-session-has-no-daemon).

- A message the read names is settled and not sent.
- The original keeps its id and its place before the later messages. The hub
  starts the session's daemon for it, and the session's journal knows the id: a
  message it already accepted gets its recorded answer, and any other runs once.
  This also holds when the first request arrives after all.
- When no answer comes again, the client waits before it sends the message once
  more: 1 second, then doubling to every 30 seconds, for as long as it is
  connected and whether or not a screen shows the session. The browser starts at
  2 seconds and doubles to a minute. A client neither reads nor sends once
  nothing is uncertain.
- A Stop pressed after the message wins, also one that got no answer itself. On
  the iPhone the message is held like the others of that Stop, with **Send now**
  and Discard. In the browser it stays delivery-uncertain with its Edit
  and Remove, and the messages behind it go on. In the browser, ending the
  session counts like such a Stop: nothing written before it starts the session
  again. A discarded or removed message never goes again.
- A session that a person must resume keeps its messages until then, the
  uncertain ones too. A deleted session refuses the message and starts no
  daemon.
- Any other read leaves the message delivery-uncertain, because a daemon may
  still run and answer. The client reads again after the same pauses.

## Owners and checks

- Shared policy and composition: `appwire-client/typescript/state/mutation` and
  the shared composer helpers. These do not authorize transport.
- Browser transactions: `cmd/evener-hub/frontend/src/stores/mutationOutboxIndexedDB.ts`.
- Browser identity checks, dispatch and resume-retry pacing:
  `cmd/evener-hub/frontend/src/stores/threads.ts`.
- Projection and presentation membership:
  `appwire-client/typescript/state/mutation/pendingMessages.ts` and
  `composer/queue/pendingTurnsStore.ts`. Presentation filtering does
  not change submission routing.
- Input a stopped session holds: `ReadPersistedClientMutationProjection` in
  [`agent/session_client_mutation_persist.go`](../../agent/session_client_mutation_persist.go),
  stamped on the saved read by `stampUnfinishedInput` in
  [`cmd/evener-hub/app_threadread.go`](../../cmd/evener-hub/app_threadread.go).
  Its check compares the projection with a restored session at each crash point.
- Pane lifetime and durable recovery owner: `composer/sourceState.ts`.
- Controls: `transcript/messages/PendingRowStack.tsx` (the transcript's
  pending rows) and `composer/Composer.tsx`, joined by the restore seam
  `composer/queueRowInsert.ts`.
- Decisions both controls share (selection capability gate, store dispatch by
  route, changed or already-sent recovery refusals): `composer/submitProtocol.ts`.
- End-to-end component checks: `composer/Composer.queuedMessages.test.tsx`, using
  the real composer, stores and IndexedDB adapter with external transport and
  browser-platform seams.

Paths beginning with `composer/` or `transcript/` are under
`cmd/evener-hub/frontend/src/panes/session/`.

### When to read the browser queue

Keep the thread subscription in `composer/queue/pendingTurnsStore.ts`
alive even when the pane closes. A remote queue change or a lifted
resume restriction can require work before anyone opens the pane.
Refresh the local view on first acquisition and when any of these
inputs change for the session.

- The thread ID or instance ID changes.
- The queue revision changes.
- `resumeOnlyFoldable` changes or the ref gains or loses mutation
  authority in `mutationAuthorityRefs`.

The persistence feed handles durable changes, including receipts and
other tabs' writes. A change to recorded turns can prove delivery.
Remember the IDs before history can trim them. A streamed reply
changes only the displayed text. It gives no reason to read IndexedDB,
scan history, visit unrelated sessions, or refresh pending rows.
Keep this distinction in the observer. Polling would delay real
updates and keep reading unchanged data.

Run `composer/queue/pendingTurnsStore.readCount.test.ts` with the real
adapter. After setup settles, replay zero, one, and ten `overlay/delta`
chunks with and without a pending message. Advance the fake clock
65 ms per chunk so batching can't hide reads. Check that the store's
display text grows from zero characters to one, then eleven. Expect
zero mutation transactions in all three samples. Check that a real queue change still reaches the
store and a recorded message retires its pending copy. Exercise
`stores/threads.resumeFences.test.ts` under the frontend's `src/` too.
A parked message must go out once when the session resumes. These
counts measure database access. Measure typing latency or browser CPU
separately.

### Test an edit while storage is busy

The two-offline-edits case in `composer/Composer.queuedMessages.test.tsx`
holds the completion of the second edit's IndexedDB transaction. Keep
the real stores, editor, and adapter. Script the transport. A click
can return before the async handler publishes the pending rows and
activates the edit. Seeing the text alone proves too little.

1. Activate the first edit, settle the projection, arm the write hold,
   and click **Edit message** on the second row. Wait for `hold.reached`
   inside `await act(async () => { ... })` so React owns the intervening
   updates. Flushing the projection here would wait on the very
   transaction the test still holds.
2. Type ` newer` during the hold. Release it inside a separate `act`.
   Wait for the merged text and flush the projection outside both
   scopes with `flushPendingTurnsProjectionForTests()`.
3. Check the stored text (`first newer\n\nsecond`), the first recovery
   as the sole owner, and an empty outbox. Reconnect, send once, and
   verify one matching payload and removal of the first recovery.
4. Before teardown, call `outlastEmptyFlushRoundForTests()` and then
   `flushPendingTurnsProjectionForTests()`. A delayed IndexedDB
   notification can start a final refresh after the last assertion.

Keep the strict console and `act` guards. A sleep, a longer timeout,
or a console mock can hide an escaping update. To reproduce the race
from issues #4942 and #4998, run the named case under load from
`cmd/evener-hub/frontend`. This Bash loop reports failure if any
worker fails.

```bash
file=src/panes/session/composer/Composer.queuedMessages.test.tsx
name='^two offline edits consolidate one durable owner and preserve typing during commit$'
pids=()
for worker in 1 2 3; do
  (
    for run in {1..20}; do
      ./node_modules/.bin/vitest run "$file" -t "$name" || exit 1
    done
  ) &
  pids+=("$!")
done
failed=0
for pid in "${pids[@]}"; do wait "$pid" || failed=1; done
test "$failed" -eq 0
```

When changing the test, first reproduce the unexpected React update
on the affected version. Keep the output of each run and check that
the case actually ran. A setup failure tells you nothing about the
race. Even sixty passes can miss an intermittent failure. Run the
whole file and the frontend checks as well.

See [S03 and S11](subsystems.md), the [iPhone app guide](../../ios/README.md),
the [web guide](../web-ui/README.md) and the historical
[Stop/outbox design](../design/stop-cancellation-outbox.md).

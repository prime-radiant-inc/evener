# History content selection

The existing AppWire `thread/read` and `thread/turns/list` methods let a client
choose which transcript content it receives. Every inclusion flag defaults to
true. An omitted flag and an explicit `true` select the same view.

| Flag | Content |
| --- | --- |
| `includeConversation` | User and assistant messages, including human steering |
| `includeThinking` | Reasoning items |
| `includeToolCalls` | Tool invocations, arguments and results together |
| `includeToolCallIntents` | Explicit tool descriptions |
| `includeSystemMessages` | System messages and non-human steering |
| `includeDiagnostics` | The detailed `thread.evener.diagnostics` object |

With tool calls excluded and intents included, a described tool stays in its
existing `commandExecution` slot with its identity, description and lifecycle
metadata. It has no arguments, output, error, images or raw tool state. Tools
without descriptions produce no intent row. Including calls and intents keeps
one item, with the description on the call. Excluding intents while including
calls omits the description field; arguments remain intact. Selection is a
bandwidth and presentation control, not a security redaction boundary.
Responses reasoning stored solely as provider metadata leaves adjacent assistant
text in one visible row.

For conversation-only reads, send `includeConversation: true` and set the other
five flags to `false`. Send the same options on older-page requests and on
refresh/reconnect reads. Metadata-only reads can use `includeTurns: false` with
`includeDiagnostics: false` to avoid fetching detailed diagnostics before a send.
Metadata-only reads and mutation relay setup preserve any existing subscription's
history selection and live overlay identities. Use an `includeTurns: true` read
to establish or change the history view.

The public `itemLimit` counts selected items. The server fills a selected page
across complete indexed source windows, skipping excluded content before applying
the public count and byte limit. It does not return empty intermediate pages
just because a source window contains only excluded items. An empty older cursor
means no older selected items remain. The usual single oversized-item exception
to the soft byte limit still applies.

Opaque cursors bind the selection, requested Ref/ThreadID target, source snapshot,
boot generation and epoch. Older-page requests retain the read's target fields.
Selected continuations use snapshot-fenced positional paging, so remote cursor
cache eviction does not invalidate an unchanged conversation. Changing any selection
flag requires a fresh latest read; reusing another view's cursor returns
`transcriptItemCursorStale`. Filtered snapshots have distinct opaque incarnation
identities, so clients' ordinary history replacement rules also separate views.
A held snapshot from another selection receives a replacement read, never an
incremental change set. Changed older items and turn status/version/usage remain
in `changes` when a smaller selected window drops them from the source's latest
window.

A window reports turn completeness from logical turn membership, not physical
adjacency: the index's item pages stamp each item's earlier/later flags from its
ordinal within its logical turn (`Index.span` in
[`internal/transcriptindex/window.go`](../../internal/transcriptindex/window.go)),
so a turn a later entry reopens reports completeness at its fragment boundaries
even when its fragments are not physically adjacent. A window holding only a
later fragment of a reopened turn therefore reports that earlier items of that
turn exist, and the omitted leading fragment gets a recovery cursor instead of
a false completeness claim.

Selection also applies to the subscription established by a read: history
updates, overlay items and their deltas use the same view. Lifecycle, status,
capabilities, queue state, delivery receipts, mutation authority and recovery
notifications remain available. History updates with no selected items still
advance the snapshot. A resync requests fresh history without retiring active
stream identities, so a failed refresh can continue receiving their deltas.
Overlay reset/end notifications still clear live state; successful subscription
replacement seeds identities from the new snapshot.

Each downstream subscription generation owns its selection and selected overlay
identities. Metadata reads and mutation relay preparation wait for overlapping
history responses to commit or abort, then preserve that resolved view. The wait
runs after preparation releases source ownership locks; mutations dispatch only
after preparation succeeds. A failed refresh preserves the previous view and live
overlay identities while still delivering daemon recovery notifications. Capture
rollback restores the previous owner and its filter; unsubscribe disposes of both.
Hub relay reads and feeds remain complete, so a compact client cannot hide data
from a full client sharing the same source.
The shared adapter in `internal/apphistory` and registration in
`internal/appserver.HandleThreadHistory` serve both Hub and daemon APIs.

Clients retain their own cached windows and drafts. The server owns selected-page
construction and history fencing; after a stale cursor, a client refreshes the
latest selected window without discarding unsent work. Source/index repair and
transport recovery remain owned by their existing subsystems.

## Transcript storage and recovery

Each persisted history has one authoritative file at
`<state-dir>/sessions/<id>.transcript.jsonl`. A writer appends plain v2 JSONL.
At rest the same path can hold a [seekable archive](../internals/transcript-archive.md)
of those exact bytes. The installed hub automatically compresses eligible
histories after at least an hour without writes. It revisits older sessions
and skips families that may still have a writer. If a file has an access
control list or other metadata the hub cannot preserve, the hub skips just
that file before scanning its records. Skips leave the batch's compression
slots available for other histories. A busy session can keep
adding delegates while unrelated idle histories compress. A missing API log
does not block compression. Archiving a session in navigation does not convert
the file.

After a hub restart, an older session server keeps the sessions it names or
registers and their delegates plain until it exits. Unrelated idle histories
can compress even if they were created after that server started. Servers
that advertise coordinated transcript writes use the usual writer locks
across versions. The hub revisits skipped histories automatically.

A family includes a conversation and all its subagents, even across
projects. A subagent that failed before launch and left no session files
doesn't hold up the family when the journal confirms it can never resume.
An unexplained missing session still makes the hub wait.

If the same account runs another hub from a different executable, compression
waits for it to exit. Separate state directories can still point to the same
projects. Running both hubs from the same installed executable avoids this wait.

If the hub cannot verify the installed executable or rule out a writer, it
leaves the history alone and checks again later. The hub considers idle
histories of every size and keeps the verified archive if it uses no more
disk blocks than the original. No migration command is needed.

If your store contains archives, roll back only to a release that can read,
resume, restore and delete them with compression off. The reader must support
the full seek table and preserve Apple provenance when restoring tagged files.
Version 0.3.79 cannot restore those tagged files.

History pages, indexes, search, forks, attention checkpoints and recorded images
read the same logical JSONL. In `evener doctor sessions`, `transcript_bytes`
counts JSONL bytes and `last_activity` uses the same open file's modification
time. A replacement preserves item identities and logical
byte offsets but changes the file generation. On `transcriptItemCursorStale`,
refresh the latest page with the same selection and keep the draft.

Use [`read_transcript`](../tools/transcripts.md), `doctor_evener` or
`evener doctor transcript` to inspect a saved session. Even `format: "jsonl"`
on `read_transcript` returns selected records. Like `--export-atif`, it is a
derived view. Live hooks receive the plain `transcript_path` when persistence
is on; after close, a raw file reader cannot infer the encoding from the suffix.
Absolute job output references keep their original paths.

`--export-atif` applies the process umask to new exports. Replacing a writable
regular file preserves its permission bits. The exporter refuses symlinks and
transcript filenames and replaces the output atomically, leaving other hard
links to the original file intact.

- **Missing search results:** `find_session_transcripts` can match metadata
  without reading the file and skips unreadable content. Hub message search
  keeps the last good hits on a read failure but clears them for an empty or
  unsupported plain transcript. Check the session directly.
- **`ErrArchiveRead` (cannot read transcript archive):** Evener could not read
  or verify the archive or a requested frame. If the header names a different
  session, Evener refuses to use those records for the requested session.
  Check that the correct file was restored at that path. If the damage affects
  only a later frame, other pages may still work.
  A damaged frame can surface as `corrupt_child_transcript` on delegate restore
  or HTTP 500 on a local image read. Preserve the file; rebuilding an index
  cannot recover damaged bytes. An empty file reports `ErrMissingHeader`.
- **`ENOSPC` on resume:** opening a writer needs room for the full plain file
  alongside the archive. If reservation fails, no writer opens and the archive
  stays readable. Free space and retry resume. For failures after append starts,
  see [write recovery](#summary-failure-diagnostics).

## Outline history reads

A transcript read can ask for outline rows with `itemsView: "outline"` on
`evener/thread/history/read` and `evener/thread/history/turns/list`. The
serving peer advertises `HistoryOutlineV1` in its initialize response features,
and a client uses that flag to choose the requested view; a hub forwarding an
explicit outline request to a source that does not advertise it fails with a
typed unsupported error. A hub forwarding a full or fragment read to a source
without the feature clamps it to the 40-item page limit. An outline row keeps
its identity, lifecycle and scalar fields, replaces stripped bodies with
`bodyOmitted` and `bodyBytes`, and carries `outlineMeta` with the display
summary the collapsed row needs (`summaryTarget`, `summaryDetail`, watch
records, first substantive line). A stripped shell row whose output carried a
background job receipt keeps that bounded receipt (its `running in background
as job_…` or `still running as job_…` footer) as `output` while `bodyOmitted`
stays set, so the collapsed row can resolve its job until the full body
hydrates on expansion. A file tool's `summaryTarget` is a workspace
path only when the call named one; a call whose arguments the daemon could not
read leaves it unset rather than naming the tool, so a collapsed row never
offers to open a file the call never named. A stripped `use_skill` call keeps
the skill name in `summaryTarget` and its optional document in
`summaryDetail`; a stripped `memory_read` call keeps its scoped page path
(`scope/file_path` for a known scope, otherwise the bare path) in
`summaryTarget`.

`evener/thread/history/items/fetch` returns the bodies of the rows the view
stripped. A successful fetch reports a row the snapshot no longer holds in
`missingPositions` and a row the batch bounded out in `remainingPositions`,
alongside the items it served. A fetch naming a different incarnation than the
request fails with a typed stale error, and a body the daemon cannot serve
fails with a typed unsupported error instead of an empty body.

`deltaOnly` responses name only the rows that changed since the snapshot the
client held, which the request names in `heldSnapshot`; a client merges them
into the history it holds. `replacedHeldHistory` marks a full window that
replaces the held history even under an unchanged identity. Both are gated by
boot generation first and epoch second: a read from an older boot or an older
epoch is discarded, while a restarted daemon's newer boot is applied even when
its epoch restarts. A saved-index fallback stays additive to held history even
when it names a replacement window. Ephemeral flush rows are re-delivered by
every read and are never persisted; a read that advances the snapshot drops
the previous copy.

A session's own daemon and the hub beside it send a read's answer after every
update the answer contains and before every later one. A hub that forwards the
read to [another machine's hub](remote-sessions.md) gets answers and updates by
separate paths, so later updates can reach a client before the older answer.
The web client therefore keeps what arrives during a read.
A `history/updated` of the answer's boot generation, epoch and incarnation with
a greater `snapshot.length` is not in the answer. Once there is one, it folds
everything that arrived during the read onto the answer in order, except the
updates the answer contains and text appended to a live row that began before
the read. Rows merge by version, so a repeated row changes nothing. Without such
an update the answer alone stands. An answer from saved history gives no order
against live updates and drops them. The shared rule is `notificationsPastRead`
in the [reducer](../../appwire-client/typescript/reducer.ts), ported to the
iPhone app's [reducer](../../ios/Packages/EvenerKit/Sources/EvenerCore/Thread/ThreadReducer.swift).
When the connection changes or notifications are lost during a read, rows can be
missing between the updates and the answer, so the iPhone app folds none of them
onto it.

An outline read trims `thread.evener.diagnostics` to the fields outline clients
read: live daemons return `commands`, `tools`, `plugins`, `skills`, `turnSlots`,
and non-terminal `delegates`, omitting terminal `delegates`, `jobs`, `watches`,
`mcp`, `hookEvents`, `agents`, and `skillDiagnostics`; saved outline
reads skip persisted delegate history while still attaching `skills` when
present. Full delegate, job, and watch history stays on the
[session activity](session-activity.md) reads.

`transcriptindex` schema version 9 stores the outline sidecar the view serves.
A stored outline belongs to the projection that produced it, so a projection
bump that changes a stored outline rebuilds the index from the journal
and transcript instead of serving the older row. The whole index is derived:
a read that meets damage, through any view, has it thrown away and rebuilt.
Damage is a record or a string it names that is blank or lies past what the
index counts, and a call id other than the one in the transcript entry it was
taken from, without which a finished command would go on running. What an
interrupted extension left past those counts is none: the next one takes the
index up where they end. The table that finds a turn by its id is replaced on
its own when it is full or unusable. If the new table cannot be filled either,
its file is removed and the update fails with that error; the next update starts
from the committed index again. A live session's read waits for the rebuild and
answers; a hub's read of a saved session answers `transcriptIndexRebuilding`
while its background repair runs. The transcript itself is only read.
When the serving peer omits `HistoryOutlineV1`, a client asks for a full or
fragment read instead of an outline view. After a resync that window names no
changes to the older pages the iPhone holds. They stay on screen while the phone
reads them again and merges what changed in place, and the reread stays owed
until it succeeds. Where the peer has outlines, the `deltaOnly` read since the
cut before the missed frames names those changes, and a full read for message
reconciliation does not stand in for it. A hub forwarding an outline request
to a source without the feature fails with a typed unsupported error rather
than a silently full payload, and it clamps full or fragment forwards to the
historical 40-item window; a direct legacy daemon without the feature serves a
full window.
The hub returns that refusal even when the first read could not route the
session and only a roster refresh found its owner. For a subscribing read, any
other error that owner answers with, such as an index it is rebuilding, reaches
the client too, which then reads the full view or retries and keeps its
subscription. A read without a subscription falls back to saved history on
those errors. Saved history also answers when that owner disappears before the
retry or no daemon serves the session.

## Manager bounded transcript reads

Manager `read_transcript` hub reads add a compact, non-subscribing view over the
same live and saved history owners. A request selects one turn window: latest,
one exact turn, a bounded forward window since a turn, or a bounded backward
window before a turn. Exact `itemTypes` filtering happens before the per-turn
item cap; `messages` selects user messages, agent messages and human steering
according to recorded source metadata. A window has one content filter: a
request that names the coarse `messages` selection is translated into that
exact `itemTypes` predicate, and any other coarse combination is refused typed.
The legacy global selection never re-pages a window. Message and tool-output body bounds apply
without removing item identity or lifecycle metadata.

The existing history packer owns both ordinary and Manager views. Its Manager
mode measures complete encoded fragments under the requested content budget,
with a 16 KiB floor and headroom below the outer 256 KiB tool-result cap. It
keeps at least one bounded fragment, trims only whole turns in the window's
direction, and limits cursor-bearing item lines to ten. Each affected turn has
one aggregate record separating items excluded by type, withheld by the item
cap, truncated beyond that cursor limit and elided by the content budget. The
record names whether to continue within the same view or re-read a wider view.

Clear keeps the workspace ref but starts a new session. When a local live read
names only the ref, the hub uses the responding session's journal for saved
titles and turns. An explicit thread ID still selects its own journal.

The replacement's metadata records the ref it took over (`workspace_ref`)
before the daemon moves its rendezvous marker. Every replacement keeps that
record, so a conversation is the session that opened it and all that claim its
ref, and the newest claim says which one answers. A daemon that resumes the
replacement serves the same ref, so a conversation stays cleared through a
daemon exit, a crash and a hub restart.

One function decides which session is current (`conversationSessions` in
`cmd/evener-hub/internal/hubcore`): the one a live daemon serves the ref with,
else the newest saved claim. Reads by the ref, or by the ref and the thread ID
it repeats, resume, fork, rename, the Board, the thread list and messages from
other sessions all reach that session, and a message is refused for age by that
session's age. A cleared session has no row and no search result of its own;
its journal stays on disk and readable by its thread ID. A replacement that was
cleared in turn also stays readable by the ref its own ID forms, as history
only: a resume under that ref starts the newest session. Deleting the
conversation, by its ref or by the ID of the session that answers for it,
removes every session it moved through; deleting a replacement that was cleared
in turn removes that session alone. A question about what one
session recorded, such as the receipt of a message, the outcome of a scheduled
run or the rest of a truncated item, names that session and is answered from its
journal, also when the ref repeats the ID.

A claim is worth nothing while another session serves the conversation. When a
Clear is abandoned its claim is withdrawn; a withdrawal that the disk refuses
stands in memory and is repeated when the daemon stops. A daemon that resumes a
session withdraws the claims that would outrank it, which covers a daemon that
died between the claim and the swap. A claim whose session still has a live
process is left to that process.

A daemon can also die after the swap and before it announces the replacement.
Its marker then names the replacement, so the hub reads that session's record
before it tells subscribers to read again. Subscriptions belong to the ref or
thread a client named, not to the session that answers. Whatever the hub itself
tells the readers of a conversation, such as a resync or a new name, reaches both.
A new name for a replacement that was cleared in turn is news to the readers of
that session alone.

A daemon from before `workspace_ref` drops the record when it resumes a
replacement and saves it. The conversation then returns to the newest session
that still claims it, or to the one that opened it, and stays there; the
replacement keeps its content under its own row. A daemon that withdrew the
older claim at each Clear leaves the sessions in between with rows of their own.

For a remote `thread/turns/list` window with `itemTypes: ["messages"]`,
the controller asks the owning hub for that page directly. It forwards the
selector and byte limits for the latest messages and for earlier pages.
The owner can answer from live or saved history. A successful window needs
neither a roster query nor a separate thread read. A versioned request for
serving facts still opens with a windowed thread read so that older hubs
can supply the latest execution turn ID. Truncated items with fetch cursors
still use the retained item store.

For live message pages the owning hub requests conversation content from
the daemon. The controller also forwards this selection when it needs a
snapshot from the owning hub for serving facts. Saved reads retain the
attachment roots and skip skill discovery for these requests, even when
a live read fails or returns an empty window. The daemon omits diagnostics while
retaining in-progress messages and the live keys for merging tool updates.
The index uses stored outlines to
identify large excluded items without loading their journal bodies. It reads
selected messages in full, including human steering. The transfer keeps the
type and position of each excluded item so the hub can count omissions and
page through interleaved turns. The hub owns truncation and fetch cursors.
Ordinary thread reads and subscriptions keep their own content selection.

Each hub logs a cursorless message window taking at least 500 ms. Compare
`total_ms` with `source_ms` across `attempts` to separate the hub's own time
and retry waits from time awaiting the remote hub or daemon. Source timing
covers initial requests and retries. It excludes older-page recovery reads.
Source counts include incoming turns and live overlay items. Returned counts
cover the packed turns. Both count inline body bytes and exclude attachment
arrays, the thread envelope and wire framing. These measurements
contain no session identifiers, message text or error details.

Window and item cursors are hub-owned and bind the requested ref, source
incarnation and projection. The client sends the requested ref with a cursor,
and the hub checks that binding. A saved item's retained entry also records
the session whose journal supplied the item. A local fetch opens that
journal, a forwarded fetch names it to the owning hub, and the requested ref
still selects the owner. A read that named no thread of its own records none, so
its fetch stays ref-only and the owning hub resolves its stable ref itself —
including a cleared ref onto its replacement. Window continuations retain
the original selection
and bounds. A settled truncated item can carry a version-fenced fetch cursor.
Before measuring or truncating a Manager window, the hub applies its visible image
and file-route enrichment once and retains that exact canonical item JSON in a
bounded least-recently-used byte store. Fetch responses slice only those retained
bytes and return base64 ranges plus another cursor until complete, regardless of
whether the item came from a live daemon, saved index, compatibility read or
remote source. The source is still re-read on each fetch to enforce reachability
and version fences. Eviction or hub restart returns the typed stale result instead
of reconstructing bytes from mutable files or routes. A remote item beyond the
ordinary translated read's reach returns `fetch-unavailable-remote`.
Older daemons receive only a legacy latest-page read: the hub applies the same
packer, refuses other window forms with a typed upgrade path, and pages
compatibility fetch recovery backward only when that daemon advertises
`PageBefore`.

A cursor mismatch refreshes the view. A changed reachable item reports its new
version. A remote or compatibility item outside the bounded recovery path reports
the named degradation instead of returning partial bytes. These recovery reads
do not change the ordinary client subscription or its selected history view.

A window continuation keeps the resolved logical turn range it was minted for:
`resolveTranscriptWindowContinuation` in
[`cmd/evener-hub/transcript_window_continuation.go`](../../cmd/evener-hub/transcript_window_continuation.go)
carries a whole-turn continuation's range in its resume window and validates it
against the cursor's anchor, so turns an earlier page withheld upstream of the
page it served are re-covered by the resumed range rather than lost. Position
slicing applies only to a cursor that resumes inside one turn (an intra-turn
cut), because physical positions do not order interleaved reopened turns like
their logical turns. An empty-range digest is valid only when the whole
resumed range is known empty — a candidate in it fails the cursor stale — and
a range that still withholds turns upstream stays open so the packer can
continue from them.

## Serving facts and status comparison

`evener/thread/history/read` and `evener/thread/history/turns/list` take the
existing read and page parameters and add serving facts to their results.
The shared browser/native client and the iPhone upgrade history requests to these
methods. A hub that does not know them is asked with the plain ones for as long as
that connection lasts; the next connection may lead to an updated hub, which is
asked anew.
Manager history reads use them too. Content selection and subscription rules
above are unchanged.

```mermaid
flowchart LR
  Source[Serving daemon or saved index] --> Cut[View, frontier and serving facts]
  Cut --> Wire[Versioned AppWire history response]
  Wire --> Client[Shared client validation and cache]
  Client --> Merge[Range replacement or fallback accumulation]
  Merge --> Model[Owner-bound history and finite page observations]
  Model --> Checkpoint[Validated checkpoint]
  Model --> Cache[Atomic rows, omissions and coverage]
  Cache --> Restore[Committed observations sampled before bodies]
  Restore --> Model
```

The serving source captures the evidence with its view. Routing carries that
evidence to the client, which selects a merge policy without declaring freshness.

| Field | Meaning |
| --- | --- |
| `servedFrom` | The branch that supplied this view, `live-daemon` or `saved-index` |
| `fallbackReason` | Saved history followed an attempted live read, `live-read-empty` or `live-read-failed` |
| `asOf` | RFC3339 observation time, not a freshness verdict |
| `latestExecutionTurnId` | Newest recorded execution in the serving view, even on an older page |
| `instanceId` | Live session instance captured with the serving cut, absent on saved history |
| `servingFactsUnavailableReason` | Why an older source could not supply serving facts |

For saved history, `asOf` is the file-stat moment whose observed length bounds
index catch-up. Later bytes need not appear in that view. The timestamp is not
request completion time and does not prove the running session is caught up.
Catch-up and projection share the sidecar lock, and the observed file identity
must match the served view. A replaced-file cut uses the existing typed
rebuild/refusal path rather than labelling replacement content with the old
file's observation moment.
For live history it is the live read's observation time. Remote hubs forward
the source's facts; a local roster or clock cannot fill missing remote facts.
An unreachable source remains an error, not a newly labelled saved response.
`older-source` names a peer reached through method-not-found degradation;
`source-unsupported` names a source that does not supply serving facts.

The caller compares a status read's `instanceId` and `activeTurnId` with the
history view's instance and `latestExecutionTurnId`. The history frontier is
not the last visible item or the last execution on an older page. An execution
can be recorded without visible items. Delivery-only and gap records do not
advance it. Missing frontier evidence means unknown, not caught up or stale.
These fields do not introduce a server-computed freshness verdict.

The live frontier's source of truth is the Session's commit-time stamp:
`Recorded && OriginalOrdinal == nil && TurnKind == Execution`. This includes
recorded-but-unsynced retained entries. Completion does not clear the stamp;
compaction replay copies, delivery records and gaps do not move it. Attach
seeds only an empty frontier from the constructor's validated transcript view,
and cannot overwrite a committed or pending stamp. Reopening a writer does not
seed it again. The stamp is an atomic turn-ID/sequence pair under the frontier
leaf: seeding stamps the pair, and each later first-record commit advances its
sequence. Only descendant installation consumes that process-local sequence;
event JSON and wire responses never carry it. The internal recorded hook is
composed with the external hook; its owned emitter delivers the first-record
refresh outside the append lock.
Construction-time first-record events wait for SessionStart publication without delaying the commit-time stamp or later runtime signals, and constructor failure or pre-start close drops held events and stops the emitter.
Close joins that emitter through the ordinary session lifecycle.

Root envelope refreshes sample `Session.LatestExecutionTurnID()`. Queue and
pending-mutation samples are ordered by the mutation-store revision they were
read at from the same committed snapshot, so an older in-flight sample cannot
restore a retired pending mutation after a newer refresh. Descendants
use a `Server.mu`-owned sampler registry bound to runtime incarnation, not just
session ID. A retained runtime owns its binding until release, before idle
reclaim or ordinary teardown; failed construction releases its binding too.
Installing a child's durable boot generation publishes through that runtime's
retained binding before input runs, outside `Session.mu`.
The descendant first-record consumer samples outside the projection gate and
`Server.mu`, then installs only if the carried registration and published
generation still match. Each immutable registry entry records its last successful
install pair, including the `SessionStart` bootstrap. An older sequence cannot
displace a newer installed stamp within that registration; equal stamps write
idempotently. A fresh registration's first install is independent of the row its
predecessor left behind. An old callback cannot write its retired frontier into
a replacement row; one beginning after replacement samples the replacement,
subject to the same ordering guard.
The cached-row install deliberately emits no notification: addressed metadata
reads see the new frontier, while existing subscribers retain their last full
row until a full read or a later `ThreadStarted` row. That subscriber lag is a
known cost, not evidence that the execution was unrecorded.

For a full Live read that allows saved fallback, the [hub](../../cmd/evener-hub/session_tools.go)
checks the returned turns for items without building a second page. No turns
or only empty, identified turn shells qualify as empty. A missing turn ID or
an unpositioned item stays on the normal validation path. An unchanged delta
does not trigger saved fallback.

On the versioned methods, live windows and normal saved browsing replace the
items in their returned range. Saved fallback windows accumulate without
erasing held history, including failed-live fallback whose daemonless identity
differs from a held live generation. Such a fallback retains the held live
identity rather than treating its daemonless token as a replacement. The phone
admits held history only for the same resolved thread and serving session,
even when a changed owner retains the same daemon instance.

A **successful** saved fallback carries `daemonless` even when ownership was
never resolved: the hub fell back after a live read failed for a reason that
says nothing about the owner, such as a relay outage or a deadline. On a success
that token is not proof the daemon is gone, and a client must not retire a
standing hold on it.

A **failed** saved read is the case that does carry ownership, and it has three
outcomes, not two:

1. **Established live owner.** When a live reply already answered and only the
   saved-history enrichment under it failed, the failure keeps that live reply's
   boot generation *and* epoch. The daemon that answered named itself, so the
   client retires the sequence it holds from a daemon that has been replaced with
   the replacement's own identity, not with a refusal to name one.
2. **Attested absence.** The failure carries `daemonless` with
   `absenceAttested: true`, on one of exactly two established facts. Either one
   roster snapshot, ancestry included, showed that nobody owns the thread; or the
   requested ref names a source this hub does not serve at all, in which case no
   daemon here could be serving it and no roster is needed — that holds even for
   a hub configured without one. The attestation is the hub's own account of how
   it knows, and it is what a forwarding layer checks before preserving a
   `daemonless` it cannot otherwise qualify.
3. **Unresolved ownership.** Everywhere else the failure carries
   `unknown-owner`: an incomplete scan, an unverified claim, a live or
   incompatible owner, unverifiable delegate ancestry, or no roster to ask. A
   `daemonless` forwarded from a legacy peer that cannot attest it is demoted to
   `unknown-owner` as well, because a peer too old to qualify its stamp leaves
   this layer no evidence it can rely on. `unknown-owner` is not a claim that no
   daemon runs; it is the hub saying it does not know. A failed read must never
   claim a daemon is gone, because the only evidence it has is that it failed.

The shared history reducer preserves higher item versions across overlapping
pages. `HistoryState.replacementScopes` records closed page intervals and their
observed snapshots under the containing history identity. Each scope also
records the entry ordinal its range end reached, because item versions and
range ends share that ordinal scale while an observed snapshot counts
transcript bytes. An older overlapping
page cannot revive an omitted key; disjoint older pages remain useful. These
observations survive validated checkpoints and cached records without advancing
`HistoryState.length`, the latest-window completeness watermark. An absent
scope field means no recorded page authority.

Every replacement bounds its own omissions by the highest entry ordinal the
response reported: a held item recorded after that ordinal survives, while an
item the response covered and did not return is omitted.

## Live message handoff

When a transcript entry replaces a live reply or communication preview, the
daemon publishes that entry in `history/updated` before sending the round's
`overlay/end`. Clients replace the preview by call ID or the stream by round
ID, so the reader sees one copy throughout. Only the end waits for publication.
New deltas and resets continue, and a round with no recorded replacement ends
immediately. A history resync replaces the overlay along with the recorded view.

A provider can give a tool call the id of a call in an earlier round. The later
call has its own live state from its start until its own result is recorded, also
when the earlier round's end reaches the overlay after the later call's entry.

A subagent that is used again, after its idle runtime was unloaded or its
session closed, continues the history its readers hold. The daemon's updates go
on from the last row it sent for that subagent, so they include the message the
subagent was given, although that is recorded before the new runtime's first
event. Readers keep what they hold and are not asked to read again. The
[history registry](../../server/thread_histories.go) carries that position from
one runtime to the next.

Recording an entry also drops the live fragments the daemon has yet to publish
for it. A reply recorded before its first fragment is published has no live
preview, and readers see it once, from `history/updated`.

The browser applies every `overlay/delta` as it arrives. For a Live session
held only in the background, each fragment updates the in-memory reply or
tool output. The first reader of the display turns gets all the fragments
received so far in one projection, even before a pane claims the session.
The browser reuses that projection for repeated reads of the same snapshot.

The cache keeps notices, not streaming text or tool output. When a delta
changes only a volatile entry in the overlay the cache just observed, it can
reuse the saved notice set. A notice change or a different starting overlay
requires a fresh projection. The cache still records current header metadata.

The first delta starts a 60 ms window for notifying the view. Later deltas
share that deadline; any other thread store change notifies the view
immediately. A render or a command during the window reads the latest state.

Offscreen rows share one scrollport width when the browser estimates their
heights during a transcript render. A resize can change line wrapping without
another transcript render, so later measurements and estimates use the live
width.

## Live overlay notice placement

An overlay notice belongs where its anchor places it: after the recorded entry
it follows, or after the prelude items when it has no preceding entry. The
shared projection retains a notice in the overlay while no held item precedes
its anchor and the loaded window starts after the transcript's first entry, so
the first visible turn never stands in for the notice's owner. A later page
that supplies the anchor's neighbor renders the notice once, at that neighbor.
A notice whose own turn is loaded or running renders without a recorded
predecessor, and so does a prelude notice once a source read or page names the
end of older history. A window whose oldest entry is 0 or 1 is not that proof:
a truncated read carries an older cursor for the omitted prelude, and the
notice waits for that page. A notice that names no turn is placed by its anchor
alone; a different turn running now does not adopt it.

The browser repository persists normal-page omissions only inside the original
wire interval. The cache commits rows, omission fences, certificates and header
observations together, preserving newer item versions and rows outside that
interval. Returned identities retain their cached version and richer payload
until the ordinary version merge applies. Accepted page writes retain their
range authority across later disjoint reads. Their commits cannot clear an
uncommitted latest-read suffix or
repair a refused extent beyond the page's upper edge. Local openings
and older-body continuations sample committed observations before reading
bodies, so an accepted omission also holds while its write is queued or
capacity-refused. Cached items newer than the observation remain readable.
Known positive identities and valid committed cached bodies
remain readable. A fenced old page cannot manufacture fresh coverage. A newer
committed certificate covering its whole range on the current baseline keeps
recovery settled. Otherwise the repository requests reconciliation, and a fresh
covering page restores durable coverage. Other generation, cursor and recovery
fences retain their existing behavior.

The legacy `thread/read` and `thread/turns/list` methods keep their old wire
shapes and stamps, including the misleading saved-window `authoritative: true`
and the old failed-live replacement behavior. Their exact-key cache allowlists
remain unchanged. New clients cache one legacy-mode transition per connection
only after typed method-not-found. Initial reads remain concurrent; already
in-flight probes fall back individually. Later calls use legacy methods directly
without another probe, and reconnect resets that cache. Old-source degradation
has no invented provenance or freshness.
Keeping both paths carries two response contracts and two merge policies;
remove that compatibility path only when legacy methods and their clients are
retired together.

## Older pages after a re-read

A client holds an unbroken run of rows down from the live end and one cursor
for what is older. A latest-window read that merges into held rows returns a
cursor of its own, for the rows below its window. One rule decides which of
the two continues
([`olderFrontier.ts`](../../appwire-client/typescript/olderFrontier.ts)):

- The held cursor, or the held end of history, continues while held rows reach
  further back than the window and the window's first row is one of them. It
  points below everything held, so nothing is loaded twice.
- The read's cursor continues when the window reaches at least as far back,
  or when a hub refused the held cursor. A hub names cursors for its own run,
  so a restart refuses every earlier one. A cursor counts as good until it is
  refused.
- The read's cursor also continues when the window has older history but its
  first row is not held: rows may be missing between the two. The held rows
  stay on screen, and the client sets their own cursor or end of history
  aside. Once a page reaches the newest row below the gap, the one set aside
  continues again. Gaps nest, newest first. Paging by position, for a saved
  view or for trimmed rows, starts above the newest gap.

A refused page re-reads the latest window and asks again in the same scroll
with the read's cursor. A second refusal ends the attempt; the next scroll
starts over. A `deltaOnly` answer carries no cursor, so the browser's outline
read after a refusal names no `heldSnapshot`. If the record grew past what the
browser holds, that window cannot tell which rows outside it changed: a second
read names the held snapshot and brings the changes, and the demand that is left
renews the cursor. The rows held below the window stay on screen, also in the
browser cache. When the thread
advertises `pageBefore`, the request also names the oldest of them as `before`,
which moves the cursor past them. Any other hub pages down through them, and
each row merges into the copy already held.

When a page or a read comes from the saved index as a fallback, the live cursor
is kept for the live view's return.

## Browser transcript cache

The browser caches recorded history by session, turn and item. The
[outline sync seam](../../cmd/evener-hub/frontend/src/stores/outlineTranscriptSync.ts)
accepts recorded updates, publishes them to open panes, and owns the
asynchronous IndexedDB writes through
[`IndexedDBTranscriptCachePort`](../../cmd/evener-hub/frontend/src/stores/indexedDBTranscriptCache.ts).
The hub owns the transcript. Unfinished replies and running-tool updates stay
in memory; a cold offline open shows the confirmed pages still on disk. A
recorded chat message up to 16 KiB lives in its outline row. For longer
messages the outline keeps a preview of up to 512 bytes. The browser keeps
one full copy separately once it receives the text, so opening a session
doesn't load offscreen replies. Replaying a preview cannot shorten that copy.
The journal records tool calls and results separately; one outline row shows
the intent and outcome. Even short arguments and output stay out of that
row, except a shell row's bounded background job receipt so its collapsed
status can follow the job. A folded shell row keeps the first line of its
command. When the browser receives the arguments, it keeps the skill name and
optional companion document
path for a skill call, or the scoped path for a memory read. Each label field
holds up to 120 UTF-8 bytes and works offline. A completed compaction with an
omitted result still offers a disclosure. Opening it shows the cached detail
if available, or fetches it when connected. An agent-note update works the same
way. A cleared note keeps its stored empty value in the row, so its summary
still says the note was cleared and it offers no empty disclosure.
For a task update, the row keeps up to 160 bytes of its folded label. Readers
can see a status change or a new note offline; successful read-only calls and
calls that only repeat the current status stay hidden.

With IndexedDB, each Live session keeps the newest 40 committed outline items
warm. The browser publishes live changes first and releases older rows only
after the matching write succeeds. If a pane already shows a larger opening
page, it keeps that page in its own bounded window when the shared tail
shrinks. A pane that opens later starts from the shared tail. A reply
superseded by a resync cannot replace the cache or retire a reader's page.
A visible delegate card's watch with turns keeps one bounded outline page,
up to the 1,000-item page it requested, in its
watched model through committed writes and a same-cut cached reopen. A
background owner keeps the subscription and updates stored versions even when
no pane is open. The body hydrator can
reclaim heavy tool outputs, arguments, reasoning and oversized prose when the
reader leaves. A legacy background session without an
outline normalizes the same heavy payloads in place without dropping summaries,
messages, or event kinds. A cached row written by an older build that held only
identity-only placeholders never becomes a read baseline: the client fetches a
full window and replaces that durable row, so the poisoned entry heals on the
next open.

In earlier iPhone builds that host the web workspace, `HubWebView` advertises
`EvenerSQLiteCache/1` and answers cache frames through a chunked `(docNonce, id)`
bridge. When the token is present, the outline sync selects
[`IOSQLiteTranscriptCachePort`](../../cmd/evener-hub/frontend/src/stores/iosSQLiteTranscriptCache.ts)
instead of IndexedDB. The port rotates its document nonce on a `pageshow`
restore, rejecting in-flight work as a clean miss, and a storage fault or the
5 s bridge deadline is also a miss. The native app owns the store behind the
bridge: one SQLite database in the backup-excluded
`transcriptCacheDirectory()`, holding every hub under a single 512 MiB
two-tier LRU budget that evicts item bodies before whole sessions.

Publication precedes persistence. Confirmed changes are batched by key: a
delta reads and writes the affected records, and a header change leaves the
history rows alone. If disk is behind the snapshot the browser sent on reconnect,
the browser shows the hub response immediately and refetches the missing changes
from the last saved snapshot. A hub read can also refill history lost when a tab
closes before a batch commits.

Two durable fences bound every write. A Clear for one hub bumps that hub's
`clearEpoch`, and deleting a session bumps the ref's generation in
`refGenerations`. A writer reads the fence before it writes, and the port
refuses a write whose fence no longer holds, so a late write cannot resurrect
cleared rows. Fences survive eviction and schema resets. A reset drops only
reconstructible transcript data. Drafts and the outbox are separate.

While Clear is pending, open panes keep their pages and live writes wait.
If the transaction aborts, local paging resumes and queued edits commit in
order. After a successful Clear, an open pane can retrieve trimmed rows from
a hub that supports position reads. It pages back from the first item in
the contiguous tail. Earlier saved rows stay out of view until the intervening
rows arrive. Cache writes remain suppressed.

Opening a conversation immediately protects it from local eviction. The lookup
is read-only. On a hit from an earlier hour, the browser queues the preview's
fence check before the separate last-access write. That write checks
the ref, incarnation and original fences, then updates only the latest metadata.
It has the same deadline as other cache writes.

The browser targets **512 MiB per origin**. Growth schedules a check at least
30 seconds later. Further writes share that pending check; normal checks run
at most once an hour. Each check reads small per-session estimates and drops
cold sessions' optional detail by key range without loading the payloads.
Reading a body never writes it back. Conversation has no time-based expiry.
A quota denial can trigger early reclamation of whole cold sessions and a
pause in optional writes.
If an outline write hits quota, its repair waits for that cleanup pass. The
live transcript remains usable while storage recovers. Rows already released
to the refused copy load from the hub, as after Clear. A pane reading its own
older page adopts them once they reach past that page. If the hub cannot be
reached, the pane still offers the older rows and loads them on reconnect.
Repair repeats at growing intervals until a write lands, also for a session in
the background. It replays the changes since the last committed cut, or
replaces the outline if cleanup removed it. Local paging then resumes, and the
shared tail continues from the oldest row on disk.

`OutlineTranscriptSync` owns the cache lifecycle for outline-capable peers.
On reconnect, an intact in-memory history supplies the snapshot immediately.
Repair starts from the last committed version that history still covers.
Otherwise the online read gives the cached outline up to 50 ms, including a
second fence check for every alias. It uses the committed rows and their
snapshot together. On a miss, error or timeout the browser asks the hub for
the latest page without a snapshot. A validated hit before the reply can
still fill an empty pane. Those rows stay visible if the connection drops.
A late result can supply the original write fence but cannot replace newer
history or cross a Clear or deletion.

An IndexedDB open reads the newest 40 items, their turn metadata and turns
still waiting for their first item. The stored range, not the size of this
preview, determines whether the browser can offer a snapshot. The range must
have passed validation and the final position must match. Otherwise the
browser can display the preview while asking the hub for a fresh page.
If the cached outline lacks validation markers, the browser replaces that
outline with the fresh page even when the snapshot is unchanged. Older pages
remain on the hub and become available offline again as the reader fetches them.

An empty `deltaOnly` response confirms the held snapshot in place; a non-empty
delta writes only the rows the hub names. Items can arrive before their turn
metadata. They reopen in position order without implying that the turn has
finished.

Confirmation of a validated snapshot preserves older pages on disk, plus any
visible scrollback and its cursor. If a full read arrives before the browser
finds a wider cached range for the same snapshot, the reader adopts the wider
range's cursor or completion once the cache confirms it. A compatible saved-index
fallback adds to that view even if the online fence check timed out. An
authoritative replacement or a different incarnation starts a fresh outline on
a cold open. A terminal history error over a readable preview leaves the
conversation on screen and ends its automatic retry.
A delta whose predecessor rows are missing
pauses the session and requests a repair read instead of writing a gap. The
reader's older-page midpoint prefetches the next outline chunk. The outline
session shares a matching in-flight read with a reader asking for that chunk.
An authoritative page goes into the cache. A saved fallback waits in memory
for demand and leaves the live snapshot and cursor intact. Each pane reaches
the oldest cached row before it shows the saved prefix, so it can still page
through the middle.
Only the pane asking for older rows trades newer rows for saved history.
Other panes keep any saved rows that fit, so a live append preserves the
reading line. Each pane can scroll back through that history in memory and
continue forward from the cache without fetching the same page again.

Each pane walks the local range in either direction, even offline. Its window
holds at most two chunks of 1,000 items each, selected by transcript position
across turns before body hydration, folding or anchor calculation. An edit
updates the readers holding that row. Only the live tail supplies temporary
previews. The pane keeps its window across layout changes and drops it on a
jump to Live. If the cache advanced while the pane was away, the pane rereads
its window on return and pages through any intervening rows before rejoining
the live tail. If the last subscriber left, the snapshot and fences must also
match. The pane keeps saved rows only if they still border the same cached
range. If a replacement no longer covers that range, the pane shows the fresh
tail instead of restoring superseded rows.
Selecting a palette match asks Find to restore that item in the
destination pane. Closing Find cancels only Find's demand. A local page must
still belong to the same reader, session, committed snapshot and alias fences
when it arrives.

Beyond the cached outline the request uses an existing server cursor or a
supported position-based request for missing ranges. If storage is full, the
requesting reader can display the returned page in memory. The durable cursor
stays in place until the retry commits that page. The paging
scheduler (`HistoryPaging` in
[`historyPaging.ts`](../../appwire-client/typescript/historyPaging.ts)) and the
pane's load-older control are part of the guarantee, not just the sync and
store beneath them: a null scheduling key or a hidden control makes genuine
cached bodies unreachable. The store's tagged scheduling key
(`olderTranscriptPageKey`) never goes onto the wire. A settled page that adds
no height, its rows hidden by the active detail level, moves no observed
geometry, so the load-older control checks the new key instead of waiting for
a resize that never comes. It only checks when the document is visible and
the view and reader are active, the same conditions that enable paging.

Automatic fill stops when the pane can scroll or the two chunks are full.
It keeps the live ending even when only part of the next page fits or the
browser keeps refusing the cache write. At the top, an upward gesture can
still trade newer rows for older ones. One gesture
can cross pages hidden by the current detail level. As soon as an older item
or turn error appears, the pane waits for the reader to scroll again.
Preserving the reading line can put the pane at the bottom of the older page,
even when the page now scrolls. That placement cannot reverse the gesture.
A continuous touch drag counts once until the finger lifts or reverses,
even when the browser takes over scrolling midway through the drag.
Wheel, touch and keyboard steps can page forward even if the pane cannot
scroll. Following resumes when the live window measures at the bottom.
The reader tracks the first recorded item to tell which way the window moved.
A notice above that item can disappear when the pane leaves the live end.

`BodyHydrator` owns the session's resident bodies in RAM and is the one layer
the transcript, Find and the command palette share. Its budget is 200 items
and 16 MiB per session. It reads a body from the cache first and then from
`thread/items/fetch`, coalesces requests, and keeps a resident body only while
its version is current. It never writes into the thread model: callers layer
resident bodies over outline items. A body no newer than its row adds content
and keeps the row's status, because the display can settle a row past its
[recorded status](lifecycles.md#turn). Pins keep a body resident for a viewport,
an open disclosure, a live write or Find's current match, and eviction skips
pinned bodies and otherwise takes the least recently used one. A failed fetch
leaves the outline row readable. An open disclosure
[keeps asking](browser-data-flows.md#from-recorded-history-to-pixels);
other rows ask again on their next demand. Fetched bodies
are offered to the cache opportunistically; a refused disk write changes
nothing the reader sees. Outline capture compares the accepted model with the
previous accepted model, skipping shared turns and item arrays and queueing
only changed rows; unchanged cold bodies are not re-admitted. Complete inline
chat renders directly from its outline row, so the hydrator keeps tool detail,
previewed long messages, and bodies already resident or pinned for a viewport,
disclosure, live write or Find match current instead of filling with offscreen
copies. An explicit request reads the exact key and version from the cache
before the hub, and incomplete skeletons never become resident bodies.
Same-version fills and ask-resolution evidence update a stored row through the
shared planner; a preview replay cannot shorten complete text.

As a reply streams, the [shared client](../../appwire-client/typescript/transcriptHistory.ts)
checks which recorded rows to show once per item list. Merging new items or
reclaiming bodies replaces the list, so the next view reflects the change.
The browser layers bodies onto the displayed messages for the reader, Find,
search and pending questions. The recorded outline supplies paging positions.
An anchored notice can shift a message's display slot without changing that
position. Unchanged messages keep their resident bodies as a reply grows.
Building the view doesn't promote every body in the eviction order. A new live
fragment or a replacement body, even at the same version, takes effect on the
next render. Tool, thought, scaffold and memory disclosures observe their own
[layered item](../../cmd/evener-hub/frontend/src/panes/session/transcript/bodyHydration.tsx).
Checking for a change when another body arrives doesn't promote the row's
body in the eviction order. Rendering the row does.

When only the final active turn changes and its items occupy the last document
positions in order, the [projector](../../appwire-client/typescript/transcriptProjector.ts)
keeps the unchanged entries and anchors. It rechecks the boundary item because
a thought can stop being live when the next message arrives. If turns interleave
or items move, document order still determines each anchor's position.
Folded groups keep their summaries and Find targets but build their detail
rows only when opened.

Reopen honors an explicit older-page demand. A caught-up pane may paint its
cached outline while the hub supplies live session fields and confirms or
extends the stored window. A reopen with missing older
history may fetch it through the retained server cursor or position-based
paging, and a usable cached snapshot or dropped opening work requires
reconciliation. A rendered retained-items flag alone does not prove a usable
snapshot: the sync's cached-open verdict and opening cut decide whether a
recovery read is owed.

### Two-phase Find

Find leaves the rows alone until the reader enters a query. It orders entries
only to compare known matches with unread bodies. Phase 1 searches the loaded outline
previews plus every body the hydrator holds, and it fires no item read for
keystrokes, including when typing lands on an outlined row. A helper in
`findHits.ts` names the searchable `bodyOmitted` items the active display
config still renders, so rows the view hides (a hidden reasoning trace, a
suppressed steering notice or tool call) never count as unsearched. When the
local scan finds nothing and either unsearched bodies or unloaded older
outline chunks remain, the bar reports an unfinished search and keeps access
to older history.

Moving to another match is the only action that reads bodies. An older step
sweeps the unread searchable bodies between the current match and the next
older known match, newest to oldest, then drains unloaded older outline chunks
and continues. A newer step scans toward the tail across locally cached chunks
and never pages older history. Find searches adjacent chunks in a temporary
window. Only a match moves the reader to that window. A miss or cancellation
leaves the reader in place. Each body is read from the cache first and then
from `thread/items/fetch`, following `remainingPositions` across split
responses in scan order. Reads are transient: they do not evict the viewport's
resident bodies, and they reach the cache only when the write is accepted.
Matches deduplicate by item id, so a full body replaces a preview match or
removes it. Landing pins only the selected match's body into the hydrator
directly, so it renders without waiting for a disk write. Closing Find or
changing the query cancels the sweep and releases the pin. The command palette
runs the same local scan over the same hydrated bodies, so typing in either
place makes no network read.

## Original transcript authors

Optional `ThreadItem.authorship` records an original author and an `inherited`
flag. It does not change message roles, item identities, positions or paging.
Authors are `human`, `agent`, `system` or `unknown`. An agent names its session
with `sessionRef`; a delegate also carries its logical parent's `ownerRef`,
stable `delegateId` and bounded canonical `delegateName`. The logical parent
can differ from the root session that physically stores the delegate.

```mermaid
flowchart LR
  Producer[Validated input or agent producer] --> Record[Durable Turn authorship]
  Producer --> Overlay[First live chunk authorship]
  Record --> History[Shared history and indexed projection]
  Overlay --> Wire[AppWire item]
  History --> Wire
  Wire --> SDK[Shared SDK model and cache]
```

Input from the person is human. A `start_session` opening task credits the agent
that started this session, including when a child starts a grandchild. The input
actor carries the starter's stable `agentRef` and its sending instance's bare
`agentSessionId`. Remote sources qualify the ref and preserve the instance ID.
Retries retain the original attribution and task text.

Parent delegate instructions retain their actual
sender, including active steering and input sent after the child completes.
Internal harness nudges are not human input. Assistant text, reasoning and
communicate previews use the same author snapshot as their durable records.
Deferred communicate messages take authorship from the original call, not the
later tool result or the page on which it appears. This includes inherited
format-1 ASSISTANT calls. Delegate context forks copy the call/result exchange
but exclude transcript-only COMMUNICATE records. The shared projector reconstructs
those messages at their results. A message no result answers stands last in the
turn shown last; when another turn opens (other than a delivery, which can land
before the result), it stays there, ahead of everything that follows, and a
result recorded later adds nothing. Ordinary forks retain the complete prefix,
including COMMUNICATE records; each dedicated record clears pending
reconstruction for its call, even when echo suppression hides the record, so the
same message appears only once.
Fresh format-1 calls still render only through their dedicated COMMUNICATE record.
Both paths preserve result/error behavior, call identity and echo suppression.

The index retains the copied call's position and any later assistant-text context
needed for echo suppression. A bounded page replays those entries with their
original format, preserving identity text runs and the call's recorded author,
without scanning earlier history. Pending context survives index close/reopen
and result append. Projection-version invalidation rebuilds older sidecars that
omitted or duplicated inherited messages; it does not rewrite the authoritative
transcript.

Ordinary forks and opt-in delegate context forks preserve original authors and
mark copied entries `inherited: true`, without mutating their sources. Fresh
edited human input is not inherited. Fork inclusion rules are unchanged.
An absent authorship field means both author and inheritance are unknown,
not fresh. Copying an old source-less entry proves inheritance but not its
author, so it becomes unknown/inherited. Placement in a child transcript,
the enclosing thread and prose that resembles a human message prove no author.

Remote sources qualify structural author refs into their own namespaces;
model-authored tool payloads and message text are unchanged. A delegate launch
or status result is hub-authored JSON: its child `transcript_ref` is qualified
with the rest of the routing refs, and the payload is re-encoded with every
field preserved. A send result (`delegate_send`, or legacy `job_send_message`)
prints the delegate's own reply ahead of its footer, so that reply text stays
byte-for-byte; only a complete legacy `job_send_message` JSON receipt is
translated, and in every send the qualified handle lives in the item's
structured state. Live, reconnect, crash
recovery and cold history reads use the same recorded evidence without extra
subscriptions or context lookups. SDK normalization and cache codecs preserve
valid metadata. Sparse updates preserve omitted attribution, but authoritative
replacements can clear it or explicitly replace a known author with unknown.

Semantically invalid but structurally decodable author evidence projects as
unknown while preserving proven inheritance. Wrong-typed and unknown JSON
fields retain the transcript decoder's existing strict outcomes. The transcript
format marker is unchanged: older strict readers can reject records containing
the new field, so downgrading a writer is not a promise of readable new history.
This shared metadata does not change human-interaction permissions.

## Request-only frame escaping

Some text in the history is a frame the harness reads rather than prose: the
`[answers]` marker that opens a reconciled reply to a pending question, and the
faux-XML openers for a delegate's report, a finished job, a watch fire, a peer
message, an assigned task, runtime reminders, shared notes and a skill's
instructions. A model that writes one of
those at a line start would otherwise reach the next request as a frame from the
harness or from the person.

The model-facing projection escapes that direction on the turns a model or
another agent wrote: assistant text, user-role input an agent recorded, a parent
agent's steer, a compaction note handoff, and a compaction artifact's fenced
bodies. The escape is request-only. The stored turn keeps the bytes its author
wrote, so transcript reads, client rendering and the authoritative transcript
are unchanged, and the same turn projects escaped again on every request.

For an [opening assignment](session-input.md#tasks-from-starting-sessions),
the model receives one `<agent-session-task>` frame around the escaped text.
The sender and authority come from the harness. A tag or `[answers]` marker in
the task cannot close the frame or supply a reply from the person.

A reply the person typed is never rewritten, even when it opens with the answers
marker: that marker is exactly how an answer arrives. The same holds for input
with no recorded authorship and for a fork's inherited copy of an unstamped
turn — inheritance proves the copy, not an agent author, so those bytes stay as
written. Fenced code, indented code and blockquotes inside model prose are
quoted content and keep their markers; only prose line starts are escaped.

A steer counts as the person's own only when it records them as its source.
Every other steer is the harness speaking, so its answers markers are escaped.
The image-description steer escapes the description and path it carries where
it builds the steer, which keeps the harness's own frames around that text as
written. The session-orientation steer renders the
model-written session log one line per entry. A resumed or forked session's
notes copy keeps the machinery mark the live projection gave it.

A compaction artifact is both the harness's framing and the model's text. Its own
headings, markers and pointer lines stay as written, and so do the person's
conversation block and the artifact's original prompt. The model's fenced bodies
— working notes, earlier summaries, the summarizer's fenced reply, an
agent-authored entry — are read through their inner structure so the prose
inside is escaped while any code the model quoted stays quoted. A summary the
checkpoint fold carries without the summary turn's closing marker is still
recognized by the layout the renderer wrote, so folding an earlier summary does
not turn its reply into quoted code.

The checkpoint's metadata lines (written paths, tool and skill names, the code
workspace manifest) carry model-chosen values, so a value holding a line break
or another control character is quoted and stays on its line. A shell result's
exit code comes from the shell tool's structured result, never from the
command's printed output, and reads as unknown when none was recorded.

The note-elicitation and summarization requests follow the same rule. They copy
stored turns into a helper prompt, so model-authored prose there is escaped the
same way, genuine replies and stored turns keep every byte, and the escapes do
not change the prompt size caps. The compaction summarizer, its partner-message
condenser, the session-log fork summarizer and the note elicitor render each
entry as a heading over a fenced body, so a tool result, a model reply or a tool name cannot start
an entry of its own and read as the person's message. An input an agent recorded,
such as a delegate's assignment, reads under the agent-message heading the
checkpoint uses, and so does a parent's steer carried among the partner
messages the summarizer condenses. A parent steering turn rendered directly
reads as a system or context entry. Neither ever reads as the person's entry. Tool
results reach them with harness frames escaped as model prose is.

## Summary failure diagnostics

The same survive-and-reconcile rule governs every partial transcript write. A
write that fails halfway keeps the original readable: the writer
(`settleFailedWriteLocked` in
[`transcript.go`](../../agent/transcript/transcript.go)) removes a clean
rollback's bytes, keeps a whole line that landed as unsynced debt the next
fsync settles, and only a partial line poisons the writer — because a whole
line is a record every reader finds. There is no per-outcome rule set and no
poisoned-transcript dead end: the writer settles every rollback outcome
itself, and reopening the transcript rebuilds the writer from the complete
records the file still holds, truncating a torn tail a crash may have left.
Until then the transcript reads as it stands: wherever a crash ended it, inside
a line or between a call and its result, readers serve its complete lines, and
at most one index repair makes every later read work. A
record whose sync waits for the writer's interval is synced when the interval
ends, although nothing follows it: a tool that runs for minutes does not leave
the answer before it exposed to a power loss. A disk that refuses that sync is
reported once and asked again, at a growing distance, until the debt is settled.
A compaction is one write: its markers, the copies of the turns it keeps and its
steering are recorded together or not at all. One that a crash cut off inside a
line is not recorded: readers leave its complete lines out too, and the next
resume takes them out of the file and goes on from before the compaction, so
every message it would have kept is still there. A
fold that fails to publish runs neither commit phase, so a restart anchors on
the last compaction marker that did land and brings back the pre-compaction
history. A served session fails closed — one diagnostic,
every later input refused — only when the transcript cannot record what it
announces (a COMMUNICATE message or a turn completion was not recorded) or what
the turn of a client's message or of an active goal needs to go on (the model's
reply);
ordinary append failures keep the session running with a warning. The results of
a tool round are kept when the disk refuses them and written once, in the turn
that ran the round and before any later entry: results the disk still refuses
refuse the entry behind them too. The exceptions are results whose effect is
undone with the write (a delegate's delivery, a loaded skill, a code workspace
change) and the acknowledged question of a canceled round. The stopped
session ([`session_fail_closed.go`](../../agent/session_fail_closed.go)) owns
its recovery: it retries with backoff while it stays open, reopening a poisoned
writer, and admits input again once the
[mutation journal](../../agent/internal/mutationstore/store.go) holds that the
stopped turn is over, so nothing runs that turn again, and the transcript takes
entries and holds the completion it owes, with the status it ended with. Every
later entry therefore follows that completion, and history never misses what a
client was shown. A turn the stop cut short before it ended [goes
on](lifecycles.md#turn) by itself, however long the stop lasted. Messages
accepted during the stop wait in the mutation journal and run when it ends,
behind that turn; an active goal continues. The session runs nothing meanwhile,
so it reports a resting state, never `active`. Closing it makes one last attempt
to record an owed completion. A poisoned writer refuses that one, and the next
restore ends the turn. A turn cut short goes on when the session is opened
again. A transcript with a damaged entry in the middle is left as it is,
and the session stays stopped beside it. A transcript that
could not be created when the session started is created at its first input, or
by the same retry; what the session recorded until then goes into it, and its
thread's history starts with the first entry. The retained
tail after compaction is preserved verbatim — a byte-identical suffix of the
pre-compaction history, not trimmed to a fit guarantee — so an occasional first
request after compaction can fail with a context-window error the user retries;
that trade keeps maximum detail in the retained tail.

A failed conversation summary leaves the existing history or the operation's
deterministic checkpoint available. The authoritative transcript is unchanged.
The next eligible compaction can install a valid summary and continue normal
model work. A locally rejected summarizer reply is one bad sample, not a route
verdict. The conversation summary resamples such a reply — an empty reply, a
reply with no summary section, an empty condensation batch — up to two more
times on the route that produced it before the next route takes over, and a
later sample that passes installs the summary without a warning. The
session-log fork summary resamples a reply that does not parse as a JSON entry
within the same budget before its error surfaces; the next completed tool
round attempts the fork again. Cut-off replies (the model's own output limit)
and deterministic failures get no resample, and a cancelled run resamples
nothing. Model selection and fallback eligibility are unchanged; an automatic
pass failing identically to the previously published failure warns once per
streak, while explicit `/compact` and `compact_context` always report their
outcome, and a completing summarize layer — including a no-op fold on a window
too small to summarize — re-arms the warning.

Context management emits `summary_failure` with the selected provider/model,
terminal failure category and available HTTP status in the existing warning
message, stating the terminal route's sample count once it exceeds one. Advice
distinguishes a failed fast/cheap route from the session model,
since changing the main model need not change an independently configured summary
model. CLI, AppWire, browser, native and Notification hooks carry these
existing message/title/hint fields without a new renderer or visibility policy.
Predictive-checkpoint recovery retains its informational `context_budget` code.

The runtime's typed `summary_failure` record separates the terminal attempt
from the last failed sample of each route that attempted the work (the
terminal route's own earlier samples included), at most two. It includes
controlled category, stage and validation reason
values, validated HTTP status and retryability when known, and each attempt's
route sample count. Provider/model names
come from routing, are bounded to 256 bytes each and have control characters
removed from display. A pre-selection failure has no invented model identity.
Provider messages, response bodies, raw error codes, prompts, summaries, headers
and credentials are excluded. The client projection keeps its existing
`raw.warning` fields: `code`, `source`, `title` and `hint`.

The [session warning publisher](../../agent/session_events.go) logs the safe
record once with `code` and `session_id`, independently of the opt-in API logger.
The daemon launcher's private stderr file is `run/logs/daemon-<session-id>.log`
under its state root. A delegate sharing the root daemon's log still records its
own session identity. The launcher retains the latest 1 MiB at launch; there is
no continuous size cap during a run. This is best-effort process logging, without
a new fsync-backed audit guarantee. An unavailable log sink does not suppress
the warning or prevent later compaction. Plain CLI execution writes to stderr;
its caller owns persistence.

The [recorded summary failure fixture](../../agent/testdata/summaryfailurewire/README.md)
exercises the real producer, projection, shared decoder and existing client
warning surfaces, followed by successful summary installation.

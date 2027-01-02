# Product subsystem map

Use this map to follow a user's action to the component that owns the work, its
durable state, and its recovery. It describes the implementation, including gaps;
the [principles](principles.md) describe product intent and the
[punchlist](friction.md) records open gaps and their product decisions.

Ownership here means code responsibility, not a team or person. A client can show
a failure while another component owns its cause. Follow both sides before adding
a retry, refusal, banner, or repair action.

Version skew between hub, daemons, clients and remote hubs follows the
direction rules in the [compatibility policy](README.md#compatibility).

The [lifecycle guide](lifecycles.md) distinguishes shared declarations, owner
guards and projections. [`appwire/lifecycle.go`](../../appwire/lifecycle.go)
declares shared vocabulary and classification; clients consume its generated
catalog. Owners retain admission and recovery authority, and locally explicit
protocols need not all enter the registry. The guide's [recovery and preservation
map](lifecycles.md#recovery-and-preservation-ownership) links important protocols
to their source owners and focused tests, without claiming a complete inventory.

## How the product fits together

```mermaid
flowchart TD
    Web[Browser] --> TS[Shared TypeScript client and state]
    Swift[Swift iPhone app] -->|AppWire| Hub
    TS --> Hub[Hub: routing, hosts, settings, navigation]
    Playdate[Playdate C client] --> Hub
    Playdate --> Transcription[OpenAI Realtime transcription]
    Hub --> Local[Local session daemon]
    Hub --> Remote[SSH attachment to remote hub]
    Remote --> RemoteDaemon[Remote session daemon]
    Local --> Agent[Session engine]
    RemoteDaemon --> Agent
    CLI[Noninteractive CLI] --> Agent
    Agent --> Providers[LLM providers]
    Agent --> Tools[File, shell, MCP, hooks and delegates]
    Agent --> State[Transcript, intent, jobs and delegate journals]
    Agent --> Memory[Host-owned personal and project memory files]
    State --> Views[History projections and indexes]
    Views --> Hub
```

Arrows show responsibility and data flow, not shared memory. Local and remote
daemons have their own state roots. AppWire carries client control, daemon control,
and ordered events; the hub also exposes HTTP surfaces. The installed `evener`
executable provides the commands that launch these processes. See
[architecture](../internals/architecture.md) for module boundaries.

## Find the owner from the user's task

| User's task | Start here | Then follow |
| --- | --- | --- |
| Start work with a chosen model and directory | S01 launch; S16 model catalog | S06 hub routing, S08 daemon, S15 provider configuration |
| Read, find, or scroll through a conversation | S02 client; S10 history | S05 protocol and S06 remote/local routing |
| Send, queue, steer, stop, or recover submitted input | S11 durable intent | S05 transport, S08 daemon, S09 session owner |
| Return after a disconnect or phone backgrounding | S02 browser or S03 native; S05 transport | S06 connection binding, S10 history, S11 pending work |
| Hear on the phone that a session needs you, failed or stopped | S03 native notifications | S05 navigation reads, S02–S03 attention bands |
| Use another machine | S07 hosts | S06 routing, S08 daemon, S20 installation |
| Delegate work, follow a job, or maintain a goal | S12 background work; S09 session | S13 worktrees/scratch, S10 history, S11 attention delivery |
| Recall, correct or forget durable lessons | S24 memory | S09 session context, S14 scoped execution, S10 historical evidence |
| Use a plugin, skill, hook, or external tool | S17–S19 extensions | S14 execution boundaries, S15 credentials |
| Approve access beyond a selected sandbox | S14 execution boundaries | S05 approval requests and decisions; S02–S03 client controls |
| See and control the hub's scheduled jobs | S02 the [Schedules page](scheduled-jobs.md#web-schedules-page) | S05 AppWire schedule methods, S06 hub schedule routes ([scheduled jobs](scheduled-jobs.md)), S21 doctor schedules |
| Let one session manage another | S01 Manager role and scope at start; S08–S09 durable session metadata | S02–S03 read-only indication, S05 authenticated binding, S06–S07 project checks and routing, S10–S12 history, input and local/remote watches |
| Let one session start another independent session | S01 session-spawning launch setting; S08–S09 durable session bit; S14 start_session tool | S05 authenticated binding, S06 hub routing, S10 history, S11 durable input and peer messages; S12 owns delegates, not these sessions |
| Diagnose a stuck session or repair setup | S21 diagnostics; S15 settings | The affected subsystem's authority and recovery owner below |

## Clients and interaction

For the browser workspace (S02), follow [browser data flows](browser-data-flows.md)
from user actions and hub events to the stores and views they update.

The session owner manages [HTML app storage](html-app-storage.md). The owning hub releases the pins of confirmed-deleted sessions and collects unreferenced preview objects at startup, and sets the [HTML snapshot viewer policy](html-viewer.md). The [web transcript](../../cmd/evener-hub/frontend/src/panes/session/transcript/tools/displayHtml.tsx) requires the hub's explicit interactive response header to embed a viewer. An inline app takes its content’s height up to two viewport heights and opens in the ordinary document pane, where S02’s workspace keeps one live frame across the transcript and the tab while the browser can move it atomically. The [tool registry](../../agent/session_tool_registry.go) keeps HTML display as a direct call across tool modes so each display has its own transcript entry.

The [Playdate client](playdate-client.md) is a small additional client surface.
Its [separate C repository](https://github.com/prime-radiant-inc/evener-client-playdate) owns paged navigation,
chat projection, scrolling, immediate microphone capture, recoverable audio,
review drafts and persisted mutation identity. Its native Tailscale transport
owns DERP, WireGuard, TCP, native enrollment, authenticated control maps and
device identity recovery. The Hub owns generic short-lived device invitations and browser approvals;
[device pairing](../device-pairing.md) defines the shared QR/acoustic wire format
and encrypted credential delivery. Each paired device holds its own revocable
secret, never the Hub's token. The Hub also owns automatic destination
discovery from the browser origin, listener and network interfaces;
the browser presents that default and lets the operator edit it before creating
an invitation. Ordinary LAN/tailnet setup requires no configuration-file edit.
Mobile settings distinguish the direct phone QR from sound invitations. Sound
setup keeps playback and approval in one flow, with all eight comparison groups
shown as four lines of two. Phone setup offers manual address entry and a QR
invitation through the same approval flow when discovery fails or the phone
needs a different destination.
The parent settings view owns setup dismissal,
keeping the loaded phone pairing link accessible while sound setup loads or fails.
The browser sends invitations and confirms matching codes. Clients own durable
settings and saved work scoped by destination
and authenticated Tailscale peer. S05 AppWire
and S06 Hub routing own its session protocol;
S10 history and S11 durable intent remain authoritative for recorded messages
and accepted input. The device reconnects and hydrates that authority, preserving
its drafts. OpenAI owns transcription; the device connects directly using SDK
TLS, without a Hub or Mac transcription proxy.

S02's shared explicit-resume drive fences mutation dispatch through identity and
outbox reconciliation, independently of overlapping reconnect reads. Releasing
that owner wakes eligible work on both identities without disabling ordinary
folded Send or bypassing Stop and recovery fences. A delivery-uncertain row is
local work like any other: the transcript pending rows' Edit and Remove reach it, and removing it
wakes the queue behind it. Editing it carries the inherited wire identity: an unchanged resend replays the existing mutation - the journal deduplicates already-delivered work - and changed content sends as a new message. A submitting row the client has already attempted and
is waiting on stays locked, as do the verbs that have their own controls.

Every undelivered user message renders in one identity-keyed stack at the
transcript's trailing row, below every server-sourced turn. The queue, pending
execution, outbox, optimistic and recovery projections are inputs to that one
row. The shared pending-message projection determines which messages appear,
in what order and who sent each one. The browser and iPhone use the sender's
host-qualified Manager reference to [open the sending session](session-input.md#queue-steering-and-stop-holds)
from both waiting and recorded messages. The browser stack supplies the
current owner's controls. Queue-entry lineage joins
a source to its consuming command while preserving the source's rendering key.
A message the session has taken stands ahead of its queue. An accepted one that
the queue does not list yet stands behind it, unless a message accepted later
still waits there.
A row leaves when recorded history supplies the same identity or input lineage,
or on an explicit terminal dismissal. The browser's pending store tracks delivery
even when no pane is open.

The browser uses the shared mutation outbox and dispatcher and stores local
intent in IndexedDB. The iPhone app keeps its own
[outbox store](../../ios/Packages/EvenerKit/Sources/EvenerCore/Mutation/MutationOutboxStore.swift). S11's daemon journal owns accepted mutations, not either client's
draft state. Outbox `superseded` retires dispatch while retaining predecessor
identity and attempt evidence for late settlement. [Message recovery](message-recovery.md)
owns the distinction between automatic own-pane draft restoration and deliberate
pending-row actions on any owner's row; [lifecycles](lifecycles.md#recovery-and-preservation-ownership)
links the preservation tests.

In the WebKit host used by earlier iPhone builds, **S02**'s outline sync selects
[`IOSQLiteTranscriptCachePort`](../../cmd/evener-hub/frontend/src/stores/iosSQLiteTranscriptCache.ts)
when the page advertises `EvenerSQLiteCache/1`, so recorded history reads come
from a native SQLite store rather than IndexedDB. Those builds carry the native side:
`HubWebView` binds the bridge to that hub's profile and answers the port's
chunked `(docNonce, id)` frames from
`HubTranscriptCache`,
one database in the backup-excluded `transcriptCacheDirectory()` with a 512 MiB
two-tier LRU budget across every hub. The server transcript stays
authoritative, and a storage fault or bridge deadline is a clean miss that
falls back to the live read.

For original transcript authors, **S10** owns durable author snapshots, first-live
publication, indexed/history projection and preservation through ordinary and
opt-in delegate context forks. **S05** owns the optional typed AppWire contract,
remote ref qualification, SDK validation/normalization and retention through
hydration, replay, page merging and derived caches. Absent metadata does not prove
either an author or inheritance. See
[original transcript authors](history-content.md#original-transcript-authors).

For [automatic session names](../internals/session-auto-naming.md), **S09**
checks [title precedence and compaction freshness](../../agent/internal/naming/state.go)
under the session lock before [saving and announcing a result](../../agent/session_namer.go).
**S06** refreshes that session’s history row when the roster
observes a name change, even if the session stays idle. Until history indexes
a new session, including one created by Clear, the sidebar uses its live name.
Renaming a live session goes to its daemon, which announces the title to every
subscriber. For a stopped session **S06** saves the title and sends the same
notification itself, so every open conversation and the sidebar change together.
For a live read by workspace ref, **S06** uses the responding session to
select **S10** [saved titles and turns](history-content.md).

A session that has neither a name nor a first message goes by a stand-in made
from the end of its id. The browser and the iPhone app show the first of these
that they have: the session's own name, the title in navigation, which is the name or
the first message, and the stand-in. A client that read the conversation before
the session had a title therefore shows the title as soon as navigation has it.
A browser tab restored from a saved layout keeps its saved title until the
conversation has been read or navigation names it. When neither knows a title,
the tab and the pane's heading show the session's ref.

For [session questions](session-questions.md), **S09** owns the atomic pending
set and its boot/revision identity. **S11** compares an answer's expected pair
at admission and persists the captured composite calls and legacy-question
count. **S10** retains that exact resolution evidence so replay preserves later
questions. **S05** owns the bounded row and pair-fenced page contract;
**S06–S07** preserve it through local and remote capability gates. The hub
roster derives attention and Manager notices from those facts, joins discovery
through its existing workspace identities, and owns bounded segment recovery.
The shared Go transcript projector publishes the call-level resolution evidence
onto the AppWire observation (`resolvedAskCalls`, `resolvedAskLegacyCount`), and
**S02–S03** receive it through the shared AppWire client. How a client renders an
answer recap from it is a separate decision, tracked in #6765. **S06** resolves
voice question membership through the same pending-call pages when the row
prefix is truncated.
Manager argument preparation and tool dispatch share an opt-in exact decoder for
fence revisions and page bounds, including pre-tool hook views and replacements.
Other arguments keep their numeric decoding.

For [browser transcript paging](history-content.md#browser-transcript-cache),
**S02** owns each pane's reading direction, limits automatic fill to the live
end and ties the scroll range to the virtual list's measured height.
A reader gesture cancels pending placement. Row resizes still keep the
reading line in place.
The pane prepares the rows and reading anchors together. Mounted rows receive
content changes directly; the list tracks their order, size and placement.
**S10** owns the shared outline range, its committed older cursor and the
outstanding page read that serves both prefetch and scrollback.
When **S10** trims the shared tail after a write, **S02** keeps the opening
page in each pane that already displayed it.

For [history serving facts](history-content.md#serving-facts-and-status-comparison),
**S10** owns saved-index coverage and the execution frontier of each immutable
view. In **S09**, [`conversation.ExecutionAnnouncements`](../../agent/internal/conversation/announcements.go)
owns the recorded frontier and queues first-record announcements.
The [session's writer hook](../../agent/session_events.go) stamps the turn ID
and sequence under the frontier lock, even if a retained record still needs
to sync. It releases that lock and calls the external listener before queuing
the announcement. Restore seeds an empty frontier from validated history.
The session emits outside the append and frontier locks, after startup and
once readers can see the record. Entries with
[conversation provenance](../../agent/internal/conversation/provenance.go) or
a frontier change wait for the matching history snapshot. Only descendant
installs consume the
process-local sequence, never event JSON or wire responses. **S08** owns the
`Server.mu` incarnation sampler registry, retained-runtime release before reclaim/teardown
and descendant first-record sampling outside both `Server.mu` and the projection
gate. Immutable entries retain the last successful install pair, bootstrap
included, so older samples cannot regress the same registration and a fresh
registration is independent of its predecessor's cached row. The
descendant's fenced cached-row install emits no notification, so subscribers
keep their last full row until a full read or later `ThreadStarted`; addressed
metadata reads see the installed frontier immediately.
**S06** owns live/fallback branch selection and forwards remote facts
without guessing from a roster. It routes [message windows](history-content.md#manager-bounded-transcript-reads)
to the owning hub, which selects the requested turns from live or saved history.
**S05** owns the versioned history methods,
frozen legacy shapes, per-connection typed-method-not-found degradation and
shared client validation, range replacement and fallback accumulation.
Status/history freshness remains a caller comparison, not a derived server
verdict.

For [push-to-talk dictation](dictation.md), **S05** advertises the available
Hub transcription service at initialization. **S06** owns the authenticated
[recording upload and draft response](../../cmd/evener-hub/speech.go) outside
the HTTP recorder. **S15** resolves the selected provider and credential.
Clients own capture and draft review. Only a separate send reaches **S11**.

For [voice conversations](voice.md), **S03** owns native microphone processing,
local playback and played-sample acknowledgements. That voice module,
[`evener-voice`](../../mobile-native/modules/evener-voice/README.md), is part of
the tree but no app builds it. **S06** owns the scoped
device/manager binding and provider bridge. Arm requires authoritative
same-instance provenance before granting capture or replacing a binding, without
changing legacy typed sessions. Its voice journal pins presentation
identity at utterance start and freezes the observed evidence with the immutable
intent before **S11** admits it through ordinary session input. Public hub input
cannot supply that evidence, and the original daemon must advertise support.
**S09–S10** retain manager execution, canonical replies and originating-request
provenance. An accepted session Stop projects interrupted execution identity;
S06 retires that execution's unfinished speech and suppresses its pending sources,
including across stale reads and unacknowledged provider setup. It preserves fully
rendered evidence and does not make Stop a global silence command.
A presentation interruption stops speech and can replace its provider
connection while preserving manager work. During audio recovery, S03 rejects and
retires each incoming speech generation; S06 cancels that unplayed presentation
so it cannot block fresh output after recovery. Canonical replies remain in S10
and cancelled speech is not replayed. Voice does not create another session queue
or give the speech provider manager tools.

The Swift iPhone client owns the S03 workspace. Its Board, conversation,
workspace file browser and host settings use the paired hub's AppWire and file
APIs. The app raises its own local notifications; the hub sends none. EvenerKit
derives session events from successive settled Board reads: a session that
newly needs the person, a turn that newly fails, and, when the person opts in,
a working session that stops with an unread reply. Each event's identity is the
hub, the session and the cause, and the app records each hub's causes on the
phone, so a cause notifies once across reconnects and relaunches. A hub's first
read seeds the record silently. Later reads raise only differences. An event ends
when its cause does, and the app withdraws its notification. While the app is in
front, the in-app banner alerts instead. Notifications arrive only while iOS lets
the app run: while it is running out of front, and during a background app
refresh. A refresh catches up with every paired hub under one deadline inside
the time iOS grants: each connects within a bound, its first settled Board is
compared with the saved record, what changed is posted and what ended
withdrawn, the saved conversations are refreshed with plain reads, and the
connection closes. Expiry stops it at once with the record and the saved
copies whole. In the background the conversation left open is out of front, so
it marks nothing seen and its session notifies like any other. Settings says
when Background App Refresh is off or Low Power Mode stops it. The icon badge
counts the Needs-you band of the hub in use. Permission is asked only
when the person turns a notification on or accepts the Board's one-time offer. A
Board question keeps its attention signal and opens the conversation
to read and answer it. The question form scrolls with the transcript while
the message composer and its draft stay hidden. A Board approval summary opens
the pending decision in the live transcript. Stop stays available when the turn can
be interrupted. Project launch sets the working directory and the
project's owning host together; when a repository project coalesces projects
across hosts, launch uses the working directory of the selected host's member.
Archived sessions unfold within the project by local calendar last-activity
folds: Today, Yesterday, This week, This month, Last month and Older, with a
Date unknown fold for undated rows. They use bounded cursor pages and
restart on a changed list revision. Tapping a session opens its transcript.
Directory listings run on the selected host, recursive file search uses
the session reference, and preview, save and share use the session-owned document
route. Its Session details sheet owns scoped activity navigation, delegate
triage, and task-link focus while the conversation retains the reader's place
and draft. Session info uses the same inspector and applies edits to the
inspected session, including when opened from the Board. Returning to the Board while
wide stays on the Board; if the Board is selected when the window widens from
compact, the most recent session reopens. Session input and drafts persist per
hub on the device. New Session and the conversation composer share an editor
for inline catalog commands, skills and attachment markers. UIKit owns the
caret while typing. Quotes, completions and attachments can request a move;
delayed selection updates leave newer typing in place. Both editors
[save typing and attachment edits in the background](message-recovery.md#persistence-and-reconnection).
The conversation composer does the same for quotes. Each editor finishes
pending writes before handing off the draft. The [native launch
form](../../ios/Packages/EvenerUI/Sources/EvenerUI/NewSession/NewSessionSheet.swift)
returns to the draft after model selection and offers effort separately when
the model supports it. While the
composer is focused or holds a draft, its capsule also shows the session’s
model and reasoning effort; each opens its existing picker, and offline or
read-only sessions show plain values without controls. Sending preserves
the visible text and the exact occurrences selected from the catalog. The Share extension saves incoming files, photos,
URLs and text until the user adds them to a draft. Saved conversations share a
100 MB on-device history budget. The Board keeps its last rows and their order
through a disconnect. At launch it restores the saved Live and Needs you lists.
Until the new Board arrives, All also shows saved conversations missing from
those rows, pins and open projects as Recent. They open through the normal
session route without implying a status, project or attention state.
Pairing again with a saved hub hands its
conversations, Board and notification record to the new credential, and the
old connection can no longer change the saved conversations. Removing the hub
clears them. When the hub in use refuses the phone's credential while the app is
on screen, the phone clears that hub's saved conversations and Board. A refusal
seen only by a background refresh clears nothing, and neither does one from a
hub that is not in use, so pairing again before a refusal in the foreground
keeps the history. While the app is on screen and connected it
keeps a saved copy of every Needs-you, Working, Waiting and Idle session on the Board,
opened or not, so any of them opens painted from the phone. Up to eight live
sessions, most recently active first, keep a background subscription through
the same shared lease their conversation joins, and their frames are written
through to the saved copy a second after they arrive. Every other session is
read once, releasing any subscription the read takes, when it has no copy or
its Board row moved since the copy was saved; a live session that comes to rest is saved, released and read
once more. Refresh reads wait while the open conversation reads and keep at
most two in flight; a held session rereads after a reconnect as any open
conversation does, which the hub serves alongside the conversation's read. A
held session keeps its subscription while it stays live. An open or held session
whose history cannot be read keeps what it shows and reads again with capped
backoff, without an attempt limit, until a read lands; it stops when its last
holder leaves and waits for the connection while there is none. A saved copy
nobody holds is read again only when its row moves. With outline support
each subscribing or refreshing read sends the held snapshot, so an unchanged
conversation costs an empty answer. Reading, opening details and searching fetch
omitted items by position and version. A conversation manifest preserves item
order and reuses unchanged body files. Clearing downloaded history removes the
phone’s transcript copies across hubs and preserves drafts, queued input and
the open conversation. After a clear, the Board’s sessions are not saved again
until the app next returns to the screen or launches; a conversation the person
opens is saved as before. Find can continue through every page of
the conversation and navigate between occurrences in one tool result. Find
builds the list of matching passages off the main actor. As replies stream in,
the transcript keeps the reader’s chosen match if it’s still in the list.
Find and historical search open more room for the transcript by hiding the idle
composer. Closing Find restores the draft and keeps the reading place.
Board search marks the match in its surrounding passage. A historical
window shows its reading mode and a Live action to return to the conversation.
Swift renders tool evidence from the recorded input, result and structured
state. It lays out code, diffs, messages and fields at reading width. Agent
reports preview the opening Markdown blocks. Shell commands show in full with
Bash syntax coloring above their wrapped terminal output. Evidence presents
the failed or running state once, alongside the recorded input and result.
Recorded delegate evidence shows the assignment before the child transcript
link and the returned status after it. Agent navigation resolves a
producer-local child reference against the owning session’s host.
An expanded `delegate_send` shows the outgoing message with its recipient and
keeps replies in order. Delivery receipts stay in the details. `notes_agent_set`
shows the recorded whiteboard or clear, preserving free-form Markdown and
giving structured notes separate current and next steps.
Appearance, text size, code size and spacing are device preferences shared
across hubs and screens. Text and code sizes include two compact choices.
The smallest text choice also sizes native controls, while iOS accessibility
text sizes remain the minimum, up to accessibility size 3, the largest the
app draws. Settings holds this iPhone’s transcript
verbosity override and the hub’s separate mobile and desktop defaults.
In Chat and Intent, consecutive ordinary calls share an action count,
including calls that fail. In Intent the group also lists the thoughts among
those calls, so a turn that thinks and acts in turns reads as one group. The
count is the calls, and anything else (a reply, a message, a notice, a
non-ordinary call) ends the group. The group starts closed in Chat and open in
Intent, where a lone call with no thought stands without a count. Each intent
can disclose its own call inline. Tools shows inputs, Activity adds results,
and Full includes recorded reasoning. A failed call stays in the group and
shows its failure row when the group is open.
The hub owns shared keyboard bindings. Native Settings operates controller
updates, inspects and retires resident daemons, and approves a selected
client’s pairing key.
A fresh hub read establishes the current identity
before a resumed send is dispatched. The composer sends before that read: the
message is recorded at once and the read binds its identity and verb
([iPhone workspace](message-recovery.md#iphone-workspace)).
The host owns its credentials, plugin registry, agent instructions and
launch configuration. The paired controller plans and applies selected remote
resources and owns the operation report. See [Evener for iPhone](../../ios/README.md).

| ID and responsibility | Entry points and implementation | State authority and recovery ownership | Owning references |
| --- | --- | --- | --- |
| **S01 Launch** — turn a prompt, model, directory, attachments and selected extensions into a session | [Hub thread lifecycle](../../cmd/evener-hub/app_threadlifecycle.go), [shared preview preparation](../../cmd/evener-hub/app_launch_preview.go), [web Spawn](../../cmd/evener-hub/frontend/src/panes/spawn/Spawn.tsx), [native new session](../../ios/Packages/EvenerUI/Sources/EvenerUI/NewSession/NewSessionSheet.swift), [CLI](../../cmd/evener/main.go) | The client owns the saved draft, including the prompt, model, directory, attachments and selected extensions. Provider connection, automatic checking and model adoption do not create a session. For hub clients, the explicit Start action owns launch activation, and the hub owns creation and initial input delivery while the daemon owns the resulting session; the CLI launches a session without a hub ([use the CLI instead](../getting-started.md#use-the-cli-instead)). A direct `thread/start` with a saved launch ID reuses that ID on an unchanged retry, coalescing creation and persisting one initial-turn ID so Turn 1 runs at most once; a disconnected creation can finish server-side ([C02](friction.md#c02-uncertain-session-creation)). An outboxed `turn/start` is input delivery for an existing session, not launch recovery, and follows [browser data flows](browser-data-flows.md#sending-and-recovering-work) and [browser controls](message-recovery.md#browser-controls). Links: [browser start and recovery](browser-data-flows.md#sending-and-recovering-work), [New session form](message-recovery.md#the-new-session-form), [New session setup](../web-ui/README.md#new-session-and-first-run-provider-setup), [ACP turn ownership](acp-harnesses.md#who-owns-a-turn), [Manager starts](../automation.md#manager-sessions). | [Getting started](../getting-started.md), [C02 keyed start](friction.md#c02-uncertain-session-creation), [browser data flows](browser-data-flows.md), [message recovery](message-recovery.md), [provider launch configuration](../internals/llm-provider-config-and-launch.md), [ACP harnesses](acp-harnesses.md) |
| **S02 Browser workspace** — browse sessions, read, compose, inspect activity and change settings | [Frontend](../../cmd/evener-hub/frontend/src), [thread store](../../cmd/evener-hub/frontend/src/stores/threads.ts), [transcript flow](../../cmd/evener-hub/frontend/src/panes/session/transcript/flow), [older-history reader](../../cmd/evener-hub/frontend/src/panes/session/transcript/useTranscript.ts), [session activity binding](../../cmd/evener-hub/frontend/src/stores/sessionActivity.ts), [host provisioning](../../cmd/evener-hub/frontend/src/panes/settings/sections/hostProvision.tsx), [host operations store](../../cmd/evener-hub/frontend/src/stores/hostOps.ts), [Schedules page](../../cmd/evener-hub/frontend/src/panes/schedules/SchedulesPane.tsx) | Stores bind visible state to the selected session and connection; Chat omits reasoning rows, while Intent and above disclose live and settled thinking. Layout, drafts, per-pane disclosure and presentation belong to the browser; durable input and history stay with S11, S10 and the hub, and New session belongs to S01. Failed-turn Retry submits the shared continue through the durable outbox only for the canonical latest turn and rechecks unresolved outbox state on activation ([failed-turn Retry](attention-navigation.md#failed-turn-retry)); [browser controls](message-recovery.md#browser-controls) own outbox, refusal and recovery presentation, while [sending and recovering work](browser-data-flows.md#sending-and-recovering-work) owns local work and delivery outcomes. Transcript cache and cache Clear follow [browser transcript cache](history-content.md#browser-transcript-cache) and [documents, browser storage and other clients](browser-data-flows.md#documents-browser-storage-and-other-clients); quota wait presentation follows [navigation session status](session-activity.md#navigation-session-status). A session fenced behind an incompatible daemon protocol shows a degraded notice in its pane: saved work is kept, the session cannot receive messages, and the person restores interaction by Force shutdown, which interrupts in-progress work, then the next message starts it again ([incompatible daemon wind-down](friction.md#h13-wind-down-for-an-incompatible-session-daemon)). Activity, lifetimes, cascade and task presentation follow [session activity](session-activity.md#client-lifetimes) and [tasks and timestamps](session-activity.md#tasks-and-timestamps); settings, workspace, rail, composer, Schedules, questions and HTML surfaces follow the guides below. The conversation claim handoff acquires bounded foreground overlap for started root and readable cascade claims before publishing a viewport change; exact retained read-view identity fences each overlap, ordinary destination acquisition adopts it, the resolved-pane boundary releases unmatched scopes only after descendant passive claims, and pane disposal, source or session-identity replacement, route departure, destination rejection and host failure cancel it with generation fences preventing stale reversal. Conversation-source ownership comes from the source pane's `sourcePaneSessionRef` projection for document opening and route reconciliation, including a job transcript's parent session; user attachments rendered in the transcript open beside the conversation from their staged absolute target (over the inline image cap as a file), restored panes keep targets outside the working and scratch roots, and whole-file downloads come from the local hub or the remote session's owning host. Assistant `file://` links bind to a document read only inside the advertised working directory, the retained artifacts directory or the session's named scratch directory, and an opener elsewhere stays an ordinary destination. The launcher and session composer share the atomic skill/command editor: target-scoped catalogs authorize offered rows, the pane-owned composer source retains text, ordered skill/command selections and UTF-16 mention locations beside attachments across remount, inspection and closing inspection, and structured drafts persist that editing metadata. File picks from the `@` completion menu insert the same indivisible pill serializing to the mention text a plain splice would produce; mention identity is editing-only, so drafts persist it while wire input, queue state and dehydrated recovery records never carry it, queued or recovered messages restore mentions as ordinary text, typed or pasted `@path` prose stays prose, and directory picks keep the drill-down splice with the menu open. A recovery-fenced session offers Send as its single action in both web and phone, for every ref shape including remote: pressing it resumes, reconciles delivery-uncertain messages and waits out a Stop started on that page, then dispatches the pressed send once, while neither client offers a standalone Resume control and a failure reports its reason on the send path with the pressed text preserved as durable pending work; only shapes Send cannot complete keep a notice (`restartRequired` daemons and retained children with work their owner must reconcile), and the pane follows a fenced daemon's exit by itself through `evener/thread/resync` with no manual refresh control. An identity-changing resume moves the pane to the resumed identity carrying the newer stored draft and replaces a cascade column's path entry in place, while staged image attachments remain per-mount composer state that neither follows identity nor survives reload ([C14](friction.md#c14-staged-image-attachments-across-identity-changes)). A finalized tool-call row is an error anchor only when it actually failed: a nonzero exit code alone stays in the output and adds no inline failure marker. Session status chrome scales context gauges against the active session or model `compactionThreshold` while disclosing the physical or unknown context window; the phone Session sheet derives host, access and plugin facts through `sessionFacts` and renders no row for a fact the thread does not carry. In Settings, Providers and credentials summarizes per-model context windows, compaction thresholds and customization state on each model row, and opens an in-sheet model editor for custom model creation and per-model capability or routing overrides. Staged attachments keep `[image N]` and `[file N]` anchors; Spawn holds Start fail-closed until the controller handshake, selected host catalog and selected harness advertise `fileInput`, Composer holds file Send fail-closed until session `capabilities.fileInput`, a drafted `[image N]` is sendable only while its bytes exist, and Send and Steer refuse stale markers while the in-place repair owns recovery. For keyed `thread/start`, the Spawn draft holds an unanswered `pendingStart` with the saved form when connected to a hub advertising `features.threadStartIdempotency`, plus a matching remote source's `threadStartIdempotency` manifest capability for remote hosts. The saved `pendingStart` retains its `clientMutationId`, uncertainty flag, form digest and launch with environment values and inline MCP definitions omitted; the request fingerprint stays in memory, and after a reload the user re-enters the omitted settings to retry the same request. Retrying an unchanged form after a transport drop or transient failure reuses the same `clientMutationId` to recover the existing session, submitting changed request parameters mints a fresh `clientMutationId`, switching to an unsupported target clears `pendingStart` on submit, and completed starts, `notAccepted` errors and `blocked` errors clear it, while older hubs and older remote hosts receive keyless starts. A form whose Start has no answer yet keeps the host and the folder of that start while the host is away, on an open page and after a reload; Start waits for the host to come back and then repeats the same request under its id. A `sessionUnavailable` refusal speaks only for the press it answers: after an earlier press under the same key whose outcome is unknown, the browser keeps the key and the start stays unconfirmed, so the next Start reuses the key ([New session form](message-recovery.md#the-new-session-form)). Settings Hosts owns provisioning: Add and provision adds a host and continues into provisioning, HostSheet opens a plan with Provision and reopens a durable run with View progress or View report, and the shared host operations store owns plan, selection and run admission and polls the durable operation record so reconnect resumes the report instead of cancelling the run. [Keybindings](../web-ui/keybindings.md) covers global shortcuts and restoring the composer selection. Harbor defines [Stop and Send placement](../web-ui/design-system.md#stop-and-send-placement) and when the composer expands. | [Web guide](../web-ui/README.md), [design system](../web-ui/design-system.md), [browser data flows](browser-data-flows.md), [session activity](session-activity.md), [message recovery](message-recovery.md), [attention navigation](attention-navigation.md), [history content](history-content.md), [session questions](session-questions.md), [session status](session-status.md), [scheduled jobs](scheduled-jobs.md), [HTML apps](html-app-storage.md) |
| **S03 Native app** — paired hub workspace and iOS integrations | [App and share extension](../../ios/project.yml), [EvenerKit](../../ios/Packages/EvenerKit), [EvenerUI](../../ios/Packages/EvenerUI) | The Swift iPhone app connects to the selected hub through AppWire. EvenerKit owns pairing, Keychain credentials, transport, history, drafts, the mutation outbox and the session events notifications report; EvenerUI owns the Board, transcript, session details, settings, notification center and Duo navigation. The transcript projection applies the selected verbosity locally: Chat keeps human and agent conversation and authored steering while hiding transcript machinery, with active questions, approvals and failures available as actionable state. The share extension holds incoming items in the App Group until their destination saves them. The app names a hub by its handshake name, else hostname, else address, and uses the name a person gives it once set ([hub naming](../evener-hub.md)). Recovery keeps saved drafts and outbox work across reconnect and backgrounding and hydrates hub authority ([iPhone workspace](message-recovery.md#iphone-workspace), [persistence and reconnection](message-recovery.md#persistence-and-reconnection)). | [Swift app guide](../../ios/README.md), [distribution](../design/mobile/ios-build-distribution.md), [message recovery](message-recovery.md), [session activity](session-activity.md), [session status](session-status.md), [attention navigation](attention-navigation.md), [voice](voice.md), [dictation](dictation.md) |
| **S05 Protocol and shared client** — identities, requests, subscriptions, results, ordered events and capabilities | [AppWire catalog](../../appwire/protocol.go), [Go client](../../appwire/client.go), [server transport](../../internal/appserver), [content selection](history-content.md), [TypeScript client](../../appwire-client/typescript), [shared state](../../appwire-client/typescript/state), [Swift wire-type generator](../../internal/appwireswift), [JSON protocol description generator](../../internal/appwireschema), [Swift client package](../../ios/Packages/EvenerKit) | AppWire defines shared request, result, subscription, capability and ordered-event contracts; the Go catalog and types are the source for the generated TypeScript and Swift bindings and the [JSON description](../appwire-protocol.json), while each client owns its destinations, credentials and transport lifetime. The transport owns the handshake, reconnect, readiness publication and result caching before ready dispatch; the browser thread store (`threads.ts`) re-subscribes its still-tracked references after `client.ts` publishes readiness, and the native thread stores (`ThreadStores`) re-subscribe when `HubSession` publishes a new generation. Client outboxes retain unadmitted work, and mutation identities allow replay and reconciliation without resending delivered bytes ([transport](../appwire-protocol.md#transport), [TypeScript client](../../appwire-client/typescript/README.md), [sending and recovering work](browser-data-flows.md#sending-and-recovering-work)). An incompatible daemon stays fenced for its owner to repair ([incompatible daemon wind-down](friction.md#h13-wind-down-for-an-incompatible-session-daemon)). Activity, question, approval and attention projections follow [session activity](session-activity.md#apis-and-ownership) and their owning guides. File input capability is advertised per target, and an offline host row leaves file support unknown rather than unsupported. For `@file` autocomplete, `evener/files/search` stays on the wire protocol with a shared Go and TypeScript fuzzy ranker covering caret-capped token parsing, image-marker range protection, splicing, optimistic narrowing and quiet empty settlement on `MethodNotFound` or transport errors without sticky host suppression so upgraded hosts work on the next query without reload. | [AppWire protocol](../appwire-protocol.md), [TypeScript client](../../appwire-client/typescript/README.md), [session activity](session-activity.md), [pulse meter](pulse-meter.md), [remote sessions](remote-sessions.md), [message recovery](message-recovery.md), [history content](history-content.md) |

S02 owns New session in the browser and installed web app. It floats at the
lower right of Sessions. In a single-pane installed drawer with a free side
edge, it moves into the edge controls. See [Harbor shell navigation](../web-ui/design-system.md#shell-navigation).
S03 owns the Swift Board, navigation and native toolbar actions.

S02's [thread store](../../cmd/evener-hub/frontend/src/stores/threads.ts)
applies live changes synchronously, derives background stream turns on first
read and groups [streaming display updates](history-content.md#live-message-handoff).
Appending reply text leaves S11's queue and delivery evidence intact.

S02's workspace store owns current logical pane slots; DockHost mirrors only
actual slot transitions into Dockview placement. Params, document bindings and
pane add/remove publications preserve every unchanged-slot pane's chosen group.
Source promotion isolates the current main without collecting unaffected
secondary splits. Cold and live desktop restore retain saved geometry; live
phone-side slot changes reconcile against restored placements while pane records,
source bindings and focus remain workspace-owned. See
[desktop recovery](../../cmd/evener-hub/frontend/src/shell/DockHost.tsx) and the
[design system](../web-ui/design-system.md#start-with-the-work).

In a Home Screen web app, S02 uses the standalone viewport sizing and side-edge
controls defined in
[cross-platform shell navigation](../web-ui/design-system.md#shell-navigation)
and [Duo layouts](../design/mobile/iphone-duo.md). Browser tabs keep those
controls inside the page.

S02's Rail owns the sidebar boundary and session-row geometry for navigation
context cards, and it lists projects by name and each project's sessions
newest-created first by default so activity does not move rows, with live
Project Managers first. Archived
sessions in the Archived sessions section and in hydrated archived projects
fold under local calendar last-activity buckets: Today, Yesterday, This week,
This month, Last month and Older, with Date unknown for rows lacking a
timestamp. The Projects/Hosts heading's view-options control (where host
grouping is
available) and Settings -> Appearance offer a project session order: Newest
created keeps that default, and Recent activity orders each project's sessions
by most recent activity; live Project Managers stay first before the date
order. The rail asks the
hub for the same order through the navigation read's `sortKey` when it
advertises `navigationProjectSort` and orders the rows it already has
otherwise. Live groups sessions by attention in every mode.
[The rail](../../cmd/evener-hub/frontend/src/shell/rail/liveBands.ts)
splits Waiting out of the [TypeScript model's](../../appwire-client/typescript/state/navigation/liveAttention.ts)
Working band. Its order control sorts each group by Newest created
(default) or Recent activity, keeping live Project Managers first. Desktop
Alt+Shift+Left and Alt+Shift+Right follow that order. The iPhone Board
classifies and sorts its rows in Swift with the same priority before its
chosen date order.
See [attention navigation](attention-navigation.md#live-project-managers).

HoverCard's shared floating layer owns the body portal, measurement and
reveal/dismiss lifetime. The session title and transcript entity links opt in
to finger holds on touchscreens, including those with a mouse or trackpad.
An attached mouse can hover to preview and right-click for its native menu.
The floating layer observes the visible card and its side-anchored row so placement follows
sidebar resizing. Session cards float beside the rail
with viewport-aware fallback; other floating descriptions keep their placement.
The session title card and Overview About share the progress, usage, timing and
Git presentation described in [session activity](session-activity.md). The card
uses the hovered row's progress; About uses the selected activity scope.
The owning hub supplies recorded Git identity through thread reads. For a
running local session, the checkout supplies the current branch when its
repository matches the recorded origin.
Three listener lifetimes stay distinct, and none grows with the number of
mounted cards. One shared document-scoped tracker, one owner per Document,
records whether a pointer is pressed or was lifted within the compatibility
window a touch browser leaves before its mouse and focus events. A long-press
gesture owns its window scroll and resize cancellation pair only from the
pointer that starts it until that same pointer ends or cancels it, so an idle
trigger owns none and a second pointer neither ends nor takes over the first
pointer's gesture. Separately, the floating-label hook dismisses a pending or
visible reveal on scroll or resize, and a visible card installs its own
document pointerdown outside-dismissal. Scroll and viewport resize cancel both
visible and pending reveals without changing navigation state. See the
[sidebar placement contract](../web-ui/design-system.md).

At 768–899px, [StackHost](../../cmd/evener-hub/frontend/src/shell/mobile/StackHost.tsx)
places that same Rail in a scrolling board column rather than a drawer.
The board uses the desktop sidebar width preference and leaves the active
reader mounted through the phone-to-tablet layout change.

For shared-notes transcript updates, S05's shared projector owns the
Conversation/System events visibility rule and prevents terminal fallback from
restoring hidden snapshots. S01 records `NOTES_CONTEXT` transcript snapshots for
both human and agent updates while omitting agent-only self-echoes from model
requests until compaction re-projects the current state. S02's browser renderer
and S03's native labelled
notice preserve complete literal text behind an initially folded disclosure,
with explicit expansion scoped to session and item. S03 keeps list-row text
bounded and resolves expanded snapshots from retained canonical turns, falling
back to available row text when that lookup misses.
Native's Conversation-only
presentation also suppresses snapshots because its display adapter projects at
Intent before applying that mode. Saved human-note messages and the web editor under Overview → About
remain independent. See the [shared-notes guide](../web-ui/shared-notes.md).

Task rows use the shared `appwire.Task` representation for persistence and protocol reads;
`agent/task` retains aliases for the store API. A task-list result of `null` means data is
unavailable, while `[]` is an authoritative empty list. SDK generation preserves this
distinction, and client adapters own validation and display-field normalization.

S02 exposes task totals in the browser footer and accessible tab name.
The Tasks panel shows progress and task groups. Standalone task surfaces retain their aggregate headers.
Activity resource rows share one padding inset at each row or disclosure summary
boundary. See [session activity](session-activity.md#client-lifetimes) for the
presentation and retained-row recovery contracts.

S05's [activity store](../../appwire-client/typescript/sessionActivityStore.ts)
refreshes jobs through the last displayed identity. It bounds the final request
by the displayed jobs still missing, so new arrivals don't silently grow the
historical window. S02's transcript and sidebar share that coverage and keep
explicit paging available. The browser's [activity subscriptions](../../cmd/evener-hub/frontend/src/stores/sessionActivity.ts)
share one store per client, session and scope. Count displays and inline
tools select their own inputs without changing which resources refresh.

S05's [transcript projector](../../appwire-client/typescript/transcriptProjector.ts)
tracks source order across live updates. It can reuse entries within the last
active turn when that turn owns the ordered end of the document. S02 layers
[resident bodies](history-content.md) over display rows and owns per-pane
grouping, disclosure, measurement and editor state. Individual disclosures
observe their own bodies in that shared cache. Time readouts and draft
controls update independently of the [transcript](session-activity.md#client-lifetimes).

## Hub, hosts and sessions

S06 groups projects by archive status. The browser and iPhone
clients use the same grouping even when an older hub supplies a separate
catalog. See the [navigation boundary](session-activity.md#navigation-boundary)
for how clients route reads back to the right project.

[External harnesses](acp-harnesses.md) run on the workspace host.
The operator maintains the agent and Node. The hub owns
[connector installation and repair](../internals/acp-connectors.md)
for Claude, Codex, and Pi. OpenCode and Antigravity speak ACP
directly. The host resolves profiles and reports available options.
New Session passes the selected values to the worker.

The detached worker owns permissions, observed history, and
vendor session recovery. [Tool mode](acp-harnesses.md#give-the-harness-eveners-mcp-tools)
controls prompt and tool replacement. Child grants remain separate.
Full mode can also supply plugins, hooks, interactive questions, tool
cards, and compaction where supported. See
[launch diagnostics](acp-harnesses.md#diagnose-a-harness-that-will-not-start)
for a failed start.

| ID and responsibility | Entry points and implementation | State authority and recovery ownership | Owning references |
| --- | --- | --- | --- |
| **S06 Hub routing and discovery** — connect clients to local and remote sessions and keep navigation current | [Hub startup](../../cmd/evener-hub/main.go), [startup phases](../../cmd/evener-hub/hub_startup.go), [RPC routing](../../cmd/evener-hub/app_rpc.go), [hubcore](../../cmd/evener-hub/internal/hubcore), [appsource](../../cmd/evener-hub/internal/appsource), [rendezvous](../../rendezvous) | The hub handles local commands over its state-root Unix socket, falling back to TCP when no socket is reachable, and routes client requests across local and remote sources. Source registries and connections describe reachable work; daemon reads establish live session identity. Manager discovery owns one timestamped fleet snapshot, mutation forwarding classifies response loss before mapping errors, keyed `thread/start` coalesces concurrent retries through `CreationStore` and persists one `initialTurnMutationId` so Turn 1 runs at most once, while a corrupt store isolates keyed starts and keyless starts continue ([C02](friction.md#c02-uncertain-session-creation)). Session-tree deletion marks the tree deleting first, confirms every claimed ACP vendor group has exited before any file is unlinked, deletes children before their parent, and retries partially deleted trees from durable markers ([recover the tree](../internals/acp-children.md#recover-the-tree)). Source owners refresh routing and subscriptions; an unavailable source stays unavailable until its owner reconnects or the client refreshes, and the rebuildable search index is rebuilt from durable metadata. Archive-decision lifetime, live thread-read merging and document reads follow their owning guides ([session snapshots](../internals/evener-hub-web-routing.md#session-snapshot-and-live-delivery), [document reads](../internals/evener-hub-web-routing.md#session-document-reads)). Manager discovery retains volatile probe facts only while current; crashed rows stay visible but one eligibility rule excludes them from every live route, and remote, alias and disk-index rows never borrow local probe facts. Mutation error representation does not authorize replay. A project's manual archive decision clears when a top-level session is created there after the decision, reconciles from the same local and remote metadata and live snapshot navigation reads, is scoped to the owning source, and never triggers from a pre-decision session or a subagent. A directory's repository is decided among its own host's sessions, each hub normalizing only its own sessions' origins and sending that value on its thread rows, rows merged across hosts carry a repository only when every member agrees, and the project summary carries `repository`; hosts that recorded different repositories for one directory stay separate rows under keys of their own, each still addressing its source and directory. A hub answers a connected hub's project roster request with its own projects, each with its working directory and repository, and its running sessions with the facts a send needs; it refuses the request when peer messaging is off and answers unavailable when navigation is not running. A status query runs in its target's own per-host request pool so reconnect settlement never queues behind an attachment upload; reads alone never launch a daemon, and a mutation status read from a local session with no live owner answers from its persisted journal without launching one. A file-bearing `thread/start` refuses before spawn or forward when the selected harness or attached remote hub does not advertise file input, and a live-only host row reports file-input support from the current handshake while offline leaves it unknown. The harness catalog carries each ACP profile's advertised config options from a cache pinned to its installation, `evener/harness/options` probes with initialize and `session/options` only without creating a session so sign-in does not block it, and ACP `thread/start` forwards chosen options while native launches refuse them ([ACP harnesses](acp-harnesses.md)). Manager transcript windows route through live, saved and remote sources without taking a subscription: the hub owns view and item cursors, capability-gated older-daemon compatibility, source-specific fetch validation and a bounded least-recently-used store of exact canonical item bytes; eviction or hub restart makes that cursor stale instead of reconstructing bytes from mutable source state ([message windows](history-content.md#manager-bounded-transcript-reads)). A failed saved read has three outcomes. After a successful live reply that established an owner, a failed saved-history enrichment keeps that reply's boot generation and epoch. It states an attested absence, `daemonless` with `absenceAttested`, only from one roster snapshot, ancestry included, that showed nobody owns the thread, or from a ref that names a source this hub does not serve at all. Everywhere else, including a legacy peer's unqualified forwarded `daemonless`, it carries `unknown-owner`, because a failed read must never claim a daemon is gone when its only evidence is that it failed. A successful saved fallback may carry `daemonless` while ownership stays unresolved, which clients must not read as the daemon being gone. A daemonless read never runs or waits behind a full transcript-index rebuild: it answers typed retryable `transcriptIndexRebuilding` while one owned background repair runs per transcript, and a live writer sharing the sidecar serializes behind that repair; a stale sidecar schema or corrupt sidecar metadata is repaired the same way without fencing the session, and only an unreadable or incompatible transcript refuses service. Hub lifecycle separates installing a binary from restarting into it: `evener/hub/restart` verifies the recorded launch path and execs it in place, and clients confirm by process incarnation rather than build version. Startup runs as named phases over one shared runtime, each returning the cleanup it owns, and shutdown runs them in reverse so the lock releases last. The hub remembers remote hosts that reached attached state in `<HubStateRoot>/attached-hosts/state.json` outside `hub.toml`, starts a non-blocking reconnect for each remembered host on boot, and leaves never-connected configured hosts dormant. For `evener/files/search`, the hub resolves session roots live through `sessionCWD` (enforcing deletion fences and mid-session worktree switches), accepts exactly one of `ref` and `cwd`, backs confined breadth-first `execenv.WalkProjectFiles` scans with a 5-second canonical-root LRU/singleflight cache, and forwards remote session refs single-hop over `RemoteHubSource` on the per-host concurrent pool. The `evener/host/request` wrapper admits the `cwd`-addressed read as an idempotent read while refusing `ref` ([FilesSearchParams](../appwire-protocol.md#filessearchparams)). Remote targets expose each attached remote host's thread-start idempotency without dialing, and keyed remote starts forward `clientMutationId` to capable hubs while refusing keyed starts as `notAccepted` when the remote hub lacks support or is offline so clients keep older remote hosts keyless. | [Hub guide](../evener-hub.md), [remote sessions](remote-sessions.md), [attention navigation](attention-navigation.md), [scheduled jobs](scheduled-jobs.md), [session activity](session-activity.md), [session search](../internals/session-search.md), [hub endpoints](../internals/evener-hub-endpoints.md#the-local-socket) |
| **S07 Remote host lifecycle** — provision, connect, deploy, detach and remove machines | [sshconn](../../cmd/evener-hub/internal/sshconn), [host registry](../../cmd/evener-hub/internal/hostreg), [host operations](../../cmd/evener-hub/internal/hostops), [host leaf controllers](../../cmd/evener-hub/internal/hosts) (remote admin proxy, credential push, attach state, error classifier, routing-origin guards and free-space probe), [hub host manager](../../cmd/evener-hub/app_host_manage.go) (config, record store, hub.toml writer and boot reconcile in the sibling `app_host_*.go` files), [host provisioning](../../cmd/evener-hub/internal/hostprovision), [provision planner](../../cmd/evener-hub/app_host_provision_plan.go), [provision run](../../cmd/evener-hub/app_host_provision_run.go), [provision worker](../../cmd/evener-hub/app_host_provision_run_worker.go), [bridge provisioning](../../cmd/evener-hub/app_host_provision_remote.go) | Provision, connect, deploy, detach and remove remote machines. `hub.toml` lists hosts; the operation store owns machine records, journal entries and staged changes. A host change writes the store first and `hub.toml` second; an undo restores `hub.toml` durably before clearing the staged marker and receipt, and boot finalizes a staged change that reached durable `hub.toml`, rolls back an unlanded one without reusing its generation, and waits for `hub.toml` durability before settling. A store whose custody cannot be proven is left untouched until repaired, and quarantine leaves a signal naming the replaced store and corrupt bytes. A store that cannot open leaves `hub.toml` hosts serving and refuses host mutations until the store opens; the SSH reconnect supervisor retries connections, and deployment failures are classified as host diagnostics ([remote operations](../evener-hub-remote-operations.md), [host operation store and recovery](../internals/evener-hub-operations.md#host-config-storage-and-recovery), [state runbook](../internals/evener-hub-state.md), [remote session recovery](remote-sessions.md#recovery)). An explicit Connect probes SSH once with `ssh -G -v -E` and passes `-o StrictHostKeyChecking=accept-new` only when the effective policy is `ask` and every loaded config file in OpenSSH's trace is readable and omits the option, preserving explicit `ask`, `yes` and `no` policies while pinning a never-seen host key in `known_hosts`. `evener/settings/overview` carries the quarantine replacement signal so web Settings → Hub and the native hub screen show it beside other hub health facts. | [Remote operations](../evener-hub-remote-operations.md), [hub operations](../internals/evener-hub-operations.md), [hub state runbook](../internals/evener-hub-state.md), [remote sessions](remote-sessions.md), [host update steps](../evener-hub-remote-operations.md#update-selected-remote-hubs) |
| **S08 Daemon lifecycle** — start, restore, retire and resume session processes | [serve](../../cmd/evener/serve.go), [session construction](../../agent/session_init.go), [session restoration](../../agent/session_restore.go), [ACP MCP surface](../../cmd/evener/serve_acp_surfaces.go), [live session and exit ownership](../../cmd/evener/serve_live_session.go), [event bridge and drains](../../cmd/evener/serve_bridge.go), [retirement requests](../../cmd/evener/serve_retirement.go), [retirement evidence](../../agent/internal/retirement/evidence.go), [status mapping](../../cmd/evener/serve_status.go), [server](../../server), [hub session lifecycle](../../cmd/evener-hub/app_threadlifecycle.go), [boot resume](../../cmd/evener-hub/boot_resume.go), [restart after a crash](../../cmd/evener-hub/crash_restart.go) | Serve, restore, retire and resume session processes. Persisted session state survives the daemon; the hub owns discovery and start, while each session owns durable restore. Every daemon requires a bearer token and publishes it in its owner-only rendezvous entry when registration succeeds; a `serve` started with `EVENER_HUB_TOKEN` keeps serving on its listener if the rendezvous write fails, so the hub, which reads the token from that entry, cannot discover or dial it, while an ACP root exits on the same failure. Hub-spawned daemons use an owner-checked Unix socket. For an opted-in ACP root, the helper holds one private grant per live binding; only MCP `initialize` and `tools/list` answer before the session store commits, mutating helper calls require a live parent prompt, and viewing tasks is not gated ([trace the grant](../internals/acp-tools.md#trace-the-grant)). Refused idle delegate release checks preserve the daemon’s idle deadline; admitted work restarts it. The hub observes daemon retirement status and restarts a crashed daemon with accepted input or resumes killed sessions on boot when configured: the daemon retirement controller records why each automatic retirement attempt did not retire the process, and the daemon server projects that status before the hub receives it; a daemon on an incompatible protocol stays fenced read-only until its process exits, with Force shutdown as its stop path; SIGTERM preserves the in-flight durable mutation for restore, while an explicit Stop finalizes the turn as interrupted ([recovery after a crash](message-recovery.md#a-session-that-crashed-with-messages-to-run), [retired versus unavailable versus incompatible](../internals/daemon-idle-retirement.md#retired-versus-unavailable-versus-incompatible), [recovery and preservation](lifecycles.md#recovery-and-preservation-ownership), [incompatible daemon wind-down](friction.md#h13-wind-down-for-an-incompatible-session-daemon)). A hub-spawned daemon serves on an owner-only Unix socket in its run directory, or a private `/tmp` directory when needed, and the hub sends a request only after the kernel reports the listener runs as the hub's own user; a hand-started or pre-upgrade daemon publishing TCP keeps its session and is dialed without that check. An ACP root whose profile lists `children` delegates through `agent/acpdelegate`: each child is a vendor process with a bare session id and a `local:<childSessionID>` thread ref, and the controller owns admission order, per-parent lifetime, concurrency and follow-up ceilings, typed refusals, run settlement and stop fences ([ACP children](../internals/acp-children.md)). `RetrySafeTurnFunctions` owns daemon turn dispatch and capability wiring; roster watching observes daemon exit through rendezvous fsnotify plus a paced tick and fans `evener/thread/resync` re-reads to subscribers. With `resume_killed_sessions_on_boot` on, the hub keeps a durable live-set and each boot resumes exactly the sessions whose daemon it verifies gone, including the supervised-restart shape where every daemon SIGTERMs and removes its file, through the ordinary automatic-resume retry with its deletion, interrupted-restore and launch fences, while not recording sessions that stopped under a watching hub and warning once per systemd unit whose KillMode would kill daemons. A web session fenced by recovery sequences its explicit `thread/resume` behind its single Send action because delivery-uncertain rows live in the client outbox. A `pi` root follows the same opt-in as every other harness: its `[mcp.pi]` block grants the MCP surface with `tools = true` and delegation with `children = [...]`. The daemon publishes each in-process child's own ref and session ID with the serving root's instance identity and root-qualified boot generation, consistently across list and read; root replacement clears descendants and rejects late old-owner events, and observing a child does not grant sandbox approval. Callbacks resolve the current session on every call, including after `thread/clear` replacement. Admission coordinates retirement and input: automatic input waits while `thread/clear` prepares and publishes the replacement, then runs against it; a clear arriving between turns waits for that step instead of being refused, and is refused if the step starts a turn or the caller gives up, so it never waits out a turn and Stop stays available. Root delegate attention parked behind a Stop does not block retirement: it waits for the user's next message, and the transcript fold and durable queue restore it on resume. The preserved in-flight execution blocks idle retirement until a resumed owner reclaims and settles it. | [Daemon retirement](../internals/daemon-idle-retirement.md), [message recovery](message-recovery.md), [lifecycles](lifecycles.md), [subagent runtime contracts](../internals/subagent-runtime-contracts.md) |
| **S09 Session execution and goals** — own turns, model/tool rounds, questions, compaction and ongoing goals | [Session](../../agent/session.go), [execution](../../agent/session_execution.go), [pending questions](../../agent/internal/admission/pending_questions.go), [restored waits](../../agent/internal/admission/restore_questions.go), [model selection](../../agent/internal/model/selection.go), [model switches](../../agent/session_model_switch.go), [model calls](../../agent/session_model_call.go), [request measurements](../../agent/internal/contextmgr/measurement.go), [Responses replay](../../agent/internal/model/continuation_anchor.go), [goal runtime](../../agent/internal/goal/runtime.go), [goal scheduling](../../agent/session_notes.go), [progress assessment](../../agent/internal/goal/progress.go), [continuation handoff](../../agent/internal/goal/continuation.go), [context manager](../../agent/internal/contextmgr), [guide disclosures](../../agent/session_prompts.go), [singlecall](../../agent/internal/singlecall) | The session loop owns conversation mutation, turns and model/tool rounds, questions, compaction, goal scheduling and memory binding. `modelSelection` orders picks by issue. Session fetches live listings outside its lock and rechecks the winner under the lock when committing the profile. A rejected pick cannot displace an earlier valid one. Admission tracks validated `ask_user` calls, pending references and the free-form await-answer pause under the session lock. The session preserves the unresolved tail through compaction ([session questions](session-questions.md#admission-and-delivery), [compaction and recovery](session-questions.md#compaction-and-recovery)). Compaction keeps the human partner messages, including steering sent during a turn and an attributed parent-agent steer, in front of the model: when the carry budget allows, a summary turn carries them verbatim beside the model text and points to the session transcript for recovery; over budget the checkpoint and carry shed agent text and tool output first, and if the partner messages alone overflow it keeps every one, trimming only the middle of very long ones with a transcript pointer, never touching short instructions. Past a quarter of the model context window, the summary carries the newest messages verbatim and gives the oldest to the summarizer, quoting their permissions and holds, with a reminder to read them verbatim from the transcript. A newest message that alone exceeds the carry ceiling has its middle trimmed with a transcript pointer when the session keeps a transcript, and otherwise goes to the summarizer with the oldest. Compaction writes a summary only when every route a summary may take (a configured cheap model and the session model it falls back to) either has neither limit known or has an effective input budget at least that of an uncapped 50,000-token window. The budget starts from a known window less a quarter for the reply, caps at a known input cap and subtracts the safety reserve (1% of the smaller known window or input cap, at least 1,024 tokens); a route below it leaves the deterministic checkpoint in place, which keeps the partner messages and carries an earlier summary forward whole, first and within its cap, so a repeated compaction still sees it. The launch prompt renders once and is reused verbatim across cold restore and root fork; environment changes reach the model through appended environment context, while context management builds each next request from history. Large foreground `shell` and `>6 KiB` `grep` results deliver a bounded `<=32 KiB` (`<=48 KiB` per round) uncached preview on the immediate model turn with `read_transcript` auto-disclosed, then fold in place to their compact `~1 KiB` digest carrying a copy-pasteable `read_transcript(transcript_ref=..., offset_bytes=...)` restore call once the assistant consumes the turn ([tool output fold](../../agent/internal/toolexec/output_fold.go)). Quiet waits and wakeability follow [session replies](session-replies.md#choose-a-call); goals and admission follow [goal](lifecycles.md#goal) and [goal admission](lifecycles.md#goal-admission); quota waits stay inside the model call and follow [rate limits and usage limits](../llm-providers.md#rate-limits-and-usage-limits). Metadata and journals retain progress for restore; summary failures keep diagnostics and recovery routes, and a served session, one a daemon consumes events from, pauses when its transcript cannot accept required turn records, including at input admission, and recovers by itself once it can record again, while ordinary append failures leave it running with a warning, and an unserved session keeps running with a warning ([summary failure diagnostics](history-content.md#summary-failure-diagnostics)). File attachments are admitted through the same journal: bytes stage in the session scratch under `$EVENER_SCRATCH_DIR/uploads/`, the canonical record keeps content hashes rather than payloads, and the model sees a bounded system-notification manifest naming each file beside user text ([session input](session-input.md)). The budget window and its source ride the model-switch record, session metadata and context metrics every client reads. With foldable history the agent gets at most one early `compact_context` prompt per compaction cycle after new work consumes 50% of the space left by the first request, or 12.5% after a `task_list` completion leaves more work; the first measured input at session start or after a successful fold sets the baseline, and explicit `compact_at_percent` or model `compaction_threshold` suppresses the prompt. Automatic compaction triggers at the configured compaction threshold (an explicit session `compact_at_percent` wins over the model's `compaction_threshold` in either direction, and 90% of the window is the default), the context meter projects that trigger in tokens while keeping the real or assumed window, the agent is nudged to compact itself at 75% (five points below a lower trigger), and a summary backstop sits at 95% at a higher trigger ([CLI](../cli.md)). Event-triggered bundled guide disclosures (`running-jobs`, `reading-transcripts`, `using-worktrees`, `using-code-mode`, `writing-code-workflows`) activate through the native skill lifecycle after qualifying tool rounds when complete content is absent from live history and no preload or pending obligation covers it, entering the inventory so `compact_context(reload_skills)` and automatic compaction can reload them and leave the immutable launch prefix untouched ([automatic guides](../internals/skills.md#automatic-guides)). Code Mode guidance rides inside `run_code`'s cached tool definition with no launch instructions preload, `using-code-mode` loads on demand and companion docs split by bundled versus filesystem skill as in S18. Layer 3 compaction checkpoints record the active `code_workspace/` generation and compact L2 variable manifest, and startup restore scans raw pre-compaction entries (ignoring synthetic interrupted repair turns) to reconcile `code_workspace/head.json` to the latest committed `Turn.CodeCalls` generation. Single-shot zero-tool sub-LM calls (`llm.query`/`llm.map` inside `run_code`) route through `agent/internal/singlecall` and roll usage onto `TurnToolResults.Usage`. A parent agent's steer into its delegate is kept alongside the partner's messages with its attribution, though it never answers the partner's questions. The summary prompt asks the model to quote the human partner's permissions, approvals, holds and stops rather than add or drop one. Nothing rewrites history ahead of the fold point, so the provider cache prefix survives until a fold. For an active `/goal`, the [goal store](../../agent/internal/goal/goal.go) marks a progress check due after three consecutive non-mutating continuation turns, on intra-turn loop detection, after eight continuation turns since the last check, or while a stall intervention is active. When a check is due, Session [calls the auxiliary model](../../agent/internal/goal/runtime.go) outside `goal.Runtime.mu` and `s.mu` at the start of the next continuation. The goal package interprets the verdict and decides whether an inline continuation can reuse a delivered prompt. Read-only investigation, planning and review count as progress, a first supported stall finding injects concrete evidence and a suggested next step as durable steering while persisting `StallIntervention` in `GoalSnapshot`, a persistent stall after that recovery opportunity blocks the goal with the concrete impediment, `waiting` parks only when wake-pending dependents exist, and unavailable or uncertain evaluations fail open. Usage-limit waits with a reset time stay inside the model call, as described under [rate limits and usage limits](../llm-providers.md#rate-limits-and-usage-limits) and [session activity](session-activity.md#navigation-session-status): every turn kind waits, with no requests until reset, the session stays busy and does not retire, a running drain does not end, idle-runtime release and retained-capacity reclamation leave a waiting delegate's runtime and input in flight alone, drive admission and a reclamation claim decide under one controller lock, a waiting drive's hung-turn bound pauses and restarts with its full timeout afterward, and its drive-budget slot is returned and retaken (queueing behind other drives if full) before retrying; notifications queue behind the turn and an active goal stays active; the call retries at the reset, retries at once on a model switch with the turn's earlier rounds becoming prior history subject to replay provenance (no other model's signed thinking or encrypted reasoning is sent), and a steer, queued message, queue steering or admitted start wakes one retry (steering rides it, including a steer arriving after the request's own steering drain) that waits again if the limit still holds, spending no model rounds; Stop or Close cancels the turn, a delegate Stop also reaches a parent-driven notification turn waiting on a finished delegate and ends it nonfatally leaving its owned work running, a one-shot `evener run` and its delegates (`TurnEndsProcess`) fail fast, and a daemon restart interrupts the wait; the session's thread failure summary names the limit and its resume time; the daemon sends it on the working thread (a delegate's on its own thread-list row, sampled from the live tree when the list is read, and on the delegate's own thread read from its stored projection: the wait's start announcement materializes the stamped summary there, and the wake that sends the retry or the turn's end clears it — the deadline passing clears nothing), the hub keeps it on the working row, on a delegate's read-only alias row and in the tree's live facts for a local delegate, and a waiting finished delegate stays working although its lifecycle reads idle (a failure summary with a resume time is the one a non-Failed row carries); every surface draws one tri-state reading, counting down to the resume time while ahead and showing pending words once passed while the daemon still holds the wait; the pane's line is the liveness level `quota`, first ahead of silence-derived readings and outside quiet gates, carrying the call's model tag and elapsed time only from a live announcement (advancing from the announcement's receipt and clamped at zero) and holding its deadline only from the live announcement's resume instant or `ThreadModel.quotaResumesAt` (no client-clock countdown from retry delay); an older unstamped daemon shows no wait, chip or elapsed attribution in the pane and installs no deadline, and only an unstamped wake or terminal frame naming the wait's owning turn ends a held wait, while sidebar roster facts still show the wait; only the daemon's zero-delay wake, a turn boundary or an authoritative read showing no wait ends it, wake and resumed-retry frames are ordinary progress with no residue (no chip, countdown or restamped stall clock), unrelated frames never end a wait, a non-active status frame drops it, and a usage limit with no reset time fails the turn with the permanent-failure attention pause. | [Session questions](session-questions.md), [session replies](session-replies.md), [lifecycles](lifecycles.md), [memory](memory.md), [history content](history-content.md), [LLM providers](../llm-providers.md), [architecture](../internals/architecture.md), [subagent runtime contracts](../internals/subagent-runtime-contracts.md) |
| **S10 History and transcript** — preserve work and provide readable, paged history | [Transcript](../../agent/transcript), [logical reader](../../agent/transcript/history.go), [restore scan](../../agent/internal/conversation/superseded.go), [archive publication and restore](../../agent/transcript/archive_replace.go), [idle catch-up](../../cmd/evener-hub/transcript_catchup.go), [batch limits and checkpoints](../../cmd/evener-hub/transcript_pass.go), [family discovery](../../agent/internal/delegatestore/read_events.go), [family reservations](../../cmd/evener-hub/transcript_reservation.go), [surviving writers](../../cmd/evener-hub/transcript_owners.go), [storage and recovery](history-content.md#transcript-storage-and-recovery), [transcript read and discovery tools](../../agent/internal/transcripttool), [live job output flush](../../agent/jobs.go), [stored transcript lookup and search](../../agent/internal/transcriptsearch), [range selection and rendering](../../agent/internal/transcriptview), [retained output and search](../../agent/internal/retainedoutput/read.go), [API log result projection](../../agent/internal/conversation/tool_results.go), [session persistence failure](../../agent/session_stream.go), [server history](../../server/history_read.go), [history queue](../../server/thread_history.go), [transcript index](../../internal/transcriptindex), [selected history pages](../../internal/apphistory), [transcript projection](../../internal/apptranscript), [live overlay](../../internal/appoverlay), [older-page demand](../../appwire-client/typescript/historyPaging.ts) | Transcript records are authoritative; indexes, projections, sidecars and the browser outline cache are derived and rebuild from those records. The history publisher delivers recorded messages before live previews are removed, and producer-stamped records project quiet-yield notices and awaited-answer pauses without a second store ([live message handoff](history-content.md#live-message-handoff)). The history packer owns Manager window selection, bounds and elision ([message windows](history-content.md#manager-bounded-transcript-reads)); the writer keeps the original readable when persistence fails and settles rollback; a served session, one a daemon consumes events from, pauses when its transcript cannot accept required turn records, including at input admission, and recovers by itself once it can record again, while ordinary append failures leave it running with a warning, and an unserved session keeps running with a warning. A derived projection or index that fails is reclaimed and rebuilt by its owner, and history reads retain their demand and paging contracts ([history content](history-content.md), [transcript tools](../tools/transcripts.md), [pagination and recovery](session-activity.md#pagination-and-recovery)). A pre-stamp legacy `communicate({})` quiet yield still renders its muted notice while unstamped assistant prose stays visible. Each build's transcript-index sidecar is keyed by its projection so an older daemon keeps its own beside the hub's; deleting a session removes every projection's sidecar; a rebuild reclaims superseded projection sidecars unused past a grace period down to their lock file so the next handle rebuilds into the same directory and lock inode, never reclaiming a sidecar in use and making the new build and pointer durable before emptying anything, including the legacy unsuffixed `.index` directory. History deletion and compaction never own deletion of active memory files, and logical forgetting never erases recorded context or retained tool artifacts. Memory-context turns remain historical user-source evidence; their original text, typed projection, browser formatted and literal-source inspection, and decode-failure behavior follow [memory context](memory.md#context-and-editing), while the iPhone's refresh notice expands through the generic transcript fold to its recorded text. | [History content](history-content.md), [transcript tools](../tools/transcripts.md), [session activity](session-activity.md), [browser data flows](browser-data-flows.md), [AppWire protocol](../appwire-protocol.md) |
| **S11 Input, queues and attention** — retain sends, steers, interrupts, queued messages and pending delivery | [Live admission](../../agent/session_client_mutation.go), [durable input commands](../../agent/internal/admission/commands.go), [queue transforms](../../agent/internal/admission/transform.go), [turn claims](../../agent/internal/admission/claims.go), [live inbox](../../agent/internal/admission/inbox.go), [Stop and claim settlement](../../agent/internal/admission/stop.go), [journal and committed snapshots](../../agent/internal/mutationstore/store.go), [durable encoding](../../agent/internal/mutationstore/persist.go), [mutation schema](../../appwire/input.go), [shared outbox](../../appwire-client/typescript/state/mutation/outbox.ts), [browser pending turns](../../cmd/evener-hub/frontend/src/panes/session/composer/queue/pendingTurnsStore.ts), [iPhone outbox](../../ios/Packages/EvenerKit/Sources/EvenerCore/Mutation) | Client storage owns unsent intent; daemon mutation and queue state own accepted work, including text atom locations and canonical activation identities. The daemon journal owns mutation deduplication and recovery answers, so `evener/mutation/status` settles already-sent payloads by id without resending bytes; editing a delivery-uncertain row replays the existing identity when unchanged or sends a new message under a fresh identity when changed. Durable recovery and mutation replay retain editing metadata without authorizing activation; live frames settle durable records, and queue rereads preserve locations for fresh clients. Recovery follows [session input](session-input.md#queue-steering-and-stop-holds), [browser controls](message-recovery.md#browser-controls), and the [stop and cancellation outbox](../design/stop-cancellation-outbox.md): the client outbox retries intent, the daemon rejects or parks it under fences, and Stop or recovery resolves it without duplicating accepted work. Delegate updates and reports reach the owner as attention, never as steering; a parent `delegate_send` into a running delegate is steering, and both composers decide Send, Queue and Resume through one shared send and queue gate. Hub backpressure (`connectionBackpressure`) refuses retry-safe mutations in band at high-water inbound-queue depth without queueing them: the shared dispatcher keeps the record queued and rolls back its attempted marker, the browser surfaces busy on the row and paces retries from 500ms doubling to 15s, and the direct-send fallback surfaces the hub message with no automatic retry. A send pressed on a recovery-fenced session parks without a request until resume reconciliation clears the fence, then dispatches exactly once and drains parked rows in order, while repeated presses keep offering Send and re-drive the resume. A failed resume drive retries automatically with capped backoff from 5 s doubling to a 60 s cap while the restart obligation stands, updating its row quietly without a new failure announcement, and a press joining an in-flight drive hears that drive's failure as its own. A user Stop retires the armed retry on either identity, including another tab's durable stop epoch, and a drive whose Stop lands mid-flight on either identity arms no automatic retry. A resume-forced reconnect re-reads both durable stop epochs once the replacement connection settles and cancels on confirmed mismatch. A reconcile that fails only because storage will not answer records `storage-blocked` and discovery retries the reconcile until it succeeds; browser discovery checks for silent peer changes every two seconds but rechecks unchanged parked work only once a minute or on a real wake. A web composer send whose durable write storage fails falls back to a plain RPC, while an iPhone outbox write failure sends nothing and keeps the draft; only the fallback may admit a storage-blocked ref, while the durable dispatcher, queued Retry and recovery banner stay fenced and a genuine reconcile failure beside a storage-blocked record still refuses the fallback ([C13](friction.md#c13-storage-unavailable-send-fallback-ordering-and-stop-fence)). | [Session input](session-input.md), [message recovery](message-recovery.md), [stop and cancellation outbox](../design/stop-cancellation-outbox.md), [AppWire protocol](../appwire-protocol.md), [session questions](session-questions.md) |
| **S12 Jobs, delegates and watches** — run background work, inspect descendants and deliver relevant attention | [Jobs](../../agent/jobs.go), [shell process lifetime](../../agent/internal/supervision/job/process.go), [job drain](../../agent/internal/supervision/job/drain.go), [journal recovery](../../agent/internal/supervision/job/recovery.go), [running job registry](../../agent/internal/supervision/job/registry.go), [watch registry](../../agent/internal/supervision/watch/registry.go), [child generations](../../agent/internal/supervision/children/generation.go), [child registry](../../agent/internal/supervision/children/registry.go), [delegate sandbox policy](../../agent/internal/supervision/delegatebox/role.go), [watch requests](../../agent/internal/supervision/watch/parse.go), [watch results](../../agent/internal/supervision/watch/result.go), [watch frames](../../agent/internal/supervision/watch/frame.go), [live watch configuration](../../agent/watch_config.go), [watch cadence](../../agent/internal/supervision/watch/clock.go), [watch fire paths](../../agent/watch_runtime.go), [delivery accounting](../../agent/internal/supervision/watch/accounting.go), [subscription history](../../agent/internal/supervision/watch/continuation.go), [watch send rail](../../agent/watch_send.go), [watch delivery ledger](../../agent/internal/supervision/watch/ledger.go), [child drive](../../agent/watch_send.go), [delegate runtime](../../agent/delegate_tree_controller.go), [inline cell delegates](../../agent/delegate_send.go) (split by lifecycle stage: [activity reporting](../../agent/delegate_tree_controller.go), [quiet watch](../../agent/delegate_tree_attention.go), [attention drive](../../agent/delegate_tree_attention.go), [owed bootstrap](../../agent/delegate_tree_restore.go), [attention escalation](../../agent/delegate_tree_attention.go), [send](../../agent/delegate_send.go), [create](../../agent/delegate_create.go), [idle restore](../../agent/delegate_create.go), [resource bootstrap](../../agent/delegate_tree_restore.go)), [activity reads](../../agent/session_activity.go), [live and retained activity queries](../../agent/internal/activityquery/), [job views](../../agent/internal/jobview/), [retained output and search](../../agent/internal/retainedoutput/read.go), [activity invalidations](../../agent/session_activity.go), [shared prose bound](../../agent/activitybound/activitybound.go) | Run background jobs, delegates and watches, inspect descendants, and deliver relevant attention. Shell, watch and delegate records keep separate durable authority: the delegate journal owns pending-attention queues and NeedsAttention projections, shell start events own background eligibility, and immutable descriptors and owner refs provide addressing. The job manager's live runs and finishing completion channels live in the [running job registry](../../agent/internal/supervision/job/registry.go), which uses the manager's `mu` for membership, iteration and finishing channels. The same lock guards active watches and detached watches awaiting a terminal flush. Output reads use snapshots and retention floors, falling back to saved job output only for a dead local owner. The receiver transcript remains rendered history, while owners drive children, retry journal delivery with backoff, and keep Manager subscriptions bounded. Guides: [session activity](session-activity.md#apis-and-ownership), [job control](../internals/job-control.md), [delegate reports](session-activity.md#delegate-reports-and-run-identity), [session replies](session-replies.md), [lifecycles](lifecycles.md), [subagent runtime contracts](../internals/subagent-runtime-contracts.md). `job_list` bounds name and description previews within its registered page budget while preserving selected membership when fixed fields fit; structured state and durable briefs remain complete, with configured-limit truncation recovery owned by the tool registry. Inherited `ToolMode` and `CodeMode` resolve after the final tool ceiling, so a child whose ceiling omits `run_code` falls back to `direct` so its authorized direct tools stay callable. Inline tool selections bound both the initial grant and which tools a child can recover on resume. Cell-owned inline delegates (`agents.run`, `agents.spawn` and `agents.send` inside `run_code`) run as generation-scoped `InlineOnly` delegates whose parent-attention packets are suppressed at the executor boundary and whose unfinished runs are torn down when the owning cell settles. Attention a settled request already presented is consumed at turn end, and compaction keeps the turn behind every pending attention item and behind an accepted generation's trigger until a settled request presents it, with a restarted owed generation restoring its turn into resumed history and restore placing a missing older turn ahead of every later pending turn the resumed history still holds, so a fold cannot hide an item from the turn that would consume it. An update or report arriving while its owner's turn runs is taken at that turn's next model request or at its end, however the turn ends. A user's stop of one delegate (`evener/delegate/stop`) ends that delegate's run alone, so the delegates it started keep running and still report to it: what they send wakes it for a new run, which presents it in the order it was sent; `job_stop` on a delegate stops the subtree ([DelegateStopParams](../appwire-protocol.md#delegatestopparams)). When the journal cannot take a finished generation, the running daemon warns once with the refusal and retries with backoff until the journal takes it, a stop closes the generation or the session closes; the result is delivered once and no successor starts before it. | [Session activity](session-activity.md), [job control](../internals/job-control.md), [session replies](session-replies.md), [lifecycles](lifecycles.md), [subagent runtime contracts](../internals/subagent-runtime-contracts.md) |
| **S13 Worktrees and scratch** — preserve working files across isolation and resume, and give each session a scratch directory for its lifetime | [Worktree tool dispatch and delegate helpers](../../agent/internal/worktree/delegate_dispatch.go) with [create, switch/adopt/exit, remove, and list](../../agent/internal/worktree/runtime_ops.go), [sweep](../../agent/internal/worktree/runtime_sweep.go), [session facade, delegate lane lifecycle, and control environment](../../agent/session_worktree.go), [Git, locks, occupant and worktree records](../../agent/internal/worktree), [worktree occupant and resume](../../agent/internal/worktree/occupant.go), [session scratch](../../agent/sandbox/session_scratch.go) and [session temp](../../agent/sandbox/session_tmp.go) | Git owns working trees and commits. A record in session state marks each managed worktree and holds its path; cleanup follows the default prompt, tool guards and collectors, and delegates report ignored files their parent should keep. A session scratch lives in its root tree, survives idle release and reopens in place on resume, including a scratch kept in an older tree so transcript paths stay valid; a permanently disposed delegate lane removes its own named scratch immediately while leaving any shared parent scratch intact, and startup sweep reclaims crash leftovers and aged unlocked empty named scratch directories under ownership protections. The scratch directory announced on a thread comes from recorded metadata and is re-read after the initial input completes, because an unsandboxed first upload can create scratch after the pre-turn read answered. See [worktrees](../developing-evener/worktrees.md) and [sandboxing](../sandboxing.md). A session's scratch path is `<tmp>/evener-<uid>/scratch/<root>/<session>`; commands get a separate `$TMPDIR` at `evener-<uid>/tmp/<session>` in a base other users can reach, readable by other users and removed at session end with redirected caches. Sandboxed and unsandboxed sessions share the same two directories, a sandboxed session keeps both outside every root it can write and moves to the next temp base when needed, and allocation, serving, removal and sweep share one list of scratch bases. A delegate sharing its parent's environment or re-rooting its wrapper uses the parent's directory and records the owner, tree and base its scratch occupies; the hub serves and removes only scratch the session's user allocated, refusing planted trees under the same names. Files uploaded with a turn materialize under that scratch at `$EVENER_SCRATCH_DIR/uploads/` and are recorded by canonical content hash so the mutation journal, transcript projection and `/doc/file` route agree on the same path ([session input](session-input.md)). The hub deletes a root's tree on archive or deletion once no daemon is running it, a writable root that contains the session's state dir, Evener's state root or the hub state root refuses the session at start, and when the repository's worktree root is such a root, as with a repository at `~/.git`, a writable session's worktree root is the folder it started in instead, and that refusal check judges the folder. Choosing a narrower workspace or turning the sandbox off restores operation ([sandbox internals](../internals/sandbox-internals.md#threat-model)), and environment swaps move scratch ownership between live environments. | [Worktrees](../developing-evener/worktrees.md), [sandboxing](../sandboxing.md) |

S08 records [startup hook context](../internals/hooks.md) as S10 history
for fresh native roots before the first prompt. A pending hook stop or
unrecorded reminder keeps the session resident under the
[idle retirement rules](../internals/daemon-idle-retirement.md).

S08 also owns [ACP worker retirement](../../cmd/evener/serve_acp_retirement.go).
The Hub sends the archive decision separately from the timeout so a short
timeout alone cannot end a [nonresumable conversation](acp-harnesses.md).

The [conversation](../../agent/internal/conversation) pairs S09's
[live history](../../agent/internal/conversation/history.go) with the S10
[recorder](../../agent/internal/conversation/recorder.go). On resume it
[reconstructs history](../../agent/internal/conversation/recovery.go) from
retained entries, [repairs interrupted tool rounds](../../agent/internal/conversation/repair.go)
and maps fork boundaries and public ordinals to the repaired history.
[Session](../../agent/session_compaction.go) publishes live repairs and retries
pending watch sends. The recorder tracks
turns held before attachment, results still owed and the entries a fold must
replay. A tool can keep private evidence in the model context while writing
a different message to disk. Only an exact
match lets history drop the message and read it back later. [Pair publication](../../agent/session_transcript.go)
holds the attention lock across both updates so a fold cannot split them.
The [history sweep](../../agent/internal/contextmgr/history_stub.go) prices
older turns it can reload exactly. The measured anchor, newest checkpoint
and newest summary stay resident.
During compaction, [fold replay](../../agent/internal/contextmgr/fold_replay.go)
selects the recorded pairs, retained turns and pending questions in one scan.
[Fold markers](../../agent/internal/contextmgr/fold_markers.go) match each
source marker once, copy skill receipts and carry coverage forward. The fold
preserves the latest [voice association](../../agent/internal/conversation/voice.go).
The [session](../../agent/session_compaction.go) publishes the fold and checks
for questions that arrived during the scan.
[Transcript writes](../../agent/session_transcript.go) release the session lock
during I/O, retry refused results in order, and leave recorded entries that
still need sync in place.

[Forks and asides](../../agent/internal/conversation/branch/fork.go) copy stored
turns and write child lineage without opening a live session. The branch owns
[inherited displays](../../agent/internal/conversation/branch/html.go) and
[rollback](../../agent/internal/conversation/branch/cleanup.go) under the same
[canonical state directory](../../agent/schema/session_layout.go).
For [forked delegates](../../agent/internal/conversation/branch/delegate_context.go),
the branch stops before an unfinished tool round, remaps fold references and
leaves the parent's execution receipts behind. It records the prefix at the
child's transcript offsets before pinning inherited displays without drafts.
Conversation [stamps input authors](../../agent/internal/conversation/authorship.go)
and [recovers steering provenance](../../agent/internal/conversation/steering.go)
from journal records. The [delegate store](../../agent/internal/delegatestore/transcript_author.go)
identifies the logical parent from durable lineage.

S09's [event stream](../../agent/session_events.go) serializes sends with close.
A full queue can drop local events until a lossless consumer registers;
descendant forwarding continues independently. The [close deadline](../../agent/session_close.go)
is published outside the stream lock so a waiting sender can observe it.

S12 binds a [shell start](../../agent/delegate_tree_controller.go) to the delegate
generation that admitted it. The [shell receipt and parent accounting](../../agent/internal/supervision/job/parent.go)
stay with that generation even if the manager rebinds. The [delegate controller](../../agent/delegate_tree_controller.go)
admits delegate turns and attention drives. The [root session](../../agent/session_init.go)
shares a separate [notification drive budget](../../agent/internal/supervision/tree_counter.go)
with every descendant. Releasing a reservation wakes waiting drives.
S13 checks [worktree owner liveness](../../agent/internal/worktree/owner_liveness.go)
separately: a free lock can mean an idle, resumable root and alone grants
no authority to unlock or collect a lane.
[Creation](../../agent/internal/worktree/creation.go) prepares a reserved lane
using the session's control environment. If Git reports a failed add, the
session reconciles the result before discarding a newly created empty lane.
[Removal checks](../../agent/internal/worktree/removal.go) distinguish a
deleted lane from an unavailable directory and protect nested worktrees,
uncommitted changes and initialized submodules. The session supplies the Git
runner and orders the checks for each operation.

S12 binds the [job manager](../../agent/jobs.go) to its session before
publishing it. The manager captures [watch snapshots](../../agent/watch_config.go).
The [job registry](../../agent/internal/supervision/job/registry.go) uses the
manager lock to let concurrent callers share one finish attempt through delivery.
It [records the finish](../../agent/internal/supervision/job/journal.go) outside
the lock. Delivery retries reuse the recorded terminal generation.
[`job.Listing`](../../agent/internal/supervision/job/listing.go) snapshots
running jobs under the manager lock and releases it before reading the
journal. Live and stored records share the same
[activity projection](../../agent/internal/jobview/activity.go).
[Stored job reads](../../agent/internal/jobview/record_read.go) prefer the
owner's journal, honor session deletion and pair the selected output log with
the record that supplies its byte count.
The session routes notices and the [system message formatter](../../agent/internal/sysmsg/sysmsg.go)
frames them for the model.

S12 builds [watch lists](../../agent/internal/supervision/watch/projection.go)
and [trigger schedules](../../agent/internal/supervision/watch/status.go) from
snapshots. The [watch ledger](../../agent/internal/supervision/watch/pending.go)
rejects stale sends and plans replacements under the manager lock. The previous
frame stays published until the manager records the replacement in the journal.

The [delegate controller](../../agent/watch_runtime.go) ends matching
when the watched run ends. The source journal retains pending frames or, for
a silent watch that promises one, a single end notice. The notice follows any
ordinary result for the same receiver. [Recovery](../internals/job-control.md#restart-behavior)
finishes the handoff without starting another run.

A [watch receipt](../../agent/internal/supervision/watch/tree.go)
fences delivery on the issuing tree. [Settlement](../../agent/watch_send.go)
checks the frame's update sequence and acknowledges the original registration
even if another watch replaces it. On restart the controller snapshots receiver identities and source
journals. [Watch recovery](../../agent/internal/supervision/watch/recovery.go)
acknowledges a stable send only after its receiver's notice is durable.
[Journal recognition](../../agent/internal/supervision/job/legacy_delegate.go)
identifies retired delegate jobs and watches so restore can warn about them
without treating their identifiers as live delivery targets.
[Cold delivery](../../agent/internal/delivery/cold.go) reuses a recorded notice
with the same attention ID, even if the regenerated text differs.

The [session](../../agent/jobs.go) reads a bounded excerpt of the job's
output. [Delivery](../../agent/internal/delivery/terminal.go) formats terminal
and watch frames. Once the [tool round](../../agent/session_tool_round.go)
has persisted a terminal `job_status` result or a terminal foreground `shell`
reply, the [owning job manager](../../agent/jobs.go)
records the completion as consumed, removes the pending wake and forwards the
receipt. Reading a child's forwarded copy cannot consume the child's notice.

S09 and S12 settle shell-completion replay from runtime notification steering,
including older untyped runtime entries. Assistant, user and tool text, explicit
human or parent steering, and other known steering kinds cannot acknowledge a
completion. Runtime frame headers establish job identity and event type;
output excerpts and watch frames cannot settle completion delivery. This
authority boundary applies to every client; S10 preserves the original
conversation content. A completion arriving during a notification turn joins
that turn's next model request. The [job inbox](../../agent/internal/delivery/inbox.go)
counts it as delivered when that request goes to the provider. A turn that ends
before dispatch leaves it owed to one more wake without writing it twice.
Watch frames settle when written, before the call. [Delegate attention](../../agent/internal/delivery/attention.go)
requires a successful round and credits only the messages its successful request carried.
The [attention cause store](../../agent/internal/delivery/attention_causes.go)
carries causal provenance across the delegate hop.
On restore, the [attention fold](../../agent/internal/attentionfold) reconstructs
what the delegate still owes from its saved transcript.
A completion that arrives while a question is open waits for the reply's turn to
end. If that turn fails or a hook stops it, the session wakes once for it; if the
turn that wake starts fails too, nothing wakes the session again for it. A turn
the user stops starts no such wake. Nor does a reply that a `UserPromptSubmit` or
`SessionStart` hook kept from the model, because the model would read it in the
turn of that wake: the completion then waits for the user's next input, and the
session rests meanwhile. So does one that arrives behind any prompt such a hook
stopped, also after a restart.
News for a delegate that is idle, such as the end of a command it started before
the daemon went down, reaches it through the root session, which wakes the
delegate and takes no turn of its own for it. The news goes out as soon as
nothing holds it back: at the end of each of the root's turns, also between the
turns of a goal, and behind the turn that answers an open question, however that
turn ends. News a Stop holds back goes out with the user's next message, also
after a restart. Every wake for work already owed asks the same question,
`notificationWakeOwed` in [session state](../../agent/session_state.go).
See [job control](../internals/job-control.md).

S09's [session loop](../../agent/session_lifecycle.go) admits inputs and
checks that an execution is still current before accepting its results.
The [attachment store](../../agent/internal/attachments/uploads.go) stages and
publishes input files, and [formats their model manifest and summaries](../../agent/internal/attachments/presentation.go).
The [session](../../agent/session_client_mutation.go) ties publication to the
journal decision and discards unused staged files while retaining its locks,
persistence boundary and live publication. The
[mutation journal](../../agent/internal/mutationstore) owns durable input
records, pending-turn settlement, persisted recovery outcomes and selected
command preparation evidence.
S11 builds [two views](../../agent/internal/admission/projection.go) from one
snapshot: the queue in arrival order and pending input in mutation ID order.
After each turn, S11 [chooses the next action and tail permissions](../../agent/internal/admission/drain.go).
Claimed input takes priority over notifications and goal continuations; the
same decision gates notification consultation, quiet-yield goal holds,
delegate attention drives, and inline continuations.
[Admission](../../agent/internal/admission/carrier.go) owns steering carrier
priority, the open rail and whether waiting steering precedes a start or queued
message. [Recovered steering](../../agent/internal/admission/stop.go) and
[pending-turn settlement](../../agent/internal/mutationstore/transitions.go)
apply the same admission and journal owners after a restart.
When queued messages become one steering input, [admission](../../agent/internal/admission/compose.go)
combines them in order, adjusts mention offsets and renumbers colliding
attachment markers in both the text and the attachments.
Command selection resolves catalog keys and expands bodies in
[session command selection](../../agent/session_skills.go), records
preparation evidence in [mutationstore](../../agent/internal/mutationstore/store.go),
and [admission](../../agent/internal/admission/commands.go) appends the selected
bodies beside the original input.
[Admission](../../agent/internal/admission/user_input_turn.go) builds the
recorded user-input turn from prose, images, materialized files and typed skill
or command selections, and
[validates staged attachment paths](../../agent/internal/admission/input.go)
before the session appends the turn.
The loop owns queue claims, lock lifetimes, effects and ordering, and
evaluates the goal when admission allows it.
One [native run](../../agent/turn_round.go) lasts for one input. Its
[round driver](../../agent/internal/turn/rounds.go) tracks tool progress and
pending previews across rounds. It times each round, passes tool calls from
the filtered reply to execution and decides when to repeat, advance or finish. The
[session](../../agent/session_lifecycle.go) makes the model call,
[applies reply classification and tool-call stripping](../../agent/internal/turn/reply.go),
handles the
[response](../../agent/turn_round.go) and [executes tools](../../agent/turn_round.go).
The driver checks for [repeated tool calls](../../agent/internal/turn/tool_loops.go)
across rounds of that input. It counts tool rounds, server continuations and
empty or bare-text retries separately. The
[turn-budget warning](../../agent/internal/turn/budget.go) checks remaining
lifetime turns and persisted steering, while [task steering](../../agent/internal/sysmsg/task_steering.go)
renders current-task and task-list reminders. A
[provider attempt](../../agent/turn_round.go) uses the model selected for
that attempt, so a quota retry can switch models within the same turn.
Primary and fallback requests use the same [effort rule](../../agent/internal/model/effort.go)
with the chosen model's capabilities. Before the session records a reply or
runs its tools, the [response guard](../../agent/internal/model/live_rollover.go)
cuts off any turn the model invented after a forged turn boundary.
The [prepared call](../../agent/session_model_switch.go) carries that attempt's
priced request and original inputs for fallback. The [model round](../../agent/internal/model/round.go)
keeps retry evidence across routes and selects the best partial reply.
Each [stream attempt](../../agent/internal/model/attempt.go) owns the
content-event window, failure phase and salvage snapshot; the
[session stream consumer](../../agent/session_stream.go) wires stream events,
partial snapshots, previews and reset effects.
[Preview replay](../../agent/internal/model/replay/tool_previews.go) overlays
pending tool results on request copies. [Output folding](../../agent/internal/contextmgr/tool_output_fold.go)
selects consumed transcript searches for replacement with shorter results.
Each [streamed tool call](../../agent/internal/model/preview.go) tracks its own
preview. If the stream fails, [salvage](../../agent/internal/model/salvage.go)
recovers text and unfinished arguments without executing the call.
[Responses planning](../../agent/internal/model/continuation.go) chooses between
full history and the turns after a [matching response](../../agent/internal/model/continuation_anchor.go).
The model decides [which group runs next](../../agent/internal/model/fallback.go).
[Recovery](../../agent/internal/model/failure.go) uses [the rejected request's media](../../agent/internal/model/request_media.go)
to select a retry. Document, content-filter and context recovery claims last
for the input. The image-count retry allowance lasts for one model recovery
loop. A server continuation starts a new loop at the same tool round index.
The session dispatches requests, applies recovery and settles the round.
[Quota-wait delivery](../../agent/internal/delivery/quota_wait.go) owns the
wait's failure summary and its paired start and wake retry payloads; the
session owns the wait lifecycle, model switch, steering and emission.
[Replay](../../agent/internal/model/replay) projects history for the selected target.
It applies the target's media limits to [user images](../../agent/internal/model/replay/user_image.go)
and [tool results](../../agent/internal/model/replay/tool_media.go) on request
copies, leaving recorded history intact for the next target.
Replay owns [media replay decisions](../../agent/internal/model/replay/media.go)
across calls, including model-specific native-image rejection and omitted or
described tool images; the session retains that state and publishes the tool
list, deferred schemas, byte count and generation as one
[advertisement](../../agent/internal/toolcatalog/advertisement.go).
The [catalog](../../agent/internal/toolcatalog/disclosure.go) compares the live
schema with the latest pending or delivered revision for that tool. The session
queues missing schemas.
A tool-image [byte retry](../../agent/internal/model/replay/image_budget.go)
owns up to three smaller requests in the same round, their cumulative omissions
and successful cutoff; the session reprices each request, resets and sends it,
and emits the omission [warning](../../agent/session_model_switch.go). Replay
applies the learned image byte budget before token admission for that provider
and model. Only request copies lose older tool images. Exhaustion returns the
provider error without stripping documents or compacting history.
[External turns](../../agent/tools_only.go) share tools without a native run.
S18's [skill reload receipts](../../agent/internal/skillstate/handoffs.go) keep
handoffs in delivery order across compaction, failed saves and restore.
[Reload selection](../../agent/internal/skillstate/selection.go) checks requested
skills against the inventory and preserves the caller's order.
The [skill document reader](../../agent/internal/skillstate/documents.go) resolves
companion paths and separates document text from read notices. The session
runs the authorized read.
The [notes store](../../agent/internal/notes/state.go) publishes saved notes and links
together. The [mutation journal](../../agent/internal/mutationstore) remains
the source of the human note. [Notes runtime](../../agent/internal/notes/runtime.go)
serializes a render with edits and appends it to history when it changes.
[Note replay](../../agent/internal/model/replay/notes_history.go) escapes the
model-facing copy of restored and inherited notes. The transcript retains the
original text for display.

S12 uses the same [role grant](../../agent/subagents.go) to list delegate
tools and start a child. [Delegate capability tags](../../agent/internal/supervision/delegatebox/role.go)
use fixed summary order, with custom tool names kept in the role ceiling's
order and the Session mapping provider-visible names. [Role preloads](../../agent/internal/skillstate/activation.go)
use one invocation shape and freeze only non-blank rendered content, while the
Session mints operation identities, prepares the activations and keeps their
order and errors. The [descriptor record](../../agent/internal/delegatestore/record.go)
accepts and encodes a result schema before describe reads sandbox, environment,
profile or provenance state, and restores committed result-schema bytes into
an independent map for idle restore and prepared runs. The [live drain](../../agent/session_jobtree_drain.go)
uses [child grace windows](../../agent/internal/supervision/children/drain.go)
to stop waiting for a stalled run without skipping its successor. Its
[drain progress](../../agent/internal/supervision/drain_progress.go) owns the
quiet-pass backoff cadence, wake carry and outstanding verdict, and
[background escalation](../../agent/internal/supervision/background_escalation.go)
owns per-set announcement counts, full-park arming and watch suppression; the
session keeps its wake probes, lock lifetimes and turn effects.

On restore, [`delegatestore.State`](../../agent/internal/delegatestore/attention_ancestor.go)
finds the nearest idle, resumable ancestor with no pending stop. The session
transfers attention. The [descriptor](../../agent/internal/delegatestore/frozen_skills.go)
validates saved skill bodies and returns a copy in the saved order.
[Delegate recovery](../../agent/internal/delegatestore/recovery.go) indexes
start triggers by delegate and generation and returns open runs in journal
order. It reconstructs a subtree stop from the state just before the request.

S12 [captures a child's structured result](../../agent/internal/supervision/children/structured_result.go)
before validating it. A result within the size limit stays on the terminal
packet even when validation fails. An explicit JSON `null` counts as a result.
The [delegate store](../../agent/internal/delegatestore/artifacts.go) resolves,
creates and removes the child's artifact directory. The session decides when
to create it and when to clean it up.

S12 coalesces pending [roster frames](../../agent/internal/supervision/watch/roster.go)
by session reference. Each delta updates the entry in its original position.
An initial snapshot or resync replaces pending entries, and the merged trigger
counts the coalesced changes, dropped entries included. The roster has its own
size budget: the watch drops whole JSON entries and reports how to recover them.

S12 refuses wait-shaped actions at the tool boundary: a repeat `job_status` on
an unchanged running target and a [sleep-only command](../../agent/internal/shelltool/sleep.go) return a
park-prefixed refusal, and the refusal text, tool descriptions and system prompt all
say to end the turn so the completion wakes the agent. The session keeps no
wait primitive. [Supervision](../../agent/internal/supervision/job_status_polls.go)
compares successive observations of a job or delegate across turns. A terminal read clears
that target's entry. See [job control](../internals/job-control.md).

[Read history](../../agent/internal/readhistory/record.go) compares recoverable
text or image bytes. A clamped read, an unnumbered tail or a read past EOF
cannot establish a repeated range. [Tool execution](../../agent/internal/toolexec/result_json.go)
measures encoded JSON in characters and distinguishes an oversized result
from an encoding error.

S06 requires local `hub_state_root` storage with best-effort OS classification,
not an exhaustive filesystem allowlist. Hub startup, session construction, session
restore and ACP harness serving create a missing state root `0700` and tighten
Evener's own default state root, which native memory also lives under, to `0700`
without touching its contents. An existing state root the user chose elsewhere
keeps its mode. A state root's owner or mode never stops the hub, a session or
memory: a default root that cannot be tightened is used as it is. Unpersisted
sessions keep their work dirs in a per-process private temp directory that each
session clears when it closes. Endpoint observation is non-owning,
Linux owners retain flock plus an OFD marker, and hub/inspector upgrades must be
coordinated. S06 keeps session search in a rebuildable sibling of `past_index_db`.
Startup reclaims the legacy mirror in the durable index once, preserving hub
identity and user decisions. A later launch retries unfinished cleanup.
S07's [web Hosts](../../cmd/evener-hub/frontend/src/panes/settings/sections/hosts.tsx)
and [iPhone Hosts](../../ios/Packages/EvenerUI/Sources/EvenerUI/Settings/HostInventory.swift)
request a deployment plan only for a selected host. Review replaces the prior
plan for that host; confirmation deploys it. The [remote operations guide](../evener-hub-remote-operations.md#update-selected-remote-hubs)
distinguishes per-host deployment from restarting the controller into an installed build.

S07's settled journal and completed custody remain durable authority
during selective offline root relocation. The [state runbook](../internals/evener-hub-state.md)
owns that bounded procedure, independent-path preservation and proof limits.

S06 also owns a project's manual archive decision's lifetime: a top-level
session created in the project after the decision clears it, because
navigation otherwise files that session as archived at birth. The rule is
reconciled from the same local and remote metas and live snapshot navigation
reads, counts only sessions created strictly after the decision, is scoped to
the owning source, and ignores subagents. Session-level archive decisions
are untouched. A project coalesced across hosts by git repository keeps one
archive decision per member project key and source, and clients fan out
archive and favorite changes to every member.

S06 publishes [session archive changes](attention-navigation.md) from the
navigation index. The [web client](browser-data-flows.md#finding-a-session)
treats the saved decision and the sidebar refresh as separate outcomes.
S06 publishes the indexed session changes from one roster scan together,
so navigation sees all completed turns in that batch. Neither roster updates
nor saved history reads wait for full-text search. Search can reuse a committed index
to apply later changes but serves it only at the current metadata revision.

S06's [session search](../internals/session-search.md) matches IDs, titles,
opening prompts, and working directories. A separate index finds messages
that contain every unquoted word as a prefix and each quoted phrase as
consecutive whole words in order. The hub returns matching sessions with
excerpts. Clients can combine the groups by qualified ref.

S06's local session-deletion owner also removes the session's voice journal
records, including journals unopened by this process. Session and project
deletion share cleanup and retry behavior; refusal preserves those records.
See [voice conversations](voice.md).

S06's local live thread-read merge uses saved tasks and diagnostics only when
the daemon omitted those fields. Present live values, including empty ones,
avoid their saved projections and the delegate attention-transcript reads that
diagnostic reconstruction requires. Missing metadata and requested missing turns
retain their saved fallbacks. Remote threads never borrow local saved state.
This applies to all AppWire clients; see
[session snapshot reads](../internals/evener-hub-web-routing.md#session-snapshot-and-live-delivery).

S06's document server resolves each read from the owning live daemon descriptor
or freshly loaded archived metadata, independently of cached navigation roots.
Missing archived metadata is a not-found result; other metadata read or decode
failures are session-unavailable results. S05's shared document read demand
preserves and paces visible, connected readers' retry intent through those faults.
The next read after metadata recovery uses its fresh directory without an index
rebuild. Browser DocPane, native Reader, raw HTTP, image HTTP and attachment
downloads retain the same owning-session boundary. The web transcript shows
the recorded write; opening it beside the transcript reads the current file.
The web pane can show Markdown or its raw source from that read. Download
serves the whole file, in bounded chunks from the owning hub for a remote
session, even when the pane shows only the first 512 KiB. See
[session document reads](../internals/evener-hub-web-routing.md#session-document-reads).
Served roots are the session's working directory, its retained artifacts
directory, and its named scratch directory (absolute paths only, each resolved
by the same containment check and announced on the thread it serves), so a
screenshot or report a tool named by path opens the same way on every client.

## Capabilities and configuration

When the hub starts or resumes a daemon, `peer_messaging` (on by default)
determines whether top-level sessions get peer tools, Managers included.
This applies to native Evener and full-mode ACP. Delegates work through
their parent. A running daemon keeps the tools it started with. The hub checks its current setting on each
request, so turning messaging off blocks calls even if the tools remain
visible.

The [peer listing tool](../../agent/internal/hubtool/peers.go) serves `job_list`
with `peers` for other running sessions on the caller's hub and on
[connected hubs](remote-sessions.md#messages-between-hosts): ref, name,
project, project key, repository, instance, directory, branch, status, task
progress and whiteboard, beside a `scope` that names the caller's own project.
S05 authenticates the caller by its daemon binding, and S06 answers from its
roster and the repository index of its tree without opening a transcript. Rows
are the other sessions' own descriptions of their work and carry no authority.
See [peer listing](session-activity.md) and
[messages from other sessions](session-input.md#messages-from-other-sessions).

A session message request with `toProject` reaches every other running
session of the caller's project on this hub and on every connected hub. S05
authenticates the caller and charges the send once at entry; S06 takes the
receivers from its roster and one repository index built from the local tree
rows of both catalogs, reads each connected hub's project roster in parallel,
and delivers to the listed session instance through the same project branch
as a bridged delivery, without resuming a session. See
[sending to a project](session-input.md#sending-to-a-project).

S14 [tool disclosure](../developing-evener/system-prompting.md#tool-surface-design-progressive-disclosure-and-kv-cache-invariance)
follows the model's context: a pending or retained definition suppresses another
copy. If the last copy is lost, the next matching trigger supplies it again.

Anyone authorized to start a native Evener session can start a Global Manager
with `manager: true` or a Project Manager by also setting `projectManager: true`
on `thread/start`. The hub rejects a scope without the role and Manager starts
for external ACP harnesses. S08–S09 preserve both flags through resume, process
restart and Clear. Fresh roots, forks and delegates do not inherit them.

The daemon owns `thread.evener.manager` and `thread.evener.projectManager`.
S06 projects them on navigation rows; S02–S03 show the role read-only.
S05 authenticates the local daemon binding and identifies cooperating peers.
S06–S07 route operations through the Manager's own hub. A Global Manager can
supervise both kinds of Manager. For a Project Manager the hub [checks each
target](../../cmd/evener-hub/session_manager_project.go) against the current
Evener project, including on connected hosts. Only ordinary sessions qualify.
The [scheduler](scheduled-jobs.md#project-managers) retains the project on
restricted jobs and attempts. S08–S11 own target mutations, actor-attributed
history and approval.
S12 owns recorded observations and bounded recovery through the same local and
remote subscription paths used by human clients. Reattachment checks the
caller's ref and instance and retains only the same target instance and
generation; replacement or runtime restart ends the watch durably with
re-registration guidance. Authenticated Manager input and sandbox approval use
the target's ordinary human owners and retain the caller's actor identity.
Only native Global Managers with `delegate` can start independent workers on
any host their hub can reach: the
create block's optional `host` is forwarded as the start source, the hub's own
roster resolves or refuses it, and the receiving hub spawns locally under its
own validation. The create call takes `prompt`, `hub` and
`reasoning_effort` (which sets the created session's effort) plus the shared
`intent` argument every tool accepts; owned-delegate
arguments such as `name` do not apply to a created worker and are refused
with the arguments named rather than silently dropped, while a worker's
display name comes from `session_control`'s `rename` on its returned ref. See
[automation](../automation.md#manager-sessions), [job control](../internals/job-control.md#manager-observation-evidence),
and [remote operations](../internals/evener-hub-operations.md#remote-manager-and-input-support).

Session spawning is a separate start-time allowance, not Manager authority or
delegation. S01 resolves the global-layer launch default `session_spawning`
(false) and per-launch override `sessionSpawning` (`Default`, `On` or `Off`);
project layers reject the field. S08–S09 persist the resolved bit with the
session, preserve it through resume, process restart and Clear, and leave
existing sessions unchanged when the global default changes. S14 owns the
native root `start_session` tool: it requires `task`, creates an independent
ordinary session in the same project, and returns that session's canonical
link. The call grants no management or supervision authority, and peer
messaging follows [messages from other sessions](session-input.md#messages-from-other-sessions).
Each agent-started session resolves the global default then in force rather
than copying the starter's per-launch override; with the default on, it can
start further sessions with no hub-wide or depth limit. S01 applies the
[current sandbox and provider rules](../configuration.md#session-spawning)
when planning a new launch.

| ID and responsibility | Entry points and implementation | State authority and recovery ownership | Owning references |
| --- | --- | --- | --- |
| **S14 Tool execution and boundaries** — let the agent inspect, edit and run commands under the selected execution policy | [Tool dispatch](../../agent/session_tools.go), [advertisement and direct admission](../../agent/internal/toolcatalog), [Manager and schedule requests](../../agent/internal/hubtool), [call preparation and communicate arguments and results](../../agent/internal/toolexec), [HTML display](../../agent/session_tool_registry.go), [file handlers](../../agent/internal/filetool), [file read history](../../agent/internal/readhistory), [task arguments and results](../../agent/internal/tasktool), [task execution](../../agent/session_notes.go), [tool definitions](../../agent/session_tool_registry.go), [argument decoding](../../agent/internal/tool/args.go), [web fetch](../../agent/internal/webfetch), [image description side channel](../../agent/internal/model/vision/sidechannel.go), [vision route, media and retry decisions](../../agent/internal/model/vision), [doctor tool](../../agent/internal/doctortool/doctor.go), [registry/breaker](../../agent/internal/tool), [shell dispatch](../../agent/internal/shelltool/handler.go), [shell requests and results](../../agent/internal/shelltool), [code mode](../../agent/internal/codemode/runtime.go), [nested code dispatch](../../agent/internal/codemode/nested.go), [code worker runtime](../../internal/codeworker), [codemode engine](../../agent/internal/codemode), [nested call scheduler](../../agent/internal/codemode/nested.go), [inline delegate waits](../../agent/internal/codemode/agent_wait.go), [settled job evidence](../../agent/internal/codemode/settled_jobs.go), [artifact line counts](../../agent/internal/codemode/artifact_lines.go), [read-only filesystem operations](../../agent/internal/codemode/fs_host.go), [outer tool result history](../../agent/internal/codemode/result_history.go), [execution environment](../../agent/execenv), [sandbox](../../agent/sandbox), [escalation](../../agent/session_notifications.go), [web approval](../../cmd/evener-hub/frontend/src/panes/session/transcript/tools/sandboxEscalation.tsx), [iPhone approval](../../ios/Packages/EvenerKit/Sources/EvenerCore/Composer/ApprovalStore.swift) | Session hosts admit nested calls under the session’s execution policy and synchronize access to live delegates. The Session scheduler orders nested calls, and each inline wait shares one result among its callers. Session configuration and resolved environment determine execution access; sandboxing defaults off. A selected sandbox whose host check timed out starts unconfirmed: each spawn rechecks, commands are refused as retryable until the check answers, and the session recovers once it passes ([fail-closed floor](../sandboxing.md#the-fail-closed-floor)). In restricted mode on macOS with networking on, egress is limited to TCP/UDP, the resolver socket and AF_UNIX sockets under granted read roots outside masked paths ([network](../internals/sandbox-internals.md#network)). Attachment reads have their own root scope. Native and ACP calls share argument repair and validation. Dispatch owns hook results, loop intervention and execution; Code Mode runs async JavaScript in a root-tree worker pool with daemon-side external calls, where consecutive read-only nested calls run together and mutations run exclusively in arrival order, and an approval grants the resolved location for one invocation. Persistent workspace snapshots and content-addressed blobs live in `<session>/code_workspace/`: generation-pinned `head.json` is promoted only after the transcript commit, copied under `.gc.lock` across forks, asides and opt-in context forks, and left intact on predecessor sessions after `thread/clear`. See [architecture](../internals/architecture.md) for execution layering and [memory](memory.md) for memory wrappers. Unconfined file tools and command working directories impose no workspace boundary, while explicit policies and derived read-only roles retain theirs. `run_code` exposes confined `fs` and `fs.promises` plus allowed Node built-ins under session policy and the selected sandbox; in `hybrid` mode connected MCP server tools move into `run_code` as `tools.<server>__<tool>` while built-in direct tools stay on the direct surface, and `code_mode_only` suppresses provider-native outer `req.WebSearch`. The Linux worker memory watchdog counts descendants through a dedicated cgroup or procfs, using parent IDs where the kernel omits child lists. An eligible file denial in an interactive root session can request approval: the card names the location actually occupied after resolving parent symlinks and notes a differing requested path, and approval grants that resolved location for one invocation without changing session policy, while a symlink retargeted after the card refuses the re-run. A human Allow or Deny records an `approval_decision` notice in the transcript as approval history whose `raw.approvalDecision` web and native rows read, shown at every detail level and never folded into a run of system events; a stopped turn or closed session records no decision ([history content](history-content.md)). Tool-definition decorators use one shared schema clone that isolates serializable container state, preserves existing explicit representations and the fallback for unserializable values, and may normalize numbers in newly handled typed containers while preserving exact JSON values. A parked tool call has its own recovery limitations. The native root's `start_session` tool requires `task`, returns the canonical link of an independent ordinary session in the same project, and grants no management or supervision authority; the persisted session-spawning allowance permits the call. | [Sandboxing](../sandboxing.md), [architecture](../internals/architecture.md), [system prompting](../developing-evener/system-prompting.md), [memory](memory.md), [ACP harnesses](acp-harnesses.md), [session spawning](../automation.md#sessions-that-start-sessions) |
| **S15 Providers and credentials** — configure an account/endpoint and keep requests usable | [Provider configuration](../../cmd/evener-hub/app_instances.go), [per-model configuration](../../cmd/evener-hub/app_instances_models.go), [file recovery](../../cmd/evener-hub/app_provider_reload.go), [child configuration](../../cmd/evener-hub/internal/hubcore/child_provider_config.go), [credential store](../../internal/credentials/store.go), [LLM registry](../../llm/registry), [providers](../../llm/providers), [auth](../../auth), [launch wiring](../../cmdutil) | Configuration files and credential stores supply registry snapshots; providers own request and authentication behavior. HTTPS keeps credentials on its host and never redirects to HTTP, while plain HTTP may redirect; provider adapters own function-call identity, reasoning replay and protocol details. Web Save and check persists the credential, then performs a model-list check without launching; transient read failures retry with bounded backoff, and later failures do not erase a successful save. After the file parses and passes its schema checks, `[providers.<name>]` stanzas that fail load or validation stay isolated so healthy providers continue; a file-level TOML syntax error, unknown key or pre-registry schema rejects the whole file, keeps the previous registry active and refuses instance writes until the file is fixed ([provider file reload and isolation](../internals/llm-provider-config-and-launch.md#provider-file-reload-and-isolation)), and OAuth refresh and sign-in follow their owning paths. An OAuth completion the hub cannot check against its starting endpoint because it cannot key fingerprints or the flow began with no captured destination is never saved: the hub discards the flow, the client starts a fresh one against the endpoint the name resolves to now, and the hub refuses that start if the endpoint still cannot be keyed. See [connecting a provider](../connecting-a-provider.md#if-saving-or-testing-fails), [provider launch and recovery](../internals/llm-provider-config-and-launch.md#request-path-recovery-guarantees), [LLM providers](../llm-providers.md), and [GitHub Copilot subscriptions](../internals/llm-provider-config-and-launch.md#github-copilot-subscriptions). A hub-observed credential write replacing the checked instance's credential while a probe is in flight makes that probe result superseded: the hub refuses it as a conflict, and guided setup repeats the fresh read and check without rewriting the saved credential. The same per-instance fence covers an in-app access edit replacing what a probe reads, including a keyless instance's endpoint or a credential-header selector whose public revision and header name stay equal, retires the stale rejection, and a keyless probe never records a credential rejection. The connector edits only its controller host, and remote launch recovery never opens the controller credential editor. Hub per-model RPCs (`evener/instance/modelGet` and `modelEdit`) inspect resolved model capabilities with field provenance from the in-memory registry and persist targeted `[providers.<name>.models."<id>"]` overrides, custom model entries and resets in `providers.toml` under the shared mutation lock and rollback path while preserving hand-authored keys and cached live model listings. Provider group headings show the display name alone, falling back to the registry ID, while the base-provider selector shows `Name · id` when display name differs from registry ID beyond case and otherwise shows display name once, falling back to registry ID ([connecting a provider](../connecting-a-provider.md)). | [Connecting a provider](../connecting-a-provider.md), [provider configuration and launch](../internals/llm-provider-config-and-launch.md), [LLM providers](../llm-providers.md), [credentials store](../internals/llm-provider-config-and-launch.md#credentials-store) |
| **S16 Model catalog and capabilities** — make the chosen models/options available without repeated discovery work | [Hub models](../../cmd/evener-hub/app_models.go), [registry](../../llm/registry), [launch-check marker producer](../../cmd/evener/internal/launchcheck/launchcheck.go), [web launch](../../cmd/evener-hub/frontend/src/panes/spawn/Spawn.tsx), [iPhone launch](../../ios/Packages/EvenerKit/Sources/EvenerCore/Launch/LaunchStore.swift) | Model choices are read and cached per owning hub, which stays the catalog source; a chooser whose owning remote hub is offline keeps the rows it cached from that hub off screen itself and reports that hub, and reads the catalog afresh when the hub returns, while other hubs keep their own lists. For non-authoritative listings, a usable live listing owns base-catalog ID visibility, curated and user-config entries stay additive, and snapshot or cache rows restore selection when live discovery is unsupported, fails or has no usable rows while the fetch failure stays diagnostic. An authoritative GitHub Copilot roster replaces that visible set: rows its picker hides or its policy disables are dropped, an omitted model is not offered and cannot start, and an empty or unsupported roster lists nothing and completes no setup. Launch-check marks an instance default only on its own usable live listing; each row carries its resolved effort ladder, reasoning capability and, when known, `defaultReasoningEffort` from the same resolver as a running session. An untouched New session draft can adopt one marked default, while explicit choices and failed reads stay preserved. Failed and empty scoped reads recover through the generation-fenced loader, and a refresh re-sends `model/list` with `refresh` set, which bypasses the client and hub launch-list caches and waits for a live result; provider recovery needs no credential resave. See [provider launch configuration](../internals/llm-provider-config-and-launch.md#configured-instance-defaults-in-new-session), [remote model changes](remote-sessions.md#changing-models), [model discovery decisions](friction.md#c07-model-discovery-and-default-launch), and [LLM providers](../llm-providers.md). On Google Vertex, `VertexSupportsGeminiModel` hides pre-Gemini-3 and unsupported preview rows and rejects them at switch, startup and fallback validation. A provider check proves only that listing request's result, not generation access, quota, billing or capability, and a listed model guarantees neither every generation nor unlimited quota. Fact precedence is base, overlay, live, then user config; ordinary reads retain stale-while-refresh caching and registry-generation fencing, and local callers can reopen connection settings after recovery while remote callers cannot. The bundled GitHub Copilot provider configuration defines `default_model` as `gpt-5.6-sol` and `cheap_model` as `claude-haiku-5.5`; the account roster is authoritative only for model availability, dropping rows its picker hides or its policy disables, offering no omitted model and completing no setup for an empty or unsupported roster, with each remaining row selecting Claude Messages, Responses or Chat Completions from its own endpoints. Only the exact `claude-haiku-5.5` id is proven for image input, Copilot Responses continuation sends full history instead of public OpenAI continuation, and the roster carries no monetary cost. Codex model discovery sends the required `client_version` query from the layered `codex_client_version` setting (default `0.888.0`), and the provider editor exposes the authored override with clearing restoring the default without affecting completion requests. Per-model `compaction_threshold` decouples automatic session compaction in `contextmgr` from wire token admission in `llm.ApplyTokenBudget`, clamping out a threshold at or above the model's positive input ceiling with a diagnostic warning. A window declared on an alias row stays the alias's own, the live row of the shared wire id does not replace it while a live row listed under the alias's own id does, and an unprovided window budgets against the assumed window and says so once, staying quiet only when a model `compaction_threshold` alone governs the budget without a session `compact_at_percent` override. `evener models inspect` and `models list --provider <instance>` apply the live listing and report the window's source, verification and active compaction threshold. The registry's row facts own capability-keyed delivery defaults — input modalities plus the adapter delivery facts decide whether a session describes tool-result media out of band or sends it inline (an explicit vision-model setting always overrides native delivery: a configured vision model still receives the description call when the primary model supports native delivery, and `off` disables the side channel): Chat Completions carries raster tool-result images in a follow-up `user` `image_url` message, rows not positively text-only try native raster delivery once per `(provider, model)` in a session, latching fallback and stripping raw image bytes on retry only after a typed 4xx unsupported-image rejection ([Vision model routing](../internals/llm-provider-config-and-launch.md#vision-model-routing)). A model refusing user attachments skips them in later history and retries history alone once without those images while preserving current and steered attachments and the original transcript ([image recovery](../internals/llm-provider-config-and-launch.md#image-recovery)). Launch-check retains usable hub-off models with `instanceDisabled`, ordinary `model/list` filters them, and New session requests the complete catalog with `includeDisabled` before applying draft-only selections. The launch-model cache is keyed by working directory: startup warms only the unscoped entry and scoped requests populate their own entries. | [LLM providers](../llm-providers.md), [provider launch configuration](../internals/llm-provider-config-and-launch.md), [remote sessions](remote-sessions.md), [punchlist](friction.md#c07-model-discovery-and-default-launch) |
| **S17 Extension installation and selection** — install/update plugins and choose their contributions | [Plugin store](../../internal/plugins), [session plugin loading](../../agent/session_skills.go), [bundled plugins](../../internal/bundled/plugins), [plugin loading](../../agent/plugin), [CLI plugin commands](../../cmd/evener/plugincmd.go) | Marketplace records, installed revisions, enablement and source paths own selected plugin content; bundled plugins join launch selection only when requested by name. Publication audits staging and keeps Git metadata outside granted roots, a staged subtree copy turns a link to a checked-out regular file into a copy of that file and recreates other links for the audit, the publication audit removes dangling, absolute and escaping links from the payload and reports the dropped paths through the CLI or the hub log, and updates use immutable revisions; the store retries interrupted marketplace renames before allowing operations and blocks those operations when recovery fails ([marketplace changes](../internals/plugin-store.md#keep-paths-stable-through-marketplace-changes)), while the auto-upgrade loop isolates per-plugin failures so other plugins continue. Install and upgrade refuse a revision with a malformed command or agent file and keep the previously working revision selected; a session already holding such a revision skips the file and runs the rest. Startup and CLI garbage collection retains published revisions for live, stopped and cold delegate selections even without session metadata, while a separate sweep removes leftover marketplace clones under source protection. See [plugins](../plugins.md), [plugin catalogs](../internals/plugin-catalog-format.md), [plugin internals](../internals/plugins.md), and [automatic plugin upgrades](../evener-hub.md#automatic-plugin-upgrades). Doctor reports unregistered published revisions as retained without offering GC deletion remediation, and a malformed command or agent file is flagged by doctor while launch resolution reports it as a diagnostic. The mobile plugin launcher buffers its selection draft until Done and Escape or Cancel discards it; Settings groups installed plugins and markets by marketplace and opens a shared detail sheet over the page, while the launcher lists each candidate's component names and load warnings under its switch with no details pane and owns only this session's inclusion switch. Updated hub and CLI writers migrate legacy metadata without moving plugin content, retrying an incomplete migration on the next mutation; policy resolution samples the completed audit to skip managed-root walks while user-owned roots keep their existing behavior. Existing-marker recovery preserves surviving old trees and reconciles a missing recorded path only to a physically owned, already-moved exact destination. Older revisions consume disk until an explicit ownership-aware policy. Later installation publishes fresh immutable paths including same-revision collisions, clone movement retains source protection and transaction rollback, uninstall/removal and edits to external directory sources keep their own semantics, and genuinely missing installs and existing broken directories retain their load errors. | [Plugins](../plugins.md), [plugin catalogs](../internals/plugin-catalog-format.md), [plugin internals](../internals/plugins.md), [automatic upgrades](../evener-hub.md#automatic-plugin-upgrades), [skills](../skills.md), [hooks](../hooks.md) |
| **S18 Skills, commands and hooks** — use reusable instructions and lifecycle automation | [Skills](../../agent/skill), [skill source recovery](../../agent/internal/skillstate/source.go), [skill lifecycle](../../agent/internal/skillstate), [skill reload](../../agent/internal/skillstate/reload.go), [plugin commands](../../agent/plugin/commands.go), [hook runner](../../agent/internal/hooks) | Catalog identity and activation state determine which skill, command or hook source is used. The owning session command map supplies path-free diagnostics; explicit commands resolve canonical identity and expand once; skill discovery handles readable directory links, outside-root targets and broken links while keeping healthy siblings usable. The shared skill parser recovers single-line unquoted descriptions containing colon-space only when the whole repaired metadata mapping validates, preserving strict invocation controls, original source bytes and complete activation bodies. The Session emits the `skill_diagnostic` warning for every client; healthy skills remain usable, and corrected sources recover at the next discovery or startup. Malformed plugin commands or agents are skipped without hiding other contributions of the plugin. Hooks follow their owning denial and output bounds. See [skills](../skills.md), [hooks](../hooks.md), [skill internals](../internals/skills.md#which-catalog-can-offer-a-skill), [automatic guides](../internals/skills.md#automatic-guides), and [prompting](../developing-evener/system-prompting.md). A preserved published revision lets an existing session load its selected skill, command and hook bytes and their companion files after an upgrade, explicit rename, automatic marketplace migration and restart, while new sessions select the current registry revision and an explicitly removed directory stays unavailable ([plugins](../plugins.md)). A command hook's captured stdout and stderr are each bounded with head and tail around an omission marker so a flooding hook cannot exhaust session memory, while the hook still runs to completion and its exit code decides. Live completion never borrows the controller palette's global inventory. Older metadata may omit a restriction. Hooks distinguish an explicit denial from an execution error and diagnose unsupported behavior. Fresh invocations of a qualifying missing-plugin skill keep their missing-source lookup and may resolve the current revision, while a durable continuation stays bound to its recorded source and reports failure when that source is unavailable; the loader skips the fresh-invocation fallback when the invocation carries a recorded source ([plugin storage](../internals/plugin-store.md#recover-a-missing-source)). | [Skills](../skills.md), [hooks](../hooks.md), [skill internals](../internals/skills.md), [system prompting](../developing-evener/system-prompting.md), [memory](memory.md) |
| **S19 MCP tools** — expose external services to an active session | [MCP manager](../../agent/internal/mcp/manager.go), [MCP runtime](../../agent/internal/mcp/runtime.go), [session MCP initialization](../../agent/session_skills.go), [MCP config](../../agent/mcpconfig), [MCP OAuth client](../../agent/mcpauth), [shared MCP resolver](../../internal/mcpresolve) | The MCP manager owns connections and discovered registrations; the tool registry owns dispatch. Existing tools attempt lazy reconnect after transport loss, and a first-connect failure redials at the head of each round within turn budget and backoff. OAuth credentials, client registrations and locks live in the host-local store shared by the hub and CLI; project MCP files contribute servers only while exact content is approved, and logout always reads them unapproved so credentials can be removed. With networking on, Evener disables host OAuth for an unmatched project HTTP or SSE server admitted under a sandboxed delegate ([discovery and porting](../internals/mcp.md#discovery-and-porting)). Call outcomes are fenced to sign-in generation, and the manager recovers at round boundaries after authentication changes. See [MCP](../mcp.md) and [MCP OAuth lifecycles](lifecycles.md#mcp-oauth). A restored connection emits an informational notice before the tool retry returns, and clients retain it quietly at Full without hiding the retry outcome. MCP OAuth credentials, registrations, challenge records and locks live in the host-local store at `<Evener state root>/mcp-oauth/` owned by `agent/mcpauth`. URL userinfo credentials exclude automatic OAuth and cannot be combined with `oauth`. MCP configuration and companion files inside a selected published plugin revision remain at their original paths across an upgrade, explicit rename, automatic marketplace migration and plugin GC ([plugins](../plugins.md)). | [MCP](../mcp.md), [sandboxing](../sandboxing.md), [hub guide](../evener-hub.md), [lifecycles](lifecycles.md) |
| **S20 Installation and upgrades** — install the application and keep local/remote processes compatible | [Installer](../../install.sh), [self-update](../../internal/selfupdate), [remote install](../../internal/remoteinstall), [binary resolution](../../internal/binresolve), [build metadata](../../buildinfo) | Published archive/checksum and install prefix determine the executable. Upgrades replace the installed binary; hub/remote lifecycle code owns running-process transitions. A running process, installed file and connected protocol version are separate facts. A locally built hub can install the selected channel's published build into the managed installation it was launched from, including when the channel's commit matches the local build; a launch path outside a managed installation reports the install target mismatch instead. The hub's `evener/upgrade`, `evener/update/check` and `evener/update/apply` RPCs resolve the requested target through `validateUpdateChannel`, so only the `release` and `snapshot` channels install; arbitrary release tags are refused. | [Getting started](../getting-started.md), [building](../developing-evener/building.md), [remote operations](../evener-hub-remote-operations.md) |
| **S24 Memory** — keep useful personal and project lessons in ordinary host-owned files | [Memory context and roots](../../agent/session_notes.go), [memory runtime, view, and tools](../../agent/internal/memoryview), [page assembly](../../agent/memorypages/write_page.go), [page parsing](../../agent/memorypages/memory_page.go), [index rendering](../../agent/memorypages/memory_index_render.go), [index migration](../../agent/memorypages/memory_migrate.go), [host state root](../../envvars/userdirs/userdirs.go), [gardening skill](../../internal/bundled/skills/gardening-memory/SKILL.md) | Files under `memory/` (personal) and `projects/<Project.ID>/memory/` (project) in the host state root are authoritative, outside history even where they sit beside it. Trusted launch binding owns scope identity; restore binds a root session saved without one from its home and persists it, and a delegate takes its live parent binding on spawn and every restore. The session schedules bounded index refreshes and owns sticky opt-out via `memory_enabled`. Its memory view decides which index changes and page notices to report and suppresses the session's own edits; storage faults affect only the failing scope and requalify its fixed directory beneath captured authority without symlink traversal. The session records the memory-context message as a transcript turn; `internal/apptranscript` projects each record into one transcript item per section; the web and native transcript clients validate the payload and own rendering and disclosure state; only the root saves while delegates read and search; cleanup and retirement preserve memory files for their separate lifetime ([memory](memory.md#ownership-and-storage), [context and editing](memory.md#context-and-editing), [faults and recovery](memory.md#faults-recovery-and-concurrent-work), [memory tools](../tools/memory.md)). | [Memory](memory.md), [memory tools](../tools/memory.md), [sandboxing](../sandboxing.md) |

## Diagnostics and shared foundations

| ID and responsibility | Entry points and implementation | State authority and recovery ownership | Owning references |
| --- | --- | --- | --- |
| **S21 Diagnosis and recovery guidance** — explain where work is stuck and what can restore it | [Doctor](../../agent/doctor), [doctor command](../../cmd/evener-doctor), [doctor tool](../../agent/internal/doctortool/doctor.go), [diagnostics](../../agent/diagnostic), [bundled doctor guidance](../../internal/bundled/skills/doctoring-evener) | Doctor reads persisted evidence without constructing a live session and does not own runtime repair; each finding traces to the subsystem that owns the recovery. The `transcript --health` command calls `doctor.TranscriptHealth`, whose Go detector lives in `agent/doctor/health.go`, while the bundled `assistant-fabrication` runbook owns audit thresholds and investigation guidance; a jobs report is one ordered fold of the persisted journal and exposes recoverable history with its integrity diagnostics. Summary failure records exclude provider bodies and conversation text and follow [summary failure diagnostics](history-content.md#summary-failure-diagnostics); harness diagnostics carry source and timestamp, and `evener harness check` opens a separate session without changing the profile record. See [Doctor README](../../cmd/evener-doctor/README.md), [ACP diagnostics](../internals/acp-diagnostics.md), [scheduled job diagnostics](scheduled-jobs.md#diagnostics-evener-doctor-schedules), and [repair guardrails](../../internal/bundled/skills/doctoring-evener/references/repair-guardrails.md). | [Doctor README](../../cmd/evener-doctor/README.md), [ACP harness diagnostics](acp-harnesses.md#diagnose-a-harness-that-will-not-start), [scheduled job diagnostics](scheduled-jobs.md#diagnostics-evener-doctor-schedules), [repair guidance](../../internal/bundled/skills/doctoring-evener/references/repair-guardrails.md), [summary failure diagnostics](history-content.md#summary-failure-diagnostics), [ACP diagnostics](../internals/acp-diagnostics.md) |
| **S22 Shared foundations** — consistent identities, environment/config values and process mechanics | [Environment](../../envvars), [identifiers](../../identifier), [execution support](../../execsupport), [invariants](../../invariant), [wire types](../../appwire) | These modules provide primitives; their callers own user intent and retry decisions. Environment overlays and command caching respect the last value for each variable, matching child process execution. Normal-build invariant calls are no-ops. Process-group and pipe handling affect cancellation and shutdown across providers, tools and host operations. | [Execution support](../../execsupport/README.md), [environment](../developing-evener/environment.md), [architecture](../internals/architecture.md) |
| **S23 Development and qualification** — keep changes verifiable and docs consistent | [Makefile](../../Makefile), [dev tooling](../../cmd/evener-dev), [scripts](../../scripts), [scenarios](../../test/scenarios), [fuzz tooling](../../fuzz), [.github workflows](../../.github/workflows) | Source, generated contracts, deterministic test fixtures and explicit live-test evidence establish different claims. Gate membership comes from workspace/module lists. Failure-oriented tests also need recovery and user-work preservation coverage when behavior changes. | [Developing](../developing-evener/README.md), [testing](../developing-evener/testing.md), [fuzzing](../developing-evener/fuzzing.md) |

## Maintaining the map

When a change moves an owner, adds a persistent store, changes a recovery trigger,
introduces a surface, or changes a user-visible boundary, update the affected row
and its owning guide in that change. Keep the user-task table and diagram aligned
with the rows. Link to stable source paths and named responsibilities; avoid line
numbers and duplicated protocol field lists in this map.

The `S`-IDs are stable keys, not a dense sequence: a retired subsystem leaves a
gap (S04 is a retired client surface) and the surviving IDs are never renumbered,
because every other doc and row references them by number. Add a new subsystem at
the next unused ID rather than renumbering.

For a failure path, be able to name the retained intent, the authoritative state,
the smallest affected scope, the component that detects recovery, and the event
that resumes work. If the implementation has no such owner or event, record the
gap in the punchlist rather than describing an intended repair as implemented.

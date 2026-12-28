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
| Let one session manage another | S01 Manager start parameter; S08–S09 durable session bit | S02–S03 read-only indication, S05 authenticated binding, S06–S07 routing, S10–S12 history, input and local/remote watches |
| Diagnose a stuck session or repair setup | S21 diagnostics; S15 settings | The affected subsystem's authority and recovery owner below |

## Clients and interaction

For the browser workspace (S02), follow [browser data flows](browser-data-flows.md)
from user actions and hub events to the stores and views they update.

The session owner manages [HTML app storage](html-app-storage.md). The owning hub releases the pins of confirmed-deleted sessions and collects unreferenced preview objects at startup, and sets the [HTML snapshot viewer policy](html-viewer.md). The [web transcript](../../cmd/evener-hub/frontend/src/panes/session/transcript/tools/displayHtml.tsx) requires the hub's explicit interactive response header to embed a viewer. An inline app takes its content’s height up to two viewport heights and opens in the ordinary document pane, where S02’s workspace keeps one live frame across the transcript and the tab while the browser can move it atomically. The [tool registry](../../agent/session_tool_definitions.go) keeps HTML display as a direct call across tool modes so each display has its own transcript entry.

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
in what order and who sent each one. The browser stack supplies the current
owner's controls. Queue-entry lineage joins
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

For [automatic session names](../internals/session-auto-naming.md), **S09** validates and
saves the title. **S06** refreshes that session’s history row when the roster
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
view. **S09** owns the Session's commit-time execution stamp, including unsynced
retained records, its validated only-if-empty restore seed, composed recorded
hook and owned emitter outside the append lock. The atomic turn-ID/sequence pair
is stamped under the frontier leaf; only descendant installs consume its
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
for inline catalog commands, skills and attachment markers. The [native launch
form](../../ios/Packages/EvenerUI/Sources/EvenerUI/NewSession/NewSessionSheet.swift)
returns to the draft after model selection and offers effort separately when
the model supports it. While the
composer is focused or holds a draft, its capsule also shows the session’s
model and reasoning effort; each opens its existing picker, and offline or
read-only sessions show plain values without controls. Sending preserves
the visible text and the exact occurrences selected from the catalog. The Share extension saves incoming files, photos,
URLs and text until the user adds them to a draft. Saved conversations share a
100 MB on-device history budget. Pairing again with a saved hub hands its
conversations, Board and notification record to the new credential, and the
old connection can no longer change the saved conversations. Removing the hub
clears them. When the hub in use refuses the phone's credential while the app is
on screen, the phone clears that hub's saved conversations and Board. A refusal
seen only by a background refresh clears nothing, and neither does one from a
hub that is not in use, so pairing again before a refusal in the foreground
keeps the history. While the app is on screen and connected it
keeps a saved copy of every Needs-you, Working, Waiting and Recent session on the Board,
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
and historical search open more room for the transcript by hiding the idle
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
| **S02 Browser workspace** — browse sessions, read, compose, inspect activity and change settings | [Frontend](../../cmd/evener-hub/frontend/src), [thread store](../../cmd/evener-hub/frontend/src/stores/threads.ts), [transcript flow](../../cmd/evener-hub/frontend/src/panes/session/transcript/flow), [older-history reader](../../cmd/evener-hub/frontend/src/panes/session/transcript/useTranscript.ts), [session activity binding](../../cmd/evener-hub/frontend/src/stores/sessionActivity.ts), [host provisioning](../../cmd/evener-hub/frontend/src/panes/settings/sections/hostProvision.tsx), [host operations store](../../cmd/evener-hub/frontend/src/stores/hostOps.ts), [Schedules page](../../cmd/evener-hub/frontend/src/panes/schedules/SchedulesPane.tsx) | Stores bind visible state to the selected session and connection; Chat omits reasoning rows, while Intent and above disclose live and settled thinking. Layout, drafts, per-pane disclosure and presentation belong to the browser; durable input and history stay with S11, S10 and the hub, and New session belongs to S01. Failed-turn Retry submits the shared continue through the durable outbox only for the canonical latest turn and rechecks unresolved outbox state on activation ([failed-turn Retry](attention-navigation.md#failed-turn-retry)); [browser controls](message-recovery.md#browser-controls) own outbox, refusal and recovery presentation, while [sending and recovering work](browser-data-flows.md#sending-and-recovering-work) owns local work and delivery outcomes. Transcript cache and cache Clear follow [browser transcript cache](history-content.md#browser-transcript-cache) and [documents, browser storage and other clients](browser-data-flows.md#documents-browser-storage-and-other-clients); quota wait presentation follows [navigation session status](session-activity.md#navigation-session-status). A session fenced behind an incompatible daemon protocol shows a degraded notice in its pane: saved work is kept, the session cannot receive messages, and the person restores interaction by Force shutdown, which interrupts in-progress work, then the next message starts it again ([incompatible daemon wind-down](friction.md#h13-wind-down-for-an-incompatible-session-daemon)). Activity, lifetimes, cascade and task presentation follow [session activity](session-activity.md#client-lifetimes) and [tasks and timestamps](session-activity.md#tasks-and-timestamps); settings, workspace, rail, composer, Schedules, questions and HTML surfaces follow the guides below. | [Web guide](../web-ui/README.md), [design system](../web-ui/design-system.md), [browser data flows](browser-data-flows.md), [session activity](session-activity.md), [message recovery](message-recovery.md), [attention navigation](attention-navigation.md), [history content](history-content.md), [session questions](session-questions.md), [session status](session-status.md), [scheduled jobs](scheduled-jobs.md), [HTML apps](html-app-storage.md) |
| **S03 Native app** — paired hub workspace and iOS integrations | [App and share extension](../../ios/project.yml), [EvenerKit](../../ios/Packages/EvenerKit), [EvenerUI](../../ios/Packages/EvenerUI) | The Swift iPhone app connects to the selected hub through AppWire. EvenerKit owns pairing, Keychain credentials, transport, history, drafts, the mutation outbox and the session events notifications report; EvenerUI owns the Board, transcript, session details, settings, notification center and Duo navigation. The transcript projection applies the selected verbosity locally: Chat keeps human and agent conversation and authored steering while hiding transcript machinery, with active questions, approvals and failures available as actionable state. The share extension holds incoming items in the App Group until their destination saves them. The app names a hub by its handshake name, else hostname, else address, and uses the name a person gives it once set ([hub naming](../evener-hub.md)). Recovery keeps saved drafts and outbox work across reconnect and backgrounding and hydrates hub authority ([iPhone workspace](message-recovery.md#iphone-workspace), [persistence and reconnection](message-recovery.md#persistence-and-reconnection)). | [Swift app guide](../../ios/README.md), [distribution](../design/mobile/ios-build-distribution.md), [message recovery](message-recovery.md), [session activity](session-activity.md), [session status](session-status.md), [attention navigation](attention-navigation.md), [voice](voice.md), [dictation](dictation.md) |
| **S05 Protocol and shared client** — identities, requests, subscriptions, results, ordered events and capabilities | [AppWire catalog](../../appwire/protocol.go), [Go client](../../appwire/client.go), [server transport](../../internal/appserver), [content selection](history-content.md), [TypeScript client](../../appwire-client/typescript), [shared state](../../appwire-client/typescript/state), [Swift wire-type generator](../../internal/appwireswift), [Swift client package](../../ios/Packages/EvenerKit) | AppWire defines shared request, result, subscription, capability and ordered-event contracts; the Go catalog and types are the source for the generated TypeScript and Swift bindings, while each client owns its destinations, credentials and transport lifetime. The transport owns the handshake, reconnect, readiness publication and result caching before ready dispatch; the browser thread store (`threads.ts`) re-subscribes its still-tracked references after `client.ts` publishes readiness, and the native thread stores (`ThreadStores`) re-subscribe when `HubSession` publishes a new generation. Client outboxes retain unadmitted work, and mutation identities allow replay and reconciliation without resending delivered bytes ([transport](../appwire-protocol.md#transport), [TypeScript client](../../appwire-client/typescript/README.md), [sending and recovering work](browser-data-flows.md#sending-and-recovering-work)). An incompatible daemon stays fenced for its owner to repair ([incompatible daemon wind-down](friction.md#h13-wind-down-for-an-incompatible-session-daemon)). Activity, question, approval and attention projections follow [session activity](session-activity.md#apis-and-ownership) and their owning guides. | [AppWire protocol](../appwire-protocol.md), [TypeScript client](../../appwire-client/typescript/README.md), [session activity](session-activity.md), [pulse meter](pulse-meter.md), [remote sessions](remote-sessions.md), [message recovery](message-recovery.md), [history content](history-content.md) |

S02 owns the New session action and its placement in the Rail, Board, Sessions
drawer, or Duo edge gutter (see
[cross-platform shell navigation](../web-ui/design-system.md#13-cross-platform-shell-navigation-and-chrome)
and [Duo layouts](../design/mobile/iphone-duo.md)). The iPhone shell can present
a native button in that spot. On a Duo with a free side edge, the active screen
supplies the actions for the native edge rail and handles taps for that
screen.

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
[design system](../web-ui/design-system.md#design-model-an-editorial-instrument).

In a Home Screen web app, S02 uses the standalone viewport sizing and side-edge
controls defined in
[cross-platform shell navigation](../web-ui/design-system.md#13-cross-platform-shell-navigation-and-chrome)
and [Duo layouts](../design/mobile/iphone-duo.md). Browser tabs keep those
controls inside the page.

S02's Rail owns the sidebar boundary and session-row geometry for navigation
context cards, and it lists projects by name and each project's sessions
newest-created first by default so activity does not move rows. Archived
sessions in the Archived sessions section and in hydrated archived projects
fold under local calendar last-activity buckets: Today, Yesterday, This week,
This month, Last month and Older, with Date unknown for rows lacking a
timestamp. The Projects/Hosts heading's view-options control (where host
grouping is
available) and Settings -> Appearance offer a project session order: Newest
created keeps that default, and Recent activity orders each project's sessions
by most recent activity, asking the
hub for the same order through the navigation read's `sortKey` when it
advertises `navigationProjectSort` and ordering the rows it already has
otherwise. Live groups sessions by attention in every mode.
[The rail](../../cmd/evener-hub/frontend/src/shell/rail/liveBands.ts)
splits Waiting out of the [TypeScript model's](../../appwire-client/typescript/state/navigation/liveAttention.ts)
Working band. Its order control sorts each group by Newest created
(default) or Recent activity. Desktop Alt+Shift+Left and Alt+Shift+Right
follow that order. The iPhone Board classifies and sorts its rows in Swift.
See [attention navigation](attention-navigation.md#live-bands-on-the-rail).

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
Intent before applying that mode. Saved human-note messages and the Notes panel
remain independent. See the [shared-notes guide](../web-ui/shared-notes.md).

Task rows use the shared `appwire.Task` representation for persistence and protocol reads;
`agent/task` retains aliases for the store API. A task-list result of `null` means data is
unavailable, while `[]` is an authoritative empty list. SDK generation preserves this
distinction, and client adapters own validation and display-field normalization.

S02's browser Tasks tab shows aggregate counts in its tab label, with task groups
directly in the body. Standalone task surfaces retain their aggregate headers.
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
| **S06 Hub routing and discovery** — connect clients to local and remote sessions and keep navigation current | [Hub startup](../../cmd/evener-hub/main.go), [startup phases](../../cmd/evener-hub/hub_startup.go), [RPC routing](../../cmd/evener-hub/app_rpc.go), [hubcore](../../cmd/evener-hub/internal/hubcore), [appsource](../../cmd/evener-hub/internal/appsource), [rendezvous](../../rendezvous) | The hub handles local commands over its state-root Unix socket, falling back to TCP when no socket is reachable, and routes client requests across local and remote sources. Source registries and connections describe reachable work; daemon reads establish live session identity. Manager discovery owns one timestamped fleet snapshot, mutation forwarding classifies response loss before mapping errors, keyed `thread/start` coalesces concurrent retries through `CreationStore` and persists one `initialTurnMutationId` so Turn 1 runs at most once, while a corrupt store isolates keyed starts and keyless starts continue ([C02](friction.md#c02-uncertain-session-creation)). Session-tree deletion marks the tree deleting first, confirms every claimed ACP vendor group has exited before any file is unlinked, deletes children before their parent, and retries partially deleted trees from durable markers ([recover the tree](../internals/acp-children.md#recover-the-tree)). Source owners refresh routing and subscriptions; an unavailable source stays unavailable until its owner reconnects or the client refreshes, and the rebuildable search index is rebuilt from durable metadata. Archive-decision lifetime, live thread-read merging and document reads follow their owning guides ([session snapshots](../internals/evener-hub-web-routing.md#session-snapshot-and-live-delivery), [document reads](../internals/evener-hub-web-routing.md#session-document-reads)). | [Hub guide](../evener-hub.md), [remote sessions](remote-sessions.md), [attention navigation](attention-navigation.md), [scheduled jobs](scheduled-jobs.md), [session activity](session-activity.md), [session search](../internals/session-search.md), [hub endpoints](../internals/evener-hub-endpoints.md#the-local-socket) |
| **S07 Remote host lifecycle** — provision, connect, deploy, detach and remove machines | [sshconn](../../cmd/evener-hub/internal/sshconn), [host registry](../../cmd/evener-hub/internal/hostreg), [host operations](../../cmd/evener-hub/internal/hostops), [hub host manager](../../cmd/evener-hub/app_host_manage.go) (config, record store, hub.toml writer, boot reconcile and attach state in the sibling `app_host_*.go` files), [host provisioning](../../cmd/evener-hub/internal/hostprovision), [provision planner](../../cmd/evener-hub/app_host_provision_plan.go), [provision run](../../cmd/evener-hub/app_host_provision_run.go), [provision worker](../../cmd/evener-hub/app_host_provision_run_worker.go), [bridge provisioning](../../cmd/evener-hub/app_host_provision_remote.go) | Provision, connect, deploy, detach and remove remote machines. `hub.toml` lists hosts; the operation store owns machine records, journal entries and staged changes. A host change writes the store first and `hub.toml` second; an undo restores `hub.toml` durably before clearing the staged marker and receipt, and boot finalizes a staged change that reached durable `hub.toml`, rolls back an unlanded one without reusing its generation, and waits for `hub.toml` durability before settling. A store whose custody cannot be proven is left untouched until repaired, and quarantine leaves a signal naming the replaced store and corrupt bytes. A store that cannot open leaves `hub.toml` hosts serving and refuses host mutations until the store opens; the SSH reconnect supervisor retries connections, and deployment failures are classified as host diagnostics ([remote operations](../evener-hub-remote-operations.md), [host operation store and recovery](../internals/evener-hub-operations.md#host-config-storage-and-recovery), [state runbook](../internals/evener-hub-state.md), [remote session recovery](remote-sessions.md#recovery)). | [Remote operations](../evener-hub-remote-operations.md), [hub operations](../internals/evener-hub-operations.md), [hub state runbook](../internals/evener-hub-state.md), [remote sessions](remote-sessions.md), [host update steps](../evener-hub-remote-operations.md#update-selected-remote-hubs) |
| **S08 Daemon lifecycle** — start, restore, retire and resume session processes | [serve](../../cmd/evener/serve.go), [ACP MCP surface](../../cmd/evener/serve_acp_surfaces.go), [live session and exit ownership](../../cmd/evener/serve_live_session.go), [event bridge and drains](../../cmd/evener/serve_bridge.go), [retirement requests](../../cmd/evener/serve_retirement.go), [status mapping](../../cmd/evener/serve_status.go), [server](../../server), [hub session lifecycle](../../cmd/evener-hub/app_threadlifecycle.go), [boot resume](../../cmd/evener-hub/boot_resume.go), [restart after a crash](../../cmd/evener-hub/crash_restart.go) | Serve, restore, retire and resume session processes. Persisted session state survives the daemon; the hub owns discovery and start, while each session owns durable restore. Every daemon requires a bearer token and publishes it only in its owner-only rendezvous entry; hub-spawned daemons use an owner-checked Unix socket. For an opted-in ACP root, the helper holds one private grant per live binding; only MCP `initialize` and `tools/list` answer before the session store commits, mutating helper calls require a live parent prompt, and viewing tasks is not gated ([trace the grant](../internals/acp-tools.md#trace-the-grant)). The hub observes daemon retirement status and restarts a crashed daemon with accepted input or resumes killed sessions on boot when configured: the daemon retirement controller records why each automatic retirement attempt did not retire the process, and the daemon server projects that status before the hub receives it; a daemon on an incompatible protocol stays fenced read-only until its process exits, with Force shutdown as its stop path; SIGTERM preserves the in-flight durable mutation for restore, while an explicit Stop finalizes the turn as interrupted ([recovery after a crash](message-recovery.md#a-session-that-crashed-with-messages-to-run), [retired versus unavailable versus incompatible](../internals/daemon-idle-retirement.md#retired-versus-unavailable-versus-incompatible), [recovery and preservation](lifecycles.md#recovery-and-preservation-ownership), [incompatible daemon wind-down](friction.md#h13-wind-down-for-an-incompatible-session-daemon)). | [Daemon retirement](../internals/daemon-idle-retirement.md), [message recovery](message-recovery.md), [lifecycles](lifecycles.md), [subagent runtime contracts](../internals/subagent-runtime-contracts.md) |
| **S09 Session execution and goals** — own turns, model/tool rounds, questions, compaction and ongoing goals | [Session](../../agent/session.go), [execution](../../agent/session_execution.go), [model calls](../../agent/session_model_call.go), [goals](../../agent/session_goal.go), [context manager](../../agent/internal/contextmgr), [guide disclosures](../../agent/session_guide_disclosures.go), [singlecall](../../agent/internal/singlecall) | The session loop owns conversation mutation, turns and model/tool rounds, questions, compaction, ongoing goals and memory binding. It owns canonical validated `ask_user` state, pending call references, the free-form await-answer pause and unresolved-tail preservation through compaction ([session questions](session-questions.md#admission-and-delivery), [compaction and recovery](session-questions.md#compaction-and-recovery)). Compaction keeps the human partner messages, including steering sent during a turn and an attributed parent-agent steer, in front of the model: when the carry budget allows, a summary turn carries them verbatim beside the model text and points to the session transcript for recovery; over budget the checkpoint and carry shed agent text and tool output first, and if the partner messages alone overflow it keeps every one, trimming only the middle of very long ones with a transcript pointer, never touching short instructions. Past a quarter of the model context window, the summary carries the newest messages verbatim and gives the oldest to the summarizer, quoting their permissions and holds, with a reminder to read them verbatim from the transcript. Compaction writes a summary only when every route a summary may take (a configured cheap model and the session model it falls back to) has a window of at least 50,000 tokens and an input cap no tighter than such a window allows; a smaller route leaves the deterministic checkpoint in place, which keeps the partner messages and carries an earlier summary forward whole. The launch prompt renders once and is reused verbatim across cold restore and root fork; environment changes reach the model through appended environment context, while context management builds each next request from history. Large foreground `shell` and `>6 KiB` `grep` results deliver a bounded `<=32 KiB` (`<=48 KiB` per round) uncached preview on the immediate model turn with `read_transcript` auto-disclosed, then fold in place to their compact `~1 KiB` digest carrying a copy-pasteable `read_transcript(transcript_ref=..., offset_bytes=...)` restore call once the assistant consumes the turn ([tool output fold](../../agent/tool_output_fold.go)). Quiet waits and wakeability follow [session replies](session-replies.md#choose-a-call); goals and admission follow [goal](lifecycles.md#goal) and [goal admission](lifecycles.md#goal-admission); quota waits stay inside the model call and follow [rate limits and usage limits](../llm-providers.md#rate-limits-and-usage-limits). Metadata and journals retain progress for restore; summary failures keep diagnostics and recovery routes, and a session that cannot record an announcement fails closed only until recording can resume ([summary failure diagnostics](history-content.md#summary-failure-diagnostics)). | [Session questions](session-questions.md), [session replies](session-replies.md), [lifecycles](lifecycles.md), [memory](memory.md), [history content](history-content.md), [LLM providers](../llm-providers.md), [architecture](../internals/architecture.md), [subagent runtime contracts](../internals/subagent-runtime-contracts.md) |
| **S10 History and transcript** — preserve work and provide readable, paged history | [Transcript](../../agent/transcript), [session persistence failure](../../agent/session_fail_closed.go), [server history](../../server/history_read.go), [history queue](../../server/thread_history.go), [transcript index](../../internal/transcriptindex), [selected history pages](../../internal/apphistory), [transcript projection](../../internal/apptranscript), [live overlay](../../internal/appoverlay), [older-page demand](../../appwire-client/typescript/historyPaging.ts) | Transcript records are authoritative; indexes, projections, sidecars and the browser outline cache are derived and rebuild from those records. The history publisher delivers recorded messages before live previews are removed, and producer-stamped records project quiet-yield notices and awaited-answer pauses without a second store ([live message handoff](history-content.md#live-message-handoff)). The history packer owns Manager window selection, bounds and elision ([message windows](history-content.md#manager-bounded-transcript-reads)); the writer keeps the original readable when persistence fails and settles rollback, while a session fails closed only while it cannot record an announcement and resumes by itself. A derived projection or index that fails is reclaimed and rebuilt by its owner, and history reads retain their demand and paging contracts ([history content](history-content.md), [transcript tools](../tools/transcripts.md), [pagination and recovery](session-activity.md#pagination-and-recovery)). | [History content](history-content.md), [transcript tools](../tools/transcripts.md), [session activity](session-activity.md), [browser data flows](browser-data-flows.md), [AppWire protocol](../appwire-protocol.md) |
| **S11 Input, queues and attention** — retain sends, steers, interrupts, queued messages and pending delivery | [Client mutations](../../agent/session_client_mutation.go), [mutation schema](../../appwire/input.go), [shared outbox](../../appwire-client/typescript/state/mutation/outbox.ts), [browser pending turns](../../cmd/evener-hub/frontend/src/panes/session/composer/queue/pendingTurnsStore.ts), [iPhone outbox](../../ios/Packages/EvenerKit/Sources/EvenerCore/Mutation) | Client storage owns unsent intent; daemon mutation and queue state own accepted work, including text atom locations and canonical activation identities. The daemon journal owns mutation deduplication and recovery answers, so `evener/mutation/status` settles already-sent payloads by id without resending bytes; editing a delivery-uncertain row replays the existing identity when unchanged or sends a new message under a fresh identity when changed. Durable recovery and mutation replay retain editing metadata without authorizing activation; live frames settle durable records, and queue rereads preserve locations for fresh clients. Recovery follows [session input](session-input.md#queue-steering-and-stop-holds), [browser controls](message-recovery.md#browser-controls), and the [stop and cancellation outbox](../design/stop-cancellation-outbox.md): the client outbox retries intent, the daemon rejects or parks it under fences, and Stop or recovery resolves it without duplicating accepted work. Delegate updates and reports reach the owner as attention, never as steering; a parent `delegate_send` into a running delegate is steering, and both composers decide Send, Queue and Resume through one shared send and queue gate. | [Session input](session-input.md), [message recovery](message-recovery.md), [stop and cancellation outbox](../design/stop-cancellation-outbox.md), [AppWire protocol](../appwire-protocol.md), [session questions](session-questions.md) |
| **S12 Jobs, delegates and watches** — run background work, inspect descendants and deliver relevant attention | [Jobs](../../agent/jobs.go), [watch configuration](../../agent/watch_config.go), [watch fire paths](../../agent/watch_fire.go), [watch send rail](../../agent/watch_send_rail.go), [child drive](../../agent/session_watch_drain.go), [delegate runtime](../../agent/delegate_runtime.go), [inline cell delegates](../../agent/delegate_inline.go) (split by lifecycle stage: [activity reporting](../../agent/delegate_activity_report.go), [quiet watch](../../agent/delegate_quiet_watch.go), [attention drive](../../agent/delegate_attention_drive.go), [owed bootstrap](../../agent/delegate_owed_bootstrap.go), [attention escalation](../../agent/delegate_attention_escalation.go), [send](../../agent/delegate_send.go), [create](../../agent/delegate_create.go), [idle restore](../../agent/delegate_restore_idle.go), [resource bootstrap](../../agent/delegate_bootstrap.go)), [activity reads](../../agent/session_activity.go), [activity invalidations](../../agent/session_activity_events.go), [shared prose bound](../../agent/activitybound/activitybound.go) | Run background jobs, delegates and watches, inspect descendants, and deliver relevant attention. Shell, watch and delegate records keep separate durable authority: the delegate journal owns pending-attention queues and NeedsAttention projections, shell start events own background eligibility, and immutable descriptors and owner refs provide addressing. Output reads use snapshots and retention floors, falling back to saved job output only for a dead local owner. The receiver transcript remains rendered history, while owners drive children, retry journal delivery with backoff, and keep Manager subscriptions bounded. Guides: [session activity](session-activity.md#apis-and-ownership), [job control](../internals/job-control.md), [delegate reports](session-activity.md#delegate-reports-and-run-identity), [session replies](session-replies.md), [lifecycles](lifecycles.md), [subagent runtime contracts](../internals/subagent-runtime-contracts.md). | [Session activity](session-activity.md), [job control](../internals/job-control.md), [session replies](session-replies.md), [lifecycles](lifecycles.md), [subagent runtime contracts](../internals/subagent-runtime-contracts.md) |
| **S13 Worktrees and scratch** — preserve working files across isolation and resume, and give each session a scratch directory for its lifetime | [Worktree tools](../../agent/session_tools_worktree.go) with [create](../../agent/session_tools_worktree_create.go), [switch/adopt/exit](../../agent/session_tools_worktree_switch.go), [remove](../../agent/session_tools_worktree_remove.go), [list](../../agent/session_tools_worktree_list.go), [sweep](../../agent/session_tools_worktree_sweep.go) and [shared git/state plumbing](../../agent/session_worktree_state.go), [worktree resume](../../agent/session_worktree_resume.go), [session scratch](../../agent/sandbox/session_scratch.go) and [session temp](../../agent/sandbox/session_tmp.go) | Git owns working trees and commits. A record in session state marks each managed worktree and holds its path; cleanup follows the default prompt, tool guards and collectors, and delegates report ignored files their parent should keep. A session scratch lives in its root tree, survives session end and reopens in place on resume, including a scratch kept in an older tree so transcript paths stay valid; startup sweep and session removal reclaim crash leftovers under ownership protections. The scratch directory announced on a thread comes from recorded metadata and is re-read after the initial input completes, because an unsandboxed first upload can create scratch after the pre-turn read answered. See [worktrees](../developing-evener/worktrees.md) and [sandboxing](../sandboxing.md). | [Worktrees](../developing-evener/worktrees.md), [sandboxing](../sandboxing.md) |

S09 and S12 settle shell-completion replay from runtime notification steering,
including older untyped runtime entries. Assistant, user and tool text, explicit
human or parent steering, and other known steering kinds cannot acknowledge a
completion. Runtime frame headers establish job identity and event type;
output excerpts and watch frames cannot settle completion delivery. This
authority boundary applies to every client; S10 preserves the original
conversation content. A completion arriving during a notification turn joins
that turn's next model request rather than waiting for the turn to end. A
completion settles as delivered once a request carrying it is sent to the provider; a turn
that ends before then leaves it owed to one more wake without writing it twice.
Watch frames settle when written, before the call.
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

S12 refuses wait-shaped actions at the tool boundary: a repeat `job_status` on
an unchanged running target and a sleep-only `shell` command return a
park-prefixed refusal, and the refusal text, tool descriptions and system prompt all
say to end the turn so the completion wakes the agent. The session keeps no
wait primitive. See [job control](../internals/job-control.md).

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
determines whether ordinary top-level sessions get peer tools. This applies
to native Evener and full-mode ACP. Managers use their own discovery and
input tools; delegates work through their parent. A running daemon keeps
the tools it started with. The hub checks its current setting on each
request, so turning messaging off blocks calls even if the tools remain
visible.

`job_list` with `peers` lists other running sessions on the caller's hub and
on [connected hubs](remote-sessions.md#messages-between-hosts): ref, name,
project, directory, branch, status, task progress and whiteboard. S05
authenticates the caller by its daemon binding, and S06 answers from its
roster without opening a transcript. Rows are the other sessions' own
descriptions of their work and carry no authority. See
[peer listing](session-activity.md) and
[messages from other sessions](session-input.md#messages-from-other-sessions).

S14 [tool disclosure](../developing-evener/system-prompting.md#tool-surface-design-progressive-disclosure-and-kv-cache-invariance)
follows the model's context: a pending or retained definition suppresses another
copy. If the last copy is lost, the next matching trigger supplies it again.

Manager is an immutable session start property, not another management
subsystem. Anyone authorized to start a native Evener session may pass
`manager: true` to `thread/start`. The hub rejects it for external ACP
harnesses. S08–S09 persist the bit in session metadata and preserve it
through resume, process restart and Clear. Fresh roots and forks do not inherit
it; a new Manager requires an explicit start parameter. A missing bit is false,
with no migration of existing sessions.

The daemon owns `thread.evener.manager`; S06 reads it, projects it on navigation
session summaries, and S02–S03 show a read-only indication on session details,
rail rows and their hover cards. S05 authenticates the local daemon binding and identifies
cooperating remote peers. S06–S07 route source-qualified discovery, model reads
and controls through the Manager's own hub, including remote targets and other
Managers. S08–S11 own target mutations, actor-attributed history and approval.
S12 owns recorded observations and bounded recovery through the same local and
remote subscription paths used by human clients. Reattachment checks the
caller's ref and instance and retains only the same target instance and
generation; replacement or runtime restart ends the watch durably with
re-registration guidance. Authenticated Manager input and sandbox approval use
the target's ordinary human owners and retain the caller's actor identity.
Native Managers with `delegate` can start workers on any host their hub can reach: the
create block's optional `host` is forwarded as the start source, the hub's own
roster resolves or refuses it, and the receiving hub spawns locally under its
own validation. The create call takes `prompt`, `hub` and
`reasoning_effort` (which sets the created session's effort) plus the shared
`intent` argument every tool accepts; owned-delegate
arguments such as `name` do not apply to a created worker and are refused
with the arguments named rather than silently dropped, while a worker's
display name comes from `session_control`'s `rename` on its returned ref. See
[automation](../automation.md#manager-sessions), [job control](../internals/job-control.md#manager-observation-evidence),
and [remote operations](../evener-hub-remote-operations.md#remote-manager-and-input-support).

| ID and responsibility | Entry points and implementation | State authority and recovery ownership | Owning references |
| --- | --- | --- | --- |
| **S14 Tool execution and boundaries** — let the agent inspect, edit and run commands under the selected execution policy | [Tool dispatch](../../agent/session_tools.go), [tool definitions](../../agent/session_tool_definitions.go), [argument decoding](../../agent/session_tool_args.go), [image description side channel](../../agent/session_tools_vision.go), [registry/breaker](../../agent/internal/tool), [shell](../../agent/session_tools_shell.go), [code mode](../../agent/session_tools_codemode.go), [nested code dispatch](../../agent/session_codemode_nested.go), [code worker runtime](../../internal/codeworker), [codemode engine](../../agent/internal/codemode), [execution environment](../../agent/execenv), [sandbox](../../agent/sandbox), [escalation](../../agent/session_escalation.go), [web approval](../../cmd/evener-hub/frontend/src/panes/session/transcript/tools/sandboxEscalation.tsx), [iPhone approval](../../ios/Packages/EvenerKit/Sources/EvenerCore/Composer/ApprovalStore.swift) | Session configuration and resolved environment determine execution access; sandboxing defaults off. A selected sandbox whose host check timed out starts unconfirmed: each spawn rechecks, commands are refused as retryable until the check answers, and the session recovers once it passes ([fail-closed floor](../sandboxing.md#the-fail-closed-floor)). In restricted mode on macOS with networking on, egress is limited to TCP/UDP, the resolver socket and AF_UNIX sockets under granted read roots outside masked paths ([network](../internals/sandbox-internals.md#network)). Attachment reads have their own root scope. Dispatch owns argument repair, hook results, loop intervention and execution; Code Mode runs async JavaScript in a root-tree worker pool with daemon-side external calls, and an approval grants the resolved location for one invocation. Persistent workspace snapshots and content-addressed blobs live in `<session>/code_workspace/`: generation-pinned `head.json` is promoted only after the transcript commit, copied under `.gc.lock` across forks, asides and opt-in context forks, and left intact on predecessor sessions after `thread/clear`. See [architecture](../internals/architecture.md) for execution layering and [memory](memory.md) for memory wrappers. | [Sandboxing](../sandboxing.md), [architecture](../internals/architecture.md), [system prompting](../developing-evener/system-prompting.md), [memory](memory.md), [ACP harnesses](acp-harnesses.md) |
| **S15 Providers and credentials** — configure an account/endpoint and keep requests usable | [Provider configuration](../../cmd/evener-hub/app_instances.go), [per-model configuration](../../cmd/evener-hub/app_instances_models.go), [file recovery](../../cmd/evener-hub/app_provider_reload.go), [child configuration](../../cmd/evener-hub/child_provider_config.go), [credential store](../../internal/credentials/store.go), [LLM registry](../../llm/registry), [providers](../../llm/providers), [auth](../../auth), [launch wiring](../../cmdutil) | Configuration files and credential stores supply registry snapshots; providers own request and authentication behavior. HTTPS keeps credentials on its host and never redirects to HTTP, while plain HTTP may redirect; provider adapters own function-call identity, reasoning replay and protocol details. Web Save and check persists the credential, then performs a model-list check without launching; transient read failures retry with bounded backoff, and later failures do not erase a successful save. Broken provider stanzas stay isolated so healthy providers continue, and OAuth refresh and sign-in follow their owning paths. An OAuth completion the hub cannot check against its starting endpoint because it cannot key fingerprints or the flow began with no captured destination is never saved: the hub discards the flow, the client starts a fresh one against the endpoint the name resolves to now, and the hub refuses that start if the endpoint still cannot be keyed. See [connecting a provider](../connecting-a-provider.md#if-saving-or-testing-fails), [provider launch and recovery](../internals/llm-provider-config-and-launch.md#request-path-recovery-guarantees), [LLM providers](../llm-providers.md), and [GitHub Copilot subscriptions](../internals/llm-provider-config-and-launch.md#github-copilot-subscriptions). | [Connecting a provider](../connecting-a-provider.md), [provider configuration and launch](../internals/llm-provider-config-and-launch.md), [LLM providers](../llm-providers.md), [credentials store](../internals/llm-provider-config-and-launch.md#credentials-store) |
| **S16 Model catalog and capabilities** — make the chosen models/options available without repeated discovery work | [Hub models](../../cmd/evener-hub/app_models.go), [registry](../../llm/registry), [launch-check marker producer](../../cmd/evener/internal/launchcheck/launchcheck.go), [web launch](../../cmd/evener-hub/frontend/src/panes/spawn/Spawn.tsx), [iPhone launch](../../ios/Packages/EvenerKit/Sources/EvenerCore/Launch/LaunchStore.swift) | Model choices are read and cached per owning hub; an offline hub withholds its cached rows until reconnection, while other hubs keep their own lists. For non-authoritative listings, a usable live listing owns base-catalog ID visibility, curated and user-config entries stay additive, and snapshot or cache rows restore selection when live discovery is unsupported, fails or has no usable rows while the fetch failure stays diagnostic. An authoritative GitHub Copilot roster replaces that visible set: rows its picker hides or its policy disables are dropped, an omitted model is not offered and cannot start, and an empty or unsupported roster lists nothing and completes no setup. Launch-check marks an instance default only on its own usable live listing; each row carries its resolved effort ladder and capability. An untouched New session draft can adopt one marked default, while explicit choices and failed reads stay preserved. Failed and empty scoped reads recover through the generation-fenced loader, and retry carries `model/list.refresh` through the hub to bypass caches and await a live result; provider recovery needs no credential resave. See [provider launch configuration](../internals/llm-provider-config-and-launch.md#configured-instance-defaults-in-new-session), [remote model changes](remote-sessions.md#changing-models), [model discovery decisions](friction.md#c07-model-discovery-and-default-launch), and [LLM providers](../llm-providers.md). | [LLM providers](../llm-providers.md), [provider launch configuration](../internals/llm-provider-config-and-launch.md), [remote sessions](remote-sessions.md), [punchlist](friction.md#c07-model-discovery-and-default-launch) |
| **S17 Extension installation and selection** — install/update plugins and choose their contributions | [Plugin store](../../internal/plugins), [bundled plugins](../../internal/bundled/plugins), [plugin loading](../../agent/plugin), [CLI plugin commands](../../cmd/evener/plugincmd.go) | Marketplace records, installed revisions, enablement and source paths own selected plugin content; bundled plugins join launch selection only when requested by name. Publication audits staging and keeps Git metadata outside granted roots, file links are normalized inside the plugin, and updates use immutable revisions; interrupted renames and individual auto-upgrade failures recover without aborting other plugins. Install and upgrade refuse a revision with a malformed command or agent file and keep the previously working revision selected; a session already holding such a revision skips the file and runs the rest. Startup and CLI garbage collection retains published revisions for live, stopped and cold delegate selections, while a separate sweep removes leftover marketplace clones under source protection. See [plugins](../plugins.md), [plugin catalogs](../internals/plugin-catalog-format.md), [plugin internals](../internals/plugins.md), and [automatic plugin upgrades](../evener-hub.md#automatic-plugin-upgrades). | [Plugins](../plugins.md), [plugin catalogs](../internals/plugin-catalog-format.md), [plugin internals](../internals/plugins.md), [automatic upgrades](../evener-hub.md#automatic-plugin-upgrades), [skills](../skills.md), [hooks](../hooks.md) |
| **S18 Skills, commands and hooks** — use reusable instructions and lifecycle automation | [Skills](../../agent/skill), [skill source recovery](../../agent/session_skill_source.go), [skill reload](../../agent/session_skill_reload.go), [plugin commands](../../agent/plugin/commands.go), [hook runner](../../agent/internal/hooks) | Catalog identity and activation state determine which skill, command or hook source is used. The owning session command map supplies path-free diagnostics; explicit commands resolve canonical identity and expand once; skill discovery handles readable directory links, outside-root targets and broken links while keeping healthy siblings usable. The shared skill parser recovers single-line unquoted descriptions containing colon-space only when the whole repaired metadata mapping validates, preserving strict invocation controls, original source bytes and complete activation bodies. The Session emits the `skill_diagnostic` warning for every client; healthy skills remain usable, and corrected sources recover at the next discovery or startup. Malformed plugin commands or agents are skipped without hiding other contributions of the plugin. Hooks follow their owning denial and output bounds. See [skills](../skills.md), [hooks](../hooks.md), [skill internals](../internals/skills.md#which-catalog-can-offer-a-skill), [automatic guides](../internals/skills.md#automatic-guides), and [prompting](../developing-evener/system-prompting.md). | [Skills](../skills.md), [hooks](../hooks.md), [skill internals](../internals/skills.md), [system prompting](../developing-evener/system-prompting.md), [memory](memory.md) |
| **S19 MCP tools** — expose external services to an active session | [MCP manager](../../agent/internal/mcp/manager.go), [session MCP initialization](../../agent/session_init.go), [MCP config](../../agent/mcpconfig), [MCP OAuth client](../../agent/mcpauth), [shared MCP resolver](../../internal/mcpresolve) | The MCP manager owns connections and discovered registrations; the tool registry owns dispatch. Existing tools attempt lazy reconnect after transport loss, and a first-connect failure redials at the head of each round within turn budget and backoff. OAuth credentials, client registrations and locks live in the host-local store shared by the hub and CLI; project MCP files contribute servers only while exact content is approved, and logout always reads them unapproved so credentials can be removed. With networking on, Evener disables host OAuth for an unmatched project HTTP or SSE server admitted under a sandboxed delegate ([discovery and porting](../internals/mcp.md#discovery-and-porting)). Call outcomes are fenced to sign-in generation, and the manager recovers at round boundaries after authentication changes. See [MCP](../mcp.md) and [MCP OAuth lifecycles](lifecycles.md#mcp-oauth). | [MCP](../mcp.md), [sandboxing](../sandboxing.md), [hub guide](../evener-hub.md), [lifecycles](lifecycles.md) |
| **S20 Installation and upgrades** — install the application and keep local/remote processes compatible | [Installer](../../install.sh), [self-update](../../internal/selfupdate), [remote install](../../internal/remoteinstall), [binary resolution](../../internal/binresolve), [build metadata](../../buildinfo) | Published archive/checksum and install prefix determine the executable. Upgrades replace the installed binary; hub/remote lifecycle code owns running-process transitions. A running process, installed file and connected protocol version are separate facts. A locally built hub can install the selected channel's published build into the managed installation it was launched from, including when the channel's commit matches the local build; a launch path outside a managed installation reports the install target mismatch instead. The hub's `evener/upgrade`, `evener/update/check` and `evener/update/apply` RPCs resolve the requested target through `validateUpdateChannel`, so only the `release` and `snapshot` channels install; arbitrary release tags are refused. | [Getting started](../getting-started.md), [building](../developing-evener/building.md), [remote operations](../evener-hub-remote-operations.md) |
| **S24 Memory** — keep useful personal and project lessons in ordinary host-owned files | [Memory context and roots](../../agent/session_memory.go), [native wrappers](../../agent/session_tools_memory.go), [page assembly](../../agent/memorypages/write_page.go), [page parsing](../../agent/memorypages/memory_page.go), [index rendering](../../agent/memorypages/memory_index_render.go), [index migration](../../agent/memorypages/memory_migrate.go), [host state root](../../envvars/userdirs/userdirs.go), [gardening skill](../../internal/bundled/skills/gardening-memory/SKILL.md) | Files under `memory/` (personal) and `projects/<Project.ID>/memory/` (project) in the host state root are authoritative, outside history even where they sit beside it. Trusted launch binding owns scope identity; restore binds a root session saved without one from its home and persists it, and a delegate takes its live parent binding on spawn and every restore. The session owns bounded index refresh, baseline projection, index news and notices, echo suppression, and per-session sticky opt-out via `memory_enabled`; storage faults affect only the failing scope and requalify its fixed directory beneath captured authority without symlink traversal. The session records the memory-context message as a transcript turn; `internal/apptranscript` projects each record into one transcript item per section; the web and native transcript clients validate the payload and own rendering and disclosure state; only the root saves while delegates read and search; cleanup and retirement preserve memory files for their separate lifetime ([memory](memory.md#ownership-and-storage), [context and editing](memory.md#context-and-editing), [faults and recovery](memory.md#faults-recovery-and-concurrent-work), [memory tools](../tools/memory.md)). | [Memory](memory.md), [memory tools](../tools/memory.md), [sandboxing](../sandboxing.md) |

## Diagnostics and shared foundations

| ID and responsibility | Entry points and implementation | State authority and recovery ownership | Owning references |
| --- | --- | --- | --- |
| **S21 Diagnosis and recovery guidance** — explain where work is stuck and what can restore it | [Doctor](../../agent/doctor), [doctor command](../../cmd/evener-doctor), [diagnostics](../../agent/diagnostic), [bundled doctor guidance](../../internal/bundled/skills/doctoring-evener) | Doctor reads persisted evidence without constructing a live session and does not own runtime repair; each finding traces to the subsystem that owns the recovery. The `transcript --health` command calls `doctor.TranscriptHealth`, whose Go detector lives in `agent/doctor/health.go`, while the bundled `assistant-fabrication` runbook owns audit thresholds and investigation guidance; a jobs report is one ordered fold of the persisted journal and exposes recoverable history with its integrity diagnostics. Summary failure records exclude provider bodies and conversation text and follow [summary failure diagnostics](history-content.md#summary-failure-diagnostics); harness diagnostics carry source and timestamp, and `evener harness check` opens a separate session without changing the profile record. See [Doctor README](../../cmd/evener-doctor/README.md), [ACP diagnostics](../internals/acp-diagnostics.md), [scheduled job diagnostics](scheduled-jobs.md#diagnostics-evener-doctor-schedules), and [repair guardrails](../../internal/bundled/skills/doctoring-evener/references/repair-guardrails.md). | [Doctor README](../../cmd/evener-doctor/README.md), [ACP harness diagnostics](acp-harnesses.md#diagnose-a-harness-that-will-not-start), [scheduled job diagnostics](scheduled-jobs.md#diagnostics-evener-doctor-schedules), [repair guidance](../../internal/bundled/skills/doctoring-evener/references/repair-guardrails.md), [summary failure diagnostics](history-content.md#summary-failure-diagnostics), [ACP diagnostics](../internals/acp-diagnostics.md) |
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

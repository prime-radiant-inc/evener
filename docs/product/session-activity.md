# Session activity

The Swift iPhone client's Overview opens a child conversation by its own
qualified reference. The child transcript header shows its parent identity
when the current thread and activity read can resolve it. The child's thread
provides its draft and input capabilities. An activity context for a different
session identity keeps the dock hidden while the transcript resynchronizes.
The session's watch details
use the daemon's cadence and delivery timestamps, and task details retain the
agent's dependency order, prompt and progress notes.
Watch tool rows show the recorded conditions and state. Transcript notices
identify output matches and periodic updates, and open the identified watch
in the receiving session or the source job's log in its owning session.
An output-match notice shows the bytes that matched and preserves the
delivered message and note. When the delivery includes surrounding output,
the notice highlights the matched bytes within it. Watch details show the
configured rule.

On iPhone, the Board's pending sandbox approval summary previews the target
when available and opens the owning
conversation at its live approval. The live transcript groups the operation,
its target and scope, and both decision buttons together. If the card exceeds
the transcript viewport, the jump starts at the operation and the reader
scrolls to the decision buttons. The control that jumps to a pending approval
is away while any of its card is on screen. When the next request takes the
place of one the reader is at, the card is shown from its operation, and Find
stays open with its query if it was; a reader
in earlier history stays there, even with an edge of the card showing. A
reader is at the card while at least half of what could show of it does. The
composer yields while any request is pending and restores its draft once the
session has no pending requests. Queued-message controls stay available while
the editor is hidden. The request also takes the place of Stop and of the
Needs you control, so the card ends the conversation: stopping the turn is
Deny, then Stop in the composer that returns, which offers Stop while its
draft is empty. While the hub is out of reach, or the hub reports a remote
session's owning host away, Deny cannot reach the session, and Stop stays
under the card as a durable action. While Find or indexed history has the
reading surface, Stop stays too, and so it does where a fold divides the
conversation: the dock owns the half below the fold, Stop takes nothing from
the transcript there, and the transcript ends at the fold.

Native Board and command-palette search combine session names with the hub's
indexed transcript hits. Search starts with top-level sessions and includes
subagents only when selected. One session appears once, with its newest
matching message when available. The hub returns up to 20 metadata hits in
its Past group and 20 sessions with three transcript hits each. Older hubs may leave message
ancestry unknown. The native root view uses only known roots in those replies
and indicates the limitation.
With subagents included, running and ended delegates appear under their
top-level conversation when the hub provides ancestry.

Opening a transcript result seeks its exact indexed item in the existing
conversation. Selecting a Board result dismisses the search keyboard and
keeps the query available in the Board. When the hub supports position reads, the conversation opens
around that result with its surrounding messages, using the indexed message's
position and verified body. Earlier and Later extend the visible history with
adjacent messages at positions returned by the hub. Live restores the previous
reading place and the conversation's live updates continue while reading
history. The hub's saved index serves these pages for stopped sessions.
When a position read is unavailable, the client pages older history
without a depth limit and fetches the target's full body when served an outline.
Leaving the conversation or cancelling stops the seek. If the indexed
location no longer exists, Find opens with the original query and explains
the lookup failure without selecting another message.

Find distinguishes the selected occurrence within a reply and keeps the
selected passage in view when the reader closes Find. The original message
keeps its reading actions, including Copy and expand for code blocks.
When matched prose or a sent message is taller than the reading area, Find and
indexed search anchor the matched words. The rest of a plain passage remains
in reading order around the match.
Find shows typed words immediately and builds the list of matching passages
off the main actor. Editing the query clears the results but keeps the previous
passage in place until the new scan finishes. Find jumps directly to the
selected passage, even when it’s far away. Calls above and below it still
open and fold after the reader moves on or closes Find.
As replies arrive, Find keeps the current results visible
or shows that it’s searching if the list is empty. Next and Previous work
even during the first scan. Find applies taps in order as results arrive,
without waiting for a reply to finish streaming. Picking a passage overrides
queued taps and keeps that passage selected across refreshes if it still matches.
Closing the results sheet cancels its whole-conversation search, including a
queued request. The local scan and pending Next and Previous taps continue.
Changing the words or session, closing Find or rebuilding the transcript
discards the old scan.
While Find or indexed history has the reading surface, the draft editor yields
and the current session's Stop and waiting-message controls stay available
when there is work to interrupt or a message to manage.

Session activity describes the delegates, shell jobs and watches owned by a
conversation. Native tool evidence links to recorded jobs and watches and
lets the reader expand the original result after live state changes.
Evidence for file changes shows the recorded tool receipt after the submitted
source or diff. An agent launch's evidence reads further pages of the
session's agents until its agent is listed, so it can show the agent's state,
and takes that reading up again after a reconnect.

Agents, Jobs and Saved links in iPhone Session details have collection search.
Agents search their subtree by name, identifier or parent. Jobs search the
owning session by description, command or identifier. Saved links search by
title and URL. Searches walk available activity pages and indicate when results
may be incomplete. An active search keeps its loaded matches across
reconnects and resyncs and continues paging after the collection refreshes.

The web sidebar presents each summary using the chosen [session list
style](../web-ui/design-system.md#session-navigation). A compact live row
puts the title above the intent, with host and age aligned above the project.
The three-line layout moves project, host and age to the last line.
A distinct status indicator leads the intent. The title
HoverCard exposes the summary's project,
host, branch, model, running-job, subagent, watch, task progress (settled of
total, plus the task in progress), session id, start time, pin-section, tier
and age context. An opted-in ACP root advertises the same shared-notes and task
surfaces as a native session, so its cards and panes read them the same way. A
pending [ACP permission](acp-harnesses.md) puts the session in Needs You. The owning hub passes `waitingOnApproval` in its shallow list so
a connected hub can show the same state without fetching the harness's choices.
Those context rows remain a navigation-domain read. The card's status line is
the exception: on a working row it reads that session's pulse from the
hub-level [`evener/activity/read`](pulse-meter.md) while the card is open.
While the card is open it reuses the session's `ThreadModel` from
`threadsStore` (`threads` or `watchedThreads`) when the session is already open
in a pane or watched by a delegate card. That model supplies About's read-only
goal, usage, work time, working directory, reasoning effort, Manager role,
session id and start time without another thread read. For an unopened online session, it calls the hub's
non-subscribing `evener/thread/metadata/read` snapshot (without turns,
overlays, or diagnostics) and holds the hydrated model only in local card state
until the card closes, without starting a `thread/read` subscription or
growing `threadsStore` watch state. An offline session, offline host, or failed
metadata read (including `MethodNotFound` on older hubs) keeps its instant
navigation rows and shows no error.

The hover and Overview About both put progress before usage. The subagent row
shows running and done; done counts every terminal agent regardless of outcome.
The Agents tab retains individual outcomes. Task progress and the current task
sit together. Context, cost and tokens stay in Usage; failed-tool counts do not
appear in either summary. Timing groups the local start date, the age of the
last update and active work time, omitting unmeasured values. Both summaries
use the selected navigation row's update time when available. Workspace pairs
each branch with its Git repository, or an explicit unavailable marker when
the branch is all the session knows. Project and directory never stand in for
the Git identity. The owning hub includes the session's recorded branch and
sanitized origin in saved reads and fills a live read's missing Git identity
only for the same working directory. Connected hubs forward that answer.
A private Git remote can name its repo without offering a forge link.
For a running local session, `evener/git/head` supplies the current branch
when the checkout's origin identifies the recorded repository. A different
or unreadable origin leaves the recorded branch in place. A stopped local
session keeps its recorded pair. A checkout may fill a missing Git fact when
it agrees with the facts the session knows. An offline hover or a session
owned by another host never probes the local checkout.

The hover card always wraps the
full session title untruncated while clamping long status intents and machine
strings so enriched desktop cards fit inside the viewport. On short viewports
(`max-height: 860px`), it trims secondary accounting and identity rows; on very
short viewports (`max-height: 560px`, such as a landscape phone) it also trims
goal, detail, progress, project and pinned rows and tightens the
status-intent clamp so the full title, status, context ring, Git pair, host,
model with effort and updated time stay inside the viewport while Overview
About retains full details. The card lists a session's notes when the
shared-notes capability allows and a note is non-blank: Your note and Agent
note rows, each clamped to two lines and to one on a short viewport. When both
previews show, Usage keeps only its context line. On a short desktop card, a
note preview takes the space of Project, Pinned, and the Repo and Branch pair.
A card with no preview keeps those rows; Overview About keeps the full details.
Hovering the title or focusing its tree row reveals that context. On a
touchscreen, a finger hold reveals it and a tap opens the session, even with
a mouse attached. The card floats beside the sidebar, aligned with the row, with
viewport-aware above/below fallback in the sessions drawer or a narrow window.
Scroll and resize cancel visible and pending reveals; a fresh gesture opens it
at the new position. See the [placement contract](../web-ui/design-system.md).
Reading a session's activity is a separate operation, so
browsing navigation does not load every session's work tree. A session's seen
mark lives on the hub: a live navigation row carries its `seen_through`, and
the activity read carries when the session's tree last moved (`lastMovedAt`).
Manager discovery is also a shallow read: it lists source-qualified sessions
and every configured host, even if that host has no sessions or is offline.
For a [Project Manager](../internals/managers.md#project-admission), the hub
filters live and saved sessions to confirmed ordinary members of the same
Evener project before paging. Navigation rows carry `manager` and
`project_manager` so clients can show the role without a detail read.
Discovery does not open activity rows, mark a session seen, acknowledge reports or
expose host credentials. Discovery pages in a stable order: creation time
newest first, then source-qualified ref, so successive reads stay diffable.
The row after a page's last one is named by its continuation cursor, and
`statusOnly` drops a row's preview and title and keeps only the jobs,
watches and reduced delegate identities a liveness probe reads. A Manager
calls `job_list` with
`hub:{mode:"activity",ref,resource:"summary"}` for the existing domain-owned
summary, or uses `resource:"delegates"`, `"jobs"` or `"watches"` and follows
each collection's cursor. Each row retains its qualified owner, so a child
read cannot confer the parent's writable identity. Partial and unknown counts
keep their existing meanings; they are not inferred from navigation.
For a Project Manager each activity request checks owners against a single
project snapshot, including children hidden from navigation. A summary leaves
totals unknown when they could include an excluded owner.

Manager discovery joins `attentionLevel` and `attentionAsOf` through the same
workspace-ref map as the roster broker. The level is `needs_you`, `error`,
`working`, `waiting` or `idle`; a `waiting` lane ended its turn with a wake
source armed (a job it owns, a live child, or an armed watch will wake it),
so it needs no action. These fields describe the roster's
published observation, which can lag the row's newer status; they are absent
for subagents and disk-only rows outside that population. Archived and remote
roster lanes retain their facts. `askPending` reports the session's own pending
`ask_user` question, and `awaitingAnswer` reports a lane stopped with
`communicate` (`next="send_and_await_answer"`) for a free-form answer, which
needs no ask paging or fence. `needsResponse` can describe a legacy or remote
`awaiting` frame without either pending fact; it does not make the row
actionable.

With [peer tools](session-input.md#messages-from-other-sessions), the
[peer listing tool](../../agent/internal/hubtool/peers.go) serves `job_list` with
`peers` and lists other running top-level sessions. Local sessions come first,
then directly connected hubs by host name or controller hub ID. Within each hub,
sessions sort by process start time, newest first, with ties broken by session
ref. Search matches the text the rows show, including a row's repository. A page
holds up to 25 whole rows within the tool result limit. Pass `nextCursor` as
`peers.cursor` to continue. Like Manager discovery, this opens no activity rows
and marks nothing seen.

Each row carries the facts a project message addresses a receiver by:
`projectKey` is the project's canonical key, `repository` is the repository
that project recorded (absent when it recorded none) and `instanceId` names
the session instance running now. Beside the rows, every page's `scope` names
the caller's own project so the caller can tell which rows share it: by
`repository` when the project recorded one, otherwise by `directory` and
`host`. `directory` is the project's key, the same value rows carry as
`projectKey`, and `host` is the source the caller's own session refs use. The
scope is absent when the caller's directory belongs to no project. Only the
tree holds repository facts, so a failed tree read leaves them out of that
listing: rows keep their project keys, instances and directories, the scope
names the directory rung, and the hub restores the repository facts on its
next successful read.

Roster question notices carry the bounded excerpt, exact composite identities,
the boot/revision pair, instance identity, composite total and call-less count.
Appending an ask or restarting the same pending set can deliver another
`needs_you` event even when the attention level stays unchanged. The roster
segment is bounded to 57,344 runes, separate from the frame body. Whole-entry
drops carry a count, up to 64 named references and pull-recovery instructions;
coalescing reapplies that bound, preserves earlier drop evidence, and keeps
the current revision with a count of the coalesced changes, dropped entries
included. The
300-entry ASCII recovery fixture remains complete in a 49,267-byte frame,
below 64 KiB. Discovery and
lane-scoped status/history reads remain the detection and recovery path when
every push delivery is lost. See [session questions](session-questions.md) and
[Manager automation](../automation.md#manager-questions-and-fenced-answers).

The Manager role and scope are fixed at session start and persist across
resume, process restart and Clear. If the hub can no longer confirm a watched
target in the project, the individual watch pauses and drops ineligible
updates. It resumes with current state when membership is confirmed again.
The [roster](../internals/managers.md#roster-watch) refreshes the affected
Manager's view, even to an empty set, without reporting a false end.

A Manager's `job_watch` belongs to its receiving session's watch
activity, even while it observes an independent worker. A hub watch create
takes the ordinary watch arguments that apply to a session watch — the `note`
payload rides every delivery, and `every` throttles observation fires where
the hub object selects exactly one event kind — and refuses the arguments a
session watch cannot express, naming each. Its recorded snapshot
and live entries keep causal generation/entry evidence; accepted terminal
completion, not an idle label or an unaccepted result, ends a completion watch.
Recorded answer links let completion follow the watched work through questions
and `send_and_await_answer` pauses (`thread/read` carries `awaitingAnswerTurnId`
alongside `awaitingAnswer` so fresh completion watches anchor on the paused
execution even after quiet wakes push it past the initial snapshot window).
The existing history index answers a targeted, non-subscribing read from one
cut; the watch retains no ancestry graph or unrelated terminal backlog. Lookup
failure ends observation explicitly, without completing the work.
Pending notices survive interruption. On reconnect the watch checks the saved
Manager caller ref and instance, then retains observation only when the target's
ref, instance and generation also match. Resync re-reads authoritative state,
including for completion-only watches. Local and remote Manager watches use the
same shared hub subscription path as human clients, with an independent lifetime
for each subscriber. Replacement or exhausted recovery ends the watch with
re-registration guidance. A runtime restart likewise ends continuing registrations
with a notice, even after prior event delivery; reconnect never revives an ended
watch. See [job control](../internals/job-control.md#manager-observation-evidence).

Opening a session (on the web, a pane opening or the page becoming visible
with it open) marks it seen through the later of an unseen turn end and motion
after that mark. The web reads that session's activity once per open for this,
and a read whose connection was replaced is read again through the new one.

The phone Board's pulse meter and quiet presentation, and the `lastMovedAt`
behind the web's seen mark, come from a different, hub-level read:
`evener/activity/read` — see the [session pulse meter](pulse-meter.md). It is
not one of the `evener/thread/*` activity reads below and carries no delegate,
job or watch rows.

A working session is stuck after ten minutes without transcript motion, and
never while one of its subagents runs. The web session pane reads that rule
from `@evener/appwire-client` (`isStuck`); the iPhone app ports it in
[`SessionActivityRules`](../../ios/Packages/EvenerKit/Sources/EvenerCore/Board/SessionActivityRules.swift). The web's short quiet hint at twenty seconds is a separate, softer
state that is not called stuck.

Transcript delegate cards and status indicators use the same
owner-qualified delegate entity projection as Activity. Retained transcripts do
not require a live diagnostics roster to display authoritative delegate state.
A receipt identifies the owned delegate and, when present, its child session; it
does not establish current status. Missing or ambiguous entity identity remains
unavailable. Snapshots of the same proven owner/delegate/child are ordered by nonzero run
generation, then terminal settlement within that generation, then comparable
projection revisions. A known generation outranks an unknown generation; two
unknown generations retain revision ordering without inferred settlement. Each
selected entity remains one whole snapshot, so resumed status is not combined
with a previous generation's report. These labels reuse the
transcript's existing activity binding without adding new subscriptions; when a
mounted delegate card, notification, or inline entity reference misses in an
incomplete subtree delegate result, it advances that binding's pagination to
recover settled state under the resolved session owner.

The web [delegate card](../../cmd/evener-hub/frontend/src/panes/session/transcript/tools/subagentModule.tsx)
watches the child transcript for quotes and counts only while the card is in
view in a visible pane and tab. Scrolling away, hiding the pane or tab, or
collapsing the card releases its share of the watch. A mounted card keeps its
last five quotes and counts so the reader keeps their place while the watch
reconnects on return. The parent still supplies status, and an open child
conversation keeps its own subscription. Preview cards never start a watch.
A subagent that is used again adds to the history its card already shows: the
message it was given and every later row arrive as
[updates](history-content.md#live-message-handoff), so the turn count and the
quotes stay complete without another read.
A daemon that resumed a session loads a resting subagent only when there is work
for it. Until then a card reads the subagent's saved history. When a subagent
that somebody has open starts, its parent's update makes the hub ask the daemon
which subagents it serves, and every reader of a newly listed one is told to
read again. Without a relay of the parent, the hub notices at its next check of
the daemons, at most about five seconds later.
The count leaves out a turn that ended before it recorded anything, as a page of
history does.

On iPhone, the child transcript uses its activity alias as the compact title.
Tapping the title reveals the conversation name and the immediate parent from
the child's activity context, including when a link opens a nested child directly.

## Navigation session status

For the path from a local daemon to the tab title and desktop alerts,
see [session status and browser alerts](session-status.md).

For a subscribed root, a status change wakes a bounded refresh of that
session's navigation facts. The hub probes the known local daemon or reads
metadata from the attached remote host. Bursts share one pending refresh.
After Clear, the workspace subscription follows the replacement session once
the remote list identifies it. Status, finish time, reply excerpt and failure
information come from the same read. An overlapping or retained remote list
cannot undo a newer status for the same instance. Periodic discovery still
covers missed events and unsubscribed sessions.

Navigation requests a status-only `thread/list` from each attached host. It
includes saved sessions beyond the default preview because an older session's
recorded repository can change how the hub groups a checkout. The remote hub
answers from indexed titles, roles, project and status facts without opening
each saved session's metadata or notes. Ordinary lists still load detail for
the requested page.

An active turn can start before the daemon consumes the answer. When the
pending question or awaited reply clears, the daemon publishes the updated
status on that turn. Navigation uses the refreshed facts: starting a turn
alone cannot dismiss a question, another question or an approval.

A top-level session's Broken/Failed status comes from its own `errored` state.
Retained failed subagents remain in the web title context, phone activity history
and Agents/Subagents detail views without making a healthy parent look broken.

The hub [checks for a wake source](../../cmd/evener-hub/internal/hubcore/attention.go)
on the session itself. A nonterminal managed shell job, a positive running
subagent tally, an active or awaiting child, or an active watch counts.
A detached process, a child's own watch, and a past failure don't qualify.

Both clients use `wake_pending` **or** a positive running-job count,
armed-watch count, or running-subagent tally on a live session row.
The counts work with older hubs and still count when `wake_pending` is
false. A session between turns with a wake source and no request for
attention belongs in [Waiting](attention-navigation.md#live-bands-on-the-rail).
Both clients show the working indicator on a Waiting row only when
its running-subagent count is positive. A child's state can set
`wake_pending` without raising that count. A job or watch alone also
leaves the row unmarked. Waiting can keep a phone subscription and counts as
work in flight for stop notifications. The session's own turn has ended,
so Waiting alone doesn't enable Stop.

On the phone, current activity appears directly below the compact title at
the live end. Reading back hides routine activity without moving the
transcript. Warnings stay visible. The activity uses the Board's reason, such
as the current intent or a wait on running agents. A newer step or provider retry
replaces a finished call's intent. A live retry also takes priority over a
background job. A quiet call still opens its evidence. The conversation keeps
the longer silence measured by the Board or the thread, so the stuck warning
can appear while the Board is offscreen. During a retry, the warning wraps
to keep the cause, attempt and duration visible. When the thread confirms a
turn has ended, its activity clears without waiting for the Board to refresh.
A wait on agents, jobs or watches can outlast the turn.
Tapping a wait on running agents opens Agents, even after the parent turn ends.
A pending sandbox or ACP approval takes precedence over current activity.
The activity returns if work resumes after the decision.
A pending `ask_user` question or a `communicate` stop with
`next="send_and_await_answer"` owns the daemon's `awaiting` state; the wire's
`awaitingAnswer` names the latter, and a pending approval is a separate reason
to show Needs you. Both the web rail and the phone Board treat legacy or remote
`awaiting` without `askPending`, `awaitingAnswer`, or a pending approval as a
rest, which a wake fact reads waiting rather than idle.
Warnings carrying a question, approval, or awaited reply still need attention. Own failure,
restart-required and existing unavailable-session presentations remain unchanged.
Background attention paused by a permanent provider failure is not live work
while no fresh wake or paced retry is armed: the session keeps its own failure
presentation until a new delegate event, a sent message, a model switch, or
another re-engagement re-arms delivery.
A usage-limit failure that names its reset time never pauses attention: the
model call that met it waits inside the turn, so the session stays working and
notifications and fresh delegate events queue behind the turn as behind any
running turn. Its working row carries the limit's summary with the resume time
(the hub keeps it on the working row), so clients say it waits for quota and
when it resumes. The summary lasts until the wait's retry goes out — at the
reset, at once on a model switch, or woken by a sent message — or until the
turn ends. The reset passing alone does not end it: the retry can queue past
the reset before it goes out (a drive retakes its budget slot first), and a
delegate's own thread read serves the same stored wait across that window,
clearing it only when the retry goes out or the turn ends, never on the
deadline. A woken retry that meets the limit again starts a fresh wait in the
same turn. The sequence that identifies waits is minted in memory from the
session's durable boot generation: each wait stamps as the generation times a
range width plus a count of the waits the runtime has issued, so no metadata
write stands between the usage limit and a reset, a model switch or a Stop. The
boot generation is minted once, before a runtime serves input — delegate
creation and idle restore mint it too — so a restored delegate's first wait
stamps greater than any wait the previous runtime issued, up to the range's
saturation at the exact-integer bound. A changed instance id or boot generation
still voids the client's previous stamps, the compatibility rule for a daemon
that restarts its numbering; dropping that rule needs a continuity signal on
the wire. The restart still interrupts the active wait; the summary clears with
its turn.

Within a runtime, clients remember the stamp of an ended quota wait so a stale
thread read cannot revive it
([`reconcileQuotaWait`](../../appwire-client/typescript/transcriptHistory.ts)).
A saved-history fallback after a failed live read or a daemonless index read
leaves the live wait and its retry details intact. A live daemon can report
that the wait has ended even when the transcript items come from saved
history.

Question resolution returns the parent to work while its turn resumes; a turn
that then ends with children still running leaves the parent waiting on them.
Once the last running child settles, each client resumes its normal
parent-state and quiet/completion presentation, even with retained failures.
Refresh and reconnect apply the same rule to newly delivered summaries
without clearing failure history or changing session lifecycle state.

A failed session keeps a distinct failure marker. A pending approval or
required restart needs attention. A question or requested reply can signal
attention on an `awaiting` turn while an `active` turn still shows Working.
A warning yields to background work unless a question, approval or requested
reply still needs attention.

In the browser, attention and work share the accent color. Labels and
shapes distinguish them. Omit the matching signal inside a Needs you or
Working group. Keep other signals beside the activity. See [Harbor session
navigation](../web-ui/design-system.md#session-navigation) for placement.

On the web, `RailWhy` names a usage-limit wait first. For a working row,
it checks running subagents, quiet or stuck status, the latest tool
intent from the pulse read, then the job's intent or command. A waiting
row can name running subagents, a job, or armed watches. The state word
fills in for missing detail. Where the layout shows question text, a
question or awaited reply can show the question or last message instead.
The title HoverCard's detail line names a pending question, approval, or failure
title, then, while the session is idle or ended, `last_message`: the opening of
the last agent message, including a reply to a background job notification.

The iPhone app's [session events](../../ios/Packages/EvenerKit/Sources/EvenerCore/Notifications/SessionEvents.swift) follow
Board bands. A warning with a wake source and no pending request reads
as work. If it persists when the last wake source clears, it can alert
then. A warning with a question, approval, or awaited reply remains
eligible throughout. First-read and offline rules still apply.

The [web classifier](../../appwire-client/typescript/sessionAttention.ts)
and its [Swift port](../../ios/Packages/EvenerKit/Sources/EvenerCore/Board/Attention.swift)
use the same precedence. Offline wins. Failure, restart, and an ended or
never-loaded session keep their own states even with a stale approval.
A warning with a pending request stays a warning. Next come a question
on an awaiting turn, a pending approval, an awaited reply on an awaiting
turn, and an active turn. Of the remaining rows, a warning shows Working
with a wake source and Warning without one. An ordinary rest shows
Waiting with a wake source and Idle without one.

Read the [navigation tally](../../appwire-client/typescript/state/navigation/selectors.ts)
directly. Counting loaded child rows misses work on other pages. Deciding
the status requires no activity subscription. For approval precedence
see [`hubapi.AttentionState`](../../hubapi/attention.go) and the cases in
[`testdata/attention`](../../testdata/attention).

On iPhone, Live and Needs You can arrive separately. When a Needs You row
identifies a pending approval, its tool and target travel together into the
Board card and alert for that session. A newer Live row that has resolved
the approval, or a different session at the same ref, takes precedence.
The [iPhone Board](attention-navigation.md#waiting-on-the-iphone-board)
applies the reader's Live order after reconciliation. A blue ring marks
work and a blue dot marks a request for the reader. Warnings use an amber
triangle and failures a red diamond, including in the transcript.

Working Live rows and their open title cards share the [session pulse
meter](pulse-meter.md) sample for each ref. The [rail activity
hook](../../cmd/evener-hub/frontend/src/shell/rail/railActivity.ts) batches
reads by source. Opening a card on a sampled row reuses its status. The
row's second line prefers the latest tool intent over the running job,
as the phone Board does.

The card settles a working status in the phone Board's order: running
subagents, then the shared quiet/stuck rule, then `latestIntent`, then the
running job's own intent, then its command, then the state word. Without a
usable read it names the running job's intent, else its command, else the
state word; a job that stated no intent keeps showing its command. It does
not derive a subagent line from the row's tally, which the card's own Subagents
row already names. The non-working statuses keep their existing vocabulary
(`Not started`, `Failed`, or the humanized state).

A quiet session is `dormant` only when its owning hub's indexed metadata
records neither a completed model response nor an accepted user input.
`thread/list` carries both counts (`turnCount` and `acceptedInputTurns`) for
live and saved rows, and the receiving hub preserves them in remote navigation
summaries. On hubs that exchange this history, a previously used idle session
keeps its activity age; only a genuinely never-run quiet session presents
`Not started`. An older owning hub that omits these counts leaves the receiving
hub without accepted-input evidence, so a used idle session can still present
`Not started`.

A row speaks for one job, and the command and intent it carries always come
from that same job, so a row never pairs one command with another job's
purpose. Which job is a stated rule rather than list order, which is not
semantic: foreground work before background, then the lowest job ID, skipping a
job that states neither.

## APIs and ownership

Daemon and hub AppWire expose four typed reads:

| Method | Responsibility |
| --- | --- |
| `evener/thread/activity/read` | Session context and independent counts for delegates, jobs and watches |
| `evener/thread/delegates/list` | Compact stable delegates, including children without a live runtime |
| `evener/thread/jobs/list` | Background shell-job metadata; output remains behind the existing output API |
| `evener/thread/watches/list` | Receiver-owned watches and bounded retained watch history |

Every request names an explicit public session `ref`. The default `session`
scope selects resources logically owned by that session. `subtree` includes
resources owned by its delegate descendants. Neither scope includes fork
originals or unrelated sessions. A watch belongs in its receiver's collection
even when another session's manager observes the source. Watch `ownerRef` and
`receiverRef` identify that logical recipient; required `sourceRef` identifies
the physical source session whose manager and journal own the watch and scope
its resolved job target. The web client's detail rows show “Notifies” with the
known recipient name, an already loaded compact delegate name, or its stable
ref. The iPhone app shows “Notifies” only when the recipient is the session on
show, and never shows a ref. Status overlays
retain compact names only for the same owned delegate; they do not transfer
report or run state between generations. Releasing a child transcript does not
remove a recipient identity still present in the parent’s loaded activity.
Output conditions use a job description only from an
already loaded entity with that exact source ref and job ID; missing metadata
keeps the raw target. Naming never adds collection demand or network reads.

The [typed contracts](../../appwire/session_activity.go) and
[generated API catalog](../appwire-protocol.md) define the fields. The
[domain reader](../../agent/session_activity.go) reads the delegate controller
or journals. For both sources, [delegate queries](../../agent/internal/activityquery/delegate_context.go)
use the recorded delegation chain to establish ancestry, select the subtree
and count delegates in scope. The
[daemon handlers](../../server/appwire_session_activity.go),
[hub handlers](../../cmd/evener-hub/app_session_activity.go) and
[source adapters](../../cmd/evener-hub/internal/appsource/session_activity.go)
carry that contract across local and remote boundaries. A remote reference
cannot borrow a coincidentally named local session when its source is unavailable.
Remote adapters qualify structural session refs and preserve opaque job transcript
anchors such as `job:<id>`. A delegate launch or status result carries a
structural child ref, so that `transcript_ref` is qualified and the payload is
re-encoded with every field preserved. A send result prints the delegate's own
reply ahead of its footer, so that reply text stays byte-for-byte; only a
complete legacy `job_send_message` JSON receipt is translated, and in every
send the qualified handle lives in the structured state. A job's qualified
`ownerRef` scopes its output actions;
the anchor is not a session routing ref.

Jobs pages and summary job counts share one domain-owned eligibility rule:
a shell job must have durable background evidence in its start journal event.
Explicit background launches and foreground jobs handed back while still running
remain eligible through terminal settlement, forwarding and restart. Retained
inline foreground output, foreground runtime-limit settlement and unclassified
historical jobs are excluded. Detached commands create no job record. Live
overlays can update an admitted row's status or output length, but cannot establish
eligibility. The clients consume the same filtered pages and counts without
reconstructing eligibility from notifications or navigation.

A session's journal also holds copies of the jobs its delegates ran. Pages and
counts attribute each job to the session its record names; a record naming none
belongs to the journal's session. Session scope excludes the copies. Subtree
scope shows each job once, from its owner's journal, and falls back to the copy
only when no owner journal it read holds the job. A fallback row's
`ownerSessionId` names the session that ran the job, while its `ownerRef` names
the session whose copy answers detail and output reads.

Complete diagnostic job history and direct saved output and job transcript reads
remain available. Activity reads neither change historical journals nor infer
background evidence from transcripts. Filtering precedes page admission; excluded
records still consume bounded scan work and advance the cursor. A long excluded
gap can yield a valid empty continuation without claiming completed empty history.

These are read APIs. They do not resume a session, start a provider, repair a
journal or change lifecycle state. Shell managers, delegate controllers and watch
managers remain the mutation authorities described by [job control](../internals/job-control.md).
Derived activity indexes are disposable; losing one does not lose the work.

## Context, tokens, cost and work time

A client that has a session open shows the context, token, cost and work
figures a new client would read, without reading the thread again. Every
`thread/status/changed` of the served session carries them complete as `meters`,
so the status that ends a turn brings that turn's figures and the one that
starts a turn brings the start of its work clock. An ordinary turn costs no
extra frame. When the figures move with no turn running, because a turn's last
events arrive after its status, or because of a compaction or a model change,
the daemon sends the resting status once more to carry them. A session watch
does not deliver such a repeat, nor a waiting question a second time with it,
because nothing changed since the watch's last status or snapshot.

While a turn runs, an open client keeps the figures from its start, and they
settle when it ends. A frame without `meters`, from an older daemon or for a
subagent, changes none of them.

## Context, counts and incomplete evidence

Each response identifies the resolved session, controller root, parent and
ordered ancestors. `ancestryKnown` distinguishes proven ancestry from a retained
index that is still being reconstructed. An empty ancestor list proves a root
only when that flag is true. Retained children remain addressable without a live
child runtime.

A stable workspace routing reference can resolve to a different session after
a clear. Keep the requested ref as the view and subscription key. Use returned
session identities and authoritative resource refs for reconciliation and
actions. Do not extract IDs by splitting opaque refs or replace a workspace
subscription with the currently resolved session ID.

Summary counts describe the requested scope independently of downloaded rows.
`known: false` means the counts are not yet established; it does not mean zero.
Summary reads use available controller state or established indexes. A source
whose complete fold has already been established can catch up appended journal
records within the shared read budget, including a first journal appearing after
an established empty source. Current job sources of a live session need no
repeated probe; invalidated unchanged sources revalidate their file evidence
without replaying records.
A descendant admitted after an established source above it was opened is new:
its journal holds nothing older, so a summary folds it from its start within the
same budget, and an open client counts a subagent started while it watches.
Any source above it can establish this, so opening a new descendant's own list
does not hide the counts of the branch below it.
Every other cold source, such as a descendant that predates that source, is
never created or scanned merely for a badge. Source replacement or shrinkage
retires establishment rather than rebuilding replacement history.
A summary of a saved session checks each established job source against its file
before it uses the source's counts, because the process that ran the session
sends this reader no notice when it appends. A changed file is folded further
within the same budget.
Establishing retained child ancestry may advance the root delegate journal in
bounded steps. Optional summary `refreshPending` identifies bounded recovery of
established source evidence or of a new descendant's journal; its absence means
no such demand. Other cold unknown counts and retained registrations with
unproved armed state do not set it.
Footer and sidebar badges show a dash for unknown counts and name that state
explicitly for assistive technology. Unknown evidence does not imply that a read
is pending; collection views show their own loading progress.

The summary's `activeDelegatePrefix` counts rows in the requested scope, newest
first, through the oldest active run. Zero means every run has settled. The field
is absent when the counts are unknown or an active ACP roster supplies live
counts without a current list order. A saved delegate count is known only while
the journal's file metadata still matches the complete index. The next collection
read folds any appended records. The summary counts in the list's creation order;
each list page checks membership by following the visited delegates' immutable
parent links.

Native Board, project/location and pinned session rows use a native-only
running-delegate chip gate over navigation tallies. Settled delegate failures
have no visual or spoken count there; shared navigation selectors and web rail
presentation retain their existing contract. The native session header's neutral
Subagents chip uses the authoritative activity total without a failure suffix.
Unknown counts with an existing delegate roster keep access and announce
“count unknown”; disconnected headers omit the chip. The native header's Tasks
chip, the Session sheet's Tasks row and the shared activity projection all
count settled tasks (done plus cancelled), the same count the web's Tasks chips
read. A session's own errors,
current questions and approvals retain their attention and priority, including
the existing offline and stale-input rules.

List arrays are always present. An empty array establishes emptiness only when
the page is complete and has no issues. An incomplete page can contain no rows
while reconstruction makes progress. Issues identify incomplete or unavailable
branches without pretending they contain no work. When a job or watch read spans
multiple journals, an unavailable source does not hide healthy siblings. The
current walk excludes that source and carries its issue; a fresh root read can
include it after recovery. Counts remain unknown while a required source is
unavailable. A read with only one source preserves its typed failure.
Summary `issues` identify unavailable physical sources encountered in the current bounded pass using the same ref/code contract as collection issues; they are not a complete source census. Failed source attempts consume the shared work allowance, and issue admission respects the response byte budget. Unvisited established sources retain `refreshPending`; subsequent summary reads continue round-robin after the last attempted owner. A partial summary preserves counts whose requested owners remain authoritative; receiver-watch counts require all contributing physical sources. The shared summary observer retries unavailable issues with its existing bounded exponential backoff, without acquiring collection demand. Successful partial RPCs do not reset that backoff. These coarse multi-source issues include corrupt journals, matching collection semantics; while observed they receive bounded retries. A sole-source corrupt journal retains its typed nonautomatic failure. Release, disposal and disconnection cancel the shared recovery timers. Bounded folding uses `refreshPending` separately, and checks the final source revisions so accepted invalidations during a fold retain summary recovery demand.


Watch state is `armed`, `ended` or `unknown`. A retained registration alone does
not prove that its runtime still has an armed watch. Recorded delivery counts
and end reasons remain useful, and retained watch history has a bounded lifetime.
A settled delegate that holds an armed timer of its own keeps its runtime: the
timer stays `armed` and fires on time, and the delegate still counts as settled,
not running. Its runtime is released once the timer has ended.

Releasing a settled delegate's runtime while its session continues leaves the
watches it held `unknown` and the watch counts of their receivers unknown.
Restoring the runtime ends those watches; it does not arm them again. Disposing
the delegate's worktree ends them too. Each of these changes invalidates
`watches` for every affected receiver and its ancestors, once a read already
returns the new state, so an open client agrees with one that has just
connected. A runtime that held no watch sends nothing.

## Delegate reports and run identity

Where the web transcript shows delegate notifications, a completed delegate’s
report opens inside its card by default. The manager’s next note appears
outside the card. Readers can collapse the report. Progress updates and job
notifications follow the usual detail setting. Chat stays conversation-only
and omits these cards.

Delegate rows carry an optional compact `name` from the immutable caller-supplied
name in the durable delegate descriptor. The domain read caps it at 200 Unicode
code points, including an ellipsis when truncated. Browser and native activity
rows prefer this label; genuinely unnamed records keep each view's existing prompt or ID
fallback. Names are display data: owner refs and delegate IDs still identify and
address delegates. Reading a name needs no child transcript or navigation lookup.

The `outcome`, `reason`, `error`, `runEndedAt` and terminal settlement belong to
the current run generation. While that generation is open, the row does not
expose a previous generation's ending: its string and timestamp fields are
omitted and `terminal` is false. `RunFinished` atomically publishes the current
generation's outcome and terminal packet. A previously captured historical
snapshot remains immutable.

`evener/thread/delegates/list` carries `reportPreview` from the durable reported
completion packet of the current settled run. It preserves a useful prefix of
up to 4,096 Unicode code points, including the ellipsis when truncated;
`reportPreviewTruncated` identifies that case. Missing, non-string or empty
reports have no preview. Terminal errors retain their separate reason and error
fields. The browser's expanded delegate activity detail presents a non-empty
preview as a compact message from the delegate's name, with the name resolving
through the standard delegate entity card and its open-conversation control.
Opening the row loads the child's conversation pane directly.

Terminal worktree evidence carries a parent-only `disposal_hint` when the
receiving session owns the delegate and can use `manage_worktree`. A dirty lane's
hint directs the parent to inspect or resume the child before disposal and states
that `force_dirty` discards uncommitted changes. Ordinary disposal refuses a
dirty lane; Evener never removes or discards it automatically.

A delegate that reports and then runs more turns in its finalization drain
settles on its latest report, so `reportPreview` shows the newer one while the
earlier report stays in the delegate's transcript. A drain turn that ends
without a terminal `communicate` leaves the earlier report as the preview.

A delegate's mid-work updates (`communicate(end_turn=false)`) never contribute
to `reportPreview`. Each reaches its owner's transcript as its own
`<delegate-notification kind="update">` row, which the browser renders as a
"Delegate update" card and the phone as "<name> sent an update", with the
delegate's message beneath.
The [attention cause store](../../agent/internal/delivery/attention_causes.go)
carries causal provenance across that hop.

A running delegate's row carries `latestIntent`, the intent line of its newest
in-flight tool call: the child session states the line when it launches the
call, the owner's controller journals it per run generation, and the row
shows it while the run is open. The read and the frame apply the same
200-code-point excerpt treatment as `name`, flattening whitespace and keeping
an ellipsis when truncated. Run settlement clears it; a resumed run starts
with none until its child states one; a restored tree shows the journaled
value until the child's next report. The controller publishes the line on the
delegate update notification at most once every five seconds, so a burst of
tool calls costs at most one frame per window while the standing line is
never dropped.

Clients show the line in place of the status word only while the row is
non-terminal and the line is non-empty; every other row state keeps today's
status text on the web, and the status word stays reachable — the sidebar
row's dot label and title, and the phone's accessibility label keep reading
it. The merge rides the existing bounded
preview gate: a client that has not advertised it keeps the read path alone,
and an absent, over-long or malformed value applies as omitted rather than
dropping the row. Older daemons never send the field, and their rows keep
today's status word everywhere.

A delegate whose run is held open while it waits on its own background shell or
open descendant subagents says so on its row. The run genuinely continues (that
hold is the documented contract, not a stall), but during it `latestIntent` and `latestActivityAt`
both stop moving, so the row used to be indistinguishable from a delegate
still working on a model turn. The row carries `drainHeldByJobs` and
`drainHeldBySubagents`: this delegate's finalization drain is holding its run
open on managed shells still in its own child session's live run registry or on open
descendant subagents below it, matched with the drain's own ownership
predicates. `runningJobCount`, `oldestRunningJobStartedAt`, and
`runningSubagentCount` come from the same join and only phrase that wait. The
hold decides whether the row reads as waiting; the count never does, because a
delegate that starts a background shell or child delegate and keeps working has
the same count and is not held. When a parent's drain holds while descendants
start or settle, the controller publishes updated hold counts to live ancestors
up the tree.

Each edge of the hold (and each change in held counts) publishes an
`evener/delegate/updated` frame sharing one monotonic `holdSequence` across both
hold kinds. That frame is the only carrier: entering or leaving the drain
appends no durable delegate event and moves no durable field, so a row a client
loaded before the shell or descendant started would otherwise never learn the
wait for its whole duration. The client applies the hold facet by
`holdSequence` outside its projection-revision ladder for the same reason, while
every other delegate field keeps that ordering. The frame carries the same
fields the read does, so the two surfaces cannot disagree. A delegate with no
hold omits those fields, and a client must read that omission as "no such fact"
rather than "known idle", since retained reads and older daemons never send
them. When an expanded parent in the Overview Agents tab is held open solely by
visible active child subagents beneath it, the row omits the redundant subagent
wait copy to stay a single-line header (still suppressing any frozen pre-drain
`latestIntent`) and reveals `Waiting on N subagents` when collapsed.

The hold states the wait, not the drain's whole span. The drain also runs turns
to handle a job completion, child update, or its own announcement, and during one the delegate
is working: the hold is suspended for that turn and restored as the drain parks
again, so a read in that window reports the work the delegate is doing instead
of a wait it is not in. The [drain progress](../../agent/internal/supervision/drain_progress.go)
owns quiet-pass and wake bookkeeping, and
[background escalation](../../agent/internal/supervision/background_escalation.go)
owns per-set announcement counts and watch suppression; the session keeps its
wake probes, lock lifetimes and turn effects.

A subagent row's leading mark is the session status dot on every surface. On the
web, `SubagentDot` keeps `StatusDot`'s turning alive ring on every open run
until terminal settlement (attention dot and failure red diamond excepted,
so failure never depends on hue alone), and shows no mark once settled unless
the run failed. On the phone, open runs show the alive circle while fresh and
dim to quiet ink once `latestActivityAt` passes the shared twenty-second
threshold, reusing the phone's existing quiet wake while its why line shows the
drain wait, else `latestIntent`, else the running command, else the subagents it
waits on, and otherwise stays empty while the dot alone speaks (with failed
xmarks and done checkmarks retired beside the band headers that already carry
those states). Shell-job rows keep their own marks and status words everywhere;
the timeline, tray and board keep their own quiet-word contracts.
The delegate, job and turn states those marks read, and which of them are
terminal, are catalogued in [lifecycles](lifecycles.md).

Both the delegate list and transcript roster carry the authoritative
`runGeneration`. The phone joins a report only when owner, delegate identity and
nonzero generation match. A resumed or settling run cannot borrow the previous
run's report, even if their timestamps coincide. Initial live reads, retained
reads and delegate notifications preserve the same counter. Candidate capture
holds generation and immutable packet evidence together; decoding report text
happens outside the controller's mutation lock. Each captured report prefix is
an owned copy bounded independently of the durable packet. A capture batch stops
at 256 KiB of cumulative report-prefix bytes, allowing at most one bounded
prefix overshoot (49,165 bytes). This bound covers report copies, rather than
all candidate metadata or total work under the controller lock. Response-byte
admission keeps excluded and unvisited delegates reachable through the opaque
continuation cursor.

A thread's transcript roster lists the delegates in its session's subtree: a
root's whole tree, or everything below a subagent. Every row still names the
root as its owner. `evener/delegate/updated` reaches the root's thread and the
thread of each live ancestor subagent, so an open subagent conversation keeps its
rows current. A released ancestor gets no live updates; its next thread read
lists the rows afresh. The [status roster](../../agent/status.go) and the
[update routing](../../agent/delegate_tree_controller.go) define this boundary.

A delegate is recorded before its own transcript exists, so a process lost in
between, or a full disk, leaves a delegate with no transcript, or with a file
that has no complete header. The transcript of a delegate that ran can also be
lost later. A saved thread read still lists that delegate, with only the
attention the delegate journal queues, and the conversation stays readable. The
delegate's own diagnostics say that its transcript is missing. A transcript that
has its header but cannot be read fails the read: its attention is unknown, not
absent. The next daemon start closes a delegate that has no transcript or header
as not resumable and keeps the session.

The [live and stored readers](../../agent/session_activity.go) share
one [delegate projection](../../agent/internal/activityquery/delegates.go).
Only the live reader samples current activity time, intent and drain holds
under the controller lock. It releases the lock before decoding reports and
checking which rows fit the response. The
[recorded producer outcomes](../../agent/testdata/subagentwire/outcomes.json)
include real done, failed, stopped and resumed runs; regenerate them with
`make fuzz-goldens` when the producer changes.

## Pagination and recovery

Rows are ordered by creation time and stable identity. Equal logical job or watch
IDs in different source sessions remain distinct throughout pagination. An opaque
cursor fixes the initial membership boundary for a walk; new creations appear after a fresh
root read even when timestamps tie or the clock moves backward. Status fields
reflect the state read for each page, so a job can finish
while its collection is being paged. This is not a transaction across the three
collections.

Cursors bind the resolved session, source epoch, resource and scope. They are
not offsets or paths. A lost derived cache or replaced journal produces a typed
stale-cursor result. Clients restart the affected collection and retain useful
displayed rows until the replacement is ready. Never combine pages from different
epochs or refresh attempts.

Pages default to 50 rows and accept a maximum of 200. Activity responses are
bounded to 256 KiB, including summaries after remote reference qualification.
If an intact ancestry context or a single projected row cannot
fit, the read returns a typed unavailable error instead of truncating identity or
returning a continuation that cannot advance. Remote ref qualification can
increase the encoded size; an oversized page is reread from the same input
cursor with a smaller limit and uses that read's own continuation. Summaries
retain their complete context and return unavailable if it cannot fit.

Cold reads share a budget of 2,000 event or projection work
units and 4 MiB of newly read journal bytes across their sources. A stored batch
is decoded one event at a time. One event and its existing atomic fold count as
one work unit under the journal's record-size limit; cancellation is checked
between events. These are input and work bounds, not a hard CPU or wall-clock
deadline. A failed job-journal scan yields the remaining allowance because no
accepted cursor reports its attempted usage; other sources continue on the next
page. Healthy reads do not incur that extra continuation. See the [cold-read budget tests](../../agent/session_activity_paging_test.go)
and the [job](../../agent/internal/jobstore/read_page.go) and
[delegate](../../agent/internal/delegatestore/read_page.go) journal scanners.

Local caller cancellation closes the request's owned daemon connection. Remote
reads use a shared connection: cancellation stops waiting, while an already
dispatched read may finish its bounded work. It does not disconnect other
subscriptions or claim to cancel remote execution.

## Shared client responsibilities

`buildEntityView` chooses the authoritative generation. Activity headings use
proven context `delegateName` fields, not ancestor titles or task descriptions.
Transcript authorship comes separately from shared `ItemModel.authorship`:
original authors survive inherited context, and missing authors stay neutral
rather than borrowing the current child or parent. Neither path acquires a
parent activity lease. Human questions and sandbox approvals remain
interactive-root-only; model-facing delegate attention is not a human request.
Route changes and late action settlement stay with their captured root ref.

[`SessionActivityStore`](../../appwire-client/typescript/sessionActivityStore.ts)
owns summary and collection demand, request coalescing, cursor recovery,
reconnects and stale-result rejection. Opening a collection observes it; closing
it releases that demand. Paging follows visible demand. Unknown summary counts
alone do not demand collection reads. The first page that makes progress schedules
a refresh of observed unknown counts. Later pages share that deadline. A page that
completes its list always counts as progress: the saved session that answers after
a daemon died has no counts until a list read builds them, and its list can be as
complete as the one already shown. A summary requested before such a page and
answered after it is read once more when it still names the count unknown or
answers from another source epoch, so an open client ends with the counts a new
client reads. A page from another source epoch than the summary's refreshes the
summary even when its counts are known. A page also disproves a refusal that the
session has no source to answer, so a summary refused that way is asked for once
more; one whose request itself is refused is not. A summary with
`refreshPending` uses the same existing paced summary timer until established
sources catch up; closing the last holder or going offline cancels that demand.

The web Overview's Agents, Jobs and Watches lists request their next bounded
page when the page boundary approaches the visible viewport. Closed completed-job
history keeps that boundary. Agents pauses its own boundary while inactive history
is closed if the loaded rows cover the same session and epoch's `activeDelegatePrefix`,
match its active count and connect every active branch to the selected session.
Opening history or losing that evidence restores the boundary. Other readers and
refreshes retain the shared cursor and loaded depth. The boundary presents a
static Skeleton and offers no manual Load more action.

The web Overview keeps Agents on the original tree when the selected
agent has a known root or an inspector origin. Jobs, Watches and Tasks
follow the inspected session. An ancestor peek still reads that ancestor’s
own subtree.

Agents observes the `subtree` scope (sharing the
`SessionActivityStore` with `useSubagentCounts`), renders active descendants
nested beneath their parent (expanded by default, collapsible, with visual
indentation capped at depth 3; an expanded parent held open solely by visible
child subagents omits redundant wait text and shows it when collapsed), and
drills the cascade along the row's loaded parent-to-child chain when a nested
row is activated. Loaded descendants whose parent row arrives on a later page
render at top level until that parent lands and nests them automatically. An
inactive row the reader could already see stays visible when that happens: the
tab opens each inactive branch above a row it has already rendered, so a page
that delivers several ancestors at once does not fold the row away, and an
explicit collapse of that branch still wins. That memory belongs to the mounted
tab, so a remount starts from the default closed state. All
settled runs in the subtree fold into one bottom `total - active` inactive
disclosure from the subtree summary (independently of the rows downloaded so
far), grouping settled runs by parent inside the fold. Jobs uses the
direct-session summary's `total - active` when known. Unknown totals keep an
unnumbered history label. Tasks
continues to use its complete task-list read and sizes its initial Skeleton
from the authoritative task total. These lists share the Overview's outer
padding and one compact row gap.

Scoped activity consumers refresh the resources named by
`evener/thread/activity/changed`, honoring its logical owner and the selected
session/subtree scope. Delegate field changes are instead applied from the
pushed `evener/delegate/updated` row when the owning source advertises the
bounded report preview and is live (`SessionActivityContext.reportPreview` and
`availability`): the store merges the frame into loaded rows by the delegate's
logical owner. The frame carries the same child ref the read row's `childRef`
names, so it patches exactly the loaded row that shares its delegate identity
without a read: no row-set proof can reassign it to another child, because two
rows under one delegate id never share a child ref. A frame from an older
producer with no child ref can name no row, so it patches nothing but its
heartbeat and asks for one read per delegate id per strictly newer revision:
the first frame for an id asks once, a repeat at the same or an older revision
asks for nothing, and a terminal frame after a running one asks again, because
only a read can land a legacy frame's other changes. The heartbeat lands
directly: the producer's activity publications advance `latestActivityAt`
without touching the durable revision, so a legacy frame's advancing activity
is taken by the one row its delegate id names when the loaded set is the whole
collection -- latestActivityAt is the independent maximum every join takes,
and a paged set cannot prove which child under the id a heartbeat belongs to,
so anything short of that is left to the read. An epoch change clears the
ladder. A
frame whose identity no loaded row matches
asks for one read per identity per source epoch, and its latest frame waits for
the read that admits its row. It reads
none of that while a fresh walk is in flight: that walk settles the frames
it carries at its displayed boundary, so they do not restart it. A walk also
freezes the membership it will serve before it starts, so a frame for a
delegate created after that freeze names a row no page of the walk can carry:
its identity's read is marked asked -- the same one-read-per-identity bound
any other ask spends -- coalesced across identities, and issued once the walk
ends; later frames for that identity during any walk defer nothing further.
A frame the
buffer evicts before that is recovered by one read when the walk ends. It also
reads on observe/paging/resync/reconnect, and when an epoch change retires its
push state; a resync and a reconnect both turn the merge off until a refreshed
live context confirms the source again, so a frame racing their re-reads is
recovered by the invalidation read rather than merged and then cleared. A frame
that arrives while a sibling announces the replacement merges
under the announced epoch, and only a row a response served seeds the new epoch's
ordering. A response that first reveals a replacement nobody announced queues one
fresh read, because the clear retires the frames it had merged and that response
alone cannot recount them. An epoch the ordering has left is retired, and so is
an announcement another one replaces, so a
response that still names either is late rather than news: it does not re-retire
the ordering or force a read, and a delegates read settling while such an
announcement stands clears it. A buffered frame places on the row its
identity names as soon as a page admits that identity, settled or not: the
applied record protects the merge against every later page of the same read,
so waiting for a settled read would strand a frame whose admitting page
leaves the collection open with nothing but a user's paging to finish it.
It keeps waiting while no loaded row carries its identity. A frame that
matches a retained row before the first delegates
response establishes the ordering's epoch is buffered until that response
settles: recorded under no epoch, its merge would be first sight to the
ordering the response establishes, and the response's older snapshot would
overwrite it, so the settlement reconciles the buffered frame with the row the
response served instead. A source that
does not advertise the capability, a retained context
whose released runtime receives invalidations but no frames, or an invalidation
that refreshes no other observed resource (the store observes none, the
notification omits it, its only other demand is an explicit read nobody retries,
or its read has permanently failed) keeps the
invalidation read. A read that was carrying that capability can also fail for
good, and the delegates it stood in for are read then.
Delegate membership is append-only within a source epoch;
jobs and watches are unchanged. Legacy job lifecycle and tree-update
notifications remain available to other consumers but do not trigger these
reads. The domain APIs and scoped invalidations form one contract; resync and
reconnect still refresh observed demand.

A collection refresh preserves every displayed page while a fresh cursor walk
rereads through the last displayed row's stable identity. Only a clean walk
through that boundary, or authoritative completion, replaces membership and
removes absent rows. Explicit paging during recovery extends the displayed
boundary; provisional refresh rows do not. Source issues remain pending across
clean continuation pages until a fresh root walk reconciles them.

When a binding replaces its client object, it passes the snapshot a fresh store
should retain: `retainedSnapshot()` returns the loaded state with any row whose
hold sample a page served before the latest boot transition stripped. The row
keeps its durable fields and reports no wait, because the transition left the
sample unattributable to either daemon, until a page of the adopted source
settles it; a state with no such row is returned as it stands. Pass that
snapshot through the store's `retained` constructor option. Only matching
requested refs and scopes retain evidence. Rows, context, issues and summary
survive in memory while the new owner recovers; read flags reset to pending,
and runtime metadata, cursors and in-flight requests never transfer.
The rows also wear the boot generation the outgoing store adopted, which relay
recovery can learn without a follow read naming it: tell the fresh store
`store.bootGeneration` with `adoptBootGeneration` before its first page. Omitting
it walks the rows back to the older generation the binding last read, and the
replacement's own naming would then retire the very waits the replacement
published. The existing fresh walk restores the displayed boundary with new
cursors, and a page that never re-publishes an omitted hold leaves it omitted.
Resolved-session replacement still retires the former evidence together.

Refresh continuations yield for 100 ms between pages and stop when their view
releases demand or the connection goes offline. A refresh walks through the last
displayed row, keeping new arrivals and any rows served alongside that boundary.
For jobs, once a page overlaps the displayed list, the client asks for at most
the remaining displayed count on the next page. Starting one job therefore
doesn't pull an entire page of older jobs into every subsequent refresh. Live
samples reuse the page's cursor and limit. Explicit paging uses the normal page
size. If a page no longer overlaps the list, the walk resumes normal pages:
only reaching the end can establish that the old boundary disappeared.

Transient failures retain useful collection rows and context and retry after 1, 2, 4, 8, 16 and then 30
seconds, continuing at that cap while observed. Reconnect and explicit refresh
can wake recovery. Proven missing resources, invalid requests and unsupported
methods do not spin. Incomplete ancestry progresses at a paced interval instead
of using failure backoff. A failed summary revokes its old count authority so
stale known totals are not presented as current. Disposal cancels timers and
ignores late results.

Temporary source-access failures and an unfinished journal append carry
`actionUnavailable` with `retryDisposition: "automatic"`. They use that same
retry owner; generic unavailable results do not automatically acquire this
meaning. A failed read preserves the last accepted journal cursor and fingerprint,
so recovery can continue without accepting changed source data as cached history.
Confirmed absence, source replacement and corrupt terminated records retain
their distinct missing, stale or unavailable results. The
[source-incarnation checks](../../agent/internal/activityquery/source.go) and
[public recovery tests](../../agent/session_activity_paging_test.go) pin this boundary.

A workspace alias can resolve to a replacement session. Resync fences pending
responses, and a changed resolved session ID retires the former session's summary,
rows and cursors together before publishing replacement evidence. A changed opaque
epoch for the same session does not erase useful rows. The requested alias remains
the routing and subscription key throughout recovery.

The [thread subscription lease](../../appwire-client/typescript/threadSubscription.ts)
shares membership by actual client object and requested ref. A first transcript
read can acquire membership while obtaining its rich response. Membership
acquisition and final release are ordered. A reader that waits on another's
first read shares its failure, unless the source refused only the outline view or
held snapshot that read asked for: that says nothing about the session, so the
waiting reader subscribes for itself or joins the owner's next read. A failure
that arrives after a newer read subscribed is ignored. A refused subscription
says nothing about the summary or lists it kept from being read: when any owner's
read later subscribes, the activity store asks once more for each one it
observes, and for a closed list when it next opens. A list or summary that the
hub itself refused is not asked for again by a subscription. A list served after
the hub refused the summary asks for the summary once more. Refused again, the
summary causes no list read, so it rests until a list is served for another
reason. On a same-thread resync, session and subtree activity owners share one
pending metadata refresh. Each scope publishes
and retries while held, even if the other scope leaves. A new resync or reconnect
retires the pending refresh. Ordinary reads, including transcript reads, remain
independent. Only the last holder unsubscribes. Transcript and activity
owners must both use this seam, because a raw unsubscribe or replacing read can
otherwise remove another view's subscription.

A successful subscribed saved-history read keeps that connection’s future event
membership even when no daemon is live. The hub buffers events before reading
the bounded saved response and releases them after it enters the connection’s
send queue. A separate connection can resume the session without making existing
transcript and activity consumers reload. Failed hydration, unsubscribe and
connection closure withdraw pending membership. Reading saved history alone does
not launch a daemon.

The [presentation adapter](../../appwire-client/typescript/sessionActivityPresentation.ts)
builds rendering models without network calls, retry timers or lifecycle
authority. Loaded descendants whose parents have not arrived remain visible
with incomplete relationship evidence. Rendering keys qualify resource IDs with
their authoritative refs. Actions keep the raw logical ID: job output uses the
returned job owner ref, delegate stopping addresses its controller root, and a
child conversation opens the returned child ref. A rendering key never becomes an
action argument. The [delegate stop handler](../../server/appwire_turn_handlers.go)
checks that root mutation boundary. Optional usage fields stay absent when unknown.
Job output panes keep the logical job ID as their title when descriptive
metadata is unavailable, while independently readable output remains usable.

### Job output pages

`evener/jobs/output` reads through the returned job owner ref and raw job ID.
Omitting `beforeBytes` selects the latest page. A supplied value selects a
backward page ending at that lifetime byte offset; explicit zero stays zero.
Omitted or nonpositive `maxBytes` selects 4 KiB. Positive limits
cap at 64 KiB.
For storage floor `F`, total `T` and limit `M`, latest selects
`[max(F, T-M), T)` and backward end `B` selects `[max(F, B-M), B)`.
Reject negative ends and ends beyond `T` as invalid. Report pruning
for `0 ≤ B < F`. The server clips a calculated start to the floor.

With bytes `[100, 200)` retained and a 64-byte limit, the latest
page covers `[136, 200)`. An end of 120 gives `[100, 120)`. An
end of 100 gives an empty page. An end of 99 reports pruning.
Explicit zero succeeds only while the floor is zero.

A [page](../../appwire/types_jobs.go) can include `job`, the
`evener/jobs/get` projection of the record resolved for this read.
Use this optional metadata to pair output with status even when
the job is outside the loaded activity pages. Keep readable output
if the metadata is missing.

Each `evener/jobs/output` page contains `offsetBytes`, `bytesReturned`, `totalBytes`,
`retainedStartBytes`, `encoding` and `data`. These describe one coherent raw
snapshot. The storage floor is independent of the displayed page start.
Invalid UTF-8 spans and split scalars travel losslessly as standard base64;
valid UTF-8 pages use `utf8`. The shared `parseJobOutputPage` validates bounds
and counts and supplies raw bytes; `decodeJobOutputText` handles display.
Contiguous pages must be joined as bytes before decoding their shared boundary.

The [TypeScript parser](../../appwire-client/typescript/jobOutput.ts)
returns the six required fields and decoded `bytes`. Read optional
`job` separately from the wire page. Invalid data yields `null`.
A [pruning error](../../appwire/errors.go) carries `CodeUnavailable`,
`evenerErrorInfo: "jobOutputPruned"`, `retainedStartBytes`, and
`totalBytes`. Use `jobOutputPrunedBounds(error)` to recover those
bounds. A missing file or
changed output generation remains an ordinary read failure. The owning live or
remote source stays authoritative; only the existing dead-local condition
permits the hub's saved-output fallback.

For metadata and output, the live [job manager](../../agent/jobs.go) takes a
snapshot of a running job directly. Otherwise the [job store](../../agent/internal/jobstore/store.go)
checks the same journal generation and file state as a full listing, rebuilds
the folded records if needed, and copies only the requested job for the caller.

The dead-local fallbacks (`LoadSessionJobGet` and
`LoadSessionJobOutputPage`) read durable history owner-authoritatively, by the
same rule the live descendant walk applies: the record from the job's own
owner's journal wins, and a forwarded copy — the owner's events as an ancestor
stored them — is fallback evidence, returned only when no authoritative record
is available. Authority comes from the owner the job ID encodes
(`identifier.JobOwnerSessionID`), never from a row's `OwnerSessionID` claim: a
forwarded copy carries the owner's own claim and is indistinguishable from the
original by its fields, so only the journal the bytes were read from separates
them. A row whose claim contradicts the identifier is not authoritative at all.
When the resolved owner is fenced, that fence is checked before any owner
journal is consulted: the saved metadata read answers from the scoped copy's
retained metadata, and output owned by the fenced owner is not served at all —
the read answers not-found, because the fenced owner's state is not this read's
to state. An unfenced owner's journal is consulted under the ranking rule below.

Authority alone does not decide a read, because a record can be the owner's and
still not establish the job's state. One rule covers both: **a record that is
not fully established must not outrank one that is.** A terminal observation is
complete on its own. A nonterminal row is established only when its own status
is — a journal that ends in a torn append, stops at a corrupt line, or folds a
row from a notification alone leaves the finish unaccounted for, so it may not
displace a settled terminal record from another journal. Launch fields the
owner left empty (command, type, start time, description, working directory,
background, explicit output path) fill from the same job's scoped record, and a
scoped start whose owner claim the identifier contradicts supplies none of them.

The returned end equals `totalBytes` at the current EOF; an empty floor page
is EOF only when the floor also equals the total. EOF describes that snapshot,
so a running job can append after an empty read.

### Job lists and log pages

The log uses byte offsets. The two inventories have separate cursors.

- `evener/thread/jobs/list` lists background jobs in the chosen
  scope. Its [thread index](../../agent/internal/activityquery/pages.go) reads bounded
  journal pages with `jobstore.ReadPage`. Pass `page.nextCursor` back as `cursor` with the same
  selection when present, even if the page has no jobs.
- `evener/jobs/list` can include foreground records for diagnostics.
  It reads one bounded tree page. Look for `branch.continuation`
  on `data.root` and on nested sessions. Send each token back as
  `continuation` with the original root ref. If the revision changes
  or the server rejects a stale token, start again at the root.
  The [historical job cache](../../agent/internal/jobstore/historical_fold.go) folds new
  records onto the last snapshot when the journal grows. The job manager's
  [live reader](../../agent/internal/jobstore/live.go) stops at the last committed
  byte. It rebuilds the snapshot if the journal generation changes and cancels
  a shared read only when its last waiter leaves.

### Browser output reading

Collapsed [background shell rows](../../cmd/evener-hub/frontend/src/panes/session/transcript/tools/shellTool.tsx)
read status from `evener/thread/jobs/list` for the viewed session. The transcript
and Jobs panel share the list. A mounted receipt for that session can request
the next page until the row appears. Start and finish events invalidate the
list. Output alone can change quiet time. Every 30 seconds the visible
transcript samples each page holding a mounted running job once. The store
reuses the page's input cursor and updates only those jobs, preserving older
rows and the next page cursor. A membership read supersedes a pending sample.
A stale cursor or a job that moved off its page calls for a fresh list walk.

[Tool evidence](../../appwire-client/typescript/toolEvidence.ts)
finds the job ID in the background receipt. Expanding the row
shows the formatted command, output preview, and **Open job log**.
This gives the reader recent output in place of the agent's launch
instructions. [The preview](../../cmd/evener-hub/frontend/src/panes/session/transcript/jobTail.ts)
requests the last 512 bytes through `evener/jobs/output` and takes
up to three parsed lines. The first line can be partial. The read
also supplies status when available. The row refreshes while live,
including a final read if the activity list learns of settlement
first.

A [hover card](../../cmd/evener-hub/frontend/src/panes/session/transcript/EntityRef.tsx)
requests the same preview on mount, even for a finished job. It
uses the activity row until metadata arrives. The card can include
an excerpt of eight formatted command lines. Open the log from the
trigger. Neither preview uses the log pane's retained reader. Both
retry transient errors with backoff. A missing job or session or an
invalid request can end retries.

The [pane-owned reader](../../cmd/evener-hub/frontend/src/panes/transcript/jobLogReader.ts)
retains two contiguous source-byte windows: up to 512 KiB of older reading and
512 KiB of live output, with at most 1 MiB in their union. This is a retained
source-byte budget, not a browser-heap limit. The existing `VirtualList` renders
byte-keyed rows and follows the bottom. Away from the bottom, the pane anchors a
visible complete glyph by its source-byte offset and pixel position within the
pane body. When pages arrive or window trimming repairs a row, restoration uses
the existing virtualizer's row measurement and scroll-offset APIs.

The [log pane](../../cmd/evener-hub/frontend/src/panes/transcript/JobLog.tsx)
keeps a single-line tab. The body wraps the intent or task above
the log and shows status, **Refresh**, **Copy job ID**, and **Jump
to latest**. The command, when available, scrolls away as the first
row of the log. Jump to latest resumes following the tail.

[Scrolling](../../cmd/evener-hub/frontend/src/panes/transcript/jobLogWindow.ts)
uses the same backward read in both directions. When scrolling
back into a gap, set `beforeBytes` to the gap's end, where the
next loaded range starts. Stop at the retention floor. To fill
a gap going forward, start at the first missing byte
or the current floor, whichever is later. Request up to 64 KiB
within the gap, skipping empty requests. For example, to read
`[120, 184)`, send `beforeBytes: 184` and `maxBytes: 64`.
A later append leaves this end unchanged.

Evicted retained text can
be fetched again. An unloaded interval remains a paging boundary until its
bytes have been read, including pages containing only terminal controls.
Output no longer retained has a separate notice; useful cached text below the
new floor remains readable. UTF-8 and ANSI state join only across contiguous
bytes, with bounded decoder carry across known eviction. A gap starts an
independent decoding range. Long lines render as bounded source-byte fragments.
A page, a trim or a window join decodes only the bytes whose rows it changes;
settled rows carry over, so per-page cost tracks the page rather than the window.

Each open pane permits one output read at a time. A visible running pane reads
the latest output every second while serving visible history demand between
live reads. Hidden or disconnected panes pause reads and retain their windows,
anchor and pending demand. Returning to a readable pane resumes them. Read
failures retry with paced backoff while successful cached output stays visible.
Closing the pane or replacing its owner/job retires the reader and rejects late
replies. This reader shares the existing pane lifetime and connection readiness;
it creates no activity subscription.

Descriptive job metadata is best effort and cannot block independently readable
output. Observing terminal metadata requires a fresh latest read after that
observation, even when an earlier read already saw EOF. Disconnecting during
that drain preserves it for recovery. Finished jobs remain history-pageable.
Refresh requests current output without discarding older reading or its anchor.

Protocol `evener-appwire-v7` requires the same contract in the hub, daemon and
clients. Older running daemons keep their work and require an explicit restart
for current live reads. There is no tail-parser compatibility path.

Test [explicit zero on the wire](../../appwire/job_output_page_test.go),
[store boundaries](../../agent/internal/jobstore/output_faults_test.go),
[saved reads](../../agent/jobs_panel_test.go), and
[hub routing](../../cmd/evener-hub/app_jobs_page_test.go).
Use literal producer bytes, including a split character. For
[reader recovery](../../cmd/evener-hub/frontend/src/panes/transcript/jobLogReader.test.ts),
delay a request across disconnect or settlement. Check the displayed
row and scroll position in [pane tests](../../cmd/evener-hub/frontend/src/panes/transcript/JobLog.test.tsx)
after a prepend, trim, and refresh.

### iPhone output reading

The iPhone uses its own [byte reader](../../ios/Packages/EvenerKit/Sources/EvenerCore/Activity/JobOutput.swift).
It requests the default 4 KiB tail and up to 64 KiB per backward
page. It keeps live and older windows of up to 512 KiB each.
It follows a visible running job every two seconds, even while
metadata is missing. A change in recorded state or output can
also trigger a read.

If a tail request fails, the reader keeps the last good window
visible. An invalid tail page clears both windows and marks the
read as failed. An invalid earlier page leaves both windows intact.

Once the reader receives a matching Jobs row that marks the job
as finished, it stops polling after a successful tail read and
retries failures with backoff. Until then, a visible reader keeps
polling every two seconds.

The [job log](../../ios/Packages/EvenerUI/Sources/EvenerUI/Evidence/JobLogView.swift)
loads earlier output as its upper boundary comes into view. Once the
reader reaches the retained limit, “Earlier output is no longer kept”
means the hub discarded the start of the log. Between two loaded
sections, “not loaded” counts all the missing bytes. The hub may
already have discarded some of them.

Scrolling back pauses automatic following. Tail reads continue. If more than 4 KiB
arrives between reads, the new page can replace the live window,
including lines on screen. A separate older window survives if its
bytes still agree with the log. Jump to the end resumes following.
Copy output takes the loaded text without its colors. A copy can
omit bytes between windows.

See the [store tests](../../appwire-client/typescript/sessionActivityStore.test.ts),
[lease tests](../../appwire-client/typescript/threadSubscription.test.ts) and
[presentation tests](../../appwire-client/typescript/sessionActivityPresentation.test.ts)
for these shared ownership contracts.

### Shell completion cards

The browser's [Chat preset](../../appwire-client/typescript/transcriptDisplayConfig.ts)
hides daemon steering, including shell completion notices. Intent and
more detailed presets include the notice where the agent received it.
Consecutive quiet turns can place it inside a collapsed
[quiet yields group](../../cmd/evener-hub/frontend/src/panes/session/transcript/TurnBlock.tsx).
Expand the count before inspecting an individual notice. The
[steering renderer](../../cmd/evener-hub/frontend/src/panes/session/transcript/messages/SteeringItem.tsx)
keeps user and parent messages separate. Quoting a notification there
cannot create a card. For eligible steering, keep complete blocks,
intervening text, and unrecognized fragments in order. Key disclosures
by view, item and fragment position. Two identical notices can be
separate deliveries.

[The parser](../../appwire-client/typescript/steeringNotifications.ts)
chooses the first nonblank status from the outer `status`, `event`,
or a historical delegate's result. Shell output stays literal even
when it resembles a result envelope. Parse `exit_code` as decimal
digits with an optional minus sign within the JavaScript safe
integer range. Preserve invalid values only in the raw frame.

| Ordinary shell notice | Interpretation |
| --- | --- |
| `cancelled` | Neutral, even with exit `-1`. An intentional stop can yield a negative process result. |
| `stopped` | Warning, even with reason `stopped_by_parent`. A reason alone cannot prove cancellation. |
| `command_exited_nonzero`, `command_killed`, `error`, `exhausted`, or a status containing `fail` | Error, even without a usable exit code. |
| `completed` or `done` | Success unless a nonzero exit contradicts it. |
| Missing or unknown status | Neutral unless a nonzero exit establishes failure. |

The [frame formatter](../../agent/internal/delivery/terminal.go) sends intent separately
from description. The ordinary secondary label prefers intent,
then description, then a specific job type. On error, the parser
can fall back to description only when the frame includes the intent
attribute. In older records a description could be the command.
Expand the [card](../../cmd/evener-hub/frontend/src/panes/session/transcript/messages/NotificationCard.tsx)
for available identifiers, status, reason, signed exit code, output
size, and an excerpt. **Raw notification** preserves the frame even
when its excerpt cannot be parsed. Keep raw text out of HTML and
make details accessible by keyboard.

A normal watch firing or delivery stays neutral even when it carries
a failed job's status. A delivery failure earns a warning. A watch
can expose both its own ID and the watched job ID. The built-in
`long_running_jobs` reminder needs neither. Historical observer
callbacks can show a message, result, or plain excerpt. A successful
callback still gets a warning. Current delegate reports have their
own card and transcript action. They omit the raw frame.

When changing this path, run [notification card tests](../../cmd/evener-hub/frontend/src/panes/session/transcript/messages/NotificationCard.test.tsx)
and [steering replay tests](../../cmd/evener-hub/frontend/src/panes/session/transcript/messages/SteeringItem.wire.test.tsx).
Include cancellation with exit `-1`, a stopped job with the same
exit, and a shell printing JSON.

## Swift iPhone session details

In the Swift iPhone client, every transcript has a Session details menu,
including a read-only delegate opened from a transcript card or the Agents list.
When known, the project name heads the menu, above the Session info shortcut.
The compact title keeps its state or parent line.
Choose a section to open it for the session being read, or choose Session details
for the directory, which includes Files. Tasks puts current steps first,
followed by remaining steps and a collapsed finished group. Each group keeps
the agent's plan order. A task link opens the exact task; returning to its list
reveals the linked row. Agents covers the selected session's delegate subtree.
Failed branches appear first, followed by active branches; both keep the
ancestors of loaded descendants visible. Routine finished agents sit behind
a count of the loaded rows in that group. More agents stays above that history
and reports loaded and hub totals when the hub knows the total. Jobs and
Watches show activity owned by that session. Files browses the workspace of
the session being read, including a delegate's workspace. Session info is
the first direct shortcut and section-switcher choice. It shows and, where
eligible, edits that session's name, goal, model, reasoning effort and Board pin.
The activity lists have a category switcher. Opening a job or delegate
from a list keeps that list in the sheet's navigation stack. Closing the sheet
reveals the underlying transcript at its reading position with its unsent draft.

The conversation carries the Needs you triage as one floating control over the
content, on the line of the waiting or refused pill above the composer:
tapping opens the next session that needs attention in the Board's order,
holding lists every session that does, and the control is gone when nothing
does or while the open conversation's own question or approval waits on the
person. From
a conversation pushed over another, the queue keeps the one beneath, and the
tap returns to it when it is the next that needs attention. The first row of
the dock stops short of it, and it stays in reach with the keyboard up.
On both Duo displays, the control sits in the vertical rail with the other
toolbar actions. It stays level with Send as the keyboard opens or closes
and as the draft grows.

The question, options, answer field and Next or Send button scroll together
as one transcript card. Next brings the new prompt into view. A question on
the Board hides the message composer while the conversation opens. After the
first read, the thread alone determines whether a question is pending, even
while its body loads. Clearing the last question restores the draft without
waiting for the Board to refresh. While a question or approval hides the draft,
Quote and queued-message Edit wait. Selecting text and removing a queued
message remain available.

The Board keeps recent conversations and New session; the system chevron
and edge swipe return there. A Board row's
Session info shortcut inspects that row without selecting its conversation.
The Session actions menu offers Archive only from an eligible stopped top-level
session's own selected conversation, including a fork continuation. Delegate
identity comes from the thread type or the matching
activity record. Settings holds the iPhone's transcript verbosity and the hub
defaults.

On iPhone, the Board keeps its rows during reconnect and restores the last
saved Live and Needs you lists at launch. Under **All**, **Recent** fills
gaps from saved titles until the new Board arrives. A title alone carries no
activity or project membership. Opening it uses the same session route and
draft as any other Board row. The time below the hub name records when the
saved Board changed. Restoring it or starting a connection leaves that time
alone. If the hub connects but the Board cannot refresh, a note above the
rows explains the failure. You can still open conversations while it retries.

The Swift client keeps its saved conversations current without views. A live
Board session it follows in the background holds a share of the thread
subscription lease keyed by the session's requested ref, the same membership
its conversation, a Needs-you card or a sheet joins; opening the session adds a
holder and closing it removes one, so neither starts nor drops a second
subscription. The background holder keeps only the thread model: no transcript
projection, activity store or composer runs until a view holds the session.
The holds are capped; Needs-you sessions and those whose own turn is active
take them ahead of waiting sessions, whose threads stay quiet until something
wakes them, and within each
group a held session keeps its hold and free places go to the most recently
active. It lets go when the session leaves Needs-you, Working and Waiting, after
saving the final state, and every holder's subscription ends with the connection
as before. An
Idle session is read once through a share of the same lease, given up as soon
as the read lands, so the subscription a hub registers for a read of a session
with a live relay ends unless a view holds it. Saved snapshots and Board
marks belong to the session's ref and instance; an answer from another instance
replaces the saved copy instead of merging into it.

## Native activity histories

The iPhone [sections menu](../../ios/Packages/EvenerUI/Sources/EvenerUI/Overview/OverviewSheet.swift)
opens two lists. Each observes its own collection. Search walks pages.
Outside search, use **More jobs** or **More agents** for the next page.

- [Jobs](../../ios/Packages/EvenerUI/Sources/EvenerUI/Overview/OverviewJobs.swift)
  shows the selected session's background jobs in one list. Failures
  come first, then running jobs, then other finished jobs. Each group
  puts newer state transitions first. A terminal `outcome` of `failure`
  gets a failed mark and a nonzero exit code when available. Other
  terminal rows say **Finished**. Open the log with `ownerRef` and
  the raw job ID.
- [Agents](../../ios/Packages/EvenerUI/Sources/EvenerUI/Overview/OverviewAgents.swift)
  reads the subtree. [DelegateTriage](../../ios/Packages/EvenerKit/Sources/EvenerCore/Activity/ActivityRows.swift)
  gives failed branches priority over active branches and keeps their
  ancestors visible. The disclosure counts the other finished agents
  loaded so far. Search includes them even when the disclosure is shut.

[SessionActivityStore](../../ios/Packages/EvenerKit/Sources/EvenerCore/Activity/SessionActivityStore.swift)
owns paging, retries and replay from the root after a stale cursor.

Physical-device scroll geometry, safe areas, keyboard and VoiceOver behavior
require separate qualification.

## Automatic agent cascade

On desktop, activating a delegate row in Agents opens or reuses the agent
cascade in the secondary pane group. The originating session keeps its ordinary
panel, tab, group and lifetime. A main center source remains
mounted with its composer and reader. A secondary source follows the group's
normal inactive-tab mounting rules while retaining its work.

[Entry](../../cmd/evener-hub/frontend/src/panes/zoom/actions.ts)
starts with the focused pane or the pane that opened the peek.
A matching session pane gets its own inspector. Two panes for
the same session can have independent inspectors. With no match,
Evener can open an inspector without a return target. [Transcript links and buttons](../../cmd/evener-hub/frontend/src/panes/session/transcript/openTranscript.tsx)
open live sessions or job logs. [Jobs rows](../../cmd/evener-hub/frontend/src/shell/activitybar/JobsTab.tsx)
open a log directly through the workspace.

A row can supply a whole chain of delegates. Follow each step's
owner, child ref, and delegate ID. Drilling again from the source
reuses its inspector. A drill within the inspector can start at the
deepest matching owner and replace the rest of the branch.

[Path resolution](../../cmd/evener-hub/frontend/src/panes/zoom/intent.ts)
uses the selected session's activity context. With unknown ancestry,
show only the validated chain ending at the selected ref, or just
that ref. Once ancestry is known, use the returned ancestors in order.
Matching delegate IDs let the reader retain the requested owner
aliases. A fork in the navigation list establishes no such edge.

Cascade and sidebar breadcrumbs use the same reconciled requested path. When
authoritative delegation proves a saved source alias occupies an ancestor
position, both surfaces pop to that alias without replacing the source binding.
Unknown ancestry stays explicit; cached edges do not establish new ancestors.
A separated inspector has no header row, title, Return button or separate path
nav in ordinary multi-pane desktop layouts: its tab label and close button carry
the selected conversation and dismissal (with horizontal tab titles truncating
inside narrow groups so the close button stays reachable), and the compact
spines are the clickable breadcrumb. When the desktop host hides the tab strip
(a `/thread/{ref}` single-pane route, an inspector seated in the tabless main
slot, or a saved legacy in-place cascade), the pane retains an in-pane Return
action so dismissal and source restoration stay reachable.

The origin conversation never renders in the cascade: while a live origin
association exists, its scope is removed from the pane entirely — no readable
column and no spine — and no surface in the pane can pop to it. The origin's
identity is still observed: when the origin's ref resolves to a replacement
session, the cascade retires its stale descendant edges and readers rather
than showing children the replacement did not produce. The pop that follows
lands the selection on the origin itself, which never renders: closing the
inspector tab on desktop or tapping Back on the phone returns to the source
conversation, and the phone — which renders the selected leaf alone — never
substitutes an ancestor column under the selected conversation's name. A first drill from the root to a direct
child shows only that child's conversation. The lone column fills
the pane. On deeper drills only the selected session is readable.
Other levels appear as compact strips. Closing the origin pane restores
the origin to the rendered path. Each scope keeps its transcript position
while folded and pauses older-history demand. Pop, reopen and Jump to live use the
existing transcript and history owners. The ordinary source keeps its own pending demand while
inspection is open. A retained source in an existing in-place cascade keeps
that demand even while collapsed. Another same-ref reader cannot adopt or cancel
it. Ordinary navigation can adopt a genuinely disposed predecessor's pending
demand. The inspector's footer and shared sidebar stay scoped to the selected
conversation. Opening Overview
from an embedded column's own chrome holds that column's scope explicitly —
the sidebar describes that conversation, its checkmarks mark it, and its
breadcrumbs show its own ancestry — until the workspace scope moves, Overview
closes, or another open request names a different scope, and the cascade keeps
focus even when an ordinary pane for that conversation exists. A focus-based
open request (an activity chip, an ordinary pane's Overview) releases the held
scope and leaves the sidebar, its preference saves and its checkmarks with the
focused conversation. Each ordinary pane's status surface remains bound to its own
conversation.

On desktop, a strip selects its conversation and shows runtime. The footer
shows the current level or an **Agent path** selector in a detached or narrow
inspector with multiple levels. The bottom status bar owns activity for the
selected conversation. The transcript scrolls between its header and composer.
The pane body stays fixed. On the phone, the selected column has Agents, Jobs,
Watches and Tasks peeks below its footer, including empty Tasks. About and
Links have no cascade chips.

Each [spine](../../cmd/evener-hub/frontend/src/panes/zoom/CascadeSpine.tsx)
maps its runtime and pending question, answer, and approval facts
through [`cadenceStateFor`](../../cmd/evener-hub/frontend/src/shell/sessionStatus.ts).
It uses the session list's indicator shapes. The exact runtime
label, including an unknown state, stays available on hover and
to screen readers. An `awaiting` runtime with a pending question can carry an
attention dot even without a navigation row. The glyph itself is decorative.
Reading the status should give one state name.

Columns and spines share summary and subscription leases by client
and requested ref. A peek mounts the chosen tab for that ancestor.
Agents reads its subtree. Jobs and Watches use the session. Tasks
uses the scoped thread and task list. Closing a peek releases its
own demand. An open conversation or sidebar may still need the
same data. Reconnect recovers the observed page extent. An empty
incomplete page still needs its continuation.

A proven missing or deleted readable scope shows its explanation inside that
column. Healthy parents, tab close (or mobile Back, and legacy in-place Return
on desktop), and opening an independent conversation remain usable. The thread
store's deletion fence outranks retained transcript content; other activity
failures preserve useful history. Transient reads keep the existing hydration
and activity recovery owners, so a recovered child becomes readable in place.

Closing the secondary inspector tab on desktop — or tapping Back in the phone
top bar — closes only the inspector and focuses its exact surviving original
pane when it remains available. A parked pane receives no focus.
For a session source the return action also requests keyboard focus
in the original editor. Closing or replacing the source retires that association; closing the
inspector then leaves no recreated source and does not adopt a reused pane ID.
Existing saved cascades without separated-inspection intent retain their
recorded source return through mobile Back or `returnFromAgentCascade`.

Inspection preserves source draft, selected skills and commands, text-owned
UTF-16 mention locations, staged attachments, pending encodes, queued inputs and
mutation identity. Opening and closing inspection preserve the visible source
row across viewport width and height changes, including later composer-height
settlement. Ordinary session and cascade browser readers retain the visible entry. A width change keeps approximate progress through its
usable reading depth, and an entry whose tail is showing keeps that tail in
place; a height-only change keeps the reading line where it was. The existing
transcript registration owns that intent;
VirtualList owns measurement and committed geometry. Restoration waits for useful
committed content and scroll read-back. Newer viewport scrolling or an explicit
positioning command supersedes older work through the pane-lifetime read view.
Native Space and Shift-Space paging count as scrolling when the input can move
that viewport. Button or disclosure activation, editable text, IME composition,
prevented defaults and input consumed by a nested scroller preserve pending reflow.
Reflow does not move editor or neighboring-pane focus. An explicit display change
retains current entry focus even while earlier geometry is pending, then restores
it to the entry or its visible proxy. Passive scroll events can enable bottom-follow
only when VirtualList's measured rows, sizer and viewport agree. A temporary
reflow clamp leaves an away reader's intent intact. A reader already following
the end retains that intent through passive measurement corrections in the same
viewport. Newly measurable viewports still require true-end admission. Existing
true-end growth and viewport-shrink corrections remain active. End following, older-page
prepend and history recovery keep their existing owners. Opening the inspector never submits or replays input.
A [column](../../cmd/evener-hub/frontend/src/panes/zoom/CascadeColumn.tsx)
embeds the live conversation with its usual session controls.
The [composer](../../cmd/evener-hub/frontend/src/panes/session/composer/retainedComposer.ts)
belongs to the pane lifetime and the requested ref. It can survive
a collapse to a spine. Mounting a column leaves its editor unfocused.
On desktop only the last rendered column registers for pane
keyboard scrolling. The selected ref can name a hidden origin.
A resume can replace a conversation in place without changing the URL.

Mounted same-ref composers keep their own text and selection. Image paste and
removal apply to the editor receiving the gesture and can persist that edit.
Submission and failed-decode cleanup update their original mounted editor without
overwriting another pane's newer persisted draft. Detached continuations remain
fenced by ownership of that shared draft.

Closing the source pane or resetting the workspace retires that source lifetime.
A fresh pane with the same ID and ref owns a new lifetime. Late recovery-write
or acceptance completion cannot change its draft, skill/command selections, mention locations, attachments
or active recovery identity. Already durable input still belongs to the existing
mutation dispatcher; retiring its editor does not cancel accepted work.

Saved workspace intent contains the selected ref, validated ordered edges and
the conversation source descriptor. New inspectors also carry a validated origin
locator with the source pane ID and ref. The
[origin owner](../../cmd/evener-hub/frontend/src/panes/zoom/inspectionOrigin.ts)
binds that locator to an exact surviving pane lifetime only during successful
workspace restore, before publishing restored panels. Missing or invalid origins
remain unbound; retiring a source removes its locator from subsequent saves.
Closing an inspector never resolves an association by pane ID alone.

Saved inspector focus survives boot and late ancestry or location recovery when
the browser route's ordinary conversation is already satisfied. A fresh pathname
still selects its requested ordinary conversation. Draft text, skill/command
selections and mention locations use their existing stores through the pane-owned
composer source.
On desktop startup, AppShell recognizes a saved legacy cascade's source as the initial
route role before route placement completes. A matching source keeps the saved
edges, pane identities and neighboring panes when the restored workspace meets
the route's existing focus and placement rules. Location and DockHost restoration
may finish in either order. A different route takes precedence; later pathname
changes retain the ordinary route-placement and companion-focus rules.
Processed image bytes and pending encodes belong to the original pane lifetime;
they are excluded from layout JSON and localStorage and are not restored by a
page reload. Phones keep the ordinary Agents row action, which opens the
conversation. A saved cascade
restored on desktop and shown at phone width exposes the selected
conversation without desktop columns, spines or an in-pane Return button; the
phone top bar's Back control closes a new inspector and leaves its original
source useful (or restores a legacy saved source). The phone's cascade chrome
stays single-layer: the mobile top bar carries the selected conversation's
name and Back dismissal control, the column's own title stays desktop-only, and
the column's runtime state and composer sit above its activity controls.
A managed child can show **Open parent** in place of the composer. The pane footer's status bar and scope crumbs are
desktop-only on the cascade: the column's own controls below the transcript
carry the activity, so the phone never stacks a second chips row at the pane
bottom.
The column's own activity controls reserve the home-indicator band on the
phone, with the same safe-area clearance the composer dock uses.

### Check a cascade change

Use the [action tests](../../cmd/evener-hub/frontend/src/panes/zoom/actions.test.ts)
for inspector reuse, parked origins, and return after a source
vanishes. Use the [path tests](../../cmd/evener-hub/frontend/src/panes/zoom/intent.test.ts)
for aliases and incomplete ancestry. Exercise simultaneous resumes,
missing children, and independent reading positions in the
[mounted tests](../../cmd/evener-hub/frontend/src/panes/zoom/Zoom.test.tsx).
A session and a job log take different routes through the workspace.

Use a test session with a chain of six descendants. Native roots
default to two levels. To build a deeper tree, start the root
with `--max-subagent-depth 6` and grant each child the remaining
depth. In a desktop browser, stage an image and start a draft in
the root. Open a direct child, then two more generations. Expect two
ancestor strips and one readable conversation. Select a strip, scroll
that conversation and verify the other reading position on return.

Leave a draft in an editable child composer. If it shows **Open parent**,
use another branch. Drill down until the child becomes a strip, then
select it again. Verify the text and recipient without sending.

Continue to the sixth generation. Expect five strips and one readable
conversation while the root stays open. Check **Agent path** below 420 px
and in a detached inspector. Closing the inspector should keep the
original draft and attachment. A reload can lose staged bytes.

To check [peeks](../../cmd/evener-hub/frontend/src/panes/zoom/ActivityPeek.test.tsx),
open the agent on a phone while its child runs. Inspect the active
row’s accessibility tree, then let it settle. Confirm that the
indicator has no second name, stays still under reduced motion, and
changes without moving focus. An active row can sit above a closed
history group. Expand the group and any nested branches before
looking for an older run. Scroll to bring the next page into range.
Try Escape with a peek and Overview both open. Only the peek should
close. To check demand release, use an ancestor whose collection has
no other reader.

See [design-system geometry](../web-ui/design-system.md#agent-cascade) for the
presentation contract and [web-testing.md](../developing-evener/web-testing.md)
for the web test playbook.

## Client lifetimes

The [browser binding](../../cmd/evener-hub/frontend/src/stores/sessionActivity.ts)
shares a store by actual client object, requested ref and scope. A committed view
acquires its holder; an abandoned render starts no read. Every visible ordinary
session pane observes its session summary and subtree summary (for Agents) by
explicit ref. On desktop the flush status footer owns discovery. On phone the
composer's session menu keeps discovery active at rest and while editing,
without a visible activity line or status footer. Opening the phone Overview
sheet mounts its activity rows as another consumer of those same scoped
summaries. Side-by-side panes retain independent counts while duplicate
consumers of one ref and scope share the same owner. The Agents tab shares the `subtree` delegate collection on the
same subtree store that supplies the count, while Jobs and Watches tabs observe
their own session-scoped collection. The
[collection gate](../../cmd/evener-hub/frontend/src/shell/activitybar/ActivityCollectionGate.tsx)
shows a placeholder during an incomplete first read. A known positive
total sets the initial line count, capped at 20. Only a complete,
empty collection proves that nothing is there. A permanent failure
with no rows shows an unavailable state.

### Loading Overview lists

[ActivityPageBoundary](../../cmd/evener-hub/frontend/src/shell/activitybar/ActivityPageBoundary.tsx)
shows a single placeholder line when more pages remain. It uses
`IntersectionObserver` with a 200px margin. Once the line comes
into range, the current view can request another page. Replacing
the rows requires a fresh observation. A pending read, error, or
permanent failure blocks the request. The shared store owns retries.
A transient error with rows leaves them visible with an update notice.

[Agents](../../cmd/evener-hub/frontend/src/shell/activitybar/AgentsTab.tsx)
reads the subtree. It nests active branches by parent and indents
the first three levels. A settled parent with active descendants
stays above them as a heading. Its selectable row lives in the
inactive group. An active parent can also head a group of settled
children. The top-level inactive count uses the subtree summary's
total minus active. The count on a parent inside history covers
its loaded settled descendants.

A closed inactive group stops continuation once the tab can
show that only history remains. The summary must report a positive
inactive total and an `activeDelegatePrefix` for the same session
ID and epoch as the rows. The loaded rows must cover that prefix
and account for every active delegate. Each active branch must
lead back to the requested or resolved session. Otherwise keep
the boundary available. A resumed run can precede the page that
names its parent. Expanding history restores page demand.

[Jobs](../../cmd/evener-hub/frontend/src/shell/activitybar/JobsTab.tsx)
uses the session's job summary for its completed total. Its closed
group leaves the boundary active. A later page can still carry
a running job. Both history groups omit the number when the
summary count is unknown. Watches page through the session's
watches without a history group.

When a collection's last observer leaves, the store drops that collection's read in
flight and any demand queued or walking behind it, explicit loads included, so
a store another holder keeps alive takes in no late page for a view that has
closed. Its retained rows stay, and the next observer reconciles them with a
fresh walk, as for any retained store.

About and Links are the first two Overview categories and carry no footer chip.
Their adapters
([`AboutTab.tsx`](../../cmd/evener-hub/frontend/src/shell/activitybar/AboutTab.tsx)
and
[`LinksTab.tsx`](../../cmd/evener-hub/frontend/src/shell/activitybar/LinksTab.tsx))
hold the shared thread model for the sidebar's explicit public session ref,
rendering the Notes editor and shared details body (including Goal when
supported) or the Links view. Links starts grouped by type. A reader can
filter, switch to Recent and open served local files beside the conversation
from their rows. In either order, show the relative added time below each
hover-underlined title when saved. Keep the raw URL in the tooltip.
The Links tab count reads any already-tracked thread model
without starting a read of its own. That model owner supplies hydration,
accounting, subscriptions and reconnect recovery. About uses the selected
session's existing activity counts (subtree for agents, session for jobs and
watches) and its own navigation task summary. About and Links add no collection
demand or cache of their own. About and the hover use the same
[Git lookup](../../cmd/evener-hub/frontend/src/shell/gitLocation.ts) to show a
running local checkout's current branch when its repository still matches.
Neither surface probes another host's working directory. The hover also skips
the lookup for an offline row. About's Launch settings disclosure lists the
session's own sandbox and network access, loaded plugins, and the tools it can
call (directly or through `run_code`), including MCP server tools under their
namespaced names and provider-native web search when the model request admits
it. A session whose daemon reports no tool inventory shows no Tools row, and
the disclosure stays omitted when access, plugins, and tools are all unknown.
When an MCP server reconnects after session start, the recovered tools refresh
the Tools row in open About panes. Overview's
category choices use the same per-session persistence without changing another
category's disclosure or scroll intent.

The composer names its receiving conversation even when a child or output pane
has focus. Job rows and output tabs use the job description when present, and
an output pane's body carries the full intent in its band above the log, the
command as the log's own scroll-away preamble, and the settled status and exit
code through the shared status strip. Each output pane publishes
its already loaded title through the [pane chrome store](../../cmd/evener-hub/frontend/src/shell/chromeStore.ts);
tab naming adds no metadata request. Closing Overview returns keyboard focus to
its visible, connected opener or a visible session-actions control for the intended
session, preferring the originating pane. Existing footer categories retain their
owning-pane fallback. After child drilling replaces the phone's session controls,
a visible parent breadcrumb outside Overview is the final fallback. Dismissal
only moves focus; it does not navigate or create a pane.
Same-session pane menus carry their explicit owning pane
identity, so opening Overview preserves that instance.
The [application shell](../../cmd/evener-hub/frontend/src/shell/AppShell.tsx)
ends route deferral when the resolved location confirms an already placed
session. Opening its child conversation then preserves child focus and the parent
URL, rather than reapplying the parent route. A nested conversation's job log
keeps that focus on the settled parent route too, following the conversation
context the child opened under rather than the transcript-type pane walk.

The [activity sidebar view store](../../cmd/evener-hub/frontend/src/shell/activitybar/activitySidebarStore.ts)
retains open/category choices and a semantic row anchor per public session ref
and category. The browser disclosure binding opts Activity into retaining explicit
fold choices, including task and watch details. These are bounded, best-effort UI
preferences: 100 recent session views and 2,000 disclosure choices. Loading them
does not rewrite storage or acquire a collection for a closed sidebar. These
preferences never contain activity rows or continuation/retry state. A committed
desktop revisit preserves the session's recency through the existing coalesced
save, so a reload does not make that session an older eviction candidate. Focus
changes while the sidebar is unmounted do not persist inherited view intent.

Without a retained choice, the desktop [Jobs tab](../../cmd/evener-hub/frontend/src/shell/activitybar/JobsTab.tsx)
folds every terminal background job under Completed, including failed,
cancelled, stopped, killed and unknown outcomes. Current jobs remain outside
the fold. Terminal job icons lose their live tone. Failed agents retain a failure mark. Successful settled Agents
use one compact title-and-time line; live work, failed, cancelled, stopped,
exhausted and unknown outcomes keep their context line. A Jobs row leads with
the job's stated intent, clamped to two lines, falling back to the command's
first line and then a compact job handle; the raw command stays out of the row
(the log pane owns it), while every row keeps a status word chip that retains
the actual outcome, the elapsed or settled time, and — while live and quiet — a
quietness chip. Live input and
approval requests retain attention color. Closing history leaves the existing
visible page boundary active, so current work on later pages remains discoverable.
Opening output uses the returned job owner and transcript ref in a secondary pane.

### Tasks and timestamps

The [tab and footer](../../cmd/evener-hub/frontend/src/shell/activitybar/activityTabs.tsx)
count done and cancelled tasks together. The
[navigation summary](../../cmd/evener-hub/frontend/src/shell/statusbar/statusScope.ts)
supplies the counts. [Overview](../../cmd/evener-hub/frontend/src/shell/activitybar/ActivitySidebar.tsx)
includes counts in tab titles and accessible names. The Tasks tab
adds a progress bar for a nonempty list. The desktop footer shows a
fraction for Tasks only when there are tasks. Without a summary a
[cascade peek](../../cmd/evener-hub/frontend/src/panes/zoom/ActivityPeek.tsx)
can still show Tasks at `0/0`. Agents, Jobs and Watches use a dash for
unknown counts where fractions appear.

[TasksTab](../../cmd/evener-hub/frontend/src/shell/activitybar/TasksTab.tsx)
uses the summary to size its placeholder while the thread model
loads. Then the [shared body](../../cmd/evener-hub/frontend/src/panes/session/chrome/TasksPanel.tsx)
requests the whole list. It refreshes on mount, on a change to the
model's task aggregate, or on **Try again**. A failed refresh keeps
the last list and offers a retry. A departed daemon can leave a
readable, stale list. An unsupported source gets no retry.

A read targets one session. [Native children](../../agent/subagents.go)
can share their parent's task store under `--share-task-store`.
Do not sum task totals across sessions to measure progress.

The standalone Tasks pane can show the model's aggregate above
the list. Overview and cascade peeks start with the groups. The
first group folds done and cancelled tasks together. Only cancelled
titles have a line through them. Current and Remaining show the
latest note when present. A task link can open both the history
group and the row. A scroll position alone never opens either.

The sidebar's Agents, Jobs, Watches and Tasks put a relative `<time>` beside
their titles when authoritative timing exists. A live agent uses the later of run start and
latest activity. A running job measures elapsed time from launch.
A separate quiet chip appears after a minute without output when
`lastOutputAt` is known. Settled rows use the end time. Tasks use completion/cancellation time, falling back to last update
for legacy rows; unfinished tasks use last update, not a claimed run time.
Watches use their latest delivery, or their armed/creation time when no delivery
timestamp is retained. A resumed Agent chooses the newer of run start and latest
activity, so an older run cannot become the current run's timestamp. Missing or
invalid times are omitted. The source ISO timestamp and its meaning and absolute
time remain available through the time element and its tooltip.
[ActivityBodyClock](../../cmd/evener-hub/frontend/src/panes/session/chrome/activityTime.tsx)
updates relative labels every 30 seconds while the document is visible.
The sidebar passes the time to watch rows and expanded details.
Task groups and open cascade peeks mount their own clocks. A tick
requires no activity read.

Agents, Jobs, Watches and Tasks use `var(--space-1)` vertical and
`var(--space-2)` horizontal row padding. Disclosure rows apply that padding once
at their summary boundary; nested watch content adds no inset. The shared
viewport padding and About field layout remain independent of row spacing.

The [Activity viewport](../../cmd/evener-hub/frontend/src/shell/activitybar/ActivityViewport.tsx)
restores the retained row after its collection and disclosures render. A row
that is already loaded can still need trailing page extent to reach its saved
viewport offset; restoration remains pending until that position is reachable
or the collection is authoritative complete. For cold
pages it positions the existing page boundary in view; each new visibility
observation supplies demand through `ActivityPageBoundary`. It starts no fetch
or retry loop. Closing the sidebar pauses positioning and page admission while
it is closed. Reopening during its exit animation can resume the same mounted
viewport's pending intent; a completed exit or scope/category replacement retires
that viewport's pending work. Reader scroll/navigation gestures and deliberate
control activation cancel pending positioning. Focus-only keys
such as Tab, modifier keys and text keys preserve it when the viewport does not
scroll. Scroll anchors update in memory immediately; the existing view store
coalesces their storage writes after a gesture. Closing, changing category or
session, and page departure flush the latest position. Other explicit view
choices remain immediately durable; unavailable storage never blocks use.
Partial results keep a missing anchor; an authoritative
complete collection can prove it absent. A row inside a closed fold does not
authorize opening that fold. A new child scope keeps an ongoing sidebar
inspection open on its current category with fresh child-specific view choices;
returning to a visited session restores that session's choices.

The [transcript activity provider](../../cmd/evener-hub/frontend/src/panes/session/transcript/TranscriptBody.tsx)
observes [session jobs and subtree delegates](../../cmd/evener-hub/frontend/src/panes/session/transcript/useEntityView.ts)
for inline entity links and controls. Direct `evener/delegate/updated` frames
also refresh inline cards from the live session, even when the reader holds an
older page. The page supplies its own turns and watch evidence. The status line
and cadence read the latest frame times independently. Job starts, finishes,
job tree revisions and delegate updates leave the reader's conversation snapshot
and pending-message delivery evidence intact. Neither these frames nor collection
refreshes ask the list to remeasure unchanged rows.
Provenance revisions stay live. Only a change to retired input IDs refreshes
the reader and pending messages. With no retired inputs or outstanding queue
settlement, a revision requires no history scan or recovery database access.
Count-only refreshes don't wake the transcript provider. It observes the
job and delegate pages and the context that determines ownership, ancestry
and availability. A retained session or a failed page still updates inline
controls. Delegate cards and inline entity controls observe the map; ordinary
tool rows do not. The [delegate tool row](../../cmd/evener-hub/frontend/src/panes/session/transcript/ToolCallItem.tsx)
reads only its status kind from the map. Updating another delegate leaves the
row's attachments alone. Its status line and expanded card read the live details
independently. The list still observes actual row resizes.
The provider shares reads with other holders of the same binding. If neither
collection is already observed, mounting the transcript starts up to two bounded
initial collection reads. Closing it releases that demand. This view lifetime does not
cause an `evener/thread/*` activity read for every session in the navigation
rail; working rows and cards share the separate pulse read, as
described under [Navigation session status](#navigation-session-status).

Each web pane prepares one transcript for the reader, Find and navigation.
A change at the live end can reuse earlier turns when their bodies, source
order and display settings still match. The pane recomputes groups that cross
a changed turn and keeps reading anchors whose inputs still match.
The pane owns the set of disclosures used by Full mode. Adding a sibling
doesn't change a settled thought's display settings. The reader reuses the
content checks for unchanged thoughts and tool calls, but still checks which
thought is live and which bodies are missing.

Streamed text and replacement bodies reach mounted rows immediately. A row
that keeps its size and position needs no new list measurement. A change in
row order, reading position or measured size lets the list preserve the
reading line or follow the live end. Expanding a group shows its current
contents. A newly visible missing body still loads, and a page of hidden
items can still advance the reader's history boundary.

Clock ticks update the visible time and cadence readouts. Title changes in
other sessions leave the reader in place. Incoming transcript text leaves the
draft editor and its measured height alone. The composer observes changes to
its own controls and checks the live thread again before sending.

Interactive root sessions write entity references as Markdown links with
human-readable labels: `job:<id>` for a shell job, `task:<id>` for a task,
`agent:<id>` for a delegate, `session:<source-id>:<session-id>` for a session
(`session:local:<session-id>` on this hub, including sibling projects, or the
known hub source ID for remote sessions), and a relative path or
`file:///abs/path` inside the session's served roots for a file. The
transcript link parser also accepts raw scheme-less `job_`, `dlg_`, and
`watch_` link targets. In browser transcript prose, including questions and
quiet-yield notices, an entity link has a leading kind glyph and underlined
words. It shows the writer's Markdown label, then the entity's known title if
the label is empty, then a short typed handle such as `job U89VhR6qIWFO`.
A watch uses the same note for its title and its preview, including in saved transcripts.
Screen readers announce the words and entity kind. Hover, focus, or long-press
to see the full ID above the details. Escape closes the card, keeps focus on
the link, and leaves Overview open. A bare ID becomes a link only when its
owner and destination are unambiguous; a failed watch lookup or a clear that
only echoes an unknown ID leaves it literal. Find matches the original bare ID,
even when the link displays a title.
Searching for all or part of the ID highlights the link; a phrase that spans
the ID also highlights the matching words around it. Find can also highlight
a phrase across an empty Markdown link; its generated label adds no search terms.
Code stays literal.
The browser resolves each link in place:
a job opens its log beside (with its hover card when loaded), a delegate opens
its conversation beside with its hover card when loaded (or the Overview Agents
tab while unresolved), a task opens the Overview Tasks tab and reveals the
linked task once loaded, a watch opens the Overview Watches tab (with its hover
card when loaded), a session opens its conversation beside (preserving mobile
Back), and a served file opens the document pane beside. Standalone Markdown
outside the transcript keeps explicit entity destinations inert. Stored
transcripts keep the Markdown verbatim.

The [native Swift iPhone client](../../ios/README.md) resolves the same
destinations with the session that owns the message. A task opens its native
detail, a job opens its owner's log, and a served file opens the native file
reader. Following a session link pushes a conversation onto the current
navigation stack so Back returns to the source. A link in a waiting question
can be followed before answering.

Sessions owns desktop search. The [palette and Find](../web-ui/README.md#find-in-session)
both reach the focused conversation. Standalone thread links retain direct Find.

The Overview toggle stays at the trailing edge of the workspace and reflects
whether Overview is open. A session’s footer counter selects that session
and the requested tab. Opening a new inspection starts in About. Drilling
with Overview open preserves the tab. A return visit can restore that
session’s previous choice. Both layouts use the same sidebar tabs. The
phone sheet contains keyboard focus until it closes.

Jobs, Watches and Tasks follow the inspected session. About and Links
share its thread model. Agents uses the original tree when known. The
[activity store](../../cmd/evener-hub/frontend/src/stores/sessionActivity.ts)
supplies subtree counts and rows for the requested owner. Active branches
start expanded. A reader can fold them or open a descendant via its loaded
parent chain. The inactive group exposes earlier runs. Keep totals available
in the footer and accessible tab names without duplicating a header above
the list.

The workspace registers only Tasks and Details session panels. Saved Activity
placements are unknown panes: the existing workspace restore omits them,
preserves registered panes and selects useful surviving focus. A valid primary
route wins before the empty-workspace Welcome fallback. Retirement leaves
Overview's independent per-session open/About choice intact and issues no
deletion or lifecycle mutation. Standalone Details retains its shared accounting
renderer.
Session action menus offer Delete only for a local top-level session whose
lifecycle is stopped, including a confirmed crash identified by an errored
navigation row with `failure.cause_kind: "crashed"`. Live sessions and ordinary
non-crashed errors keep Delete hidden; Force shutdown remains the recovery action
for eligible live sessions.
Expanded watch details reveal the full user note as wrapped text, regardless of
how much fits in the compact collapsed row.
Overview and native retain their separate history groups and own-session error
priority.

Activity delegate rows use the shared opener, which requests the child's
conversation pane — reusing an already open one for that session — and keeps
the child's parent context so an unchanged root URL does not steal focus; a
fresh phone host's Back returns along that recorded context to the retained
parent pane before falling to welcome.
Ancestor buttons reuse an already open conversation pane for the scope. The
opener names the view it opens: the conversation for a session ref, the
transcript for a job log. Saved layouts restore a legacy session-ref
transcript pane as its conversation pane; job-log transcript panes keep
their pane.

The [browser ownership tests](../../cmd/evener-hub/frontend/src/stores/sessionActivitySubscriptions.test.ts),
[visible paging and action tests](../../cmd/evener-hub/frontend/src/shell/activitybar/activityApi.test.tsx)
and the iPhone app's
[activity store tests](../../ios/Packages/EvenerKit/Tests/EvenerCoreTests/Activity/SessionActivityStoreTests.swift)
exercise these boundaries. Browser geometry is a separate qualification gate; these contracts do not establish a device or provider run.

## Navigation boundary

Navigation uses representation version 3 independently of connection protocol
`evener-appwire-v7`. Clients request version 3 and the hub advertises that
representation. There is no version 2 emission or fallback path.

The hub lists each project in `projects` or `archived_projects` according to
its archive status. Saved session origins do not affect placement. Older clients
require the `test_runs` descriptor, so the hub keeps its count at zero and
returns an empty page for that catalog until the next protocol break.

Older hubs can mix active and archived projects in `test_runs` in any order.
Clients place rows by `is_archived`. Both Projects and Archived can fetch the
next page, even if every row so far belongs to the other list. Switching lists
keeps the pages already loaded. A failed page stays retryable while the other
catalog can still advance. On reconnect, the Board keeps the older hub’s rows
until fresh data replaces them or the manifest confirms the catalog is empty.

While a Board is visible, it retries failed reads of the mixed
catalog until they succeed or the hub reports it empty. Each chip shows the
section’s ordinary total plus the mixed rows already assigned to that section.

Unrelated folders in Projects and Archived can share the `no-project` key
when their working directories are missing. Keep their rows, expansion state
and pages separate. An unscoped read finds Projects first, so use the original
key and source catalog for an archived folder’s root and pages. The same rule
applies to `test_runs` until the minimum supported hub no longer sends projects
there. A location without a catalog uses an unscoped project read.

Each hub normalizes its own sessions' git origin remotes and sends the value on
its thread rows; the controller reads a remote row's repository from that value
alone and normalizes only its own sessions' origins, so a host that sends no
repository has rows without one until it is upgraded. Projects whose sessions
record the same normalized remote coalesce across hosts when they span more
than one source, even when their working paths differ. The coalesced catalog
row carries a catalog-scoped repository-derived key, the union of its owning
sources and a member list naming each host project's key, source and working
directory; its tiers, project detail, paging, archived list and session
locations use that key. Each member keeps its own (source, project key)
favorite and archive decisions, so clients address mutations to the
member for each host and launch with the member's working directory. Projects
without a usable network origin and single-host projects stay separate, and
coalescing is per catalog so active and archived rows never merge across the
Projects and Archived catalogs. Navigation pages place live Project Managers
first before slicing, including coalesced project tiers, so continuation
keeps the same order ([attention navigation](attention-navigation.md#live-project-managers)).

A project is one repository wherever git names one, and otherwise is the
canonical directory its working directory resolves to on its own host: the
root of the main checkout for a Git session, which a session in a
subdirectory or a linked worktree shares, or the working directory itself
outside Git.
Project memory, history, state, favorites and archive stay keyed by that
directory; the repository only groups and addresses projects. Two origins are
one repository when `identifier.NormalizeRepository` returns the same
nonempty value for both: it removes credentials, query strings, fragments,
default ports and a trailing `.git`, and returns nothing for a local path, a
loopback host or a git transport helper, so a repository value never carries
a credential and such remotes never merge projects. A directory's repository
is decided among the sessions of that directory on one host, so sessions that
record different repositories leave it without one, and the same path on two
hosts is two projects unless both record the same repository. Project
identity reads only the origins a session records; no hub probes a session for
a missing one, although the About view still reads a local checkout's Git
details for display. A session whose working directory was deleted keeps the
project its hub recorded for it.

Navigation carries own-session running-job and watch counts plus bounded running
command text for rail status lines. It carries no job or watch detail arrays and no
separate `subagents` resource. Session activity reads supply those details.
Attention and the existing compact root subagent tally keep their own meanings;
collection downloads do not establish their authority. See the
[navigation schema](../../hubapi/navigation.go) and
[web routing guide](../internals/evener-hub-web-routing.md).

The normalized navigation graph stays flat. The separate
[archived list](../../cmd/evener-hub/navigation_archived_list.go) retains fork
originals as bounded inline conversation rows. They remain independently
openable and revealable through their continuation's disclosure in the
[browser rail](../../cmd/evener-hub/frontend/src/shell/rail/railNodes.ts).
When depth, node or byte limits trim these rows, `omitted_descendants` reports
the excluded fork originals without counting delegate activity.
Fork originals are separate conversations, outside either activity scope; this
archive path does not restore subagent or job/watch detail to navigation.

When changing this boundary, update the [subsystem map](subsystems.md), public
contracts, domain producers, routing tests and actual client lifetimes together.
Preserve user-visible assertions when migrating an activity consumer to a new
API, and verify recorded delegate outcomes in `agent/testdata/subagentwire`
through the shared adapter. Paging tests must cover refresh
and reconnect after loading multiple pages, including a visible row on a later
page. The APIs are useful independently of a particular panel or navigation layout.

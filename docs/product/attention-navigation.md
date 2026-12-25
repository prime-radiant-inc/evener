# Attention navigation

Needs you is the triage tier for sessions a person must act on, and Next
needs you is how the web moves a reader through it. This page owns the web's
attention surfaces: the floating control, its controller and history
retention, and the composer controls that guard acting on a session (Stop,
and Retry after a failed turn). Which sessions belong in the tier is a
membership rule shared with [session activity](session-activity.md); this
page owns what the client does with that membership.

## Membership

Only an actionable condition puts a session in Needs you: a pending `ask_user`
question, an awaited free-form answer (`awaitingAnswer`), a pending approval, a
warning, or a restart. The daemon's `awaiting` state comes from a pending
question or a `communicate` stop with `next="send_and_await_answer"`; approvals
carry their own pending fact. Legacy or remote `awaiting` without `askPending`,
`awaitingAnswer`, or a pending approval normalizes to Idle and does not enter
the tier. A failed session stays in the tier too, under its own error level,
ordered first. The hub owns the rule once:
[`hubapi.NeedsAction`](../../hubapi/attention.go) decides the actionable
conditions, and the hub's
[`attentionLevel`](../../cmd/evener-hub/internal/hubcore/attention.go) adds
the error and waiting levels, so the needs-you tier and the summary derive
from one shared answer, not two. A session whose turn ended while it owns a
wake source (a job it owns, a live child, or an armed watch will wake it)
carries the waiting level: it wakes on its own and asks nothing of a person,
so it never enters the tier. The shared client states the same rule for the
browser and the phone in
[`attentionNeedsYou`](../../appwire-client/typescript/sessionAttention.ts).
See [navigation session status](session-activity.md#navigation-session-status)
for the full attention-class precedence order.

A delegate row never drives a waiting-for-human state. Only a top-level
session carries Needs-you membership: `tierEligible`
([attention.go](../../cmd/evener-hub/internal/hubcore/attention.go)) excludes
any session its persisted meta marks a subagent, any session a live entry
reports as its running child, and any fork original its ForkLabel marks
superseded, nested under its active continuation. An unlabeled fork is two
independent sessions: the original keeps its own Live row and stays
eligible. A subagent waiting on its parent is internal bookkeeping;
surfacing it as human attention would create false alarms and duplicate
notifications. Client delegate rows follow the same rule: the wire's delegate
phase vocabulary is `idle`, `running`, `settling`, `stopping` and `closed` —
it has no human-attention value — and a delegate whose delivered input is not
yet consumed reads as running work, not attention
([`delegateDotState`](../../appwire-client/typescript/delegateDetails.ts)).

Archiving is a clearing verb for the population too, and it reaches the whole
project as well as a single session. `tierEligible` drops a session whose own
decision archives it and one whose owning project's decision does, so a
manually archived project stops claiming attention for every session under it.
That project decision is cleared when a top-level session is created in the
project after the decision: launching a session is using the project again, so
the new session is not filed as archived at birth and the project's earlier
sessions return to their tiers. The rule is per owning source and counts only
sessions created strictly after the decision, compared at the decision row's
one-second precision so a session created in the decision's own second counts
as covered. An existing or resumed session,
or a subagent's spawn, leaves the archive in place, and a session's own
unarchive decision still cannot override a project archive.
Only the manual decision counts here: the sidebar's age-based auto-archive
never clears attention, because a needs-you session does not decay. Live
applies the same manual decisions plus its age rule
([`LiveSessionArchived`](../../cmd/evener-hub/internal/hubcore/tree.go)), so a
manually archived session or project cannot leave Live and keep a needs-you
badge lit. An age-archived session does leave Live while it stays in
needs-you: the badge is right, and the row joins the band from the hub's tier
rather than from Live's loaded pages.

The iPhone unfolds archived sessions under their project and groups the
results by local calendar last-activity folds: Today, Yesterday, This week,
This month, Last month and Older, with a Date unknown fold for rows that have
neither timestamp. The web rail nests the same folds inside each project's
Archived sessions subbranch and inside a hydrated archived project. The iPhone
requests the hub's last-activity archive order
so the newest activity appears first across cursor pages. The web archive
keeps its creation order. When a hub does not confirm the requested archive
order, the iPhone identifies its creation-ordered pages in the archive.

When a session's project is known, archiving or restoring the session
refreshes the navigation resources that changed. If the hub cannot place
the session, a publication also asks clients to refresh every loaded
project. A decision that changes no resources needs no publication.

For favorites, the hub indexes [remote membership](../../cmd/evener-hub/web_api_tree.go)
once per navigation snapshot. A remote session must belong to its complete
source. A row in the combined list alone cannot prove ownership, and
conflicting or incomplete evidence stays inconclusive.

Search scoped to top-level sessions follows the navigation tree's lineage
rules. It excludes nested fork originals and children reported by the live
roster before limiting title or message results.

## Live bands on the rail

The rail's Live section answers "who needs me" before anything else. It reads
as four bands, each a fold that starts open and remembers being closed:
Needs you, Working, Waiting, Idle. The phone Board shows the same bands, and
both read the same shared model
([`liveBands`](../../appwire-client/typescript/state/navigation/liveAttention.ts)),
parting its Working band's waiting rows into a band of their own, so the two
clients agree on which band a session is in. The phone floats a may-be-stuck
row to the top of Working. The web rail's Live heading control orders the
sessions inside each band by Newest created (the default) or Recent activity;
its Alt-arrow cycling and reveal follow that displayed order. Band membership
is still the shared attention classification:

- **Needs you** is a failed session, a pending question, an awaited answer, or
  an approval, or a warning or restart. Its displayed rows follow the selected
  Live session order; Next needs you still walks the band in the hub's
  needs-you order (failed first, then a pending question, an awaited answer, or
  an approval, then a warning or restart, oldest first within each). The band
  also shows needs-you sessions that Live's loaded pages have not reached, so
  a session that needs a person is never behind Live's own
  "+N older" row. The band pages the tier itself: while the hub lists
  needs-you sessions in pages the rail has not read, the band ends with its
  own "+N older" row, and that row is not a session, so neither the band's
  count nor its fold grows with it. The row sits inside the band's fold
  whenever the band has a loaded row for it to follow. A band that no loaded
  row draws cannot hold the row there, so it stands after the bands instead,
  beside Live's own paging row, and names the band it pages ("Needs you ·
  +N older") so the two do not read the same. Activating either row reads the
  next page. A read that fails keeps the rows already loaded, raises the
  rail's error toast, and leaves the row in place, so the same control
  retries the page. The band shows every row of the hub's tier, including one
  the rail files as archived by age: the tier never decays, and Next needs you
  walks these rows in the hub's needs-you order. The header's chip is a
  second number: it is the hub's attention summary, which files a failed
  session under its own error count while the band lists it here, so a failed
  session shows in the band without adding to the chip. The two sections are
  read separately; while the
  needs-you section lists a session, its copy is the one the rail shows.
- **Working** holds the sessions whose own turn is active (the phone floats a
  may-be-stuck one to the top).
- **Waiting** holds the rows whose turn ended while something they own will
  wake them.
- **Idle** holds the rests nothing will wake.

The rail keeps the shared model's classes without a promotion rule of its
own, so a resting row that owns a wake source keeps its waiting class while
it sits in Waiting. A waiting row whose running subagents will wake it draws
the working dot; one only a job or an armed watch will wake draws none.
The shared model bands a row nowhere when its host is offline, it has ended,
or it has not loaded; the rail and the phone Board both keep such a Live row
at the end of Idle rather than dropping it
([`railLiveBands`](../../cmd/evener-hub/frontend/src/shell/rail/liveBands.ts)).
A host out of reach says nothing about its sessions, so the hub keeps the state
that the host last reported and marks the rows offline. Until the host is back
they count for nobody's attention, in their project's dot and count too, and
offer no Rename or Shut down, because nobody can reach them.

Live is grouped by attention in every Organize-by mode; hosts group the
Hosts/Projects section below it. Live rows use the three-line reading target
on every layout: the title, the line saying why the row is in its band, then
quiet metadata led by the row's status indicator, the age once, the actual
project name, and any host cue.
A Live row names its host only when Live spans hosts and the row is away
from this hub, or its host is offline.

A Live row says why it is in its band only where the band's name and the
row's indicator have not already said it: the kind of attention on a
Needs-you row, what a working row is waiting on or what the job it is
running says it is for (falling back to that job's command), and what will
wake a waiting row: its running subagents, the running job's intent or
command, or its armed watches, falling back to the state word. The words
come from the shared
[`whyLine`](../../appwire-client/typescript/state/navigation/liveAttention.ts);
the rail prints its state word and leaves the sentence that only says to
open the session to the phone.

The order on screen is the order the keyboard walks: the live-session chords
(Alt+Shift+Arrow) follow the bands top to bottom and their selected session
order
([`liveBandRefs`](../../cmd/evener-hub/frontend/src/shell/rail/liveBands.ts)),
and revealing a session opens the band that holds it. Rows do not animate
when a session changes band.

A row that changes band is a new row under its new fold. Two things keep
that from costing the reader anything: while a dialog opened from a row's
own menu is open (a rename in progress, a confirmation), the bands hold every
row where it was, with its fresh facts (or as it last was, if the sections
stop supplying it), and settle when the dialog closes
([`holdLiveBands`](../../cmd/evener-hub/frontend/src/shell/rail/liveBands.ts));
and a row that had keyboard focus keeps it across the move. A Live row is
one row whichever section or page supplied it, so Live's own page arriving
after the needs-you section does not replace a row the reader is using
([`Tree`](../../cmd/evener-hub/frontend/src/widgets/tree/index.tsx)).

## The floating control

The Next-needs-you control floats above the composer at every web width —
phone, tablet and desktop — in the measured overlay stack
([`FlowOverlay`](../../cmd/evener-hub/frontend/src/panes/session/transcript/flow/FlowOverlay.tsx)),
so it never consumes transcript space or disturbs the composer's own controls.
A dormant transcript docks it in the pane's attention dock instead. The
control renders per focused conversation: the focused session pane, or a
cascade's active leaf.

The control stays visible while the composer has focus. Only three things
suppress it: an in-progress IME composition in the focused conversation, a
pending question or approval there, and an open blocking modal or the command
palette. Editor focus never hides it — a session open autofocuses its
composer, so a focus-based rule would take the control away before the reader
could ever use it — and a saved draft never hides it either.
[`ConversationBody`](../../cmd/evener-hub/frontend/src/panes/session/ConversationBody.tsx)
owns that gate: its `hidden` input is the composer's IME-composition signal
(`onEditingChange`, reported by
[`Composer`](../../cmd/evener-hub/frontend/src/panes/session/composer/Composer.tsx)),
and the shared `blocked` snapshot from the controller
([`nextNeedsYouVisible`](../../cmd/evener-hub/frontend/src/panes/session/NextNeedsYou.tsx))
covers the palette and blocking modals. There is one shared blocked snapshot,
not one observer per consumer; the palette reads the same controller through
its own subscription and defers its needs-you actions until the snapshot
unblocks.

"Needs you" is a claim that a session is waiting on the reader, so the same
predicate also decides whether there is one to offer. The control appears for
a resolved next session, or while rows it already holds have another page of
the queue still to read — the last loaded row has no known successor until
that page arrives. It does not appear while the queue is merely unread, while
a read is in flight, or after a read failed: nothing there says a session
needs the reader, and the manifest's attention count is not evidence on its
own, because it refreshes on its own schedule and can lag a queue that
drained. A cold shell and a failed navigation surface therefore show no
control, and the queue stays reachable through the chord and the palette,
which demand page zero from the same controller. The sidebar header's count
comes from the hub's attention summary, not from this predicate, so neither
surface invents presence on its own.

A long press on the Next button opens the list of other needs-you sessions;
the button beside it — a More affordance (an ellipsis icon labelled "More
needs-you sessions"), not a down arrow — opens the same list with a click.
Rows that cannot act yet (a page still refreshing or failed) render disabled
with their state as the row's meta, and the list offers a Load more control
bounded by the queue's remaining pages.

## Controller ownership

One shared needs-you controller owns the queue for the whole shell:
[`createNeedsYouController`](../../cmd/evener-hub/frontend/src/shell/needsYouActions.ts)
builds the snapshot from the shared navigation store's `needs_you` section,
and every activation surface — the floating control, the Mod+J chord, the
palette's next-needs-you command and its needs-you result rows — enters this
one controller, so each produces the same paging, URL and placement from the
same state. The controller resolves the next session from the focused reader:
after the focused one in server order, wrapping to the first, except while
more of the queue is unloaded — the last loaded row has no known successor
until the next page arrives, so a wrap there would skip unread rows
([`resolveNextRef`](../../cmd/evener-hub/frontend/src/shell/needsYouActions.ts)
and [`nextNeedsYouRef`](../../cmd/evener-hub/frontend/src/shell/rail/needsYouCycle.ts)).

The provider builds the controller during render so the shell's content
commits on the first pass, and starts observation on the first subscriber's
effect, never in an effect that gates children
([`NeedsYouProvider`](../../cmd/evener-hub/frontend/src/shell/NeedsYouProvider.tsx)).
Building is pure: a controller whose render React discards under StrictMode
registers nothing, and the effect replaces a disposed controller rather than
handing consumers a released owner. `dispose()` releases every subscription,
the popstate listener and the modal observer exactly once. Additional
consumers share the one controller and add no store subscriptions of their
own.

A deferred navigation (a queue page still loading, a modal closing) cancels
when the world moves: a popstate, a route change, a navigation
client-generation change, the focused reader changing identity (including a
Clear rebinding or a cascade rebind), a palette state flip, or a modal
transition. The visible
control's own unmount and the control's visible-to-hidden flip cancel the
controller's pending intent the same way, so a late reply cannot act for a
control the reader can no longer see.

## Hops and retention

Activating a session from the needs-you queue — the floating control, the
chord or the palette — is one hop through
[`openAttentionSession`](../../cmd/evener-hub/frontend/src/shell/attentionHistory.ts).
A hop retains the exact source reader invisibly under workspace ownership
rather than disposing it or exposing another pane: the source pane moves to
the `parked` slot, keeps its pane lifetime, its transcript read view, its
composer draft and its staged work, and Back restores that exact reader —
same lifetime, same reading position — without adding visible panes. Forward
returns to the destination the same way. Only attention substitution parks a
source; ordinary pane placement adopts no hidden retention. Closing the
attention target retires its history entry instead of reopening the closed
conversation over the parked source, and closing the source retires the entry
that owns it. An entry survives a mobile remount: restoration runs before the
shell publishes any stale focused URL. A drill inside a cascade an entry owns
refreshes that entry's placement rather than invalidating it.

Attention navigation preserves structured work, not new caret state. A hop
preserves draft contents, selected skills and commands, staged images, pending
attachment processing and transcript reading position — the retained reader's
own state. It adds no new caret or selected-text-range retention across
editor remounts: selected skill and command metadata is one thing, a text
selection range is another, and attention navigation owns no restoration
promise for the latter. Separate views of one conversation within a tab (an
ordinary pane and a cascade column embedding it) do not synchronize their
drafts live; each reader keeps its own pane-lifetime composer source, and
navigation preserves each through the hop rather than introducing an editor
collaboration protocol between them.

## Composer Stop

While a stoppable turn runs and the draft is empty, Stop occupies Send's slot
in the composer, at every web width. A sendable draft restores Send, with
Stop still reachable through the session menu. "Sendable" is the composer's
full content rule — text, attachments, selected skills and commands all count
([`hasContent`](../../cmd/evener-hub/frontend/src/panes/session/composer/Composer.tsx)),
so an image-only or selection-only draft keeps Send in the slot. The phone
states the same rule its own way in
[`composerShowsStop`](../../mobile-native/src/session/composerSlot.ts), where
the screen owns the whole-draft test.

Only a Send-to-Stop swap needs protection, and the web gives it a brief
activation delay: when the slot flips from Send to Stop in one session, the
new Stop button stays inert for 500 ms
([`useInlineStopReady`](../../cmd/evener-hub/frontend/src/panes/session/composer/useInlineStopReady.ts)),
so an accidental double-tap that began on Send cannot stop the turn. The
delay is that swap only: a composer that opens already showing Stop acts at
once, leaving Stop does not arm a later delay, and the session menu's
deliberate Stop action has no delay. Distinct element keys replace the
button across the swap, so a press begun on one cannot finish on the other.

## Failed-turn Retry

A turn that fails offers **Retry** from its failure end-cap
([`TurnFailureEndCap`](../../cmd/evener-hub/frontend/src/panes/session/transcript/TurnFailureEndCap.tsx));
a reconnect-class failure (a daemon or session that went away) labels it
**Reconnect & retry**. Retry is a continuation, not a replay: it submits the
shared continuation text
([`TURN_CONTINUATION_TEXT`](../../appwire-client/typescript/turnContinuation.ts))
as a new message and leaves the previous prompt where it is, in both the
browser and the phone. It does not reconstruct or resend the earlier user
input, and it is not the delivery retry a queued or unaccepted message has —
that Retry belongs to [message recovery](message-recovery.md).

The Swift iPhone client's Chat preset shows the latest turn's failure and its
Retry action in the conversation dock. Other presets show the action on that
turn's transcript end-cap. Both placements use the same eligibility and send
path.

One shared decision answers every Retry question, and both clients run it:
[`retryEligibility`](../../appwire-client/typescript/retryEligibility.ts).
The action appears only on the latest canonical turn; an older failed turn
followed by a newer one offers nothing. A running turn that is not the failed
one, an active session with no running identity, and a history view whose
window is invalidated are all vetoes
([`isLatestRetryTurn`](../../appwire-client/typescript/turnContinuation.ts)).
At activation the decision is re-read synchronously against live state, so a
button captured before the model advanced submits nothing. Not-latest and
not-failed hide the action; the pending answers keep it visible but disabled.
Service availability is a client-specific gate, not a shared one: the native
client derives its Retry availability from whether the service can send
(`serviceReady: canSend` in
[`errorAction.ts`](../../mobile-native/src/session/errorAction.ts)), so a
session with no service offers no Retry, while the browser reports the
service as ready and lets submission surface any connection failure itself.

At most one pending continuation exists per presser: the shared submission
guard (`beginSharedSubmission` in the browser's
[`threadsStore.continueTurn`](../../cmd/evener-hub/frontend/src/stores/threads.ts))
refuses a second Retry while the first is awaiting acceptance or definitive
refusal, including through lost-reply reconciliation — a missing reply is not
permission to send again, because any unresolved submission of this client's
blocks a second Retry from acting on a stale failure
([`ownPendingTurnInput`](../../appwire-client/typescript/state/mutation/pendingEntries.ts)).

That protection is per client, not global: the browser keys its mutation
identity to the tab (sessionStorage; see
[`mutationClientIdentity`](../../cmd/evener-hub/frontend/src/stores/mutationClientIdentity.ts)),
so the guard spans a tab's mounted views and its reloads, while a separate
tab or device holds its own guard. Simultaneous presses across tabs and
devices are not deduplicated server-wide; expanding that boundary would be a
separate server-side contract.

## Opening position

A session opens at the live end, with one exception: a finished reply the
reader has not seen opens at that reply's start, so they read it downward
instead of scrolling back from its end to find where it began. Both clients
offer that exception, each with its own memory of what was seen; the web
makes it opt-in.

The web remembers, per session and per browser, the latest finished turn at
the moment the reader left the pane
([`useSeenDivider`](../../cmd/evener-hub/frontend/src/panes/session/transcript/flow/useSeenDivider.ts));
a turn still running then has not been read to its end, so the reply it goes
on to finish is unseen. The first turn after that mark carries the "New since
your last visit" divider, placed after the messages that opened the turn and
before its reply. When that turn has finished, the pane opens there: at the
top of the turn when the reader's message is short enough to keep the divider
in the upper part of the viewport, and at the divider itself when it is not,
so a long pasted prompt never pushes the reply out of view. The jump pill
offers the live end from there. A reply short enough to share the viewport
with the end is simply the live end.

The live end keeps the opening in every other case
([`unseenOpeningTurnId`](../../cmd/evener-hub/frontend/src/panes/session/transcript/flow/useSeenDivider.ts)):
nothing unseen, an unseen turn that is still running (the reader follows it
live, and the divider still marks where it began), a pending question or
approval (the live end is where the dock is), and a mark that is not among the
loaded turns. A reader with a retained reading position up the transcript - a
hidden tab, a parked attention hop - returns to that position, not to the
unseen reply. The landing is the opening's alone: a transcript that reloads
under an open pane does not send the reader back, and the reader's own scroll
cancels a landing still in flight
([`useTranscriptScroll`](../../cmd/evener-hub/frontend/src/panes/session/transcript/flow/useTranscriptScroll.ts)).
The web makes that exception opt-in, off by default: Settings > Conversation
display offers "Open at unread replies"
([`prefs.ts`](../../cmd/evener-hub/frontend/src/stores/prefs.ts)). Off, an
opening keeps the live end and the divider still marks where the new reply
began; on, a finished unseen reply opens at its start, and the jump pill
offers the live end from there. The choice is per browser, so opting in on
one machine does not move another reader's opening.

The mark is local to the browser, so it is independent of the hub's
cross-device seen state: opening still marks the session seen through the
rules in [session activity](session-activity.md), and a reply already read on
another device still counts as unseen here - it opens at its start when
"Open at unread replies" is on.

The phone's Display page owns the same open-at-unread-replies preference
([`openAtUnreadReplies`](../../mobile-native/src/display/displayPreferences.ts)),
on by default there: with it, a reply that finished since the reader last
reached the end opens at that reply's start, past the reader's own message,
its time marker and its attachments; a pending question or approval still
wins. The web's default is off, because the web reader already has the jump
pill at the live end.

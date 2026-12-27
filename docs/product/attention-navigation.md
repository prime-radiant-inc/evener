# Attention navigation

Use **Next needs you** to work through the hub's queue. Use the Live
section to see what each session is doing. The two can differ. For
example, a session with a warning and a running job can appear under
**Working** and still be next in the queue.

## Membership

The hub queues failures first, requests for a reply or approval next,
and other warnings and restarts last. Within each group it puts the oldest
update first. See [`sortNeedsYou`](../../cmd/evener-hub/internal/hubcore/tree.go).

[`NeedsAction`](../../hubapi/attention.go) accepts a warning, a required
restart, a pending approval, or an `awaiting` session with a pending
`ask_user` question or a request for a free-form reply (`communicate`
with `next="send_and_await_answer"`). A stale approval cannot override a
failure, restart, ended session, or session that never loaded.
[`DeriveAttention`](../../cmd/evener-hub/internal/hubcore/attention.go)
counts failures separately under `error`.

A bare `awaiting` with no request for input or approval counts as a
finished turn. Like an idle turn, it counts as `waiting` if something can
wake it and `idle` otherwise. The hub gives waiting sessions the same
Live paging rank as active ones. Neither a wake source nor a finished
turn alone calls for a reply. See [navigation session
status](session-activity.md#navigation-session-status) for the client rules.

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

The web rail groups loaded sessions under **Needs you**, **Working**,
**Waiting**, and **Idle**, in that order. Each nonempty group has a count
and a fold. Folds start open and remember when you close them. Waiting has
its own keyboard stop even when it's the only group.

[`railLiveBands`](../../cmd/evener-hub/frontend/src/shell/rail/liveBands.ts)
combines Live and Needs you by session ref. It splits `waiting` rows out of the
[TypeScript model's](../../appwire-client/typescript/state/navigation/liveAttention.ts)
Working band, then sorts **each** group by **Newest created** (the default)
or **Recent activity**. That choice changes the order you see, including
the order of failures. **Next needs you** still follows the hub's queue.

- **Needs you** includes failures, questions, requests for a free-form
  reply, approvals, restarts, and warnings that call for attention. The
  queue pages independently of Live. Its **+N older** control sits inside
  the fold and adds nothing to the session count. Even a row from Live
  alone can create that fold. Only when no Needs you band renders does
  **Needs you · +N older** appear after the bands. A failed read leaves
  loaded rows in place, shows an error, and lets you retry with the same
  control. The queue can include a session
  the rail files as archived by age: the tier never decays, and Next needs you
  walks these rows in the hub's needs-you order. When both sections supply a
  session, the rail uses its Needs you copy.

  The web sidebar badge counts the queue, including failures. With a
  current manifest, [`selectNeedsYouCount`](../../appwire-client/typescript/state/navigation/selectors.ts)
  reads the section count when present. Without a usable manifest it
  counts loaded rows from the current generation on pages free of errors.
  The hub also reports an attention summary. That summary counts failures
  separately under `error`.
- **Working** holds the sessions whose own turn is active (the phone floats a
  may-be-stuck one to the top), unless a higher priority condition such
  as an approval blocks the turn. It also includes warnings with a wake
  source unless a question, awaited reply, or approval blocks the warning.
- **Waiting** means the turn ended and a job, delegate, or watch can wake
  the session. The working dot appears only when the row lists at least
  one running subagent. Even a wait on a child can lack the dot if the
  hub reports only that a wake is pending. Entering Waiting sends no alert.
- **Idle** includes sessions at rest with nothing armed. The web rail also
  sorts unavailable Live rows into Idle. The shared classifier gives
  offline, ended, and never-loaded sessions no band of their own.

For an offline host, the hub retains the last reported states and marks
the rows offline. They contribute no attention to the project. The
rail withholds Rename and Shut down until the host returns.

Live groups sessions by attention in every Organize-by mode. Host
grouping applies to the Hosts/Projects section below it. Each Live row
shows a title, a reason, and metadata with the status, age, and project.
An offline row names its host. When Live spans hosts, the rail assumes
the local host if present, otherwise the most common host, and labels rows
on other hosts.

[`whyLine`](../../appwire-client/typescript/state/navigation/liveAttention.ts)
gives a usage-limit wait priority. For a waiting session it otherwise names
running subagents, the job's intent or command, or armed watches, in that
order. With no detail it says **Waiting**. A separate unread mark tells the
reader about new replies. It has no bearing on which band holds the row.

On desktop, [Alt+Shift+Left and Alt+Shift+Right](../web-ui/keybindings.md#live-session-navigation)
cycle through Live in band order, including rows in closed folds.
[Reveal](../../cmd/evener-hub/frontend/src/shell/rail/useRailReveal.ts)
scrolls to an already visible copy. If none is visible, it checks loaded
project rows before expanding a Live fold such as Waiting.

While a row's dialog is open,
[`holdLiveBands`](../../cmd/evener-hub/frontend/src/shell/rail/liveBands.ts)
keeps existing rows in place, updates their facts, and retains missing
rows until the dialog closes. A row moves between groups without
animation. The [tree](../../cmd/evener-hub/frontend/src/widgets/tree/index.tsx)
restores keyboard focus to a moved row if it remains visible. If a closed
fold hides the focused row, focus falls back to the first visible item.
A ref already present from Needs you keeps its identity when its Live
page arrives.

### Waiting on the iPhone Board

The Board calls its idle section **Recent**. The Board omits empty
sections. When at least two destinations have content,
[`BoardIndex`](../../ios/Packages/EvenerUI/Sources/EvenerUI/Board/BoardIndex.swift)
shows counts and shortcuts inline or under **Sections**. A `+` on
Working, Waiting, or Recent means more Live pages remain. Reaching
the end of the Live list requests the next page.

[`BoardClassifier.bands`](../../ios/Packages/EvenerKit/Sources/EvenerCore/Board/BoardRow.swift)
takes the first copy per ref, Live first, with separate [approval
reconciliation](session-activity.md#navigation-session-status). It floats
possibly stuck rows to the top of Working and otherwise preserves input
order there. Waiting and Recent each show the latest turn end first,
falling back to the last update and breaking ties by ref. Unavailable
Live rows follow the sorted Recent rows. The Needs you deck shows cards,
so a failure that has recovered can leave the deck.

Include Waiting in row lookup, previous and next navigation, and the
[session event scan](../../ios/Packages/EvenerKit/Sources/EvenerCore/Notifications/SessionEvents.swift).
[`ConversationRefresher`](../../ios/Packages/EvenerKit/Sources/EvenerCore/App/ConversationRefresher.swift)
checks all four groups in order, newest activity first within each.
Needs you and Working have first claim on live subscriptions. Waiting
takes the places left. In each priority group, keep existing subscriptions
first and fill vacancies by most recent activity.

When changing these groups, exercise a list with only Waiting and a list
without it. Move a session into and out of Waiting. Check the fold, count,
unread mark, keyboard order, focus, and reveal path. On macOS, run
[the EvenerKit tests](../../ios/scripts/test-kit.sh) for Board membership,
lookup, conversation refresh, and session events. Keep the shared
three-band API intact. Splitting the group is a display choice. It
requires no new AppWire field, Cadence state, widget, or alert.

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
so an image-only or selection-only draft keeps Send in the slot. The
iPhone app decides its own slot in
[`ComposerBar`](../../ios/Packages/EvenerUI/Sources/EvenerUI/Composer/ComposerBar.swift).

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
Service availability is a client-specific gate, not a shared one: the iPhone
app passes whether its connection is up (`serviceReady` in
[`SessionScope.retryEligibility`](../../ios/Packages/EvenerKit/Sources/EvenerCore/App/SessionScope.swift)),
so a disconnected session offers no Retry, while the browser reports the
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

The iPhone app has the same open-at-unread preference
([`openAtUnread`](../../ios/Packages/EvenerKit/Sources/EvenerCore/App/AppSettings.swift)),
on by default there; a pending question or approval still wins. The web's default is off, because the web reader already has the jump
pill at the live end.

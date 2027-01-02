# Attention navigation

Use **Needs you** to work through the hub's queue. Use the Live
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

## Live Project Managers

A live [Project Manager](../automation.md#manager-sessions) leads its class in
every navigation list. The role comes from the row's immutable start-time bits:
`manager` and `project_manager` must both be set. Global Managers (`manager`
without `project_manager`), past sessions and ended rows keep ordinary order.
Idle counts as live: a row is live when the live set names it by ID or
canonical ref and its normalized state is not ended. Priority does not change
membership; a row stays only in the tiers, bands, Live and pin sections that
already hold it.

The hub applies this order before slicing pages: project tiers (`current` and
`recent`, including projects coalesced across hosts), Live, Needs you and
named pin sections. Live Project Managers come first, in the existing order
within their class; the remaining rows keep the existing order within theirs.
Needs you keeps its failure, request and warning/restart bands and
oldest-first alert order; pins keep their activity order; projects keep the
chosen Newest created or Recent activity order. Both date preferences remain
effective within each class, including among multiple live Project Managers.
Paging continuation counts from the prioritized order, so a live Project
Manager is never pushed to a later page, and the remaining rows follow without
gaps or duplicates. Shared hubcore alert order and source slices stay
unchanged.

Client sorting keeps the same priority: live Project Managers lead each
sorted list or band before the chosen date preference applies, and the
preference orders rows within each class.

## Live bands on the rail

The web rail groups loaded sessions under **Needs you**, **Working**,
**Waiting**, and **Idle**, in that order. Each nonempty group has a count
and a fold. Folds start open and remember when you close them. Waiting has
its own keyboard stop even when it's the only group.

[`railLiveBands`](../../cmd/evener-hub/frontend/src/shell/rail/liveBands.ts)
combines Live and Needs you by session ref. It splits `waiting` rows out of the
[TypeScript model's](../../appwire-client/typescript/state/navigation/liveAttention.ts)
Working band, then sorts **each** group by **Newest created** (the default)
or **Recent activity**, keeping live Project Managers ahead of that
preference and applying it within each class. That choice changes the order
you see, including the order of failures. **Needs you** follows the same
Sessions list preference for loaded destinations, with live Project Managers
first. The hub still determines membership and which rows arrive on each
page, placing live Project Managers first before paging. Loading another
page can change where an ordinary session falls in the browser's sorted list.

Use the plain **+N older** row below the bands to load the next Live page.
It can bring in more Working, Waiting, and Idle sessions. Needs you has
its own paging control. Both can appear at once.

- **Needs you** includes failures, questions, requests for a free-form
  reply, approvals, restarts, and warnings that call for attention. Live
  Project Managers lead the queue; its existing bands and oldest-first order
  remain behind them. The queue pages independently of Live. Its **+N older**
  control sits inside the fold and adds nothing to the session count. Even a
  row from Live alone can create that fold. Only when no Needs you band
  renders does **Needs you · +N older** appear after the bands. A failed read
  leaves loaded rows in place, shows an error, and lets you retry with the
  same control. Aging out of Live does not remove a session from Needs you.
  When both sections supply a session, the rail uses its Needs you copy.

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
grouping applies to the Hosts/Projects section below it. The session list
style applies to both sections. Compact rows pair the title with the host
or age, then activity with the project. Three-line rows place the age,
project and host below the activity.
An offline row names its host. When Live spans hosts, the rail assumes
the local host if present, otherwise the most common host, and labels rows
on other hosts.


[`whyLine`](../../appwire-client/typescript/state/navigation/liveAttention.ts)
gives a usage-limit wait priority. For a waiting session it otherwise names
running subagents, the job's intent or command, or armed watches, in that
order. With no detail it says **Waiting**. The unread mark signals
unseen activity. Even a quiet turn that ends without a reply can
[set the mark](../../cmd/evener-hub/internal/hubcore/session_seen.go).
It has no bearing on which band holds the row.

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

The iPhone Board's
[`filters`](../../ios/Packages/EvenerUI/Sources/EvenerUI/Board/BoardIndex.swift)
show counts for All, Needs you, Working, Waiting and Idle. Choosing a band
limits the list to that band. All restores the groups, pins and projects.
Search is independent of the filter. A `+` means the count is a lower bound.
Working, Waiting and Idle depend on Live pages. Needs you loads separately.
All depends on both. Reaching the end requests the next Live page even
when no loaded row matches. After a failed page read, the Board refreshes
through that page automatically. Rows restored from disk remain usable,
but Live counts stay lower bounds until a fresh read confirms the end.

[`BoardClassifier.bands`](../../ios/Packages/EvenerKit/Sources/EvenerCore/Board/BoardRow.swift)
takes the first copy per ref, Live first, with separate [approval
reconciliation](session-activity.md#navigation-session-status). Within
each band the Board puts live Project Managers first, then uses the saved Live
order within each class: newest creation first by default, or most recent
activity first. Unavailable Live rows appear in Idle. A recovered failure can
leave Needs you.

The [iPhone Needs you queue](../../ios/Packages/EvenerKit/Sources/EvenerCore/App/NeedsYouDeck.swift)
follows that same order, including failures, with live Project Managers first.
A later Needs you page can insert an ordinary session anywhere in its class
order. The Board lets people open loaded rows immediately and reports an
empty queue only after the last page.
Next (including the shortcut and palette) and **Skip for now** wait for the last Needs you
page, wrap at the end and never reopen the current session.
**Skip for now** changes the visible conversation without
submitting an answer, approval or external harness permission. The open
hub retains unfinished answers for that session and question, separate
from its message draft.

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

## Needs you

Press **Needs you** to advance through Needs you, or use the down
chevron to choose a destination. See [the queue control](../web-ui/README.md#needs-you)
for keyboard and touch behavior.

[ConversationBody](../../cmd/evener-hub/frontend/src/panes/session/ConversationBody.tsx)
lets the transcript scroll beside the control. It shares the desktop task or
goal row when present and stays in the footer in an empty
conversation. On desktop it stays with the main conversation when focus
moves to a file or agent beside it. On a phone it follows the visible
conversation, including a linked session above the one retained for Back.
A mobile agent inspector has no queue control. The down arrow over the
transcript scrolls to the latest content within the same conversation.

Check these conditions when the button disappears.

1. The focused reader must be free of IME composition, a pending question,
   an approval, and an external harness permission request. Focus in the
   composer and draft text alone keep the control available.
2. The controller blocks during an open palette or a modal in the main
   document or the focused reader's document. A dialog in an unfocused
   popout falls outside that check.
3. [`nextNeedsYouVisible`](../../cmd/evener-hub/frontend/src/panes/session/NextNeedsYou.tsx)
   needs a selectable successor or a reason to page. In the second case
   `canLoadMore` must be true and either `remaining` must be positive
   or the controller must hold a row for another session. A cold read
   or a failed read without those signals leaves the button hidden.
   Check the keyboard shortcut or the palette even if the button is absent.

## Controller ownership

[`NeedsYouProvider`](../../cmd/evener-hub/frontend/src/shell/NeedsYouProvider.tsx)
constructs one [controller](../../cmd/evener-hub/frontend/src/shell/needsYouActions.ts)
above the desktop and phone hosts. The first subscriber starts observation.
If React discards a render, the unused controller has no subscriptions to
leak. The provider replaces a disposed controller on a StrictMode remount.
Disposal releases subscriptions, the popstate listener, and modal observation.

The default Mod+J shortcut, footer button, and palette command share
`runNext`. The browser deduplicates loaded rows by ref and sorts them
using the Sessions preference. The hub determines page membership.
Start at the first row if the current session is absent. Otherwise advance one row and wrap at the end. A lone
current session has no successor. While more rows remain, the last loaded
row has no known successor. Wrapping there would skip sessions.

### Paging and failed reads

- [`selectSectionCanDemand`](../../appwire-client/typescript/state/navigation/selectors.ts)
  uses the manifest count only until a visible page settles. Before
  that, an unknown count or a count larger than the loaded list allows
  demand. A settled response with no data counts. The last visible
  page with data supplies `remaining`. If no rows remain and no page
  failed, an outdated manifest total cannot reopen a finished queue,
  even if two pages overlap.
- A failed page or positive remaining count permits demand. A populated
  page loading again also keeps `canLoadMore` true. The floating list
  disables **Load more** while the controller is loading.
- If the next ref is missing or unavailable, Next can request one page
  and recalculate. Demand retries the earliest visible failed page at
  its original offset and limit before advancing. **Load more** requests
  a page without navigating. Fresh rows on other pages stay selectable.
- A press on a named session stays bound to that session through a
  refresh or retry. If it disappears, the reader stays put until the
  next press.

### Stale choices

The first page by offset containing a ref determines its availability.
The controller publishes `selectable` and `refreshState` for each choice.
An error means `failed`, a stale page means `refreshing`, and a missing
page prevents selection even without a reason. A change of refresh state
alone must reach subscribers. Both the list and the empty-query palette
expose unavailable rows with `aria-disabled` and the reason, when known,
in `data-refresh-state`.

The floating list omits the current session. The palette can include it.
The [palette](../../cmd/evener-hub/frontend/src/shell/palette/CommandPalette.tsx)
checks the rendered choice and reads the latest snapshot before closing.
A stale page at that point leaves the palette open. For an available row
it closes, waits for the controller to unblock, and checks again. If the
page went stale in between, the palette stays closed and the reader stays
put. The controller verifies membership and page freshness and refuses
to reopen the current session.

### Cancel a pending action

A later action, browser history traversal, route change, new navigation
client generation, or change of focused reader can invalidate a pending
Next. Check the session binding and thread instance as well as the pane
ID. Clear can replace the thread under the same route. A palette or
modal transition also cancels a pending Next. When the control disappears
from a still-focused reader, `ConversationBody` cancels pending navigation.

A palette action waiting for its own dialog to close has a separate
lifetime. Any workspace write, even a host change, can cancel it.
A new palette opening, a newer modal, a client generation or route
change, browser traversal, or unmount also discards it. A late reply
may refresh the queue without moving the reader.

## Hops and retention

[`openAttentionSession`](../../cmd/evener-hub/frontend/src/shell/attentionHistory.ts)
records the destination in browser history. With a focused pane it
also records the departure. Each distinct jump gets a step. Back and
Forward can restore a reader even when two entries share a URL.

- [Placement](../../cmd/evener-hub/frontend/src/shell/attentionPlacement.ts)
  focuses an already presented target in place. To open another target
  from a focused pane, it parks that pane and fills its slot with a
  parked or new destination. Independent panes keep their places.
- Without a focused origin, opening a target that is not on display
  calls [`replacePrimary`](../../cmd/evener-hub/frontend/src/shell/workspace.ts).
  This clears the other panes. Back has no departure binding to restore.
- Parking preserves the reader, its transcript position, structured draft,
  staged images, and pending attachment work. The history entry points
  to the live objects. It stores no second copy. Separate views of one
  session do not synchronize drafts live. Restoring a reader promises
  neither caret position nor text selection across editor remounts.
- Check the runtime generation, URL, placement revision, pane lifetime,
  requested ref, and read view before restoring a conversation. A drill
  in a cascade refreshes the current entry. A change between desktop
  and phone hosts can keep the same reader. Explicit Close invalidates
  the affected binding. Discarding Forward history releases parked panes
  that no remaining entry needs. Reload loses runtime bindings. Never
  rely on reload to restore attachment bytes.

### Phone toolbar Back

In the web phone layout, toolbar Back can perform a local return.
[`StackHost`](../../cmd/evener-hub/frontend/src/shell/mobile/StackHost.tsx)
can defer to a pane's own Back action. In its conversation handler it
dismisses a cascade first. For an ordinary session owned by the current
attention entry it can use browser Back when the immediate predecessor
has a valid binding. Otherwise it looks for a previous presented pane,
then a retained parent where applicable, and falls back to Welcome.
A top-level session with no return path can hide the button.

When a local return opens Welcome from a session route, the phone host
publishes `/`. [`AppShell`](../../cmd/evener-hub/frontend/src/shell/AppShell.tsx)
skips an effect whose captured pathname no longer matches the address
bar. Reopening the session from the previous render would push spurious
history entries. The phone host waits while actual route placement is
deferred, so a temporary Welcome pane cannot overwrite a pending deep link.

### Verify navigation changes

Use the real controller and scripted client. Exercise a cold queue,
overlapping pages with an inflated manifest count, failure and retry,
and a page that goes stale between render and activation. Keep the list
mounted with a populated retry or a failed page. A click on a detached
row proves nothing. Check initial focus, refusal, recovery, and navigation
through both Enter and click. Observe route pushes and replacements.
An ordinary return to Welcome from a different path should push `/` once.
A successful attention Back traverses history without adding an entry.

Try Next twice, then Back and Forward. Check reader identity, draft
contents, staged image bytes, a pending attachment, scroll position, and
unrelated panes. Include a secondary origin, a cascade, a visible target,
a host swap, and explicit Close. Leave and return during a pending read.
Confirm that reconnecting after a later page cannot steal focus.

At widths of 320, 390, 700, 899, 900, 1024, and 1400 CSS pixels, check
long titles, list bounds, keyboard resize, hold cancellation, and the
click after a hold. Confirm that Send and Stop remain reachable and that
the last message clears the footer and the floating scroll button.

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

# Browser data flows

A pane, a cached conversation and a subscription have different lifetimes.
To trace work, start with the **owner** that asks for data. Follow its read to
both the browser store and the hub, then check what keeps that read current.
For example, a session can appear from disk while the hub sends the latest
history window. A second pane can join that session without another read.

```mermaid
flowchart LR
    UI[Routes, panes and controls] -->|claims and actions| Stores[Browser stores]
    Stores -->|selectors and display turns| UI
    Stores <-->|preferences and drafts| Local[Web Storage]
    Stores <-->|history cache and outbox| DB[IndexedDB]
    Stores <-->|peer notices| Tabs[Other tabs]
    Stores <-->|reads, writes and events| Client[Shared AppWire client]
    Client <-->|WebSocket| Hub[Hub]
    UI <-->|HTTP shell, files and images| Hub
    Hub <-->|routing and subscriptions| Source[Local daemon or remote hub]
    Hub <-->|navigation and saved reads| Index[Roster and indexes]
```

## Opening a workspace

- **Address and authorization.** The page origin selects the controller hub.
  Its [HTTP handler](../../cmd/evener-hub/web.go) serves the app at deep links
  as well as `/`. With authentication enabled, [a sign-in link](../../cmd/evener-hub/internal/hubedge/sign_in_code.go)
  sets an HttpOnly cookie and redirects. The links from the terminal and from
  Settings are `/auth/code/<code>`: fetching one shows a page with a button, and
  pressing it uses the code, which works once within ten minutes and not after a
  hub restart or once the browser that made it is signed out. [`/auth/<token>`](../../cmd/evener-hub/internal/hubedge/auth_token.go)
  links from older hubs sign in directly every time. A link shown for phone
  pairing holds [a secret made for one device](../../cmd/evener-hub/internal/hubedge/device_secret.go)
  instead. Its first use starts that device's sign-in, which every later use of
  the link shares. Unused, it works for 30 days, unless the browser that made it
  is signed out first. The cookie holds a random secret of that browser's own,
  never the hub token, and lasts a year from its last request. The hub keeps [each signed-in browser and paired device](../../cmd/evener-hub/internal/hubedge/browser_sessions.go)'s
  secret as a hash in `browser-sessions.json` beside `auth-token`, so sign-in
  survives hub restarts and upgrades. Replacing the hub token signs every
  browser and device out. A cookie that still holds the hub token is swapped for a
  secret of the browser's own on its next request. A browser that opens a
  sign-in link while signed in keeps its session.
  `/manifest.webmanifest` gives an installed app a `start_url` link holding the
  installing browser's own secret, so the app shares that browser's session
  even with a cookie jar of its own. The manifest's fixed `id` keeps it the
  same installed app when that link changes. Installed apps whose saved link holds the
  hub token still sign in with it and get their own session. The
  browser supplies the cookie on protected HTTP requests and the WebSocket
  upgrade. Host pickers route work through that same controller.
- **Placement.** [AppShell](../../cmd/evener-hub/frontend/src/shell/AppShell.tsx)
  initializes display preferences and notifications. Routes, browser history
  and pane actions update the [workspace](../../cmd/evener-hub/frontend/src/shell/workspace.ts):
  pane identities, parameters, focus, slots and document bindings. `DockHost`
  restores layout from local storage. Dockview popouts share the workspace;
  new tabs boot their own. `StackHost` owns the mobile stack.
  [Session shortcuts](../web-ui/keybindings.md#session-pane-cycling)
  use an in-memory list of routes visited since page load. The first
  navigation from a session records its initial URL alongside the destination.
  AppShell sets `data-workspace-viewport` on the document root before panels
  measure their layout. The workspace and the portaled Sessions drawer use
  that same committed viewport. A streaming transcript update cannot change
  the host by adding or removing a descendant.
- **Connection.** [useBrowserConnection](../../cmd/evener-hub/frontend/src/shell/useBrowserConnection.ts)
  binds navigation and starts background transcripts. [AppwireClient](../../appwire-client/typescript/client.ts)
  dials `/rpc` on this origin, correlates replies and fans out notifications.
  Each `initialize`/`initialized` handshake publishes server identity and features
  with the ready connection. A failed heartbeat, a transport loss and a first
  connection that fails all go to the client's one reconnect backoff, so a page
  opened while its hub is away connects by itself when the hub is back. The
  backoff has no limit of attempts or time. Opening the socket and the handshake
  each have the 30-second request deadline; a dial that passes one closes its
  socket and returns to the backoff. A protocol refusal closes the client.
  [browserClient](../../cmd/evener-hub/frontend/src/shell/browserClient.ts) builds
  the client and tells it how the page is used. Pauses grow to five seconds while
  the page or a window with one of its panes is visible, and to one minute while
  all are hidden. When the network returns, the page gets the focus or one of
  its windows becomes visible, the waiting client dials at once; it never has
  two attempts in flight.
  Stores revalidate their reads and subscriptions. A client replacement retires the old bindings. [ConnectionBanner](../../cmd/evener-hub/frontend/src/shell/ConnectionBanner.tsx)
  explains a connection that stays away. It probes `/` for authorization and
  missing web assets on close, and every ten seconds while a redial stalls and
  the page is visible. It can start a new client for a closed one.
- **Routing.** [Hub RPC](../../cmd/evener-hub/app_rpc.go) routes by source to a
  local owner or [connected host](remote-sessions.md). Keep the requested,
  source-qualified `ref` as the view and subscription key. Use the returned
  session, instance and generation to identify the work: Clear can change the
  session behind a stable ref. Reading saved work does not resume the daemon.

## Finding a session

The rail, reveal and attention controls share the [navigation store](../../appwire-client/typescript/state/navigation/store.ts).
It keeps the manifest, Live and Needs You sections, pin and project pages and
locations in memory. Expansion persists locally. `evener/navigation/read`
asks the [hub](../../cmd/evener-hub/app_navigation.go) for a shallow projection
of the roster, saved metadata and organization decisions. A valid base allows
conditional replies. A known root opens while [location lookup](../internals/evener-hub-web-routing.md#navigation-identity-and-mutations)
confirms placement. A child waits for its owner. [Archived lists](../../appwire-client/typescript/archivedListStore.ts)
have separate cursor reads and reset on connection replacement or recovery.
A change inside an archived session leaves its project's archived count as it
was, so an invalidation that names a project marks its loaded archived lists
stale. The rail rereads a stale list it holds, one request at a time with the
revision it has: the loaded rows stay until the answer arrives, at the depth the
reader had paged to. A list marked while it is being read is read once more.

The [browser demo](../../cmd/evener-hub/frontend/src/dev/fixtureHub.ts) records
the same activity time on a thread and its summary whenever a turn changes.
It preserves creation time and refreshes Live and Projects together.
The opening read and playback updates share a history identity. Each step sends
only changed items, so the reader merges them without rereading the thread.
A change of history identity still triggers a fresh read.

The [rail](../../cmd/evener-hub/frontend/src/shell/rail/railResources.ts)
groups loaded project pages once per projection. Each catalog keeps the first
entry for a project. A project can reuse its rows while its inputs stay the same.

`evener/navigation/invalidated` refreshes matching resources. Because targets
omit individual refs, the [revalidator](../../appwire-client/typescript/state/navigation/revalidator.ts)
also refreshes every **active** location. A route, visible session pane,
pending reveal, one-shot lookup or mutation awaiting confirmation can share
the same placement. The [conversation pane](../../cmd/evener-hub/frontend/src/panes/session/ConversationBody.tsx)
keeps it while a pending question replaces the composer menu. The last
owner releases it. A later visit checks for moves
and deletions. A sequence gap or an advanced sequence on reconnect refreshes all
loaded keys. A new generation starts over. At the same sequence the store
retries stale and failed resources.
The hub's list of pin sections decides which sections exist. Once every page of
that list has been read, the store drops the rows it holds for a section the
list leaves out and no longer asks for them. A list that failed, was not read or
has more pages says nothing about the sections it does not name, so their rows
are kept.
[Rail actions](../../cmd/evener-hub/frontend/src/shell/rail/actions.ts) reconcile
pins, archives and deletions with hub replies and invalidations. A successful
session archive reply confirms the write. An empty target list does not mean
the sidebar is current. A broadcast can arrive before the reply or while the
browser checks the session's location. Before updating the cached archive flag,
the browser waits for that location and any visible rows still refreshing for
the session. A project archive can override a session restore. One
deadline covers confirmation, even if new broadcasts restart individual
reads. A deferred, failed or timed-out refresh releases the temporary hide
and leaves the cache alone. The sidebar can catch up on a later invalidation
or reconnect without repeating the write.

The rail shows a confirmed change, such as a new pin, before its refresh lands.
If the refresh fails, the change stays shown until the hub's lists it affects
have been read again. Then the rail shows what the hub answers, even when the
hub no longer has the change.

Navigation rows carry status and tallies. Opening a project does not request
its sessions' activity collections.

**The palette searches the open session and the hub separately.**
The [palette](../../cmd/evener-hub/frontend/src/shell/palette/CommandPalette.tsx)
filters local commands and scans loaded text, including resident bodies.
For this scan, double quotes become word boundaries. The palette looks for
a case-insensitive substring after normalizing whitespace. **Search older
messages in this session** pages through a private window. Editing the
query starts again at the live tail without moving the pane.

With a ready connection and nonblank search text, the palette waits
150 ms before sending the trimmed query to
[`evener/search`](../internals/session-search.md). A token and the query
guard against late replies. A metadata match can come from a live title,
ID, saved name, opening prompt, or working directory. Message search
requires all word prefixes in one message. Quoted words must be whole,
adjacent, and in order. Punctuation between words can produce a hub hit
that the local scan misses.

The palette groups Live and Past hits by family. It adds the newest
matching message snippet to a listed session by qualified ref. It puts
the remaining matches in **Found in messages**, preserving hub order.
It skips a separate message row for the focused session when **In
session** or Find offers a local match. Selecting a hub result opens
the session. A local match opens Find if it can show the item in the
active transcript. Otherwise selecting the row just closes the palette.

In-session [Find](history-content.md#two-phase-find)
scans loaded previews and resident text locally. Stepping through matches
reads omitted bodies in order. Older can fetch more history. Newer searches
cached pages even when the current page has no match. When scrolling pushes
the selected match out of the loaded window, Find clears the selection and
keeps the query open. A refresh restores the selected match if it still
exists. Changing the query or closing Find cancels the sweep and releases
its match pin.

## Who holds a conversation?

[threadsStore](../../cmd/evener-hub/frontend/src/stores/threads.ts) keeps
canonical `threads` and independent `watchedThreads` projections. Count
[owners](../../cmd/evener-hub/frontend/src/stores/threadOwners.ts) by ref,
not by visible tab. Several paths can request the same conversation:

| Trigger | Work and lifetime |
| --- | --- |
| Mounted reader | [useThreadClaim](../../cmd/evener-hub/frontend/src/stores/useThreadModel.ts) starts `ensureThread` when ready and releases on unmount. A disconnected first open can preview disk. A started claim survives disconnect. Pane handoff overlaps claims. About, Links, Tasks, session panels and session-bound document views can also claim a thread. |
| Live roster | [Background transcripts](../../cmd/evener-hub/frontend/src/stores/backgroundTranscripts.ts) sweep Live pages even outside the rail, walking children for live rows of kind `session` whose host is within reach. A partial sweep can add holds. Only a complete, current, single-revision sweep can remove absent refs. Incomplete sweeps retry. Shell disposal releases pages and holds. |
| Delegate quotes | An expanded [delegate card](../../cmd/evener-hub/frontend/src/panes/session/transcript/tools/subagentModule.tsx) in view in a visible pane and tab watches the child with turns. Hiding or collapsing releases its watch, retaining recent quotes. A preview adds none. The watch path distinguishes lean reads from reads with turns. |
| Temporary or pending work | Older paging holds history until the operation settles. Pending mutations can pin a ref after panes close. Recovery Send claims its destination. A dirty note can retain a reader. Final release rechecks ownership before dropping the model. |
| Activity alone | A scoped observer can establish membership with `includeTurns: false`. A later conversation read still needs turns. |

**Membership and data reads.** [ThreadSubscriptionLease](../../appwire-client/typescript/threadSubscription.ts)
shares membership per client and ref. The first acquisition reads with
`subscribe: true, replaceSubscription: false`. Concurrent owners wait for
that transition. If the source refuses only the outline view or held snapshot
the acquiring read asked for, they subscribe on their own account, so activity
still loads. Subsequent `read` calls request their own data with
`subscribe: false`; `ensure` can reuse membership alone. On resync, session
and subtree activity share one pending `refreshMetadata` read. A new resync
requires a fresh read, and each scope still owns its activity pages and retries.
Last release sends
`thread/unsubscribe` on the ready connection. The [hub relay](../../cmd/evener-hub/app_relay_read.go)
shares an [upstream connection](../internals/evener-hub-web-routing.md#session-snapshot-and-live-delivery)
across a root and its descendants. The relay orders notifications around
snapshot capture. Each downstream ref keeps its own subscription and replies.
Requests that need a relay another request is starting wait for it. When that
request is withdrawn, its client leaves, or a deletion refuses it before it
subscribes, they start the relay themselves; only a refusal by the source reaches
all of them.

### Targeted refresh

The [hub relay](../internals/hub-relay.md#recover-a-broken-connection) can lose
its upstream feed while the browser socket stays ready. Treat
`evener/thread/resync` as a request to read the named ref again. The notice
doesn't supply the missing events. Refreshing the sidebar alone can leave the
session marked closed even as new events arrive.

[handleNotification](../../cmd/evener-hub/frontend/src/stores/threads.ts)
sends the hint straight to `handleReady`. It closes that ref's mutation
dispatch gate and checks the ordinary reader and watch owners independently.
An unowned ref gains no reader. A watch requests turns only if needed.
A second hint can replace a pending read even on the same connection.

Apply the [history response](#from-recorded-history-to-pixels) and replay
eligible buffered events. Check the client, epoch, and current attempt before
publishing. A superseded reply cannot restore an old daemon's state. On a
failed refresh the previous model can stay visible while its owner retries.
Don't infer permission to send from the cached view.

### Saved and remote sessions

A client that opens a stopped session subscribes to saved history, which no
daemon feeds. When the hub [resumes a session](../../cmd/evener-hub/app_threadlifecycle.go),
whether for somebody's message, setting or goal, for a schedule or after a hub
start, it sends every subscriber of the session `evener/thread/resync`, and the
client's re-read subscribes it to the new daemon. The subscribers of a delegate
get that signal [once the daemon serves the delegate](session-activity.md). It
does not matter whether the client that asked for the daemon lost its connection
before the daemon was ready, or whether the hub replaced a daemon that was
retiring. The hub does not subscribe on a client's behalf, because a daemon
takes a subscription for somebody who can answer an approval.

A session of a remote host is read first and subscribed when the answer is in.
What the host sent meanwhile is in neither the answer nor a later frame, so a
client that joins a [running relay](../../cmd/evener-hub/app_relay_start.go)
after missing any of it gets `evener/thread/resync` as its first frame. The
other subscribers missed nothing and get none. The answer of a read can also
arrive behind updates that are newer than it. The page
[keeps those updates](history-content.md#outline-history-reads), on screen and in
its saved outline.

A read can also overtake changes of the queue that were sent before it. A
`thread/queueChanged` with a lower revision than the queue held for the same
thread does not replace it, so a waiting message stays on screen. A Clear starts
a new thread with a new queue.

A session whose daemon speaks another protocol is read from saved history, and
that read withholds every action. When that daemon is gone, by a forced shutdown,
an exit or a crash, or a daemon of the hub's own version serves the session
instead, the hub sends the same resync to the readers of the session and of its
delegates.

A hub that relays a session of a remote host is a subscriber of that host's
hub, and its clients' re-reads reach the host as snapshots. Its
[remote source](../../cmd/evener-hub/internal/appsource/remote_hub_subscription.go)
therefore answers a resync of the host's hub itself: it repeats its own
subscribed read, then passes the resync on. A resync that a daemon sent goes
straight through, because the subscription it arrived on is intact. When the
repeated read fails, the hub's relay attaches to the host anew and sends its
clients a resync for that.

`evener/delegate/updated` can reach the root thread without a child watch.
The [activity store](../../appwire-client/typescript/sessionActivityStore.ts)
can merge the pushed row for an eligible source and generation. Otherwise an
activity invalidation refreshes the collection. Neither supplies child history.

**Warm and cold opens.** An intact model with continuous Live coverage opens
without a history request or disk lookup. A new reader promotes queued work
or joins a pending read for the same conversation. A subscription alone says
nothing about which messages arrived. A cached preview still needs confirmation
before it can authorize a send, even if activity is already subscribed.
[Transcript residency](../../cmd/evener-hub/frontend/src/stores/transcriptResidency.ts)
paces offscreen reads. Foreground and independent watched reads need not wait
for the background queue.

## From recorded history to pixels

1. **Choose the history to confirm.** `readThreadHydration` prefers usable
   history in memory. On a cold open it shares one outline lookup with the
   offline preview. Once connected it allows up to 50 ms for that lookup and
   validation, including time spent waiting before a pane joins. IndexedDB
   reads the newest 40 outline items. Only a validated range with a matching
   tail supplies a `heldSnapshot`. The source can confirm
   those rows, send changes or replace the window. Readers keep their offline
   scrollback when the source confirms the preview or sends a delta. A
   replacement retires those pages. A miss, error or timeout
   starts a latest-page request without a snapshot. A late hit can fill a
   still-empty pane while the request is pending. It cannot change the
   request, authorize a send or overwrite the answer.
   The read that follows a refused older cursor names no snapshot either, so its
   window brings a new cursor; it merges into the rows held in memory and in the
   cache. See [older pages](history-content.md#older-pages-after-a-re-read).
   The [IndexedDB adapter](../../cmd/evener-hub/frontend/src/stores/indexedDBTranscriptCache.ts)
   uses read-only transactions for both foreground and background lookups.
   They can overlap other readers but still wait for earlier writers. A blocked
   upgrade fails the lookup promptly. A timed-out read aborts its own transaction
   without closing the connection under other readers.
2. **Serve the read.** The client uses `evener/thread/history/read` and its
   `turns/list` counterpart. A typed method-not-found switches that connection
   to `thread/read` and `thread/turns/list`. Outline peers return slim rows;
   unsupported outlines fall back to full items for that ref. The hub uses
   [live history](../../server/history_read.go) or a [saved index](../../internal/transcriptindex).
   Ordinary windows replace their ranges. Saved fallback after a failed or
   empty live read adds evidence without erasing held history. A stale held
   snapshot causes a retry without it. See [serving facts](history-content.md#serving-facts-and-status-comparison).
   The [hub dispatcher](../../internal/appserver/dispatch.go) admits 16 concurrent
   slow reads per connection. A slow read that arrives while the slots are occupied
   waits outside the ordered worker, so later ordered requests, including writes,
   keep dispatching; once the bounded wait backlog is full the worker waits for a
   slot as backpressure. A browser timeout stops the caller waiting; it does not
   cancel a history read on the hub. After 30 seconds the hub logs a single
   [snapshot of the occupied slots](../internals/evener-hub-web-routing.md#stalled-reads).
3. **Merge and publish.** The store checks ownership and generation, replays
   notifications across the read's snapshot boundary and publishes the model.
   For an agent-started session, the shared client validates the opening
   input's `agentRef` and `agentSessionId` and keeps the task text verbatim.
   For remote sessions, the hub qualifies `agentRef` with the source ID in
   pending mutations, live updates and history reads. It leaves the sending
   instance's `agentSessionId` unchanged.
   The transcript identifies the starting agent in the speaker header,
   separate from the task body. It reads the sender from `PendingMutation.actor`
   while the opening turn is pending and from the history item once recorded.
   The [model-only frame](history-content.md#request-only-frame-escaping)
   stays out of browser history.
   An answer of whole rows, as a daemon without outline history sends it, names
   only its latest page. Updates that arrived during the read still refresh the
   older rows the page holds. A read that fails or is replaced leaves them to the
   next one. Row versions decide, so no row returns to an older state.
   The [history merge](../../appwire-client/typescript/transcriptHistory.ts)
   stops at the first matching item for a single update. A second lookup in
   the same turn builds an identity index for the rest of the merge. Display
   order stays separate from identity.
   A resync or gap can request another read. A superseded reply cannot
   authorize a cache write. `history/updated` publishes a
   recorded replacement before `overlay/end` retires its live preview.
   [Overlay notices](history-content.md#live-overlay-notice-placement) wait for
   their anchors. In scrollback, notices follow their recorded neighbors;
   live previews and streams stay at the tail. The jump button counts new
   items at the live tail even as older items roll off. Paging through history
   leaves that count alone. If a live turn fails, the button follows the
   turn's identity back to its displayed row.
   The [shared reducer](../../appwire-client/typescript/reducer.ts)
   applies stream changes in memory. The browser groups display notifications
   for deltas and derives background display turns on first access. The
   [transcript](../../cmd/evener-hub/frontend/src/panes/session/transcript/useTranscript.ts)
   bounds each reader's outline before hydration, row folding and layout.
   When a display change groups tools, the reader waits for the group's open
   or closed state to take effect before restoring the reading position. It
   keeps the visible tool in place if the group stays open and uses its summary
   if the group closes. Explicit navigation supersedes a pending restore.
4. **Save confirmed rows.** [Outline sync](../../cmd/evener-hub/frontend/src/stores/outlineTranscriptSync.ts)
   batches writes after publication, keyed by origin, ref and incarnation.
   IndexedDB stores outline, turn and body records. Unfinished streams stay
   in memory. After commit the shared model keeps the latest 40 cached items
   and any saved prefix that only exists in memory. A pane already showing a
   larger opening page keeps it in its own window. A pane whose window reaches the
   live tail takes the tail's recorded rows before they roll off, including rows
   another tab saved first. On remount, a live pane
   can show the current tail immediately; a detached pane restores its anchor.
   On iOS WebKit, an absolute restore waits for touch and momentum to settle;
   that placement supersedes a deferred crossing correction, and new navigation
   or reader intent cancels the pending restore.
   Each pane can page into the prefix at the oldest cached row. If a write fails or
   storage evicts the copy, readers keep the rows they show. Until the cache
   recovers, requests for the older rows go to the hub by position, as they do
   after Clear. Sessions without `PageBefore`, such as those of another host,
   get a full window from the repair read instead and page on from its cursor.
   A repair read follows at once and then at growing intervals,
   from 5 seconds up to 5 minutes, until a write lands. Live updates start no
   write of their own in the meantime.
   Quota pressure sheds optional detail before whole cold sessions. Clear-cache
   and deletion fences reject late writes. A failed Clear leaves local paging
   available. See [cache recovery](history-content.md#browser-transcript-cache).
5. **Extend or expand.** Each pane pages through IndexedDB first, including
   offline, keeping up to two adjacent 1,000-item chunks. Missing ranges share
   [HistoryPaging](../../appwire-client/typescript/historyPaging.ts). Prefetch
   and a reader asking for the same page share the outstanding request. A stored
   hub page advances the shared cursor without moving other panes. Restoring
   the reading line after a page change does not count as scrolling in either
   direction. At the live end, a growing row extends the scroll range only
   when the list commits its measured height. The reader follows that growth
   once. An upward wheel releases the live-end target before the first pixel
   moves. Older lookahead resumes on upward input, and newer lookahead
   resumes when the reading line moves forward. Automatic fill uses only the
   space left in the live window. When a short pane shows both ends, an upward
   gesture pages back through hidden rows. Returning to the bottom pages
   forward through hidden rows. Reads use a cursor or a supported position.
   A stale cursor refreshes the latest window, and the same request goes on
   [from the read's cursor](history-content.md#older-pages-after-a-re-read).
   [BodyHydrator](../../cmd/evener-hub/frontend/src/stores/bodyHydrator.ts)
   coalesces versioned demand, trying disk before `evener/thread/history/items/fetch`.
   Readers layer resident bodies onto outlines. Viewport and disclosure pins
   protect detail. A failed read keeps the summary on screen. While its row stays
   open, the body is asked for again after pauses that grow from 1 to 30 seconds,
   and at once when the connection comes back. Closing the row or the
   conversation ends that. A position the hub reports missing is not asked for
   again unless the row gets a newer version. An open tool, thought, scaffold or
   memory row then says that the step is no longer in the transcript, until a
   body arrives. Each session sends at most two reads of 64 bodies at a time.
   If a local page fails to load in either direction, the reader keeps its
   place. Retry requests the same range without another scroll. Search Older
   can also retry a failed older page.
   If Find cannot read a local page, it reports an incomplete search and
   keeps the current match until the reader retries.

## Sending and recovering work

- **Start.** [New session](../../cmd/evener-hub/frontend/src/panes/spawn/Spawn.tsx)
  keeps one first-message composition in page memory across working directories
  and hosts while the page is open: the prompt, staged attachments and pending
  shares stay together. Launch settings stay keyed by working directory, and
  each draft with something to lose is saved: text, choices and the launch ID of
  an unanswered Start in local storage, attachment bytes in IndexedDB. Environment values and inline MCP server
  definitions stay in the page's memory: the record leaves them out, says so, and
  keeps only a one-way digest of the whole form. A reload, a new tab or a return opens
  [the saved form](message-recovery.md#the-new-session-form), and only Start sends
  it. Defaults,
  provider, model and plugin discovery and directory checks follow the selected
  host. Access asks for a directory until the form has one. Choosing a
  directory starts the launch settings lookup; clearing it discards the
  preview. When Advanced overrides the model, the composer picker opens on
  that model. Dismissing the picker preserves both choices. Choosing a model
  in the composer replaces the draft's model and clears the Advanced override.
  The inherited effort preview leaves out any Advanced effort override.
  Like Start, it reads `effective.reasoningEffort` first, then
  `effective.env.EVENER_REASONING_EFFORT` if the first value is blank.
  It ignores case and surrounding spaces, treats `off`, `null`, `false` and `0` as `none`, and
  adjusts the level to one the model supports. Without a configured effort it
  uses the model's `defaultReasoningEffort` from `model/list`.
  If the model reports neither supported levels nor a default, the preview
  shows **Effort**. It also shows **Effort** when `effective.env` sets
  `EVENER_PROVIDERS_CONFIG`: Start can load different defaults and limits
  than `model/list` reports. An empty value disables the user layer.
  In both cases, explicit off stays visible and the menu still offers choices.
  A refresh can fill in missing model limits from an
  earlier list for the same host, harness and directory. The latest list can
  change or withdraw the default. The form ignores results from a previous
  selection and never copies preview values into the draft or sends them as
  overrides on Start.
  A directory picked in the form targets the host it was browsed on. A
  harness chosen in the form comes along, unless that directory's draft already
  holds a choice for the same host. [thread/start](../../cmd/evener-hub/frontend/src/panes/spawn/startThread.ts)
  carries launch choices and input directly. The draft keeps the **Manager**
  choice in Advanced. **Off** (the default) omits both flags. **All projects**
  sends `manager: true`. **This project only** also sends `projectManager: true`.
  Choosing an ACP harness clears both flags, as does restoring a draft once the
  selected host confirms the harness is ACP. The rail reads `manager` and
  `project_manager` from navigation. Session details read `manager` and
  `projectManager` from `thread.evener`. Both show the role read-only.
  An explicit Session spawning
  choice in Advanced travels with the draft: Default omits `sessionSpawning`
  from `launchOverrides`, On sends `true`, and Off sends `false` to override a
  global On. The choice applies only to the session being started; a resumed
  session keeps its saved state. Each new session resolves its own value from
  the hub's current default and any per-start override, independent of its
  parent. Where supported, an unchanged
  retry reuses the launch ID, also after a reload once left-out settings are
  entered again, and after the hub refuses a
  retry because it cannot reach the host while an earlier attempt's outcome is
  unknown. Success clears the saved form and the copies of the sent shared
  message this page wrote or held, keeping independent forms and unanswered
  Starts, and returns the ref to open. [Git lookups](../../cmd/evener-hub/frontend/src/shell/gitLocation.ts)
  supply branch details for launch and local sessions when available.
  A Start or Resume error can include a full [harness report](../internals/acp-diagnostics.md).
  The [New session](../../cmd/evener-hub/frontend/src/panes/spawn/Spawn.tsx)
  draft shows it only for the host and harness that failed. A new attempt
  clears it. The [conversation view's Resume control](../../cmd/evener-hub/frontend/src/panes/session/ConversationBody.tsx)
  holds a refused resume's report. The [notice](../../cmd/evener-hub/frontend/src/panes/harness/HarnessDiagnosticNotice.tsx)
  shows the report, in a bounded scrolling area, when its disclosure opens.
- **Compose.** The [session draft](../../cmd/evener-hub/frontend/src/panes/session/composer/draft.ts)
  saves text, selections and marker positions by ref in local storage. Picked,
  pasted and dropped bytes stay with the composer until submission. File
  [completion](../../appwire-client/typescript/fileMention.ts) searches the target
  host. Slash choices combine local actions and session capabilities. The
  [command catalog](../../cmd/evener-hub/frontend/src/stores/commandCatalog.ts)
  refreshes controller discovery on demand, reconnect and plugin updates.
- **Commit locally.** [Send](../../cmd/evener-hub/frontend/src/stores/threads.ts)
  captures the Stop boundary before asynchronous work. The [outbox](../../cmd/evener-hub/frontend/src/stores/mutationOutboxIndexedDB.ts)
  stores intent, identity and attachment blobs in IndexedDB. Pending turns and
  queue controls project those rows alongside the thread. `turn/start`, queue, steer,
  drain, promotion, queue cancellation, interrupt, Clear and human notes use
  this path. Only the [four ordinary send verbs](../../appwire-client/typescript/state/mutation/composerMethods.ts)
  can go directly on storage failure, subject to ordering and admission checks.
  Send, Queue and Steer are also stored
  [while the hub is away](message-recovery.md#the-order-of-a-clients-own-messages),
  and the reconnect sends them.
  Send becomes a queued message while a turn runs or an earlier message of this
  browser [still waits in the outbox](message-recovery.md#the-order-of-a-clients-own-messages).
- **Deliver.** The [dispatcher](../../appwire-client/typescript/state/mutation/dispatcher.ts)
  orders work per target, restores [attachment bytes](session-input.md), and
  checks receipts against the wire mutation ID. The daemon journal deduplicates
  retries. Acceptance transfers queue ownership to the daemon, and
  `thread/pending-mutations/changed` tells every other open tab and device
  of the input while it [waits](session-input.md#queue-steering-and-stop-holds).
  The [pending-message projection](../../appwire-client/typescript/state/mutation/pendingMessages.ts)
  matches the sender by mutation ID. If `thread/queueChanged` arrives first,
  the queue's `actors` list gives the sender at each position. The browser
  keeps that sender until the recorded item replaces the waiting message.
  On both rows, the [sender link](../../cmd/evener-hub/frontend/src/shell/SessionRefLink.tsx)
  opens the session named by the Manager's `actor.managerRef`, including the host.
  `actor.projectManager` distinguishes Project Manager input from Global
  Manager input, even when the sender's session is no longer open.
  The store notes in memory which starts arrived with no parked message ahead
  of them, because the set does not say.
  A read marked `waitingInputUnknown` replaces neither the queue nor the pending
  input the store holds.
  Queue updates and recorded items replace local previews. A cancellation can leave no
  transcript item. The store uses `retiredInputs` from an authoritative
  `thread/conversation-provenance/changed` event to settle the pending row.
  The receipt of a steer that took waiting messages settles their saved copies.
  Their rows stay, as delivering, until the session names the steer with their
  words.
  An accepted message that an authoritative page of rows does not name, such as
  one filled by a long turn's tool calls, is settled by the daemon journal's
  answer. The store asks once until the outbox or the named messages change.
  Notifications that arrive while a session read is out join the conversation
  with its answer. A `history/updated` among them settles the stored row at once,
  and the row [stays in memory](message-recovery.md#one-message-in-several-tabs)
  until the conversation names the message.
  A row that left the queue stays drawn until the transcript names it or a later
  authoritative page of rows lists it as neither queued nor pending.
  A late read cannot discard a newer local commit. Reconnect reconciles
  pending refs before dispatch.
  A Clear answer carries the new session as it stood when the Clear ran, and a
  repeated answer carries that same early state. The store applies it only over
  a model of the session the Clear closed. A model that already shows the new
  session, or a later one, keeps its rows, its saved copy and its canceled
  messages. A read the answer overtakes is discarded and issued again.
- **Resolve uncertainty.** A lost reply can hold later sends behind a status
  check (`evener/mutation/status`). [Recovery](message-recovery.md) compares
  uncertain rows with history. An unchanged Retry reuses the identity. Edits
  live in IndexedDB with the recovered attachments. An edit of a message in the
  daemon's queue commits its text with the cancellation and
  [shows it once the daemon let the message go](message-recovery.md#editing-a-message-in-the-daemons-queue).
  A cancellation with no answer stays open until a daemon answers it, and lets
  later messages pass where no daemon runs. Sending edited text
  consumes the durable source and enqueues the replacement atomically. Stop
  cancels unattempted sends as it records the session interrupt.
  A Clear with no answer from a stopped session moves to a recovery row that
  [the person retries or dismisses](message-recovery.md#a-clear-among-a-clients-messages).
  Messages written after a Clear take the new conversation's instance in
  IndexedDB before they go out.
  An interrupt with no answer goes out again on a live read only while the turn it
  was pressed against [can still run](message-recovery.md#a-stop-with-no-answer);
  the page keeps that turn in memory, never in IndexedDB. The person's Retry is a
  new press and goes out whatever runs. When a read's serving
  facts establish that no daemon runs the session, an interrupt with a message
  behind it [settles](message-recovery.md#a-stop-whose-session-has-no-daemon), and
  a message or note save with no answer goes out
  [again under its own id](message-recovery.md#a-message-whose-session-has-no-daemon).
  An interrupt with nothing behind it stays and asks for no reads by itself while
  no daemon runs the session.
- **Direct controls.** Model, effort, rename, goal, compact, fork and shutdown
  issue requests outside the outbox. Replies, thread events and rereads update
  consumers. A [compaction](lifecycles.md#requested-compaction) goes on after its
  answer; the thread's status follows it. A fork without an answer
  keeps its `clientMutationId` in page memory; the same fork asked again sends
  that id, so the hub returns the session it already made. An aside copies the
  session as it stands, so one asked after another message reached the session is
  a new fork. Force Stop uses a separate recovery socket. Resume can change the
  ref; the store moves affected work and checks the resumed session.
- **Questions and approvals.** The [answer dock](../../cmd/evener-hub/frontend/src/panes/session/composer/askDock/askDockStore.ts)
  follows pending [questions](session-questions.md) in thread models and
  hydrated tool results. It keeps choices by ref. Each question retains custom text in memory while the user changes choices. Submission rejects blank custom answers and sends only the selected answer and any note. It
  remembers in page memory which outbox row carried which answers, and offers
  them again when the thread store reports that this page
  [took that row back](session-questions.md#an-answer-that-is-taken-back)
  before it left the browser, or that the hub refused it for good.
  Sandbox and [ACP](../../cmd/evener-hub/frontend/src/panes/session/ACPPermissionCard.tsx)
  decisions resolve the named request directly. The conversation keeps the
  pending choice and any submission error when the card scrolls out of view.
  A failed submission re-enables the choices for that request.
  An older daemon's status frames
  [leave out what the session waits for](session-questions.md#live-ownership).
  The thread store then reads that session once when it starts to wait, and once
  when it leaves a wait the page still shows.

## Attention, activity and panels

| Consumer | Source, fanout and refresh |
| --- | --- |
| [Attention](attention-navigation.md) | Navigation carries the manifest summary and `evener/attention/changed`. [Browser alerts](session-status.md#browser-alerts) use the summary for tab counts and the changes for sound and desktop notifications. |
| [Rail rows and hover cards](../../cmd/evener-hub/frontend/src/shell/rail/RailRow.tsx) | A card reuses a canonical or watched model or reads metadata once without turns or a subscription. Working rows and cards [share a pulse sample](../../cmd/evener-hub/frontend/src/shell/rail/railActivity.ts) per ref. While visible and connected, the rail groups `evener/activity/read` by source, up to 500 refs per request, on first demand and every 10 seconds. It skips pending refs and falls back to row facts after 20 seconds without a fresh answer. Each local batch costs one [roster scan](../../cmd/evener-hub/app_activity.go). When Overview moves the rail offscreen, these reads pause while Live transcripts keep updating. |
| [Seen marks](../../cmd/evener-hub/frontend/src/panes/session/markSeen.ts) | A session in front updates local read progress and sends the hub its seen mark for other devices. Opening or returning to the visible pane samples [motion](pulse-meter.md); a failed read leaves the turn end as evidence. New turn ends advance the mark. |
| [Session activity](session-activity.md) | The [activity store](../../appwire-client/typescript/sessionActivityStore.ts) shares demand by client, ref and scope. Summary and paged collections are separate. [Agents](../../cmd/evener-hub/frontend/src/shell/activitybar/AgentsTab.tsx) stops asking for older pages while history is closed and the summary and loaded tree account for every active branch. The [transcript](../../cmd/evener-hub/frontend/src/panes/session/transcript/useEntityView.ts) independently asks for session jobs and subtree delegates. Panels also request watches and activity details. Updates refresh interested views; reconnect and resync rebuild requested depth. Releasing the last observer releases its lease. |
| Background shell commands | [Collapsed rows](../../cmd/evener-hub/frontend/src/panes/session/transcript/tools/shellTool.tsx) show status from the same session jobs list as the Jobs panel. A missing row can advance the list a page at a time. Every 30 seconds the visible transcript samples only pages containing mounted running jobs, once per page. Expanding a row reads its bounded tail; a hover card reads a tail on demand. Either repeats a failed tail read with growing pauses while it stays open. |
| Job output and tasks | A [job log reader](../../cmd/evener-hub/frontend/src/panes/transcript/jobLogReader.ts) polls metadata and live output by owner ref and job ID while readable, retains byte windows and pages older output on demand. Terminal jobs stop live polling. [Tasks](../../appwire-client/typescript/taskPanelState.ts) use a separate list refreshed by task updates and resync. |
| Other session views | Links, goals, notes and session details follow thread fields and updates. The context meter, tokens, cost and work time follow [the status frames](session-activity.md#context-tokens-cost-and-work-time), with no read after a turn. [Human note drafts](../../cmd/evener-hub/frontend/src/stores/humanNoteDrafts.ts) coalesce saves and track confirmation; a due save waits in the draft, outside the outbox, until this connection has read the session and it takes notes, and stays there unsent if [the conversation was cleared or its note changed](../web-ui/shared-notes.md) during the wait; a save [another tab settled](../web-ui/shared-notes.md) ends when the shared outbox no longer holds it and the session's note has arrived. [Schedules](../../cmd/evener-hub/frontend/src/panes/schedules/useSchedules.ts) read the hub list, page runs and act on [scheduled jobs](scheduled-jobs.md); schedule updates refresh the list. |

## Documents, browser storage and other clients

- **Session files.** Opening a path binds a document pane to its session. The
  [reader](../../cmd/evener-hub/frontend/src/panes/doc/useDocumentRead.ts) keys
  demand by origin, session and reference. The [owning host](../internals/evener-hub-web-routing.md#session-document-reads)
  resolves the path against session roots. [Same-origin HTTP](../../cmd/evener-hub/doc_serve.go)
  serves a capped preview or whole download at `/doc/file` and inline images
  at `/doc/image`. The pane renders Markdown or text locally. Reopening or
  reloading can issue another read. Local links in rendered Markdown resolve
  against the open document's directory and use the same session-root checks
  and [document opener](../../cmd/evener-hub/frontend/src/panes/doc/openDoc.ts);
  web links keep their destinations, and a local link outside those roots is
  refused in place. A visible mutable text file is checked
  every three seconds while its pane and owning window are visible. If a
  previously readable file briefly disappears, the pane keeps its last copy
  and checks again on the same schedule until the file returns. Moving
  it to a separate window transfers visibility tracking to that window.
  Superseded results cannot replace the current file.
  [Transcript images](../../cmd/evener-hub/web_workspace.go) use a separate
  content-addressed route, `/s/<ref>/images/<sha>`. That route re-derives the
  media type from the stored bytes and serves only allowlisted raster image
  types; local and host-proxied transcript image responses are attachments
  with `X-Content-Type-Options: nosniff`, and a client-declared transcript
  media type is never replayed. Both image routes advertise content ETags.
  A matching `If-None-Match` on a read returns `304` without image bytes after
  the hub resolves and validates the current image; remote reads still fetch
  and validate the owning host's answer. Missing or unavailable images keep
  their ordinary error response instead of validating a cached copy.
- **HTML previews.** When an authorized snapshot read advertises
  `X-Evener-HTML-Interactive: 1`, the transcript embeds the [viewer](html-viewer.md)
  for that version. Its scripts run in an opaque frame on load, including when
  revisiting history. The frame cannot read the chat. Ordinary web requests are
  blocked, but some browsers may allow WebRTC traffic.
- **Local choices.** [Preferences](../../cmd/evener-hub/frontend/src/stores/prefs.ts),
  layout and read progress use browser storage. Theme, focus, scrolling and
  selection can change the view without a hub write. [Transcript display](../../cmd/evener-hub/frontend/src/stores/transcriptDisplay/crossTabSync.ts)
  uses a channel and storage events for local overrides. [Hub defaults](../../cmd/evener-hub/frontend/src/stores/transcriptDisplay.ts)
  use revision-checked writes and refresh on reconnect.
- **Shared storage.** A [tab identity](../../cmd/evener-hub/frontend/src/stores/mutationClientIdentity.ts)
  in session storage survives reload. Tabs share the origin's IndexedDB.
  BroadcastChannel wakes outbox readers; online, focus, visibility and timer
  checks also discover work. A tab that removes a row because its session
  history names the message adds that row's wire ID to the wakeup (`recorded`).
  Only a wakeup carries this: storage and the hub do not. A tab whose own
  connection has not brought the message
  [keeps the row in memory](message-recovery.md#one-message-in-several-tabs)
  until it can show the message itself. A wakeup without the field is an ordinary
  one, and a removal by the person never has it.
  [Cache lifetime messages](../../cmd/evener-hub/frontend/src/stores/cacheLifetime.ts)
  tell peers about clears. Each tab has its own connection and subscriptions.
- **Earlier embedded web clients.** The Swift iPhone app connects directly to the hub. For the WebKit host, the [iPhone bridge](../../cmd/evener-hub/frontend/src/shell/iPhoneHost.ts)
  exchanges routes, commands and shared files with its native host. When
  available the [SQLite port](../../cmd/evener-hub/frontend/src/stores/iosSQLiteTranscriptCache.ts)
  supplies the transcript cache in place of IndexedDB.

## Configuring the hub and its hosts

- **Configuration.** [Settings](../../cmd/evener-hub/frontend/src/panes/settings/sections.ts)
  combine local preferences with hub data. [Keybinding overrides](../../cmd/evener-hub/frontend/src/stores/keybindings.ts)
  follow the connected hub. [Host routing](../../appwire-client/typescript/hostRouting.ts)
  scopes configuration reads and writes. Launch settings, [extensions](../../cmd/evener-hub/frontend/src/stores/extensions.ts)
  and agent instructions keep host-specific views. Change notifications,
  including forwarded host events, and reconnects refresh those views.
  AGENTS.md, Session defaults and Project overrides retain unsaved edits in
  memory for the current browser client and host registration. The file path
  or project directory further scopes each draft. Save or discard clears it.
  Reloading the page ends this in-memory lifetime. These drafts are never
  written to web storage.
  The schema-driven [launch settings form](../../cmd/evener-hub/frontend/src/panes/settings/sections/launchServer.tsx)
  saves the global-only `sessionSpawning` Boolean default to the selected host's
  global launch layer with `evener/launch/setLayer`; project settings render no
  editable control for it. It is off by default and allows native Evener
  sessions that use it to start child sessions.
  The [MCP servers section](../../cmd/evener-hub/frontend/src/panes/settings/sections/mcpOAuth.ts)
  reads the selected host's `evener/mcp/overview` through host routing and
  refreshes on launch-config changes and that host's
  `mcpServer/oauthLogin/completed` notification. Sign-in start, completion,
  and sign-out are forwarded to the same host, and a stale endpoint refusal
  refreshes the row. Overview rows project grantable `requiredScopes`
  separately from generation-bound `deniedScopeSets`, which render as a
  persistent danger notice without a grant action.
- **Provider setup.** The [credentials store](../../appwire-client/typescript/state/credentials/instances.ts)
  sends `evener/auth/test` for the selected connection. The browser describes
  the result from its status without displaying provider output. A successful
  Copilot check with no usable models (`no_usable_models`) leaves guided setup open;
  `unsupported` means the provider has no way to run the check.
  A model switch sends `evener/instance/setModelDisabled` immediately,
  separately from saving connection edits. Refreshing the model list uses
  `evener/instance/refreshModels`. If the requests overlap, the refresh
  determines which models appear and their details. The browser keeps the
  saved setting for each affected model still listed, whichever reply
  arrives first. An alias and its target on the same connection share a
  switch setting. Each control shows its own errors inline.
  A successful retry clears that control's error. Replacing the connection
  clears its errors and discards its late replies.
- **[Dictation](../../cmd/evener-hub/frontend/src/panes/settings/sections/hubSpeech.tsx).**
  Settings → Hub reads the saved provider, model and availability from
  `evener/settings/overview` and uses this Hub's provider connections.
  The browser keeps edits in the open form. Save sends the two IDs and
  expected revision to `evener/settings/speech/set`. Two empty IDs turn
  dictation off. The form sends no audio or credentials. The
  `evener/settings/speech/changed` notification updates the saved choice
  without replacing local edits. Credential changes and reconnects refresh
  availability. After a failed save the browser checks the Hub's current
  choice before the user retries.
- **Operations.** Host pickers, provisioning, harness inventory and resident
  daemons use [visible-window polling](../../cmd/evener-hub/frontend/src/panes/settings/sections/useSettingsPoll.ts).
  The harness inventory poll carries failure summaries. Opening **Harness
  output** requests `evener/harness/diagnostic` from the selected host.
  Reopening can reuse the loaded report. Credential changes refresh provider status. OAuth dialogs and [device pairing](../../cmd/evener-hub/frontend/src/panes/settings/sections/devicePairing/DeviceSetup.tsx)
  poll pending exchanges. Device invitations travel by QR code or sound. The
  Clients section makes two links with `evener/mobile/pairing`, one to copy and
  one for the QR code, so each device has its own sign-in. It makes them once
  each time it opens, and again for **New link**.
  When they are unavailable it makes a single-use link with
  `evener/signIn/createLink`. Its [signed-in browsers and devices](../../cmd/evener-hub/frontend/src/panes/settings/sections/signIns.tsx)
  come from `evener/signIn/list` on open and after each change.
  `evener/signIn/revoke` ends that sign-in, its requests and its sockets. A
  browser's open pages then show the sign-in prompt in the connection banner, which asks
  again every ten seconds while they reconnect. A browser
  that signs itself out reloads. After an update the [restart watcher](../../cmd/evener-hub/frontend/src/stores/hubUpdate.ts)
  probes `/api/health` independently of the socket.

### Agents and provider setup

Settings reads the Hub’s built-in agent names from the same embedded role
definitions used by the runtime. The roster is read-only. A session can
also receive plugin roles and different tool permissions at launch.

While an endpoint edit is
pending, save or discard it before entering credentials. Discarding the edit
restores any unsaved credential for the original endpoint. Changing a new
connection’s URL clears the credential draft before creation. The provider list
shows the credential source without exposing the key.

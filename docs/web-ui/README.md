# Evener Web Hub — UI/UX

Design documentation for the web hub (`cmd/evener-hub`).

## Current

- **[Message recovery](../product/message-recovery.md)** — local queue Edit/Remove,
  durable composer ownership, offline recovery and Stop races.
- **[Session activity](../product/session-activity.md)** — ownership of scoped
  delegate, shell-job and watch reads, compact navigation, pagination and shared
  recovery. Use this contract when changing activity surfaces or subscriptions.
- **[design-system.md](design-system.md)** — the authoritative design law, starting with
  the [editorial-instrument rationale](design-system.md#design-model-an-editorial-instrument):
  conversation for understanding, evidence for verification and controls for intervention.
  It records behavioral consequences, tradeoffs and review questions, then tokens,
  the editorial system (cool neutral paper/ink with an indigo accent, serif reading, a flat
  frame with rounded, quietly raised objects), inline tool/delegate
  grammar and provenance, source coverage, type, space, motion, the cadence instrument,
  the widget library under `cmd/evener-hub/frontend/src/widgets/`, and the
  [cross-platform shell navigation contract](design-system.md#13-cross-platform-shell-navigation-and-chrome).
- **[iPhone Duo layouts](../design/mobile/iphone-duo.md)** — bottom-anchored
  `EdgeGutterRail` and native `EdgeSessionToolbar` slot order across cover,
  inner portrait, and inner landscape, plus the iOS Home Screen `black-translucent`
  and `100dvh` standalone viewport contract.
- **[motion.md](motion.md)** — how the web hub moves and why: the four jobs motion may do,
  the six recipes with their tokens, reveals, the three continuous animations, scrolling,
  and the checklist for adding an animation. The reference behind design-system.md §5.
- **[decisions.md](decisions.md)** — historical choices from the 2026-06 visual
  brainstorm onward, with point-in-time source verdicts. Read this before changing a
  transcript or navigator behaviour: it distinguishes a reasoned departure from
  a regression, and several apparent regressions are neither.
- **[ux-plan-2026-07.md](ux-plan-2026-07.md)** — the five-participant study of
  the SPA against the old server-rendered build, and the plan that came out of
  it. Cited from live source comments.
- **[typography-spacing-critique-2026-09-06.md](typography-spacing-critique-2026-09-06.md)** —
  measured critique of type scale, measure, rhythm and balance on desktop and
  phone. The ramp, measure and rhythm work landed; the current editorial system
  supersedes its two-face premise. See the canonical guide for shipped values.
- **[keybindings.md](keybindings.md)** — the keybindings dispatcher: registry,
  scope stack, precedence layers, per-binding policy flags, and how to
  register an action or a chord, the shipped default binding map (including
  the Phase 3 navigation chords and the AskDock keyboard contract), plus the
  hub-persisted override sync (payload contract, validation split, failure
  posture).
- **[parity/](parity/)** — the behaviour-parity checklists the React rewrite was
  graded against, mined from the legacy hub before it was deleted. The code they
  cite is gone, so their `path:line` citations no longer resolve; they survive
  because live source comments cite *them* for why a behaviour is the
  way it is, and every wave plan used them as its acceptance floor.
- **[specs/](specs/)** — dated, point-in-time designs and surveys (multi-pane
  workspace, observer auto-open, transcript density, steering ghost,
  keybinding system). The multi-pane one is still named as source of truth by
  its implementation plan.

## New session and first-run provider setup

The New session form keeps its working-directory and task drafts while provider
setup and model selection open, fail, retry and close. When the selected local
host has no usable provider access, the prerequisite appears before the task
composer and opens the existing Connect provider dialog. Remote targets name the
missing remote setup but do not expose the controller's credential editor.

**Save and test** persists the credential or resolved host access and requests
only that connection's model list. A failed check keeps a successfully saved
credential and offers retry; unsupported listing has an explicit unverified
continuation. A successful check hands the connection's actual instance name to
**Choose model**, which scopes the first view to that instance. Failed or empty
model reads offer a cache-bypassing retry. Local launches may reopen connection
settings; remote launches cannot write controller credentials.

Provider connection and model choice never start a session. A person explicitly
chooses the session model and selects **Start**. Start may also create a blank
session, whose task is written later. The Effective access summary, a tile under
the task card beside the working-directory tile, comes from launch resolution; an explicit Advanced sandbox override wins over
the Access mode choice. Its Change action opens this form's Advanced controls and
focuses the setting that owns the displayed value. Task prose does not grant or
restrict tool permissions.

The [first-task guide](../getting-started.md) walks through this path. The
[provider guide](../connecting-a-provider.md) covers authentication alternatives,
model-list limits and recovery.

## Settings

Settings groups controls by task:

- **Preferences:** Appearance, Conversation display, Input & shortcuts, Notifications.
- **Agent setup:** Providers & credentials, Agents, AGENTS.md, Session defaults.
- **Extensions:** Plugins, Skill directories (the host's full discovery order plus the editable extra list), MCP servers.
- **System:** Hub, Hosts, Clients, Storage, About.

Search matches destination names and control keywords, such as font, Enter,
tokens, marketplace and plugin directory. Results open the owning page.
Session defaults and the New session form include a **Commit provenance**
control for recording the Evener version, model, host and session ID in commit
messages the model writes.
Phone density opens Appearance; desktop or mobile layout opens Conversation
display; desktop notifications or quiet opens Notifications. Pairing still opens Clients.
Clients shows this hub's key-bearing link, copies it for another browser, offers the
browser's install action (or the platform's Add to Home Screen steps), and pairs the
native app by QR or sound. `/settings/mobile` is retired: no redirect, so an explicit
old link resolves to Appearance like any other unknown section.
Appearance is the default. Explicit unknown or retired `general`, `display`
`plugins` and `inrepo` section URLs open Appearance, without aliases or a remembered
section overriding that request. A host-qualified URL retains its host scope.
AppShell replaces retired or unknown URLs before placing their settings pane,
so mobile URL synchronization cannot restore retired params or discard Forward history.
Project settings remain reachable through the Project settings action in each sidebar project menu.
They combine repository-file review and explicit trust with local overrides for the
selected host and working directory. Shared `.evener/launch.toml` settings apply
only after approval of the reviewed hash; `.evener/launch.local.toml` overrides
remain separate. Discovery checks that directory, not its ancestors. Repository
inspection failures do not prevent editing local overrides.

Conversation display edits one device layout at a time, initially the current
device class. Both shared layouts remain available through the layout selector.
Use the shared default clears only the selected layout's browser-local override.
Thinking is intent-level content: Chat omits reasoning rows. At Intent and
above, live and settled thinking render as unfoldable disclosures. Compact
rows use the shared icon rail and UI-size summary type when Reasoning is off;
Full retains the richer reasoning presentation. "Thinking open by default"
controls their initial state, with an explicit reader choice taking precedence.
Broken-turn thoughts above Chat follow the same disclosure and keep their
neutral summary label.
Scope and the local-override action appear before the editor. Editing a shared
default keeps both browser-local layout choices. **Use the shared default** clears
only the selected layout's browser-local override, without writing shared defaults.
The preview stays visible; Technical details contains revisions and inventories.

On phones, settings opens as a full-width list. Drilling into a page and using
Back preserves the list's search and scroll position. Desktop keeps the list
beside the selected page.

Input & shortcuts brings Enter-to-send and keyboard customization together.
Enter-to-send and character-key accessibility stay visible. Customize shortcuts
opens the searchable editor; folding or filtering it preserves captured chords
and pending writes. Synchronization failures and retry remain visible outside it.
Failed saves and same-hub reconnects retain the proposed shortcut. **Retry**
reloads the hub's current shortcuts without saving again. Once recovery finishes,
focus the retained capture and press Enter to save explicitly, or Escape to cancel.
Replacing the hub connection discards its proposal; it never moves to another hub.
Enter-to-send and character-key enablement remain browser-local; keyboard
overrides retain their existing hub synchronization. Appearance and notification
preferences retain their existing browser storage. Conversation display keeps
its Desktop/Mobile hub defaults and browser overrides. Organization does not
change persistence or introduce new synchronization.

Inside the iPhone app, Settings → Notifications also controls this phone’s
failure alerts, questions and approvals, holding alerts while reading or typing,
and haptics. The phone supplies the saved values and applies changes across hubs.

Notifications shows Loud for only when sound or desktop notifications are enabled.
Hiding that control preserves its selection. Browser tab indicator is independent
of those channels. The desktop switch records a browser-local preference, not a
promise that the browser can deliver notifications. Inline status explains blocked
or unsupported notifications; toggling on preserves the preference in those cases
but warns that delivery is unavailable. A browser permission prompt appears only
when enabling with an undecided permission. Denying or dismissing that prompt
leaves the preference off; a rejected request also leaves it off and raises an
inline alert with retry guidance. Other preferences remain usable while the browser
prompt is pending. Resolved permission choices never trigger another prompt.
To recover from a denial, allow notifications in the browser's site settings and
reload. Unsupported browsers can use sound instead.

Plugins has one home with Installed, Browse and Sources views. Sources contains
marketplaces and additional plugin directories under one host picker. With no
installed plugins, **Browse plugins** opens Browse. With no marketplaces,
**Manage sources** opens Sources, where **+ Add marketplace** accepts a reviewed
repository URL, `owner/repo`, or local directory containing a
`.claude-plugin/marketplace.json` catalog. See the
[plugin marketplace guide](../plugins.md#install-from-a-marketplace).
After adding a source, **Browse plugins** opens its catalog list. These navigation
actions never install or enable plugins; installation is a separate confirmation.

Plugin and marketplace read failures have separate retries. A failed marketplace
read does not hide Installed; a failed plugin read does not prevent browsing
catalogs, but installation waits until the installed inventory is available.
Cached installed-plugin details remain inspectable during a failed read or retry.
Plugin mutations wait for that retry to finish, and an install confirmation does
not reinstall a target that the refreshed inventory already contains.
Directory loading and editing recover independently of both inventories.
Temporary marketplace read failures retain source add/edit drafts and let you
keep typing; retry the read before saving. Untouched source editors follow
canonical changes. An edited source that changes elsewhere requires **Reload
latest** or **Keep my edits** before Save; neither choice saves by itself.
Host switching keeps reads and saves bound to the selected host, and replacement
host registrations never inherit drafts. Skill directories remain separate.

Source and shortcut recovery applies while staying in the same editing context.
Save or cancel before leaving: Settings does not provide a Stay/Discard navigation
confirmation. These recovery behaviors do not change launch-form saving.

The former General summary's runtime, listen address, masked token and token
age belong to Hub; state/index paths, run directory and page size belong to Storage; version
and credits belong to About. Hub and Storage fold these read-only facts under
Technical details; updates, resident controls and browser-cache management stay
visible. Existing stores and APIs remain authoritative.

## Older history demand

The browser [transcript reader](../../cmd/evener-hub/frontend/src/panes/session/transcript/useTranscript.ts)
retains older-page demand across transient failures, unresolved reads, and
navigation away from a session. Returning resumes paced recovery without another gesture.
Jump to live explicitly abandons that reader's demand, including demand from
its removed predecessor panes. An independently open session or transcript
keeps its demand even when its tab is inactive. Workspace pane identity and
session ref determine which readers remain open; replacing a pane record does
not itself abandon its demand. The thread store owns loaded content and page
merging, and an already-started read can still merge after cancellation.

The workspace Dock integration activates an already selected pane by activating
its group, preserving the mounted transcript and its native scroll position.
Selecting a different tab still activates that panel. Transcript scroll and
history recovery remain owned by the existing reader and virtual viewport.

## Find in session

Find searches the rendered conversation in a session pane or a cascade's active
column. On desktop headers and single-pane `/thread/{ref}` share links, the
magnifying-glass trigger opens `FindBar` directly; it also opens from ⌘F / Ctrl+F
while that conversation holds the keyboard, from **Find in session…** in the
session menu, from `/find` in the composer, and by choosing a findable match or
activating the **Find in session** header action inside the command palette's
**In session** section. On ordinary touch layouts (phone, tablet, Duo edge
gutter, and native iPhone), the magnifying-glass `Search` trigger opens the
command palette in `searchFirst` mode, where matching commands still display
above session sections while initial selection highlights the first **In
session** match when available so Enter lands on the active conversation first,
**Search older messages in this session** pages older unloaded history
inline through the palette's own standalone `useTranscriptReader` (sharing
`useOlderSearchDemand` against the focused session's `HistoryPaging` owner
while `FindBar` uses the conversation pane's existing reader), and choosing a
hit hands off to `FindBar` on the typed words for
in-transcript stepping. `/find` is a session command, so the palette does not run
it: typing it there hands it to the composer, as for every session command. The
menu row is left out where the viewport is too short for the menu to hold it
without scrolling (a landscape phone); `/find` and the chord remain.

- **What matches.** A hit is one projected conversation entry the active view
  renders (`src/panes/session/find/findHits.ts`): user and agent messages,
  thought summaries (when the display mode shows thinking traces), action-row
  rationales, steers and notification cards (including raw disclosures), memory
  refresh indexes, system notices and warnings, and tool call summaries or
  bodies. Disclosures hiding matching text open automatically before Find lands
  on the row. Case and the shape of whitespace are ignored; that rule is shared
  with the phone and the palette (`appwire-client/typescript/findInSession.ts`).
- **What is searched.** A message as its row shows it
  (`src/panes/session/find/messageText.ts`). A reply is read as its rendered
  Markdown: no formatting marks, a link's label without its address, a
  character reference as the character it shows, code and authored HTML as
  written. A finished Mermaid fence is drawn as a diagram,
  so its source is not searched. A prompt is read as typed.
- **The palette's In session section** lists loaded matches across the active
  transcript projection of the focused conversation (`src/shell/palette/search.ts`)
  and pages older unloaded history inline via **Search older messages in this
  session** (stopping on recorded-item boundaries, including split turns and
  clipped job-notification raw disclosures while ignoring live overlay streams).
  Reasoning summaries appear in palette results only when the active display
  mode shows them (raw reasoning traces are never searched). Choosing any
  displayed result Find can land on hands it to `FindBar` on the typed words; a
  result Find cannot land on closes the palette without opening Find.
- **Order.** Typing lands on the newest loaded match. Enter or the up control
  steps older; Shift+Enter or the down control steps newer. The position counts
  from the newest match, so it does not shift as older pages arrive.
- **Marks.** The current entry is outlined. Matching words are painted with the
  CSS Custom Highlight API, which changes no transcript DOM; where a browser
  lacks it, the outline alone marks the match. Painting follows the match
  rule: a phrase is painted across the elements it spans, read as continuous
  across inline formatting (emphasis, a link) and as separate words across a
  block, a code block's line or a line break. Each open transcript keeps its
  own painted words, in the highlight registry of the window it renders into
  (a popped-out session has its own).
- **Older history.** Typing reads only what is loaded. Stepping older past the
  oldest loaded match reads older pages, as Find's own consumer of
  [`HistoryPaging`](../../appwire-client/typescript/historyPaging.ts), until a
  match appears or the start of history is confirmed. While older history is
  unread the count carries a `+` and an empty result reads as not found *yet*;
  "No matches" is said only at the confirmed start. A failed or disconnected
  read leaves the search waiting and it resumes by itself; a permanent failure
  shows its explanation and the search stays incomplete.
- **Refresh and reconnect.** A refresh or resync replaces the loaded window
  with the newest page. If that drops the page holding the current match, Find
  reads back to it rather than losing the reader's place.
- **Leaving.** Escape or the close control closes Find, withdraws only Find's
  older-history demand, clears the marks and returns focus to where it was (the
  composer when that element is gone). Changing the words also withdraws the
  search for the old ones. The reader's own paging demand is untouched.
- **Scrolling.** The transcript's scroll owner moves the reader
  (`useTranscriptScroll`'s `jumpToRow`, or `holdPosition` when the match is
  already in view): every landing ends bottom-following and supersedes any
  retained placement, so later output offers the way back to latest instead of
  carrying the reader off the match. The virtual list follows appended output
  for any reader within its end threshold, whatever the scroll owner was told,
  so a landing on a match already in view at the live end also moves the
  reader a few pixels off the end. A conversation that fits on screen has no
  end to step off, so the scroll owner keeps the choice itself (`holdsPlace`):
  the list stops following new output (`VirtualList`'s `followEnd` off, which
  still keeps the reader's place when older pages arrive above), and the end
  being in view does not count as arriving there. The hold ends when the
  reader moves the transcript, jumps to latest, or Find no longer has a
  current match (closed, or words with no match); a reader then at the end
  follows new output again.
  Jumping to latest ends a search into older
  history and leaves no match current, so neither a match arriving later nor
  a refresh reading back to the old one can pull the reader away again; Find
  stays open on its words, and stepping starts over from the newest match.
- **Phone.** The bar docks above the transcript, so the on-screen keyboard,
  which lifts the composer, never puts it over the send control.

Find's state belongs to the mounted conversation: switching away from the pane
closes it.

## Browser transcript cache

The browser loads a session's transcript from the entry-backed repository, which
is the source of truth for what it holds. The server transcript stays
authoritative, and the [transcript repository](../../cmd/evener-hub/frontend/src/stores/transcriptRepository.ts)
is the browser's single owner of recorded-history ingestion and persistence; it
writes keyed item, turn and coverage rows to the existing `evener-session-cache`
IndexedDB. First foreground opening of a background-only session restores the
latest 200 bodies; older retained identities remain locally pageable. Within the
same source revision, the repository remembers the oldest foreground-loaded
position. Releasing the last foreground reader reclaims ended bodies under the
existing resident and pending byte budgets, not that loaded boundary. A local
reopen restores the required range, including complete tool payloads and
explicit-empty bodies, while accepted newer versions win over the opening cut.
A second foreground owner shares the established reader without opening again.

The thread store owns the bounded local-opening hold and automatic source
recovery. Complete current local coverage needs no activation read; usable
retained bodies may also avoid a read under the existing authority rules even
without a cache certificate. Body restoration alone creates no coverage,
freshness or server cursor. Missing required bodies or metadata that cannot be
reconstructed from retained history, failed writes and opening deadline expiry
fall back to source recovery. An established view, whose last accepted local
open still holds with no invalidation since, restores on remount without that
deadline: the local restore keeps waiting, and only a genuinely stalled
storage read settles the opening early. A settled stall keeps the loaded
range only while its required bodies stay resident; a view whose release
reclaimed them hands the open to source recovery, so the display recovers
even though storage never answered. The late result of a settled stall acts
only while its opening still owns the route, a live pane and the newest
opening: it republishes the range when usable and falls back to source
recovery when it cannot restore the required range, merging into whatever
the repository published in the meantime — local older pages and accepted
updates — instead of replacing it with the opening's captured snapshot, and
the local continuation derives from bodies still missing after the merge,
so paging that already exhausted stays exhausted. The
accepted baseline
supplies the display and
cursor for subsequent older paging and live updates. Reconnect and source changes
still reconcile, retiring obsolete cursors. Clear, deletion, final release and
superseded openings fence late publication, and the opening hold settles on
success, recovery or cancellation. The pane's read view and scroll owner retain
reading placement across responsive remounts; a genuine close and new pane still
starts at latest.

The legacy client-side cache is not migrated: old
cached transcripts are discarded on upgrade and rebuilt from the server. Active
unfinished output stays in memory and may exceed the background budget, and
charged ended-body overage is an accepted exception. Clear from Settings
suppresses persistence for the existing cache lifetime; a new explicit
foreground acquisition and authoritative read, or a new browser lifetime, can
then establish a fresh one. The affected surfaces are the session transcript
pane and its older-history reader; the settings storage row owns Clear.

DockHost retains saved tab labels while an inactive pane's session name is
unavailable. Loaded navigation or live thread metadata updates the label when
it recovers. Changing the pane's type or session ref retires the old title hint.
Hydrated panes can publish their own tab titles without extra resource reads.
The cascade tab keeps its registered selected-leaf title; its whole-view heading
does not replace that label on remount.

## Transcript reading position

Browser transcript readers retain the visible entry across viewport width and
height changes. A width change keeps approximate progress through the entry's
usable reading depth, and an entry whose tail is showing keeps that tail in
place rather than filling the pane. A height-only change, such as later
composer-height settlement after a pane widens, keeps the reading line where it
was. The existing
[transcript registration](../../cmd/evener-hub/frontend/src/panes/session/transcript/flow/useTranscriptViewRegistration.ts)
owns that intent; VirtualList owns measurement and committed geometry.
Mounted and remounted readers use the same reflow policy. Retained placement
waits while the thread store's ref-scoped local opening restores bodies, then
retries against accepted content and committed geometry. A settled empty or
anchorless projection completes its normalized fallback instead of waiting for
nonexistent entries. Restoration also waits for scroll read-back. Newer
viewport scrolling or an explicit positioning command supersedes older work
through the pane-lifetime [read view](../../cmd/evener-hub/frontend/src/panes/session/transcript/transcriptReadView.ts).
Reflow preserves editor and neighboring-pane focus. Row-only height changes,
end following, keyed older-page prepend and history recovery keep their existing
owners.
An explicit display change restores focus to the same entry or its visible proxy,
even when the viewport also changes. If that entry disappears, focus moves to the
Transcript region.

## Floating Next-needs-you control

The focused conversation carries one
[floating attention control](../../cmd/evener-hub/frontend/src/panes/session/NextNeedsYou.tsx)
above the composer at every width. **Next** moves to the next session that needs a
person. The horizontal-ellipsis **More** button opens the same queue's list, where
each row selects that session and **Load more** asks for another page. A row whose
page is refreshing or failed is refused and says why; a refused row cannot
navigate. A press held
for 500 ms opens the list. Movement beyond 10 CSS pixels, release, cancellation,
lost pointer capture or unmount ends a pending hold without
opening anything. A completed hold consumes the single click its release emits;
the next intentional click still runs Next.

The control and the New Content affordance share one stack at the transcript's
trailing bottom edge, with New Content above Next. Only the Next slot (together
with the stack's bottom inset, which carries the phone's floating composer
reserve) becomes end clearance inside the virtual list, so the last transcript
row scrolls clear of Next without changing `scrollHeight` as the scroll-to-latest
pill mounts and unmounts at the bottom. A dormant or empty transcript floats
the same control above the composer in its own dock.

Each stack slot mounts only while its control would actually render — the New
Content pill exactly when its own gate would show it, Next only while its
visibility predicate holds — and the stack disappears entirely while neither
would. End clearance disappears whenever Next is unmounted, so no clearance
band pads the transcript's end until Next floats over it.

That predicate also answers whether anything needs the reader: Next mounts for
a session it can offer, or for rows already loaded while another page of the
queue is still to read, and stays unmounted while the queue is unread, a read
is in flight, or a read failed. A manifest count with no loaded row behind it
never mounts it.

The control hides while an IME composition is in progress, while a question or
approval is pending in the focused conversation, or while the command palette or
another blocking modal owns interaction. It returns when that state ends. Editor
focus and a saved draft never hide it. Because that suppression unmounts the
control rather than leaving it mounted-but-hidden, the mounting gate owns the
cancellation the control performed on its own visible-to-hidden transition: a
needs-you navigation armed before suppression began is dropped, so a delayed
reply cannot navigate the reader's pane away mid-edit. Losing focus unmounts the
control without that cancellation — the shared controller's reader guard drops a
deferred navigation when the focused reader changes, so nothing armed survives a
pane the reader has left.

Keyboard Next, the palette's needs-you rows and the palette's next-needs-you
command share the shell's one needs-you controller. The palette renders each row
from the controller's published choice: a row whose page is refreshing or failed
is refused, says why, and stays in the palette until the page is current again.
The floating control changes none of their ordering, validity or navigation
decisions.

A settled `needs_you` page owns completion: when it reports no remaining rows,
the queue is finished and neither Next nor **Load more** asks for another page,
whatever the navigation manifest's own count still says. The manifest total
justifies demand only before any page has settled. A failed boundary page keeps
its retry, and a populated page whose retry is in flight keeps the control
available until that read lands.

## Session Overview

Both session action menus offer **Overview** for inspection. It opens the shared
sidebar on the intended session, retaining that session's category choice.
The categories are About, Links, Agents, Jobs, Watches and Tasks. About shows session
details through the shared Details renderer and adds no footer counter; Links lists saved
session links with Recent/Grouped filtering and local-file Open beside.

`/status` opens About and keeps it open on repeated use. Its completion reads
“Show session details in Overview” and remains searchable by details and info.
Saved standalone Details panes remain available. `/tasks` retains its existing
standalone pane toggle. Footer counters still focus their owning pane
before selecting their category. A checked desktop session-menu Overview action
closes that session's sidebar; the rail action opens the requested session.
On desktop, Overview places **Hide Overview** on its inner-left seam beside the
workspace (mirroring the left rail's inner-right **Hide sidebar**), enforces a
340px width floor on coarse pointers (280px fine), caps its displayed width
without altering its saved width when both sidebars fit beside a 460px center
column, and transiently yields the left rail only when the current rail width
plus Overview's pointer-specific minimum leaves less than 460px for the center.

Phones use the same sidebar as a full-screen surface whose header reserves
`env(safe-area-inset-top, 0px)` under translucent standalone status bars. On
Home Screen web installs with a Duo edge gutter, mobile Overview omits its
in-header close control and portals through `[data-mobile-overlay-host]`
outside `.content`'s clipping so its fixed web `EdgeGutterRail` stays visible
below `CommandPalette`; on the native Duo edge-toolbar path, mobile Overview
stays inside the WebView (omitting its in-header close control) and delegates
its edge actions to native `EdgeSessionToolbar` through the
`IPhoneSessionsToolbar` bridge. Opening transfers focus
inside after the menu closes, and Tab stays inside until dismissal. Closing
returns to a visible opener or a visible session-actions control for the intended
session, preferring the originating pane. Existing footer categories retain
their owning-pane fallback. If child drilling replaces those controls, focus
returns to the intended parent's visible breadcrumb outside Overview without
navigating or creating a pane. Desktop Overview remains nonmodal.

Once a navigation location confirms the already open parent, the shell ends
route deferral. Opening a read-only child keeps that child focused while the
address bar retains the parent URL on both phone and desktop.

## Workspace geometry

[DockHost](../../cmd/evener-hub/frontend/src/shell/DockHost.tsx) owns the desktop
Dockview integration. Its empty floating overlay host stays out of layout so
cached grid dimensions cannot enlarge the document during a native window resize.
Dockview still owns layout and resize observation. Populated floating windows
keep their placement, permitted overhang and native pointer input, including
input outside the workspace bounds. The integration does not clip those windows.
The [shell guard](../../cmd/evener-hub/frontend/scripts/shellguard/run.mjs)
checks native resize and real floating-window preservation in Chrome.

## Exited-session controls

An exited session's follow-up keeps its model selector, session actions and Send
visible before typing. Its empty editor rests at one line and expands to three
when focused. It stays expanded while focus moves through the controls or their
pop-up menus and dialogs, including overlays outside the card's DOM. Focus is
tracked while the session is live, so stopping preserves an already-focused
editor. Leaving the composer shrinks only the empty editor; drafts and attachments
keep it expanded. Send remains disabled until there is content and sending is
available. The inline session chrome owns activity discovery at rest and while
engaged, without a second discovery mount.

The model picker remains available when the session advertises `changeModel`.
Selecting a model uses `thread/model/set`; the hub owns resuming a cold session
and applying the choice. Closing the desktop picker restores focus to its
trigger, including after a selection.

## Reasoning-effort control

The effort control beside the model picker shows the effort the session runs
at. A session that follows its model's default shows the tier that default
resolves to (the thread's `defaultReasoningEffort`, replaced on every model
switch), the same way it shows a tier the user picked. Opened, the list keeps
the unset option as `<tier> (default)`, so following the default stays distinct
from pinning that tier. When the daemon or the model's row cannot resolve the
tier, or when the model's dialect would not carry it, the session control
reads `(default)`: the provider's own default is not a tier evener can name.
A dialect drops the resolved tier when the provider's API can only spell an
effort name the row's ladder does not vouch for, and the enable-only dialects
carry no tier at all whatever the ladder lists. The new-session form applies
the same unset-effort labeling to the effort its launch configuration
resolves.

## Directory fields

All directory selection uses the [shared directory-picker contract](design-system.md#directory-selection-one-shared-interaction). Read it before adding or changing a path field; older plans and parity checklists describe retired interactions.

## The examples are the running app

There is no static example gallery to keep in sync. Run the dev server and open
**`/dev/widgets`** — every widget, every documented state, in both themes,
rendered from the real tokens. `src/dev/WidgetGallery.test.tsx` fails the build
the day a widget has no section, so it cannot silently go stale.

**`/dev/type`** does the same for the type system itself: Inter operations, Source Serif 4
reading (normal and italic), JetBrains Mono evidence, the size ramp, the
three line-heights, the eyebrow recipe, the four rhythm steps and a paragraph
at each measure, in both themes, so a ramp change is reviewed as a picture
rather than a diff.

**`/dev/surfaces`** renders real composite surfaces, including transcript evidence,
for checking the implemented editorial system in context. The guide's
[coverage summary](design-system.md#editorial-source-coverage) distinguishes direct
transcript/shell/form/composer/ledger work from inherited shared surfaces.
Source coverage is not browser acceptance. The guide's separate
[acceptance snapshot](design-system.md#acceptance-and-limits) records the draft PR,
automation, panel endorsements, pending native retest and preview refresh, and validation limits.

The galleries are dev-only: `App.tsx` gates it behind `import.meta.env.DEV`, so a
production build does not contain it and there is no link to it from the app.

## history/

The 2026-06 visual brainstorm, and the planning docs for the hub that no longer
exists.

`history/mockups/` holds 23 topics, each rendering four labelled alternatives,
plus `TARGETS.md` (what each topic set out to fix) and the tokens they were
built on. `history/examples/` holds the golden reference screen, a hard-cases
screen, the three explored visual directions, and the brief all three had to
render.

These remain historical evidence of interaction and hierarchy decisions;
`decisions.md` names their specific gaps and the superseding editorial direction. They are not maintained, their tokens
share two names with the live ones, and the app they were built against was
deleted in `660376f78`.

Older plan documents cite these files at their previous paths, without the
`history/` prefix. Those documents are point-in-time records and were left
unedited; the filenames are unchanged, so the paths still resolve by search.

## Goal

External-product polish for a power-user, dark-first agentic coding tool.
Conversation-first, first-class subagents, honest liveness. The current rationale and
tradeoffs live in the [design system](design-system.md#design-model-an-editorial-instrument);
[decisions.md](decisions.md) preserves the original principles and their later departures.

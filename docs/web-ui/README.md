# Evener Web Hub — UI/UX

Design documentation for the web hub (`cmd/evener-hub`).

## Current

- [Harbor design system](harbor-design-system.md) covers layout and interaction across screen sizes.
- [Message recovery](../product/message-recovery.md) covers offline
  queue controls, [automatic and explicit restoration](../product/message-recovery.md#browser-seat-and-selection-ownership),
  [reconnect scheduling](../product/message-recovery.md#how-the-browser-schedules-recovery),
  and races with Stop.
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
- **[iPhone Duo layouts](../design/mobile/iphone-duo.md)** — Duo cover, inner
  portrait, and inner landscape chrome, edge-toolbar slot order, and iOS Home
  Screen standalone viewport support.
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

## Rail working indicator and row summaries

A rail row spins its StatusDot's `--alive` ring while its turn is active, while
a background shell job still runs (`running_job_count` above zero, which keeps
an idle session spinning between turns), or while a top-level row's live tally
contains a running subagent.
Failed is red; a pending question, approval, or restart need outranks work and
shows the amber Needs-you dot, and a warning yields to work unless it also
carries a question. A Live row uses the three-line reading target on every
layout: title, its `RailWhy` status line, then quiet metadata with the age once,
the actual project name, and any host cue. `RailWhy` names a usage-limit wait first.
For working rows it checks running subagents, quiet or stuck hints,
the root's latest tool intent, then the running job's intent or
command. Without a fresh [pulse](../product/pulse-meter.md) the row
can still use its subagent tally and job details. Waiting rows can
also name armed watches. The state word fills in for missing detail. A Needs-you row keeps its
attention reason. The idle or ended HoverCard shows `last_message`,
the opening of the last agent message (including a reply to a background job
notification), after any question, approval, or failure title.
[Session activity](../product/session-activity.md) has the full precedence.

## New session and first-run provider setup

The New session form keeps its working-directory and task drafts while provider
setup and model selection open, fail, retry and close. The browser
[saves the form](../product/message-recovery.md#the-new-session-form), so a reload
or a later visit goes on with it. When the selected local
host has no usable provider access, the prerequisite appears before the task
composer and opens the existing Connect provider dialog. Remote targets name the
missing remote setup but do not expose the controller's credential editor.

**Save and test** persists the credential or resolved host access and requests
only that connection's model list. A failed check keeps a successfully saved
credential and offers retry; an unsupported listing has an explicit unverified
continuation (GitHub Copilot has none). A verified account with no usable models
is reported as such: guided setup does not finish and offers no bypass. A
successful check closes the dialog, refreshes the host's instances and model
list, and returns focus to the draft. An untouched New session draft adopts the
connected instance's single marked default model from the fresh listing;
otherwise the draft leaves the model as it was and the user keeps or changes it. Failed
or empty model reads offer a cache-bypassing retry. Local launches may reopen
connection settings; remote launches cannot write controller credentials.

In **Settings → Providers & credentials**, connection fields wait for **Save**.
Each model's enable switch saves immediately, and a failed save returns the
switch to its saved state with an inline error. **Refresh live models** re-fetches
that instance's model list on demand, and **★ make default** sets the default
provider instance.

Provider connection and model choice never start a session. A person explicitly
chooses the session model and selects **Start**, or presses Cmd+Enter on macOS or
Ctrl+Enter. Start may also create a blank session, whose task is written later.
In an open session, **Send** posts a follow-up with the same default chord, and
**Steer** sends a mid-turn correction.

Choose a working directory so Evener can resolve the session's permissions.
Open **Access** to change **Access mode**. On a phone, tap **Access mode**
directly. An explicit sandbox override under **Advanced** takes precedence.
Task prose does not grant or restrict tool permissions.

The [first-task guide](../getting-started.md) walks through this path. The
[provider guide](../connecting-a-provider.md) covers authentication alternatives,
model-list limits and recovery.

## Settings

Choose a page by task. The [section list](../../cmd/evener-hub/frontend/src/panes/settings/sections.ts)
defines the order, labels, and search terms.

| Group | Pages |
| --- | --- |
| Preferences | Appearance, Conversation display, Input & shortcuts, Notifications |
| Agent setup | Providers & credentials, Agents, External harnesses, AGENTS.md, Session defaults |
| Extensions | Plugins, Skill directories, MCP servers |
| System | Hub, Hosts, Clients, Storage, About |

The filter trims the query and matches part of a label or keyword
without regard to case. For example, `font` finds Appearance, `Enter`
finds Input & shortcuts, `tokens` finds Conversation display, and
`pairing` finds Clients. A match opens a page. It leaves the choice of
control to the reader.

[Settings](../../cmd/evener-hub/frontend/src/panes/settings/Settings.tsx)
keeps the list beside the page on desktop. A bare `/settings` reopens
the last known section or Appearance. Phones show the list first.
Back from a page restores the filter and list position.

- [Routing](../../cmd/evener-hub/frontend/src/shell/routing.ts)
  accepts `/credentials` and `/settings/providers` for
  `/settings/credentials`. **Session defaults** keeps `launch-evener`.
  **Plugins** uses `plugins-manager`.
- [AppShell](../../cmd/evener-hub/frontend/src/shell/AppShell.tsx)
  replaces an explicit unknown section with `/settings/theme` before
  placing the pane. This keeps the host query and Forward history intact.
  The rule covers `general`, `display`, `plugins`, `inrepo`, and `mobile`
  on both layouts, even with a remembered page.
- `project` needs the selected directory and host. Open it from the sidebar
  project menu. It stays out of the global list and remembered selection.

**AGENTS.md**, **Session defaults** and **Project settings** keep unsaved
changes in memory while you visit other sections or go Back. Return to
the same host and directory to resume. Save to keep your edits before
reloading or closing the page. Revert or discard to use the saved values.
If the host changed while you were away, review the conflict before saving.

Clients offers a browser sign-in link, installation or Add to Home Screen
instructions, and native app pairing by QR code or sound. Session defaults
and the New session form offer **Commit provenance** for including the
Evener version, model, host, and session ID in commit messages the model writes.
Both also include a **Session spawning** control. Session defaults leave session
spawning off; **New session** can inherit that default, turn it on, or turn it off.
See [Configuration](../configuration.md#session-spawning).

For [project settings](../../cmd/evener-hub/frontend/src/panes/settings/sections/project.tsx),
confirm the selected host and directory before approving anything.
[Discovery](../../internal/launchconfig/paths.go) reads shared
`.evener/launch.toml` and local `.evener/launch.local.toml` from the
selected directory. Review each file before trusting its hash.
[Approval](../../internal/launchconfig/trust.go) follows project identity.
A branch switch or a linked worktree can reuse a previously approved
hash. Saving local overrides approves the saved file. The local form
remains available if inspection fails, but the hub refuses to overwrite
an unreviewed file.

For [automatic discovery](../mcp.md#approve-a-projects-servers), review
`.evener/mcp.json` at the Git root
and choose **Trust this file** in **Project settings**. Evener checks
the file's content even if you already trust the launch file.
If an approved launch file names another existing MCP file, look for
its own [review card](../../internal/launchconfig/mcp_trust.go).
The [resolver](../../internal/launchconfig/resolver.go) excludes a
file also named in **Session defaults** from this additional check.
A **New session** override applies to that session. On
[restore](../../agent/session_config.go), Evener remembers who
chose files inside the project. The [directory draft](../../cmd/evener-hub/frontend/src/panes/spawn/spawnDrafts.ts)
can retain this override after [launch](../../cmd/evener-hub/frontend/src/panes/spawn/Spawn.tsx).
Clear one-time paths from **Advanced → MCP config files** before the
next launch. The
[project page](../../cmd/evener-hub/frontend/src/panes/settings/sections/inrepo.tsx)
resolves the directory without that override, so it can still show
the file for review.

[Conversation display](../../cmd/evener-hub/frontend/src/panes/settings/sections/transcript.tsx)
starts with the current layout. Switching between Desktop and Mobile
keeps each layout's draft and save state. Changes request a new shared
default on the connected hub. Check the preview, then expand **Technical
details** for the confirmed revision and the shown and hidden items.
Wait for confirmation before relying on a draft. **Retry** after a
read failure fetches the defaults. **Retry** on a failed save can send
the proposed change again.

A local view takes precedence. **Use the shared default** clears only
that layout's browser override. Editing a shared default preserves
existing overrides. The independent **Open at unread replies** switch
belongs to this browser and works even without hub support for defaults.

Thinking is intent-level content: Chat omits reasoning rows. At Intent and
above, live and settled thinking render as unfoldable disclosures. Compact
rows use the shared icon rail and UI-size summary type when Reasoning is off;
Full retains the richer reasoning presentation. At Intent, thoughts between
adjacent calls sit inside the action group and fold with it, while the group
still counts only calls and a thought with no call stays on its own. "Thinking
open by default" controls their initial state, with an explicit reader choice
taking precedence. Broken-turn thoughts above Chat follow the same disclosure
and keep their neutral summary label.
[Appearance](../../cmd/evener-hub/frontend/src/panes/settings/sections/theme.tsx)
and browser notifications use [browser preferences](../../cmd/evener-hub/frontend/src/stores/prefs.ts).
Session list style has separate phone, tablet, and desktop values.
**Input & shortcuts** keeps **Enter sends** and **Character-key shortcuts**
local to the browser. The [shortcut editor](keybindings.md#shortcut-editor)
syncs overrides with the connected hub. Cmd+Enter on macOS or Ctrl+Enter
starts a task in **New session** and sends a follow-up in an open session by
default. See the
[composer examples](../daily-work.md#change-how-you-read-and-send-messages)
for Enter and Shift+Enter.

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

[Plugins](../../cmd/evener-hub/frontend/src/panes/settings/sections/marketplacesPlugins/index.tsx)
opens on **Plugins** with an installed count. The selected host applies
to both **Plugins** and **Directories**. Skill directories have their own
page.

- The [plugin list](../../cmd/evener-hub/frontend/src/panes/settings/sections/marketplacesPlugins/PluginsSection.tsx)
  groups installed rows by marketplace. Expand a catalog or filter the
  list to find a plugin. Use **Manage** beside a registered source to
  edit it, or **+ Add marketplace** to add a source. Adding a source
  installs nothing. [Installing a plugin](../plugins.md#install-from-a-marketplace)
  requires confirmation and enables it by default on that host. New
  sessions can use those defaults or a custom selection. Existing
  sessions keep their selections.
- A failed marketplace read leaves installed plugins visible. A failed
  plugin read leaves catalogs available. Cached plugin details remain
  readable, but changes wait for inventory recovery. Before confirming
  an install, the client checks whether the plugin has since appeared.
  **Directories** lets you edit extra plugin folders independently of
  either read.
- Retry a failed marketplace read before saving. Drafts can survive
  a failed read or reconnect on the same client. A clean editor follows
  incoming changes. If the source changes during an edit, choose
  **Reload latest** or **Keep my edits** before saving. Neither writes
  by itself. Switching hosts discards the draft.

Save or cancel before leaving the editor. Settings has no general
confirmation when you leave a page.

[Hub](../../cmd/evener-hub/frontend/src/panes/settings/sections/hub.tsx)
shows updates and resident daemons, dictation when available, and any
operation store quarantine notice. Its idle timeout concerns daemon
retirement. The [overview response](../../cmd/evener-hub/app_rpc_settings_overview.go)
can also report the listen address, spawn timeout, and token age.
The Hub page has no rows for those fields. Keep the token itself private.

[Storage](../../cmd/evener-hub/frontend/src/panes/settings/sections/storage.tsx)
keeps the browser cache visible. **Technical details** shows the state
and run directories and, when available, the past index and page size.
The config row gives the usual path. Run `evener hub endpoint --json`
as the service user with the service's environment and any `--config`
argument. Use its working directory or an absolute path. When `state`
is `running`, read `running.config_path` for the file the running hub
selected. The top-level `config_path` describes the inspection command.
**About** shows the hub version and commit when known.
The credits remain available if the overview fails.

When changing Settings, exercise the [web tests](../developing-evener/web-testing.md)
at the transport boundary. Check the selected page and host after Back,
Forward, and reconnect. Inspect the saved value or outgoing request.
Cover a local override alongside a shared draft, a failed inventory read
alongside a directory edit, and a filtered shortcut during recovery.
Check both layouts and themes in a browser.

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
magnifying-glass trigger opens `FindBar` directly; ordinary touch layouts route
their session-header and edge-gutter `Search` trigger to the command palette in
`searchFirst` mode (see
[Command surfaces](design-system.md#9-command-surfaces-palette-vs-composer) for
selection rules, inline older-history paging, and `FindBar` handoff). Find also
opens from ⌘F / Ctrl+F while that conversation holds the keyboard, from `/find`
in the composer, from the command palette's **In session** results or **Find in
session** header action, and from **Find in session…** in embedded cascade
column menus (ordinary session composers omit Find from `Session actions` at
every viewport height because the palette covers transcript search, and cascade menus also
omit it when the viewport is too short for the menu to hold it without
scrolling; `/find` and the chord remain). `/find` is a session command, so the
palette does not run it: typing it there hands it to the composer, as for every
session command.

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
- **The palette's In session section** searches the active transcript
  projection (`src/shell/palette/search.ts`), including reasoning summaries
  only when the active display mode shows them (raw reasoning traces are never
  searched), and pages older history inline before handing landable hits off to
  `FindBar` (see [Command surfaces](design-system.md#9-command-surfaces-palette-vs-composer)).
  A listed row Find cannot land on closes the palette without opening Find.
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

The [outline sync](../../cmd/evener-hub/frontend/src/stores/outlineTranscriptSync.ts)
writes recorded changes by key to `evener-session-cache` through
[`IndexedDBTranscriptCachePort`](../../cmd/evener-hub/frontend/src/stores/indexedDBTranscriptCache.ts).
Unfinished replies stay in memory. Messages up to 16 KiB live in the outline.
Longer messages keep a preview of up to 512 bytes there and one full copy
on disk once received. The reader loads that copy when it needs the message.
The outline keeps tool intent and outcome; opening a tool can cache its
arguments and output.

Readers of the same session share its live display. When a reader needs a hub
read, it starts alongside the cache lookup. An early disk result can paint
confirmed history; a late one cannot replace a newer reply or undo a Clear or
deletion. Offline, the reader can show the pages still on disk. The hub supplies
missing history and live session fields. The pane holds paging and scroll
placement while the display opens. Responsive remounts keep reading placement;
a new pane starts at latest.

The browser checks its 512 MiB soft target during idle work after cache
growth. Cold tool details go first; old conversations can remain offline for
as long as space permits. A quota denial can reclaim cold sessions. Schema
upgrades can discard cached history and refetch it without touching drafts,
the outbox or deletion fences. Active unfinished output and retained ended
bodies can exceed the background memory budget. Clear from Settings
suppresses persistence for the existing cache lifetime; a new explicit
foreground acquisition and authoritative read, or a new browser lifetime, can
then establish a fresh one. The affected surfaces are the session transcript
pane and its older-history reader; the settings storage row owns Clear.

Live updates refresh queues and questions only for the sessions they change.
A late question body refreshes its own session. Unloading a session releases
its listener without treating an unanswered question as resolved.

Command rows on the same thread snapshot can reuse the delegate fingerprint
when their summary suffix matches. History capture reuses an outline and
body size only for the same immutable object. A new object with the same
key and version can carry a newly available body.

DockHost tracks names for open tabs. Tabs, session headings and the document
title consult loaded navigation only when the live name is missing.
If neither has a name, an inactive pane keeps its saved
label. Changing the pane's type or session ref retires the old title hint.
Hydrated panes can publish their own tab titles without extra resource reads.
The cascade tab keeps the selected conversation's title on remount.

## Transcript reading position

See [Read earlier replies](../daily-work.md#read-earlier-replies-in-the-browser)
for the controls. Session panes and cascade columns use the same
[reader](../../cmd/evener-hub/frontend/src/panes/session/transcript/TranscriptBody.tsx).
Job logs have their own reader.

### Open a conversation

A fresh view normally starts at the end. When a reader changes
sessions or unmounts, for example when you close an Evener pane,
the browser can [remember the last settled turn](../../cmd/evener-hub/frontend/src/panes/session/transcript/flow/useSeenDivider.ts)
in the live tail. A tab reload or close can miss that cleanup.
Two tabs can overwrite the same record. At the first
usable opening, look for that turn and its successor in the loaded
history. The successor marks the boundary. **Open at unread replies**
defaults to off and affects the landing independently of the marker.

With the switch on, a finished successor can take the reader to
the divider or the first row of that turn. A pending question,
sandbox approval, or retained place away from the end takes
precedence. A pending ACP permission by itself leaves the jump
eligible.
If the successor is still running, skip the jump. An active
reader who scrolls away can follow a new **Failed turn** to its
row before returning to live work. A single tool error need not
fail the turn.

### Keep the entry in view

The [view registration](../../cmd/evener-hub/frontend/src/panes/session/transcript/flow/useTranscriptViewRegistration.ts)
keeps the reading point for each [view](../../cmd/evener-hub/frontend/src/panes/session/transcript/transcriptReadView.ts).
Start from the last coherent measurement before a resize, even
if another resize follows. Use the entry crossing the top of the
viewport or the next visible entry below it. Two views of the
same session can restore different entries.

The [anchor rules](../../cmd/evener-hub/frontend/src/panes/session/transcript/flow/viewAnchor.ts)
preserve approximate progress when lines wrap. Subtract viewport
height from entry height, with a minimum of zero. For example,
a 1,400px entry in a 400px viewport has 1,000px of travel. If you
have read 500px into it and it shrinks to 800px, restore 200px
into the entry. Two exceptions matter.

- If the bottom was already visible above the viewport's lower
  edge and the top was out of sight, preserve the visible tail.
  Keep a single visible pixel if that was all that remained.
- If only the viewport height changes, a reader away from the end
  normally accepts the browser's current position. For example,
  the [phone toolbar](../../cmd/evener-hub/frontend/src/shell/mobile/StackHost.test.tsx)
  can shift the scroll offset to keep the reading line in place.
  A pending restore uses the captured offset for an unchanged
  entry. An entry that starts below the viewport's upper edge
  also keeps its offset. Browser bounds apply.

During a local opening, keep the retained position pending even
when placeholder rows have appeared. Once the opening settles,
retry against the accepted rows and committed layout.

Resolve a streaming entry to its recorded key. Prefer a mounted
member of an expanded group. A closed group can stand in for its
members. Match by source before falling back to the nearest
message, preferring the preceding message on a tie. When the row
is outside the rendered window, request it and wait for layout.
Only fall back to the fraction of the whole scroll range when
there is no matching target. A settled empty view lands at zero.

Reflow leaves focus alone. A display change can restore focus to
the same entry, its visible proxy, or the transcript region. A
new scroll gesture or positioning command supersedes outstanding
placement. Retiring a view also retires its pending work. A
reader following the live end keeps following through passive
measurement changes. A temporary scroll limit during resize
cannot establish that intent for someone reading earlier entries.

### Measure before paging

[VirtualList](../../cmd/evener-hub/frontend/src/widgets/virtuallist/index.tsx)
owns the rendered range, keyed prepend compensation, and row
measurements. Measuring a new row during ref attachment can
cause React to mount the next set of short rows before the first
commit returns. Repeating that cycle can exhaust the update limit.

For a dynamic list, queue attached rows in a set. A microtask
checks batch identity, drops detached nodes, and passes each
remaining row to the virtualizer inside `flushSync`. Rows newly
mounted by that correction join the next batch. Later size
changes reach the list through ResizeObserver. Unmounting or
disabling dynamic measurement invalidates queued work.

A layout callback checks the rendered rows, sizer, and viewport.
For a retained entry, [restoration](../../cmd/evener-hub/frontend/src/panes/session/transcript/flow/useTranscriptViewRegistration.ts)
bounds the target to the available scroll range. Check that the
entry is visible and that the measured scroll position is within
1.5px of both the target and the virtualizer's offset. The
separate 4px threshold measures distance from the end.
Avoid adding the prepend distance a second time during restoration.

While a recorded opening loads, hold both short-page filling and
requests near the top. After placement, the
[scroll hook](../../cmd/evener-hub/frontend/src/panes/session/transcript/flow/useTranscriptScroll.ts)
rechecks the same session and scroll element. An upward request
can authorize a page within three viewport heights of the top
(minimum 1,500px). Landing there by itself leaves an
overflowing page alone. A visible, measured page that fits the
viewport, even exactly, can load more without a gesture. See [reader tests](../developing-evener/web-testing.md#test-a-transcript-reader).

## Sessions and global search

The Sessions filter narrows the list by text and status. All removes the
status restriction. Clearing the text keeps the selected status. Escape
clears the text first, then the status. An empty filtered list can open
global search with the current query. Closing search leaves the list intact.

The magnifier and Command-K both include commands, sessions and matches
from the focused transcript. The magnifier puts matches in the current
session first. Command-K favors an exact command. Enter opens the
highlighted result. Arrow selection follows the chosen result when
additional matches arrive.

In Overview, Agents shows the full tree for the original session. Jobs,
Watches and Tasks belong to the selected session or agent. Use the named
parent link to go up one level and Back to revisit the previous view.

## Needs you

The [queue control](../../cmd/evener-hub/frontend/src/panes/session/NextNeedsYou.tsx)
shows **Needs you** and the next session's title when available.
Press it to advance. Press **More** (the down chevron) or hold
the main button for 500 ms to choose from the other loaded sessions.
Moving more than 10 CSS pixels, releasing early, or cancelling the gesture
ends the hold. A completed hold consumes the trailing click.

The list focuses its first enabled button, which can be **Load more**.
If none qualify it focuses the list itself. Escape returns focus to More.
Scrolling inside the list keeps it open. Outside clicks, outer scrolling,
and resizing dismiss it without forcing focus back to More.

Needs you floats above the input with clearance at the end of the transcript.
It shares the desktop work row when a task or goal is visible. On desktop
it stays in the main conversation. On phones it follows the visible
conversation and disappears in the agent inspector. A pending question,
approval or permission request hides it until the decision is resolved.
New Content floats independently over the transcript.

The control appears for an available successor. It can also appear
when the controller can request a page and either the queue reports
more rows or it already lists a different session. That keeps a
populated page usable during a retry. A count in the navigation manifest
alone cannot put the control on screen.

Text input through an IME, a pending question or approval,
an external harness permission prompt, the palette, or a blocking
modal can hide it. Ordinary editor focus and a saved draft leave it
available. A change of reader invalidates a pending jump. If the same
reader loses the control, `ConversationBody` cancels the jump.

Keyboard Next, the palette, and the footer control use the
[same controller](../product/attention-navigation.md#controller-ownership).
The list and palette label unavailable rows **Refreshing** or
**Couldn't refresh** when the controller knows the reason. Tab can
reach these rows in the list, but clicking or pressing Enter on one
leaves the list open. Fresh rows on other pages still work.

The last visible page with data supplies the remaining
count. Once a visible page settles, a larger manifest count cannot
keep **Load more** alive. A failed page can still be retried.

See [history and draft retention](../product/attention-navigation.md#hops-and-retention)
for what Back restores and how phone toolbar Back chooses its destination.

## Session Overview

Use **Show Overview** on desktop, the header button on a phone,
or the edge control on Duo. You can also open Overview from a rail
row or an embedded cascade column's menu. The ordinary composer's
session menu leaves inspection to the header and sidebar.

After you dismiss Overview, a session you haven't inspected starts
on **About**. Switch to a new session while Overview is open and it
keeps the current tab. A return visit can restore the session's own
tab and open or closed state. Submit `/status` to select About even if
Overview is already open. The desktop footer opens the tab you
select and focuses its pane first.

| Tab | What to look for |
| --- | --- |
| About | Check the goal, usage, workspace, session, and launch settings. **Usage** shows tokens used against the model's context window, or the configured auto-compact threshold when set, with percentage and remaining headroom; a `~` on the window marks an assumed window, and ended sessions omit the meter. Where goal editing is available, choose **Set goal** for a new goal, **Save** for an edit, or **Clear** to remove it. Leaving the field won't save an edit. |
| Links | Filter saved links, switch between Recent and Grouped, or open a local file beside the conversation. |
| Agents | Compare active subagents with the total at every depth. Expand inactive branches for finished runs. |
| Jobs | Check running and total background jobs in this session. Expand completed jobs to find failures too. |
| Watches | Compare armed watches with the total in this session. Expand a watch to check its conditions and deliveries. |
| Tasks | Compare completed and cancelled tasks together with the session total. A task can have notes. Expand it to read them. |

Scroll to fetch more agents, jobs, and watches. The totals can
include rows you haven't loaded yet. Expand inactive agents to
fetch older branches. If a session has four tasks, one done and
one cancelled, **Tasks** shows `2/4`. It can show `0/0` before
a task summary arrives.

`/tasks` toggles a separate Tasks pane. Saved Details panes still
open. A checked cascade menu item closes that session's Overview.
The rail action opens the requested session. See
[sidebar sizing and placement](design-system.md#13-cross-platform-shell-navigation-and-chrome).

Phones use the same sidebar as a full-screen surface. Opening transfers focus
inside after the menu closes, and Tab stays inside until dismissal. Closing
returns to a visible opener or a visible session-actions control for the intended
session, preferring the originating pane. Existing footer categories retain
their owning-pane fallback. If child drilling replaces those controls, focus
returns to the intended parent's visible breadcrumb outside Overview without
navigating or creating a pane. Desktop Overview remains nonmodal.

Once a navigation location confirms the already open parent, the shell ends
route deferral. Opening a child can keep that child focused while
the address bar retains the parent URL on both phone and desktop.

### Follow a chain of agents

On desktop, choose **Agents** and select a direct child of the root.
Its conversation opens beside the main pane. If you started in a
secondary tab, the inspector can share that tab group. Select a
grandchild to see both generations in the inspector. Each column
scrolls separately. Earlier ancestors appear as narrow strips.

- Choose an ancestor's strip or its name in the footer to go back
  to it. Use its counters to inspect work without leaving the
  current branch. Selecting a different child there replaces the
  rest of the path.
- Before sending, check the name of the conversation above the
  message box. If Evener says the owning session still holds the
  child, go to the owner to request a follow-up.
- Close the tab to return to the original pane. If the tab strip is
  hidden, use **Return to previous view** where offered.

In a phone browser, selecting an agent opens its conversation.
If you narrow a desktop workspace with a cascade open, the phone
layout shows only the selected conversation. Use **Back** to leave.

## Workspace geometry

[DockHost](../../cmd/evener-hub/frontend/src/shell/DockHost.tsx) owns the desktop
Dockview integration. Its empty floating overlay host stays out of layout so
cached grid dimensions cannot enlarge the document during a native window resize.
Dockview still owns layout and resize observation. Populated floating windows
keep their placement, permitted overhang and native pointer input, including
input outside the workspace bounds. The integration does not clip those windows.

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

The closed effort control beside the model picker shows the tier, such as
`high`, whether you follow the model's default or pin that tier. Open the
picker to see which is selected: `high (default)` follows the default as it
changes, while `high` pins the tier. The thread's `defaultReasoningEffort`
updates on each model switch. If you follow the default and Evener can't
resolve a tier or send one to the provider, the closed control shows
**Effort** and the open picker shows `(default)` selected. Some APIs only
turn reasoning on or off. Others require a tier the model lists as supported.
The new-session form uses the same labels for the effort it inherits from
the launch configuration.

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

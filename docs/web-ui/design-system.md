# Evener Web Hub — Design System & Style Guide (v3)

Status: **current editorial design system**. The canonical
system for the React + CSS Modules frontend under `cmd/evener-hub/frontend/src/`.
The real `/dev/widgets`, `/dev/type`, and `/dev/surfaces` galleries show it in both themes.

**Platform scope.** This guide governs the web frontend, including its phone browser
layout. The native iPhone app is governed by the [Swift app guide](../../ios/README.md).
The web's one palette is [the shared palette source](../../appwire-client/typescript/palette.ts). Typography, geometry, and navigation remain
platform-native: do not copy this guide's type sizes, radii, or breakpoint rules literally
onto iOS. The native app uses neutral light/dark surfaces, SF interface text, optional
Source Serif reading text, Menlo evidence, and native stacks and sheets.

The iPhone app hosts this same mobile workspace. Its shell draws the ordinary
conversation header with iOS controls. The web composer, navigation, Find,
Sessions, Overview, sheets and menus share a material palette with translucent
fills, highlights and edges. Safari, other iPhone and iPad browsers, and the
Home Screen web app use these same controls. Long lists, messages, code and
documents keep their reading surfaces. The native shell starts opaque until
iOS reports glass availability. Browsers use their backdrop support and
reported transparency and contrast preferences. Settings changes take effect
in place.

In an iPhone or iPad conversation, the composer and its floating menus use a
single Glass-HQ scene over the visible transcript. A worker served by the hub
draws the material. WebKit keeps the editable field, action labels and touch
targets above it. The controls retain their CSS material until the renderer
is ready and whenever it becomes unavailable. Reduce Motion keeps the CSS
material and stops the transcript renderer.

The Duo inner display keeps the Board and the reader side by side while there
is room for both at the chosen text size. When iOS reserves a side edge for
the status area, the native edge rail or the Home Screen `EdgeGutterRail`
owns the workspace's edge actions, keeping the `sidebar.leading` control
anchored in the bottom-most slot across reader, Welcome, navigation pages,
the Sessions
drawer, and Overview (see §13 and the
[Duo layout guide](../design/mobile/iphone-duo.md)). The composer stays with
the conversation.

In the hosted composer, WebKit owns editing, selection, dictation and the
keyboard. Value selectors use the platform picker. Command menus and inline
completions use the shared web actions, with system text, thumb-sized rows
and a denser glass surface so commands stay readable over a conversation.

The approved [editorial-instrument design](../superpowers/specs/2026-09-09-tufte-webui-design.md)
supersedes the Beautiful UI aesthetic mandate for palette and typography; shape, enclosure
and elevation follow the radius ladder and elevation steps in §2.
It does **not** replace the interaction law, widget APIs, semantic color meanings,
accessibility floors or honest-liveness rules. Source now implements tokens, shared
widgets, typography, inline tool/delegate hierarchy, shell, forms, composer and ledgers.
Some surfaces inherit shared styling rather than a separate redesign; see
[source coverage](#editorial-source-coverage). Release verification is recorded separately
under [acceptance and limits](#acceptance-and-limits); this guide is not a release certificate.

**Provenance and attribution.** The 2026-08-13 system adapted
[Beautiful UI](https://www.beautifului.dev), MIT License, Copyright (c) 2026 Shane Levine.
Its licensed attribution remains at `cmd/evener-hub/frontend/LICENSES/beautiful-ui.txt`.
The interaction patterns and widget inventory below retain that history. Earlier visual
systems (the server-rendered hub, wave-2, Fjord/Ledger, Beautiful UI) are recorded in git
and [decisions.md](decisions.md), not repeated here as competing current mandates.
Source Serif 4 is self-hosted from `@fontsource-variable/source-serif-4` 5.3.0,
SIL Open Font License 1.1; the package notice and license are reproduced below.

---

## Action icons

Use the same symbol for the same action in the browser, the installed Home
Screen app, the iPhone shell and the on-device editor. The hub draws these
symbols from [Lucide](https://lucide.dev) (ISC); native iOS controls use the
corresponding SF Symbols.

Import each icon from its own path, such as `lucide-react/icons/plus`. Importing
from `lucide-react` itself makes every unit test file that reaches the icon load
the whole set. Type-only imports from it are fine.

| Action | Shape | Lucide icon | iOS symbol |
| --- | --- | --- | --- |
| New session, including within a project | Plus | `plus` | `plus` |
| Send a message or start a session | Paper airplane | `send` | `paperplane.fill` |
| Attach an image | Paperclip | `paperclip` | `paperclip` |
| More actions | Three horizontal dots | `ellipsis` | `ellipsis` |
| Back | Backward chevron | `chevron-left` | `chevron.backward` |
| Show or hide Sessions | Window with the leading sidebar marked | `panel-left` | `sidebar.leading` |
| Show or hide Overview | Window with the trailing sidebar marked | `panel-right` | `sidebar.trailing` |
| Search or find in a session | Magnifying glass | `search` | `magnifyingglass` |
| Settings | Gear | `settings` | `gearshape` |
| Switch hubs in the iPhone app | Server rack | `server` | `server.rack` |
| Close a sheet | Cross | `x` | `xmark` |
| Share through the system share sheet | Up arrow emerging from a square | `upload` | `square.and.arrow.up` |

The plus opens a new-session form. The paper airplane submits it. A compact
composer shows the plane alone in a circle. A wider composer can also show
**Send** or **Start**. Keep the action name on an icon-only button for people
using a screen reader. Include a count in that name when its badge
conveys information, as with sessions that need attention.

Shared web action glyphs use an 18 px canvas on a roomy desktop and a 24 px
canvas on a phone or coarse pointer. Keep a 44 × 44 px touch target for a
standalone icon button. Center the visible strokes on both axes and leave room
for the full stroke, including rounded ends. On a labeled button, center the
glyph in its own slot beside the text. Check the control at its rendered size
in light and dark themes. The **IconButton**, **Menu** and **SendIcon** sections
in `/dev/widgets` render the production drawings.

Every web icon paints one optical weight: 1.5 CSS px at every box size
(`widgets/internal/iconStroke.ts`). Lucide states its stroke in viewBox units,
so each glyph opts into `nonScalingStroke`; a 12 px glyph and a 24 px glyph
then draw the same line, and `styles/icon-family.contract.test.ts` fails any
other declared weight, any icon element drawn without the exemption, and any
stylesheet that states a stroke weight. A glyph reached through a lookup table
(`widgets/toolicon`, `widgets/chevron`, `panes/session/transcript/tools/taskCheck`)
is covered where it draws instead: each of those suites asserts the 1.5 px
stroke and the non-scaling effect on the rendered nodes. The same contract applies to the glyphs that
are not actions: `widgets/toolicon` (one glyph per tool family),
`widgets/chevron`, `widgets/dialog/CloseIcon`, `widgets/openbutton`,
`widgets/copybutton`, `widgets/sendicon`, `widgets/steeringglyph`,
`widgets/failureglyph`, and the pane glyphs beside them.

The product mark (`widgets/toolicon`'s `mark` kind), the Forge brand marks
(`panes/session/composer/ForgeMark`), the app mark in
`notifications/favicon.ts`, and the meter and cadence charts keep their own
drawings: a brand mark must not change when the icon family does, and a chart
mark's weight is part of its data.

## Design model: an editorial instrument

**Conversation supports understanding; evidence supports verification; controls support
intervention.** This is our design argument, inspired by Tufte, not a quotation or a claim
of measured usability improvement. Typography and spacing serve that division of work.
The reader should be able to follow a claim, inspect what happened, and act without
losing the conversation that made the evidence relevant.

- **Put evidence beside claims.** A tool row leads with authored intent, then the exact
  action and target, then native code, diff, output or structured evidence. Intent explains
  why; it does not replace the action or prove the result. This adds hierarchy rather than
  another generated summary for the reader to trust.
- **Disclose detail, not consequences.** Collapse bulky evidence to keep a conversation
  readable, but leave failure and actionable status legible. Disclosure inspects in place;
  Open navigates independently. Neither action should accidentally trigger the other.
  Progressive disclosure costs an extra action to inspect detail; it must not conceal
  the reason to inspect it.
- **Shared desktop icon rail (Option A).** Above `700px`, every transcript run row sits inside `.runContent` or `.intentGroupItems` (`--speaker-gutter`, 34px) and seats its leading icon in the `0–24px` speaker-avatar column via `styles/railseat.module.css` (`.seat` + `.gutterPull`) — live/compact/settled thoughts, tool calls, folded tool runs, static and collapsible notifications, steering dividers, and turn failures — so every line of readable text aligns on one unbroken vertical margin at `34px`. Below `700px`, the gutter collapses and leading icons sit inline ahead of their line.
- **Keep thinking at intent density.** Chat omits reasoning rows. At Intent and above,
  compact live and settled summaries share the icon rail, the transcript activity
  type, and a `--rhythm-item` vertical inset. Their chevrons disclose the same quiet,
  italic reading text. Full keeps the richer reasoning presentation with its settled
  bulb seated in the same icon rail.
- **Keep different facts distinct.** Delegate lifecycle, attention, immutable launch receipt
  and child-authored report answer different questions. A successful launch is not finished
  work; an earlier report is not current activity. Prefer an honest unknown to an inferred
  success. This is less reassuring than a single green badge, but more useful for supervision.
- **Preserve the path into evidence.** Nested transcript inspection retains the owner and
  immediate parent. Back returns to that parent, not an arbitrary focused pane or the root;
  when the exact originating surface survives, retain its identity even if a session and a
  read-only transcript share a ref. Context bookkeeping is the cost of letting a reader
  investigate without rebuilding their place. See
  [Open routing](../../cmd/evener-hub/frontend/src/panes/session/transcript/openTranscript.tsx)
  and [retained origins](../../cmd/evener-hub/frontend/src/shell/workspace.ts).
- **Let filename Open own its placement.** On a settled session route, opening
  or reopening a filename moves the exact source pane to main and opens
  the document beside it. A read-only transcript takes that place even if
  a session pane shares its ref. When an inspector column opens a file,
  the inspector (`sessionZoom`) keeps its secondary slot and the routed
  session stays in main.
  Filename links remain source-bound through popout content updates and redocking.
  The canonical document binding retains that source for Back. Reconnect and
  settled location refresh do not replay the old route over this selection.
  Route reconciliation waits until the opening stack finishes when document
  hydration publishes a reference before the exact source owner arrives.
  New or pending URL intent still takes precedence. Generic documents and
  stale or mismatched source bindings do not override route placement. See
  [document Open](../../cmd/evener-hub/frontend/src/panes/doc/openDoc.ts) and
  [route reconciliation](../../cmd/evener-hub/frontend/src/shell/AppShell.tsx).
- **Return to reading, not a fresh end landing.** The pane-lifetime transcript
  read view retains the source's measured entry and offset while a document is
  open. The session pane owns that reader, so the capture is restored when the
  conversation remounts rather than by a separate read-only transcript view:
  [transcriptReadView.ts](../../cmd/evener-hub/frontend/src/panes/session/transcript/transcriptReadView.ts)
  holds the capture and
  [useTranscriptScroll.ts](../../cmd/evener-hub/frontend/src/panes/session/transcript/flow/useTranscriptScroll.ts)
  admits it before scroll initialization, including when content arrives after
  hydration. The shared body and VirtualList still own committed measurement and
  restoration. A retained away reader does not acquire end-follow intent from an
  unmeasured port. For fresh readers, follow the [opening rules](../product/attention-navigation.md#opening-position).
  Newer reader movement supersedes the retained capture.
- **Reconstruct the host, not the workspace.** Switching from a living phone
  workspace to desktop, including its first desktop mount, restores dockview
  geometry around the exact living pane records, their current slots and the
  latest selection. Document Back owners, captured
  file references and reopen generations stay with those records, outside pane
  params and saved layouts. Phone-created panes survive; closed panes do not
  return from stale geometry. Cold layout restoration creates fresh records and
  honors route intent without resurrecting runtime owners. Programmatic slot
  moves do not count as user selection. DockHost moves only panes whose logical
  slots change, keeping the promoted main isolated and leaving unchanged-slot
  panes in their user-chosen groups. Params, document-binding and pane add/remove
  publications do not collect secondary splits into one group. Cold and live
  restore retain saved group geometry; live slot changes made on phone reconcile
  against saved placements without moving unaffected panes. See
  [desktop recovery](../../cmd/evener-hub/frontend/src/shell/DockHost.tsx).
  The phone shell (`StackHost`) slides between panes as the Slide recipe
  (recipe 4 in [motion.md](motion.md)).
- **Quiet the frame, lift what you act on.** Pane scaffolds and tables stay square and flat;
  fine rules and aligned columns carry the structure. A section is a `Card`. The composer,
  selected rail row and secondary buttons keep their lift. One object gets one edge. Fields
  look editable, overlays retain boundaries and keyboard focus remains visible. Distinguish
  attention, activity, failure and selection with text or shape as well as color.
- **Let the conversation read as conversation.** At every width, the speaker row
  introduces the words that follow. Delivered messages sit directly on the page. Spacing
  and aligned icons group routine tool calls. A failed call stands out before the reader
  opens it. Keep native evidence inspectable and the Open action separate from the
  disclosure. Pending delivery keeps its own cue.
- **Optimize readable density, not maximum density.** Prose gets a reading face and measure;
  operations use compact sans; machine evidence uses mono. Larger prose occupies more space
  but separates reading from scanning. Shared size and width preferences remain available.
  Phones reflow speaker rows, controls and evidence rather than shrinking a desktop page;
  wide evidence scrolls within its surface instead of widening the page or shrinking targets.
- **Keep session reading controls in the header.** On desktop, Find in session occupies the
  session pane header's action slot as an icon-only secondary square; below 900px, ordinary
  touch session headers carry Search (opening the command palette in search-first mode, §9)
  beside Overview as 44px icon controls (§12, §13), while single-pane `/thread/{ref}` share
  links keep direct Find in session. On desktop, the ordinary composer menu leaves Find to the
  header and Overview to the sidebar's Hide/Show control, and retains Verbosity, turn verbs, and
  session management. Rail and embedded-column menus keep their existing inspection access.
  Mobile session titles align left; see §13 for Sessions, Board, and Back placement across
  non-gutter and edge-gutter layouts.
- **Keep session status inside its pane.** Every visible desktop session pane ends
  with its own
  flush status footer, never one strip spanning sibling panes. The footer leads with that
  session's working directory and repository/branch, then its Agents, Jobs, Watches and Tasks
  counts. A count click focuses the owning pane before opening the matching Overview category.
  The shared sidebar retains its scope breadcrumb and an accessible, visually hidden
  “Overview kind” label. About is the first category and has no footer counter.
  On the mobile and tablet shell (`899px` and below, Home Screen safe-area windows with
  under `900px` of workspace width, and primary-touch landscape phones up to `1000×700px`
  including the Duo's `951×669pt` inner display), phones keep one bottom surface:
  the pane renders no separate footer strip below the composer. The control row carries
  Attach, the session menu and Send or Stop, plus Steer whenever the card is expanded. Overview holds the activity tabs and
  session facts, so their arrival never moves the card's persistent controls. The card remains the
  lowest interactive surface. The composer dock owns the home-indicator band, and that band is one
  token: `--dock-clearance` in `tokens.css` (`max(0px, env(safe-area-inset-bottom) -
  var(--keyboard-inset, 0px))`). Every dock reads that one value, and it yields when the
  on-screen keyboard covers the band. The working-directory strip follows that shell breakpoint:
  mobile and tablet shells read the session's working directory and branch through the top bar's
  Overview (About), while desktop shells retain the separate status footer. An empty composer
  with room folds to one row: Attach keeps its leading utility slot, the message field
  keeps a readable floor left of the status chrome and absorbs all leftover width, and
  the session menu sits flush beside Send or Stop with no hidden-Steer gap. When content
  arrives, Attach and the primary action keep their slots while Steer enters to the
  primary action's left (shifting the menu left only when inline Steer appears). Steer
  draws as a steering wheel at the attach clip's and Send plane's own size, so the row
  reads as one set of glyphs; its word follows them at the same rung.
  On desktop, tablet, and Duo inner layouts, focus, including session-opening
  autofocus, never grows the empty card; typing or another content contribution expands
  it immediately. Clearing while focused keeps that expanded shape stable,
  and leaving the empty editor folds it on the spatial recipe (§5). The space
  around the card keeps its outgoing height until the animation starts, so a
  transcript resting at its end stays there through the fold. The folded empty row
  hides inline Steer; Session actions keeps queue draining available whenever
  inline Steer is unavailable. A focused clear preserves the
  existing control geometry. Where the 559px pane-width compression rung
  hides Send, Stop and Steer's words, their glyphs and accessible names remain.
  At container widths up to 340px, the card yields its inline padding and column
  gap in every state; the field's own text inset remains, leaving half the card
  for writing beside three tap targets without moving them when content arrives.
  A narrow phone's resting composer (`< 600px` wide or `< 600px` tall) stays a
  compact one-line pill (Attach, field, Session actions, Send or Stop) through
  mount autofocus and expands on explicit editor tap or focus, or when draft or
  attachment content arrives, to reveal Model and reasoning effort below the
  editor so either can be changed before typing. Duo inner displays (669×951
  portrait, 951×669 landscape) and tablets
  (>= 600px wide and >= 600px tall) keep the same one-line folded chrome ladder
  as desktop: below 620px card width the resting row drops its effort readout
  before the model label yields, and editor focus returns the dropped effort
  readout in place without resizing the row; only content (a draft, an
  attachment) stacks the card. At the 466px Duo cover width the resting pill
  drops its block padding and field gap (`promptcard.module.css`'s 440–500px
  portrait query, with the matching dock gap in `composer.module.css`), and
  focus or content expands the card to expose Model and reasoning effort while
  keeping persistent controls anchored at zero bottom padding and zero Attach
  inset. The four activity categories stay in the app's Overview tabs. The
  OS-owned Duo system rail is not a public customization surface, so no counters move
  there. The Overview underline tabs meet the 44px `--tap-min` floor.
- **Let the lowest footer own the safe area.** A pane with a flush `edgeFooter`
  below its padded composer footer gives that edge footer the home-indicator band
  at every width. The composer footer keeps only its ordinary `--space-3` gap, so a
  wide landscape phone cannot reserve the same band once above the status bar and
  again inside it.
- **Keep the loading face honest and seat-scoped.** A loading session pane shows a `Loader`
  status over a static four-line `Skeleton` and delays its force-stop recovery copy by
  eight seconds (`RECOVERY_HINT_DELAY_MS` in
  [Session.tsx](../../cmd/evener-hub/frontend/src/panes/session/Session.tsx)); the pane's
  face has no presentation footer while loading. The deleted and loading faces stay with the
  seat ([ConversationBody](../../cmd/evener-hub/frontend/src/panes/session/ConversationBody.tsx)):
  a cascade column renders its own bare `Loader` inside its column chrome, keeps its
  verbosity control when the conversation is unavailable, and inherits none of the pane's
  recovery affordances.
- **Keep session inspection together.** Where session action menus offer Overview, they retain
  the intended session's category choice. `/status` selects About without toggling a
  standalone Details pane. About reuses the shared Details renderer and its accounting.
  Phones move focus into the full-screen Overview after menu dismissal and contain Tab
  until close. Return to a visible, connected opener, then a visible control for the
  intended session, preferring the originating pane. Desktop remains nonmodal. Existing
  standalone Details views and the `/tasks` pane toggle retain their behavior.
- **Keep inspection readable at larger text sizes.** Desktop Overview defaults to 320px
  wide and is user-resizable (`280–640px` on fine pointers, `340–640px` on coarse pointers
  so all six 44px-tap-floor tabs fit without clipping, clamped against narrow desktop
  viewports and reserving a `460px` center workspace floor beside an open Sessions rail)
  from its left edge using the same edge-resize separator contract as the Sessions rail.
  When the viewport cannot fit both sidebars beside that `460px` center floor (for example
  a widened rail at `1024px` or a `920px` desktop window), the left Sessions rail yields
  transiently in memory without mutating the persisted `sidebarHidden` preference, returning
  automatically when Overview closes or the window widens; explicitly showing the sidebar
  (`Show sidebar` or `⌘B`) while yielded closes Overview and restores the rail. Its desktop
  top chrome row places Hide Overview on the leading inner seam with its bottom rule aligned
  with `PaneScaffold`'s header rule, and places the wrapping scope breadcrumb directly below
  that row.
  Both desktop and mobile use one shared `Tabs` underline tablist with six
  two-level headings (About, Links, Agents, Jobs, Watches, Tasks: label on top,
  count underneath; About stays a single centered label) without wrapping onto
  multiple rows or shortening labels or counts, scrolling horizontally when
  larger text sizes or narrow widths exceed the strip. Links has its own tab
  with its inline filter field and Recent / Grouped mode switch on one row,
  per-link relative timestamps via `ActivityTime` in Recent mode when `addedAt`
  is set, hover-underlined label rows (with Open beside for local files), and a
  sticky bottom destination bar (`pointer-events: none`) that reveals the full
  wrapped URL on hover or keyboard focus instead of stacking multi-line URLs
  under every row. About omits empty groups. Its sections can include
  inline-editable Goal (with a quiet empty row when the session supports goals,
  explicit Set goal or Save, Clear for an existing goal, and Cancel),
  Activity (subagent and task progress, running jobs, and watches),
  Usage, Timing (Started, Updated, and work time), Workspace (repository
  and branch, copyable directory, distinct project, and host), Session
  (State with `StatusDot`, model and effort, copyable session ID, and
  role for managers), and a collapsed Launch settings disclosure. Its body
  scrolls vertically while the page stays fixed. Phone controls retain the tap
  floor.
- **Keep Overview lists compact.** Agents, Jobs, and Watches fetch more
  rows as the reader approaches the static `Skeleton`. Agents can
  pause at a closed history group once only settled runs remain.
  The top-level history counts come from the subtree summary for
  Agents and the session summary for Jobs. Leave an unknown total
  unnumbered. Tasks loads the whole list. All four lists share the
  body padding and `--space-1` row gap. See [loading Overview lists](../product/session-activity.md#loading-overview-lists).

  Check long names and intents together on a narrow screen. Try a
  short name beside a 200-character intent at 360, 390, and 430 CSS
  pixels, with larger text and several nested branches. Check both
  themes. Keep the name recognizable and the time readable.
  Try the center and edges of the disclosure button. It should fold
  the branch without opening a conversation. Check keyboard focus
  and the touch target in a real browser. The old Activity tree
  used a separate Open button and a different layout.
- **Preserve useful saved placements.** Workspace restore omits retired Activity
  panes through its unknown-pane handling. Registered panes keep their bodies and
  reachable tabs; valid session routes win before Welcome. Overview restores its
  own open/category choice independently. Inline discovery keeps its existing
  scope and renderer.

The provenance corrections and nested navigation/focus repairs change behavior. Folding,
disclosure persistence, keyboard rules, preferences and semantic hue roles are retained
contracts, not inventions of this redesign. Other surfaces gain a coherent shared system
without necessarily gaining a new workflow; the coverage section identifies that boundary.

**Review questions.** Can a reader distinguish intent from execution and a receipt from a
report? Is failure visible before expansion? Can they open evidence without toggling its
disclosure, then return to the immediate context? Are editable fields and keyboard focus
unmistakable in both themes? At phone widths and larger text settings, do prose, controls
and wide evidence remain usable without hiding content? Review the real components and
workflows, not only token swatches.

## Inline tools and delegates

**Tools stay in the conversation.** Use the shared
[ToolRow](../../cmd/evener-hub/frontend/src/panes/session/transcript/ToolRow.tsx)
grammar: authored intent first, then action/target and compact result metadata.
Descriptors supply content and native evidence, not independent row layouts.
Keep disclosure separate from file/transcript opening; retain existing folding and
disclosure persistence. Evidence stays in its native code, diff, output or structured
renderer rather than becoming a second prose summary.

**Match counts to what they count.** Tool intents and action counts use the same
regular italic sans: 15px on a 21px line at the default text size, scaled with the
reader's font setting (`--font-transcript-activity`). Use `--ink-hi` for both.
Compact thoughts, their token counts, and steering labels use the same type in
`--ink-mid`. Expanded evidence keeps its own typography.

**Group routine work by spacing and alignment.** Leave the page visible between calls,
with no card or vertical line around the run. A prose or notification row breaks the
run. Keep the action divider even for a single call. Its hairline header has 2px of
vertical padding per edge, and its open body starts at the header's bottom. A collapsed
Thought takes only the space its disclosure needs. On narrow screens and coarse pointers,
each disclosure and separate Open control owns at least 44px in the layout, including Open
on a wrapped summary's last line. Let larger text and expanded evidence grow the row.

Keep each kind icon at the head of its row. A failed call gets a quiet `--surface-1`
band and its failure glyph even while collapsed. Opening evidence reveals it directly
under the call on `--surface-inset`, with one hairline above. Keep the native code,
diff and output boundaries, including their internal scrolling.

A failed call badges its kind icon: the `--danger` ✗ overlays the icon's
bottom-right corner instead of opening a second inline column beside it, so the
failure marks the glyph the reader is already scanning. The badge is a sibling
of the aria-hidden icon seat, not a child, so the seat's hidden state never
hides the one signal on the row that says the call failed. A descriptor with no
kind icon keeps the inline cross; a failure is never unmarked.

**Delegates are durable collaborators, not launch-tool status.** The inline
[delegate renderer](../../cmd/evener-hub/frontend/src/panes/session/transcript/tools/subagentModule.tsx)
and [row model](../../cmd/evener-hub/frontend/src/panes/session/transcript/tools/subagentModuleStore.ts)
take lifecycle from the owning thread's stable delegate projection. Keep the immutable
launch receipt separate: a completed launch call does not prove the delegate completed.
Without authoritative owner state, only an explicitly in-flight launch proves activity;
otherwise show unknown rather than infer success or liveness from the receipt or child
transcript. Attention is a separate signal from lifecycle.

Use the current run's start for elapsed time, not the old launch receipt. Child-authored
words remain distinct from machine metadata and may remain visible on resumption; they
do not establish current lifecycle. Expanded activity shows the five most recent authored/activity
items, with full history behind Open transcript. Omit unavailable counts and timing;
distinguish unavailable activity from an empty loaded transcript. These are provenance
rules, not permission to fabricate a summary or rewrite stored evidence.

### Reading a shell call

[ToolCallItem](../../cmd/evener-hub/frontend/src/panes/session/transcript/ToolCallItem.tsx)
resolves the renderer and remembers disclosure choices across
remounts. The reader can reveal the summary and the body separately
when the display level hides both. Use ToolRow's native buttons,
`aria-expanded`, and separate Open action. Test with Enter and
Space. Opening a row can request a missing body. Keep the loading
state distinct from a command that produced no output.

[Shell calls](../../cmd/evener-hub/frontend/src/panes/session/transcript/tools/shellTool.tsx)
share a renderer for `shell`, `exec_command`, and `run_shell_command`.
The collapsed summary can name the command. Opening it substitutes
**Ran a shell command** so the formatted command appears once.
A failure alone does not open a call. Display settings and explicit
toggles determine whether the shell body opens.

- Use the typed `exitCode` first. For older shell records,
  [shellOutput](../../appwire-client/typescript/toolEvidence.ts)
  looks for a trailing bracketed footer or buffered `exit_code=`
  trailer. Treat this as a fallback. A command can print similar text.
- An [exit alone](../../appwire-client/typescript/itemFailure.ts)
  earns a small cross with the nonzero code as its accessible
  label. A nonblank tool error or a failed or interrupted status
  gets the failure treatment instead.
- If a nonnegative typed code lacks a matching trailer, the
  foreground body appends `[exit N]` for display. Keep any
  conflicting text. Never synthesize an exit line from `-1`.
  A background receipt opens a [job preview](../product/session-activity.md#browser-output-reading)
  and links to the log.

### Display and copy

The [browser](../../appwire-client/typescript/toolSummaries.ts) and
[iPhone](../../ios/Packages/EvenerKit/Sources/EvenerCore/Transcript/ToolSummary.swift)
can omit a leading `cd <cwd> && ` when the directory is known and
a command follows. Match the directory and spaces as given. Leave
quotes, other paths, and other separators alone. A change of working
directory can make an old prefix visible again.

The expanded browser call takes `command` or the older `cmd` argument.
Pass the original to **Copy command**. The [widget](../../cmd/evener-hub/frontend/src/widgets/shellcommand/index.tsx)
shows the formatted command without a language label or line fold.
Its [scanner](../../cmd/evener-hub/frontend/src/widgets/shellcommand/shellCommand.ts)
preserves source newlines. It can break after top-level `&&`, `||`,
`|&`, `|`, `;`, `;;`, `;&`, and `;;&`. Keep trailing spaces and
tabs with the operator. Indent the next line by two columns in CSS.
Skip a break before an existing newline, backslash-newline, or
the end. Leave a lone `&` and the pipe in `>|` intact.

Quotes, backticks, escapes, comments, parentheses, and braces
protect operators from splitting. The scanner treats `#` at line
start or after unescaped horizontal space as a comment. These
rules help readers scan a command. They cannot validate shell
syntax. Preserve every character even in malformed input.
Render token text in React spans.

The foreground output has two independent limits.

1. [AnsiTailBuffer](../../appwire-client/typescript/ansi.ts)
   keeps up to 8,000 UTF-16 code units from the tool output.
   It moves the cut past a low surrogate and tracks styling and
   partial escape sequences across that cut. The live buffer assumes
   appends. Rebuild it on settlement, a new item, or a new session.
   When settled output exceeds the budget, prepend the shared
   [tailFoldNote](../../appwire-client/typescript/toolCallText.ts)
   once. Calling `tailFold` here would slice the rendered tail again.
2. [CodeBlock](../../cmd/evener-hub/frontend/src/widgets/codeblock/index.tsx)
   parses ANSI styling before folding to the last 100 lines.
   Earlier lines, including the truncation note, can sit behind
   the disclosure. **Copy output** uses the buffer's raw tail,
   including escape sequences and any original footer. Omit
   synthetic styling, the added note, and any added exit line.

[AnsiLineContent](../../cmd/evener-hub/frontend/src/widgets/codeblock/ansiLine.tsx)
renders text and styled spans. Named colors use theme tokens.
Extended colors use RGB. Preserve resets and inverse styling.
Leave blink inert. Consume cursor and title controls without
executing them. Never interpret the output as HTML.

Exercise the [formatter](../../cmd/evener-hub/frontend/src/widgets/shellcommand/shellCommand.test.ts)
with quotes and unfinished commands. In [shell rendering tests](../../cmd/evener-hub/frontend/src/panes/session/transcript/tools/shellTool.test.tsx)
check both the clipboard and visible text. Keep a one-line
over-budget case to catch wording differences with `tailFold`,
and literal control sequences split at the cut to catch lost styling.

## Agent cascade

Desktop Agents rows open or reuse a read-only cascade in the secondary pane group.
Keep the original center conversation mounted with its composer and reading position.
The origin conversation never renders in the cascade — no column and no spine —
so a first drill shows only the subagent's conversation, and that lone column
fills the pane. Keep the selected child and immediate parent readable above the
removed origin; earlier ancestors become live 52px spines, and the spines are
the breadcrumb: an ordinary desktop secondary inspector omits its scaffold
header row (no title, no Return button) and has no separate path nav, while
horizontal tabs truncate long titles so the active tab's close button stays
reachable in narrow groups. When the desktop host hides the tab strip (a
`/thread/{ref}` single-pane route, a main-slot inspector, or a saved legacy
in-place cascade), the pane retains its in-pane Return action. The parent is
400px wide. The leaf flexes with a 440px minimum. Narrow desktop surfaces
scroll horizontally and reveal the selected leaf instead of squeezing either
reader. Parent and leaf transcript scrollers remain independent, desktop leaf
columns omit per-column activity controls and readable parent columns place
their compact peeks in their header so the pane's bottom status bar is the
single bottom activity strip (mobile columns keep their single bottom activity
strip since the pane status bar is desktop-only), and the pane body hosting
the spines and columns never scrolls as a unit.

Only ancestor spines use the session list's
[StatusDot](../../cmd/evener-hub/frontend/src/widgets/statusdot/index.tsx):
a turning alive ring for active work, an amber dot for attention and a red diamond
for failure. Idle and ended states have no glyph. Under reduced motion the ring
is the static working dot. Each spine maps its own raw runtime status through
`cadenceStateForStatus`: `systemError` means failure and `closed` means ended;
unknown values remain quiet. Hover and visually hidden text preserve the runtime
label, including unknown states, rather than replacing it with the indicator's
family label. Readable parent and leaf columns keep their full status labels.
Counts, focus and activity ownership remain unchanged.

Ancestor controls open a scoped peek. Keyboard activation of a delegate replaces
the path after that ancestor. Tasks remains inside the peek. One Escape closes
only the topmost peek; the path and sidebar survive. Parent text selection never
retargets the selected-leaf footer or sidebar.

Only explicit drill, pop or return gestures animate geometry. Reconnect, status
and late ancestry updates preserve geometry and focus. Reduced motion makes
geometry changes immediate. Unknown ancestry stays visible rather than inventing
a root or discarding the retained path.

Closing the inspector tab on desktop (or tapping Back on the phone) closes only
the inspector and focuses its exact surviving source lifetime.
A session source receives editor focus without moving its reader. A retired source
is never recreated or replaced by a reused pane ID. Existing saved cascades without
separated-inspection intent retain their recorded return behavior through phone
Back or the desktop legacy in-pane Return action. Saved intent preserves the selected
ref, edges, read-only source and origin locator without serializing transcript
payloads or image bytes. At the existing phone breakpoint, a saved cascade shows its selected live
conversation with its composer, runtime state, and single bottom activity strip
(using the phone top bar's Back button to dismiss); ordinary Agents activation keeps transcript
navigation. See the [ownership contract](../product/session-activity.md#automatic-agent-cascade).

## Editorial source coverage

The [approved surface scope](../superpowers/specs/2026-09-09-tufte-webui-design.md#other-surfaces)
and [real-component SurfaceGallery](../../cmd/evener-hub/frontend/src/dev/SurfaceGallery.tsx)
provide the coverage references. Direct source work covers transcript tool/delegate rows,
shell/rail/mobile structure, welcome/spawn/settings/provider forms, composer/queue/AskDock/
attachments, and activity/task/detail ledgers. This extends beyond a token-only restyle.

Documents, read-only transcripts, menus, dialogs and notices inherit shared Markdown,
CodeBlock, PaneScaffold, palette, radius and overlay styling; this is not a separate
interaction rewrite for each surface. Gallery examples and deterministic tests support
source coverage, not a claim that every workflow, theme, viewport or assistive technology
has passed browser acceptance.

## Acceptance and limits

Release snapshot, 2026-09-10: the implementation is integrated and
[PR #1124](https://github.com/prime-radiant-inc/evener/pull/1124) is an open draft, not
merged-main acceptance. Source review, automation and hands-on review are separate evidence:

- **Source and automation:** source changes were reviewed and integrated. The latest
  unchanged browser suite and build passed; the final integrated twelve-gate run and its
  full-output and power-state audits passed. An earlier writer scroll-guard failure was not
  reproduced and remains unresolved; later passes do not explain it.
- **Hands-on panel:** phone and workspace reviewers endorsed their reviewed surfaces.
  The same tools reviewer still owes the mixed-origin native retest; its rejection remains
  open. Source regression tests for nested Open/Back repairs do not substitute for that retest.
- **Preview:** the detached preview still serves an older build; the authorized refresh
  has not happened. It is not evidence for the final integrated implementation.

No perceptual color/leading A/B study, real-device, Safari, assistive-technology or live-provider
validation is claimed. Automated contrast and geometry checks constrain the design; they do
not establish reading comfort or usability. The accessibility gaps in §8 remain documented.

## 1. Direction (the design law)

**Reading before chrome.** Cool neutral paper/ink with one indigo signature, not sepia
decoration, the sidebars seated on the page itself with their split carried by a hairline
and a soft cast. Dark remains the
default; `system`, `light`, and `dark` preferences keep their existing behavior. A page is
flat, a field is visibly editable, an object the reader acts on is a rounded surface with a
quiet lift, and a floating layer retains a boundary and depth. Use whitespace, aligned
columns and fine rules for structure; use one rounded surface for one object, and never a
box inside a box.

**Three faces with distinct jobs.** Source Serif 4 for reading prose and editorial page
headings; Schibsted Grotesk for controls, labels, tables and compact operations; JetBrains Mono for code,
commands, paths and machine identifiers. Comparable operational figures use tabular sans,
not monospace. Keep authored text and machine evidence visibly distinct.

**Geometry is not decoration.** Preserve the shared reading/wide measure, alignment,
font-size preferences, timestamp rail, safe-area/keyboard rules and 899px mobile boundary.
Corners come from the radius ladder (§2) and nest concentrically: an inner corner is the
outer corner less the inset between them, so a control inside a card never crowds the
card's arc.
Do not shrink targets or hide overflow as a substitute for containing wide evidence.
The page frame follows the column it names: a session header shares its content
measure, while the settings header stays on the nav axis, and the spawn pane omits its
desktop header bar because its tab already names it while keeping `mobileTitle` for the
phone top bar. The header takes this from the
pane's existing scaffold marker, not a second layout prop, so the session title stays
aligned with the reading column.

**Color is meaning.** Attention = a human/action is needed; alive = active work;
danger = failure/destruction; accent = links, focus, selection and the one primary action
on a surface. Accent is the brand hue, an indigo, and it is never a status. No decorative status
hues, invented activity, speculative progress bars or color-only distinctions.

**Motion is evidence.** Nothing moves on its own. Preserve measured cadence and
reduced-motion behavior. The one continuous motion allowed for agent liveness is
`StatusDot`'s working ring: it turns only while the owning status authority reports active
work and becomes the static working dot under reduced motion. See §5 and
[motion.md](motion.md) for the recipes and the other two continuous animations.

**Signature — the cadence instrument (`<Cadence>` widget):** the full activity treatment used where
a surface has room and frame evidence: a state dot plus a 64×10px activity
trace of the last ~60s of frame arrivals as vertical ticks that fade with age. As the window
slides, the trace keeps surviving ticks mounted, including distinct ticks for frames that
arrive in the same millisecond. Working = fresh
ticks (alive token); quiet = ticks visibly aging to `--ink-low`; needs-you = dot and trailing
edge in attention amber; failed = danger. The caller supplies the clock so ticks age even
when frames stop arriving. **A trace with no in-window frames renders only the dot, no SVG.**
Props: `{state: "idle"|"working"|"needs-you"|"failed"|"ended", frameTimes: number[], now:
number}`.

The browser rail uses a deliberately smaller status grammar instead of `<Cadence>` because its
navigation summaries carry no frame trace and a session row stays one line unless it has a reason
to say more (below). Its indicator
is `StatusDot`, with StatusDot's labels: amber dot = Needs you, red diamond = Failed, turning alive
ring = Working. The shape difference keeps needs-you and failed distinct without hue, and the
accessible name carries the state for assistive tech. Precedence is failed, needs-you, working. Idle and ended rows reserve
no indicator.

**Rail header.** In the persistent desktop rail and tablet board, one row leads with
the evener mark, a 24px `--accent` tile holding two level bars in `--on-accent` (an equals
sign, the same mark the agent's `SpeakerAvatar` wears), then the `evener` wordmark.
Settings, Search and the hide control sit hard right as one cluster with no gap between
them, so the app's name and its global actions
share a line. The mark is decorative (`aria-hidden`); the wordmark names the product. The
wordmark never truncates: the row is sized to fit at the 200px sidebar minimum, where the
mark's gap to the wordmark tightens. No rule closes the header: it
shares the rail's one surface with the tree, and the first section's eyebrow does the
dividing. The rail names the product once; it does not also print the hub's advertised
server name, which is the constant `evener-hub` on every hub. Whenever the docked rail or tablet board is hidden, the shared decorative `EvenerMark`
tile stays anchored at the same far top-left corner (`x = 16px`, row 1) ahead of
navigation controls: leading `Show sidebar` in the desktop/wide-tablet collapsed chip
(`--collapsed-rail-inset` widens horizontally while keeping the header band at
`--collapsed-chip-inset`), leading the top bar in `StackHost` and native iPhone
`SessionHeader` (fading with the title while the reading bar collapses), and leading the
Sessions drawer's top row via `Sheet`'s `headerLeading` prop (or the compact brand strip
on edge-gutter Duo drawers) instead of sitting beside the filter input.

**Rail rows.** Compact rows sit one `--space-2` in from both rail edges and use `--radius-control` corners. Hover is the `--hover-1` wash
and a press is `--hover-2`. The selected row, the session the workspace is showing, lifts
onto `--surface-1` with `--shadow-card-ringed` and semibold ink, the one selected-row
recipe `Tree` and `ListRow` share. `Tree` owns the inset, all three states, the press and
the nested levels' guide rails (§3); the rail contributes row content only. Section
headings stay full-bleed above the rows. On desktop, the session list and transcript
scroll independently. Rows below the fold, including their unread labels, never
extend the page or move the composer out of view.

Settings → Appearance → Session list style saves a browser-local choice for the
current layout: phone, tablet, or desktop. Automatic clears that layout's override.
Changing layouts uses the destination's saved choice without editing it. Automatic
uses Three lines on the phone drawer and tablet board, and Compact rows on desktop.
Live rows use Three lines on every layout, because the Live section mixes projects
and a row's project is part of telling its active and idle sessions apart.
In Three lines, one reading target
holds the semibold title, one status line, and quiet metadata led by the row's
`StatusDot` when it has one, then the age once, then the resolved checkout name
and any host cue. A Manager row's role chip rides the status
line so it stays visible without narrowing the title and metadata. Reserve the status
line even when it is empty.
Use the question or work from the navigation summary where the layout shows it: the
narrow shell and the flat layout print a pending question's own words, while a Live
row on a compact desktop rail keeps the attention word. Omit missing metadata and
its separator. A session that has never run says so in the status line
instead of showing an age. The flat `Tree` drops the left guides and selected-row lift,
using a modest selection tint and a separate keyboard focus ring. On touch layouts
the menu is always visible in Three lines, matching the phone drawer; on a
desktop rail, including Live rows, it appears on row hover, while its menu is
open, or when the trigger itself has focus. Its trailing slot floats, vertically
centered, over the full-width row text instead of beside it, and the text fades
out under the trigger while the menu is revealed. Where a pointer cannot hover,
the row keeps a right gutter for the menu instead, as does any row that carries
a disclosure chevron, so the chevron stays visible beside the floating menu.
The menu and disclosure remain separate controls.

**Dock tabs, sashes and the status bar.** A dock tab is a pill seated in the tab strip
with a hairline of strip around it and no divider between tabs. The focused group's
active tab lifts onto `--surface-1` with `--shadow-card`, the way the selected rail row
does; another group's active tab stays on the strip, so one tab lifts at a time. A
splitter shows an `--accent` line while a pointer is over or dragging it, the same line
the rail's resize handle draws. A floating group takes `--shadow-overlay`. The session
status bar sits on the pane's own surface, and each activity counter is a
`--surface-canvas` pill on it.

Compact shows the indicator, title, and age/actions on the top line, with a
quota wait spanning the full row width below; Live rows use Three lines instead.
When a session has
unread replies, its title reads one weight rung above the row's baseline:
semibold on Compact, and bold where the baseline is already semibold (Three
lines, phone). The row carries no unread glyph, and timestamps stay right-aligned.
The full title and facts are available in a shared `HoverCard` on
the title. Hovering the title or focusing the owning tree row exposes it. On a touchscreen,
a finger hold exposes it and a tap activates the row. Session pin stars
do not appear on the row.

The title card and Overview About use the same summary layout at their existing
widths. After the goal, give subagents the full row (`5 running, 116 done`),
then show the task fraction and current task. Done uses ordinary ink: it means
finished, including failed agents. Context, cost and tokens follow progress.
Group Started, Updated and Work time together so an age cannot be mistaken for
time spent working. Put Repo immediately above Branch. When the repository is
unknown, say so and keep the branch. Overview wraps full Git names; the hover
bounds them for short viewports. See [session activity](../product/session-activity.md).

**Live bands.** The Live section reads top to bottom as Needs you, Working, Waiting,
Idle: each band that has sessions is a fold in the section's `Tree`, its name in
medium ink followed inline by a middot and uncolored low-ink tabular count before
its trailing chevron (`Needs you · 2`, `Working · 3`, `Idle · 2`, and project
rollups `evener · 2`) so the count stays uncolored and the row's status dot and
reason text carry attention color, and all four start open. Rows do not
animate when a session changes band. A Live row's second line, in caption
type and medium ink, truncates and never wraps, and it prints only what the band
and the dot have not already said: on a Needs-you row the kind of attention (question,
approval, failure, warning, restart) in the dot's own ink; on a working row what it is
waiting on or running, or its wait for a usage limit. A row that is simply working or
idle falls back to its state word. The third line is quiet metadata led by the row's
status dot when it has one, then the age once, then the actual project name and,
where Live spans hosts and the row is away from this hub or the host is offline, the
host cue. Compact rows outside Live show a second line only for the usage-limit wait.

In the narrow shell and in Three lines, the reason and age stay regular even on the
selected row. A pending question shows its own words when supplied and falls back to
the attention label otherwise. The title and reason share one control: tap either line
to open the session, or hold either line to reveal the full name and context.

The rail's New-session control (`RailCreateButton`) is an icon-only `IconButton variant="primary"`
(`size="md"`, a plus glyph named `"New session"`) rendered as a sticky floating action button
over the bottom-right corner of the session list (`.newSessionRow` as the last child of `.body`)
across desktop, tablet split, and non-gutter mobile web drawers, so the list keeps full vertical
height without an external footer bar while in-flow end placement lets the final session row
scroll clear above the button at maximum scroll. The strip stays pointer-transparent except over
the button itself, pads clear of `--dock-clearance` (`0px` on desktop), and on tablet split
(`--composer-action-inset`) and wide iPad (`body[data-docked-composer-action]`) aligns vertically
with Send or Stop in the focused bottom-docked conversation while preserving native iPhone
`createButton` glass frame reporting via `useIPhoneCreateButton`. On Duo single-pane edge-gutter
hosts (Home Screen PWA safe edge and native `EdgeSessionToolbar`), New session moves into the top
slot of the open drawer's edge gutter and suppresses `.newSessionRow` via `RailCreateActionProvider`.
The session status bar stays below the composer, including when its controls wrap.
Sessions and Overview use the leading and trailing sidebar symbols across platforms.
The controls size their glyphs for compact desktop toolbars and larger touch targets.
It is the list's primary verb, one ladder step above the rows; the task surface still keeps at
most one filled primary of its own, keeping primary treatment inside the rail/drawer body
without moving into an external drawer footer, covering the final row at max scroll, or
showing two filled primaries outside it.

The archived section keeps its existing grouping (archived projects, then per-project
archived lists) and loads automatically as you reach it: an archived overflow row that
scrolls into view (within a 200px margin) fetches its next page through the same activation
path as a tap, while Live and other active tiers keep explicit demand paging.

Ancestor spines share this compact renderer, not the rail's status authority.
The rail retains navigation-summary arbitration, including running jobs and
descendants, and maps normalized `errored` and `ended` values through
`cadenceStateFor`. Spines use runtime metadata from their existing scoped activity
binding and the separate raw-status mapper. Sharing the glyph adds no activity
read, subscription or retry owner.

Session context cards float 12px beyond the sidebar's right edge, vertically centered on the
owning row and shifted to keep 8px of viewport clearance. An open card follows the row while
the sidebar is dragged to a new width. When the card cannot fit beside the
sidebar, it opens above or below the row with the same 12px gap. The card stays in the body portal
and does not reflow navigation or take focus. Scroll and viewport resize dismiss it and cancel
pending reveals, including long presses; a fresh gesture reveals it at the new position. The
window scroll and resize cancellation listeners a long press arms live only while its initiating
pointer holds the gesture, so an idle trigger owns none and a second pointer neither ends nor
takes over the first pointer's press. Containment applies when the card's dimensions fit the
viewport. Other HoverCards and tooltips keep their default placement.

---

## 2. Tokens as shipped

The one palette lives in [the shared palette source](../../appwire-client/typescript/palette.ts),
which the phone aliases and which owns the shared OKLab mix. `src/styles/tokens.css` declares that palette
as custom properties for the web, alongside the type, space, radius, and motion values the
web app uses; consumers only ever write `var(--name)` — no component CSS branches on theme,
the light-theme block (`[data-theme="light"]`) redeclares every color token under the same
name, and `token-contract.test.ts` (§4) fails CI if a token exists in one theme's block but
not the other's or if a value drifts from the shared palette.

**Color** — the cool neutral roles below are implemented in both theme blocks. All existing
token names are retained. The table is a reference; `tokens.css` is authoritative for the
web's custom properties, and `@evener/appwire-client/palette` for the values themselves.

| Role | Dark | Light |
|---|---|---|
| Page `--surface-0` | `#111214` | `#F6F7F9` |
| Wells `--surface-canvas` | `#16181C` | `#EEF0F3` |
| Evidence/structural fill `--surface-1` | `#1D2025` | `#FFFFFF` |
| Floating layer `--surface-2` | `#1D2025` | `#FFFFFF` |
| Evidence inset `--surface-inset` | `#191C21` | `#F2F4F7` |
| Hover / selected `--hover-1/2` | `#252931` / `#303034` | `#E7EAEF` / `#DCDEE3` |
| Editable field `--field` | `#23272E` | `#F1F3F6` |
| Fine / strong edge | `#333842` / `#4C535F` | `#D5D9E0` / `#A7AEBA` |
| High / medium / low ink | `#F1F3F6` / `#B2B7C0` / `#9AA1AC` | `#1A1D23` / `#555B66` / `#5C626D` |
| Accent `--accent` | `#8A96FF` | `#4F5BF5` |
| Accent as text `--accent-ink` | `#96A1FF` | `#3A44D6` |
| On a solid accent fill `--on-accent` | `#111214` | `#FFFFFF` |
| Theme-invariant accent fill `--accent-fill` | `#4F5BF5` | `#4F5BF5` |
| White ink on `--accent-fill` `--on-fill` | `#FFFFFF` | `#FFFFFF` |

PaneScaffold shares the page ground. `Card`, the prompt card and the
selected rail row sit on `--surface-1`, one step up from the page. Evidence and overlays still have their own grounds. Fine borders are structure,
not text. Low ink clears 4.5:1 on page and evidence surfaces: dark 7.20/6.56, light 5.72/6.14.
Readable secondary metadata uses medium ink; low ink stays placeholders, disabled and timestamps.

The four semantic hues keep their names, roles, 15% OKLab `-bg` washes and 40% `-edge`
companions. Text uses `-ink`, never the bare hue. Light attention/alive/danger/accent text
colors are `#9C4908` / `#0F6E36` / `#BD1B21` / `#3A44D6`, darkened to preserve AA on their
own tinted grounds.
The tests compute every semantic pairing, including each hue's own wash, at ≥4.5:1.

Accent is the brand indigo. It carries focus, selection, links and the one primary action:
the filled primary `Button` (which is also the composer's Send) and the agent's
`SpeakerAvatar` tile are solid `--accent` with `--on-accent` content. `--on-accent` is the
only ink that may sit on a solid `--accent` fill; it turns with the theme because `--accent`
does (white on the deep light indigo, the dark page ground on the pale dark one) and the
contract holds the pair to ≥4.5:1 (light 5.06, dark 7.04) and the fill to ≥3:1 against the
page, well and evidence grounds. Where a filled accent surface stays white-on-indigo in
both themes (delivered user message bubbles on both clients, and filled native actions), it
uses `--accent-fill` (`#4F5BF5`) with `--on-fill` (`#FFFFFF`), clearing 5.06:1 text contrast
and ≥3:1 surface separation in both light and dark themes. The primary's hover and pressed fills mix the accent toward
`--ink-hi`, which is away from `--on-accent` in both themes, so each state gains contrast.
Tooltips retain their inverted mini-palette. ANSI roles and values are unchanged.

Diff notation remains independent of semantic status. Dark add/delete stays `#16261B` /
`#261722`; light is `#DCEFE4` / `#F3DFE8`. Background contrast against the page stays within
1.05–1.2, content ≥4.5, marker ≥3, with additions lighter in grayscale and explicit +/− signs.
The PWA manifest and HTML theme-color are synchronized to the dark page `#111214`; once a
theme is applied, `applyTheme` rewrites the meta to the active page ground so light-theme
browser chrome does not stay dark.

The neutral grounds are the cool-neutral ruling, not a preference: no warm or beige ground
may replace them. The accent is the one chromatic signature laid over them. The rail and
the Overview sidebar share the page's `--surface-0`; their split from it is the 1px `--edge`
hairline plus the one-sided `--shadow-rail`/`--shadow-overview` casts, and `--surface-canvas`
belongs to wells (the dock tab strip and its inactive tabs, status bar pills, the
segmented-control track, diagram and preview wells). Delivered agent messages share the page
ground, while delivered user messages sit in a `fit-content` rounded `--accent-fill` bubble
with `--on-fill` white text (`--radius-chip` toward the avatar, `--radius-pane` on the other
three corners) in both light and dark themes; non-user `UserMessageView` callers (`delegate_send`)
and dashed provisional pending rows keep neutral surfaces. Keep the dashed accent edge for a
message awaiting delivery.
`token-contract.test.ts`, `pwa-manifest-colors.test.ts`, and `prefs.test.ts`
pin the palette; change them together
with the tokens, never one at a time.

**Type** — three shared families, no CDN font requests:

- `--font-sans`: `"Schibsted Grotesk Variable"` plus system sans fallbacks. Controls, labels, operational tables.
- `--font-prose`: `"Source Serif 4 Variable", Georgia, "Times New Roman", serif`. Reading and page headings.
- `--font-mono`: `"JetBrains Mono Variable"` plus system monospace fallbacks. Machine evidence.

Schibsted Grotesk, JetBrains Mono and Source Serif 4 are wired to their package Latin variable WOFF2 files. Source Serif 4
uses the package's actual exported normal CSS and `wght-italic.css` for real italics; all assets
are served locally by Vite/the built frontend, with package Unicode-range subsetting.

The reading face is not negotiable against a sans swap: prose stays Source Serif at every
density. Making the app denser means changing the shared size and leading tokens —
`--font-size-prose` and `--line-height-prose` — never replacing `--font-prose`. Duo composer
and status compaction is a separate width treatment and never touches the reading ramp.

After any face, size-step, or tracking change, visually inspect `/dev/widgets`,
`/dev/surfaces`, `/dev/type`, and the running app across light/dark themes and phone/desktop
widths, and run `make test-web-browser` for end-to-end smoke verification (see
[web-testing.md](../developing-evener/web-testing.md)).

The `--font-size-caption/ui/body/pane-title/page-title/display` ramp is
12/13/15/20/26/34px. **`--font-size-prose: calc(16px * var(--font-scale))`**, declared on
`body` alongside that ramp so S/M/L/XL (0.9/1/1.1/1.25) scale reading text too. Phone body remains
16px; editable phone controls use `max(16px, var(--font-size-body))`, even under S. The serif
reading step is 16px at M in both viewports. Weights are 400/500/600/700; leading body/ui/title is
1.6/1.4/1.25. Reading surfaces use `--line-height-prose`, declared on `body` beside the size ramp so the
comfortable-density preference scales its default 1.45 leading, independently of editor and general UI geometry. Display tracking remains −0.02em.

Markdown keeps the prose face but composes with its host's size (the root falls back to `1em`);
reading surfaces pin `--prose-font-size: var(--font-size-prose)` on the host that owns their
prose, `--markdown-ink` stays the ink hook, and `--markdown-strong-weight` is the emphasis hook:
strong defaults to semibold, so a host that already renders its body semibold (the ask question
cards) opts strong into the bold token. `--markdown-heading-size` is the caption-sized host's
opt-out from the document heading ramp: a host that renders Markdown at caption size sets it to
`max(1em, var(--font-size-body))`, and h1/h2 then compose with that host exactly as h3 already
does. Unset means the fixed page-title/pane-title ramp, so every reading surface (agent messages,
the doc pane) keeps the document ramp unchanged. Inline code stays JetBrains Mono at 0.86em with a quiet underline; fenced code
explicitly keeps the mono face. Markdown tables use the sans face at UI size (`--font-size-ui`,
`--line-height-ui`), tabular figures, content-sized columns (`table-layout: auto` with word-level
wrapping and horizontal scroll fallback for very wide tables; the renderer tags long inline code
and link labels, and those wrap anywhere inside the cell, so a long path or URL breaks inside its
column instead of widening the table while short code tokens and plain words keep their
word-level floor), transparent headers and fine
horizontal rules; wide tables (five or more columns with body rows) reflow into bordered
list-style record cards when their container narrows to 559px or below, while four-column and
narrower tables stay tabular. PaneScaffold and EmptyState headings use the serif;
buttons, fields, dialog labels and other compact operational headings do not inherit it globally.
`faces.test.ts` pins the new contract and the unchanged operational sans rules; `/dev/type`
shows all three faces (including real serif italic), the ramp and both measures.

**The eyebrow recipe.** `--tracking-eyebrow` (0.06em) replaced `--tracking-micro` and the four
other tracking values that were in use, and it is now THE uppercase tracking in the app. The
recipe it backs is one rule with no variants: `--font-size-caption`, `--font-weight-medium` (or
semibold where a header band wants more), `--ink-mid` or darker, `text-transform: uppercase`,
`letter-spacing: var(--tracking-eyebrow)`, at most two words. It is reserved for short labels inside a
page (existing rail/settings section labels); DiffTable
headers remain sentence-case. An eyebrow is NEVER a pane title: a PaneScaffold title
is the page's own heading, set sentence-case at `--font-size-pane-title`, semibold, `--ink-hi`
(§6). Literal `font-size` values outside `tokens.css`, `letter-spacing` outside the
`--tracking-*` tokens, and any uppercase rule that is not a complete eyebrow are all enforced by
`src/styles/token-contract.test.ts`.

**Faces and figures.** Mono is for machine text and nothing else: code, paths, shell command
summaries, diffs, and the identifiers in the Details panel. The chrome a reader looks at
constantly stays on the sans face with `font-variant-numeric: tabular-nums`, which buys column
alignment without switching faces: the model chip (`chrome/modelswitch.module.css:.value`), the
status row's percent/clock/queue figures, the rail's relative ages, and the turn footer.
`src/styles/faces.test.ts` pins those four rules off disk.

**Space & shape** — `--space-1` through `--space-9` (4/8/12/16/24/32/40/48/64px — IBM Carbon
Design System's own spacing progression, adopted because it's the only well-known scale that
exactly fits the plan's stated endpoints (4, 64) and step count (9) while staying on the 4px
grid; unchanged by the re-theme). `--space-half` (2px) is the one step below the grid: a
hairline inset inside a pill or a tight two-line stack. It is written by name, never as
arithmetic on `--space-1`.

Button shape follows its content across the website, Home Screen app and native app.
An icon alone sits in a circle. A label, with or without an icon, sits in a capsule.
The resting fill, pressed feedback and focus ring follow the same outline. This
includes **Needs you**, **Latest**, counters and the actions in a notice.
Phone windows center short confirmations below the toolbar in the usable pane,
including on the Duo inner display in landscape. The composer and its Send or
Stop button stay clear while the keyboard is open. Desktop windows put notices
in the lower right. Native notices with an action give its label a separate capsule.

| Token | Value | Used by |
|---|---|---|
| `--radius-chip` | 6px | keycaps, small inline tags, tight inner corners |
| `--radius-control` | 8px | fields, rail and tree rows, dock tabs, menu items, tooltips, icon seats |
| `--radius-pane` | 12px | cards, code, diff blocks, menus, dialogs, popovers, hover cards, grouped phone lists |
| `--radius-panel` | 16px | prompt cards, the notes panel's lower corners and the bottom sheet's top corners |
| `--radius-toast` | 22px | transient notices on web and native. A short message fits a 44-point capsule. Longer text wraps while the corners keep their radius. |
| `--radius-pill` | 999px | action buttons, toolbar groups, chips, badges, count pills, switch and meter tracks, segmented controls, round avatars |

A surface nested in another takes the next step down, so the two arcs stay concentric:
for example, a `--radius-control` option row inside the `--radius-pane` question frame. The page
frame is not on the ladder: PaneScaffold, tables and side sheets are square, and a bottom
sheet rounds only its top corners, on the panel step. Existing widget
dimensions and touch targets do not depend on the radius.
`--dock-clearance` is the home-indicator band a bottom dock keeps its content
clear of, `max(0px, env(safe-area-inset-bottom) - var(--keyboard-inset, 0px))`:
0 off a phone, and it yields as the on-screen keyboard rises so a dock spends
the band once rather than padding under it.

**Transcript rhythm** is four named steps over that same grid: `--rhythm-line` (2px, inside
one item), `--rhythm-item` (4px, between related items), `--rhythm-group` (8px, at a group
boundary) and `--rhythm-exchange` (16px, before a new exchange). These are gaps, not control
heights. `src/styles/rhythm.test.ts` checks where the steps are used, and the
`transcript-spacing` browser guard measures the messages and the bars in `/dev/type`.

**`--session-measure` is the app's one reading measure**: 44rem (704px; actual character count depends on the face and preference), declared on `<body>` and raised to 64rem under
`<body data-transcript-measure="wide">`. Settings → Theme → Transcript width is what writes that
attribute, through `stores/prefs.ts`. The transcript column, the composer, the cold start, the
spawn form and the settings content all read the same token, so they widen together and can
never drift apart the way a hand-copied literal did, keeping plain agent paragraphs centered
within a readable line length on wide panes. Pane bodies pad `--space-5` on desktop and `--space-4`
below 900px (`panescaffold.module.css`).

**Motion** — the duration, easing and scale tokens are tabulated in §5 and declared in
`tokens.css`; transitions name their properties explicitly, never `transition: all`. The press
is a `transform: scale()` on `:active` by one of two tokens: `--press-scale-control` (0.97)
for buttons and button-like chips, and `--press-scale-row` (0.985) for full-width rows,
whose ends would otherwise travel much further. It is transform only, so nothing around the
control reflows; a refused (`disabled` or `aria-disabled`) control does not respond; the
`transform` transition sits in the control's one base `transition` list, and the `:active`
scale alone lives inside `@media (prefers-reduced-motion: no-preference)`. See
[motion.md](motion.md) for the recipes these back.

**Focus rings** — `--focus-ring` (2px solid accent) and `--focus-ring-danger` (2px solid danger).
Every interactive widget gets `outline: var(--focus-ring)` on `:focus-visible`; `--focus-ring-danger`
applies to destructive controls (a red cancel button's ring, for instance). The outline-offset
varies per site (positive, outside roomy controls; negative, for rows flush inside a clipping
container). One exception: `shell/palette/commandpalette.module.css` keeps a deliberate quiet
`2px var(--accent-edge)` ring on `.input:focus` — a full-strength `--focus-ring` on an actively-
typed text input is louder than the palette wants. Hand-rolled ring geometry (bare `px` + `solid`
outlines in any order/unit, the outline longhands, or the retired inset-ring `box-shadow` hack) is
contract-banned; see §4. Dropzone's dashed drag-target outline is signage, not a focus ring, and
holds the second (and last) contract exception.

The prompt card is the composer's focus treatment: the card is the prompt surface's single
visible box, so it carries the focus affordance for the seamless textarea inside
(`promptcard.module.css` `.card:focus-within`) with the ring on the card's own edge
(`outline-offset: 0`) and the hairline set to `--accent` at the same time, so the composer
reads as one accent line rather than an accent ring around a white card line.

Every `:focus-visible` element also carries `--focus-ring-scroll-margin` (6px: the ring width plus
the largest positive outline-offset, with a sub-pixel scroll-rounding allowance). A keyboard
scroll-into-view aligns the focused box with the scrollport edge; this margin keeps the ring, which
paints outside that box, from clipping. `global.css` owns the one rule, and token-contract checks
every positive outline-offset in the tree against it.

**Stacking order** — The app's own z-index values are tokenized to keep stacking context
predictable. The ladder: `--z-raised` (1, local resize handles/overlay controls within a pane,
and the docked sidebars' casts above the workspace),
`--z-sticky-bar` (20, pane-level pinned bars), `--z-dialog` (1000, modal dialogs + scrim),
`--z-menu` (1020, menus, popovers, anchored floats), `--z-tooltip` (1030, tooltips beat menus),
`--z-toast` (1040, tops the app's own ladder). Raw z-index integers are contract-banned; see §4.
dockview's stylesheet sits outside the ladder: its drag overlay is 999 (`--z-dialog`'s 1000
clears it deliberately) and its drop-target container is 9999, which sits above everything for
the duration of a dock drag.

**Elevation** — depth is quiet and has three steps plus the docked sidebars' casts and a
focus halo. Each shadow token is
declared in both theme blocks, because the shadow ink differs by theme.

| Token | Value (light / dark shadow ink) | Used by |
|---|---|---|
| `--shadow-card` | `0 1px 2px` at 6% ink / 35% black | outlined `Card`, a provisional message awaiting delivery, raised segmented-control thumb, secondary buttons, summary tiles, grouped phone lists |
| `--shadow-card-ringed` | a 1px `--edge` ring plus `--shadow-card` | a raised surface with no border of its own, so the ring costs no box size: the flat `Card`, the selected row (rail and settings nav), the active dock tab |
| `--shadow-raised` | `--shadow-card` plus a wide soft ambient, `0 8px 24px` at 6% ink / 40% black | the one surface a pane is about: the prompt card (the session composer and the New session task card) |
| `--shadow-rail` | one-sided `8px 0 24px -12px` at 6% ink / 40% black | the docked Sessions rail's cast onto the page it overlays |
| `--shadow-overview` | the left-pointing mirror, `-8px 0 24px -12px` | the docked Overview sidebar's cast onto the page it overlays |
| `--shadow-overlay` | a 1px `--edge` ring plus `0 12px 40px` | floating layers: menus, popovers, toasts, dialogs, sheets, hover cards, floating dock groups |
| `--focus-halo` | `0 0 0 4px var(--accent-bg)` | under the prompt card's accent hairline while focus is inside it |

A flat `Card` draws its edge as a 1px `--edge` ring in the same `box-shadow` as
`--shadow-card`, so the ring costs no box size. `--shadow-overlay` embeds its own ring; do
not double that edge with another border. `--shadow-color` supports sheets' directional
variants. Tooltips retain their inverted palette and boundary.

The page frame has no elevation. PaneScaffold uses a page heading and separating rule
without a rounded outside border or tinted header, and DiffTable uses horizontal rules
rather than framed grids. Fields are sunken, not raised: Input, Select, Textarea and the
shared picker triggers keep a 1px `--edge` border that strengthens to `--edge-strong` on
hover and focus, the `--field` fill and the `--shadow-inset-field` hint, with unchanged
focus and phone sizing. A focus ring is always `outline: var(--focus-ring)`; the halo is an
addition under it, never a replacement.

---

## 3. Widget inventory (locked API)

Every widget lives at `src/widgets/<name>/` (`index.tsx` + `<name>.module.css` +
`<name>.test.tsx`), is re-exported from the controller-owned barrel `src/widgets/index.ts`, and
has a gallery section at `src/dev/gallery-sections/<name>.tsx` showing every documented state in
both themes (enforced by `src/dev/WidgetGallery.test.tsx`'s completeness test — see §4).
`src/widgets/internal/` (currently just `requireClass`, a CSS-Modules type-safety helper) is
implementation machinery, not a widget: no gallery section, not in the barrel.

Every widget's public component and types are exported through that barrel,
`src/widgets/index.ts`; VisuallyHidden, Banner, MermaidDiagram, HoverCard, and the CloseIcon and
DirectoryIcon glyphs are in it like the rest. Widgets that compose a sibling
import it from its directory (`../button`), never through the barrel, because the barrel
re-exports them and would form a cycle. Many app modules still import widget directories and
widget-internal modules (`internal/requireClass`, `toast/store`, `disclosure/disclosureStore`)
directly; the barrel is the documented import path, not yet an enforced one.

This table is the actual shipped surface, not the plan's original sketch — a few shapes evolved
during implementation (noted inline); this table is the one to trust.

| Widget | Props | Notes |
|---|---|---|
| **Button** | `{variant?: "primary"\|"secondary"\|"quiet"\|"danger"\|"dangerQuiet"\|"link"; size?: "xs"\|"sm"\|"md"; icon?: ReactNode; children: ReactNode; onClick?; disabled?; type?: "button"\|"submit"\|"reset"; wrap?: boolean} & Omit<ButtonHTMLAttributes, those>` | `forwardRef<HTMLButtonElement>`; spreads unrecognized native attributes (aria-\*, data-\*, id, ...) onto the `<button>` — `className` stays computed-only, never caller-overridable. An `aria-disabled` refusal (either spelling) swallows the click while keeping focus, and cancels the browser's default so a refused submit or reset button never submits or resets its form; `isAriaRefusal` and `refuseClick` are exported for IconButton and ListRow, which refuse the same way. `wrap` lets a long label break across lines (the welcome pane's "Jump back in: <session title>"): the size's height becomes a floor, the tap floor still applies, and `variant="link"` ignores it. Full width is the caller's layout (a flex column or grid stretches the button), not a prop. `variant="link"` is the inline text action (a task title in the composer's current-work line, a Retry beside an error, a "Show full note" toggle with `aria-expanded`): still a real `<button>`, in `--accent-ink` with an underline, font inherited from the surrounding text, no height or padding, `size` ignored; it inherits the surrounding `white-space`, so in a nowrap line a long label ellipsizes inside its own box and in prose it wraps; the focus ring is Button's. `primary` is the one primary action on a surface: a solid `--accent` fill with `--on-accent` content, stepping toward `--ink-hi` on hover and press so each state gains contrast. `secondary` is the raised common control: `--surface-1`, a 1px `--edge` border and `--shadow-card`. Every variant but `link` gives under a press (`--press-scale-control` over `--motion-duration-press`, reduced-motion gated, and not while refused). The canonical exemplar every other widget's file layout/CSS/test style mirrors. |
| **IconButton** | `{label: string; icon: ReactNode; variant?: IconButtonVariant; size?; onClick?; disabled?; disabledReason?: string; type?; badge?: BadgeProps} & Omit<ButtonHTMLAttributes, those \| "aria-label">` | Icon-only Button; `label` is required and becomes `aria-label` (no visible text). `IconButtonVariant` is Button's variants minus `link` (no text to underline). `forwardRef` + rest-spread, mirroring Button — reuses Button's CSS classes directly (read-only import), which does NOT carry over ref-forwarding/prop-spreading, so this is fixed independently. An `aria-disabled` refusal (either spelling) swallows the click, cancels the form default and keeps focus, exactly as Button's does; both use Button's `isAriaRefusal` and `refuseClick`. `disabledReason` says why a disabled button is disabled (the queue strip's Steer now / Edit / Remove when the session refuses queue actions): with `disabled`, the button refuses through `aria-disabled` instead of the native attribute so it keeps focus, and a Tooltip shows the reason on hover or focus and wires it as the button's `aria-describedby`. Ignored while the button is enabled; `disabled` without a reason stays natively disabled. `badge` (Badge's own `{count; tone?}`) overhangs the button's top-right corner inside the button, so it hides, moves and clicks with it, and catches no clicks of its own; it never renames the button, so put the count in `label` when a reader needs it (the hidden rail's Show sidebar, the phone's Sessions trigger). Pass `undefined` for no badge. |
| **CopyButton** | `{text: string; label?: string ("Copy"); variant? ("quiet"); size? ("xs")} & Omit<IconButtonProps, "label" \| "icon" \| "onClick">` | The standard copy-to-clipboard control: an IconButton with a copy glyph whose name and glyph switch to "Copied" for 2s after a successful write. Pass a specific `label` ("Copy output", "Copy raw JSON") so screen readers say what it copies. A missing `navigator.clipboard` or a rejected write is a silent no-op. |
| **OpenButton** | `{label?: string ("Open"); onClick?; tabIndex?; describedBy?: string; href?: string; word?: string ("open")}` | The standard "open out of this surface" affordance, one treatment everywhere: a quiet `sm` IconButton carrying the box-arrow **OpenIcon** glyph (exported alongside), tooltip "Open", accessible name `label` — keep it specific ("Open transcript", "Open beside: src/a.ts"), since many open controls share a screen. `href` renders an `<a>` instead (new tab, no opener, no referrer) showing `word` before the glyph — settings' "open in editor". Owns `stopPropagation` because it always rides something clickable (a disclosure head, a tool row, a tree row). |
| **Cadence** | `{state: "idle"\|"working"\|"needs-you"\|"failed"\|"ended"; frameTimes: number[]; now: number}` | The signature widget — see §1. Pure (no timers, no `Date.now()`); ticks render as SVG `<rect>`s, age→opacity in 4 buckets (15s each, half-open `Math.floor` boundaries); needs-you tints the freshest ticks amber too ("trailing edge"), not just the dot. |
| **Chip** | `{children: ReactNode; tone?: "neutral"\|"attention"\|"alive"\|"danger"; onRemove?: () => void}` | Small labeled pill (`--radius-pill`); `onRemove` renders a remove button, `aria-label` derived from string children or `"Remove"`. |
| **Badge** | `{count: number; tone?: "neutral"\|"attention"\|"alive"\|"danger"}` | Compact 20px numeric count pill (`--radius-pill`, tabular figures), caps display at "99+". The neutral tone uses `--surface-inset` with a `--edge` hairline so it reads cleanly on both `--surface-0` headers and `--surface-1` cards. |
| **StatusDot** | `{state: CadenceState; decorative?: boolean}`; also exports `STATUS_LABEL: Record<CadenceState, string>` | The one session/agent status indicator (imports `CadenceState` from Cadence, doesn't redeclare it) — for tighter contexts than Cadence's full trace: rail rows, pane tabs, ancestor spines, the command palette, delegate rows. Carries its own accessible name since nothing else labels it standalone; the names (`Idle` / `Working` / `Needs you` / `Failed` / `Ended`) are the one status vocabulary, exported as `STATUS_LABEL` for text that names a session's state (a hover card's status line). A caller whose own adjacent text already names the status passes `decorative`, which drops the glyph's role and name (kept: its shape, geometry and motion) so assistive tech hears one label, not two — the compact ancestor spine, whose exact runtime label is the one that stays, uses it. `working` is an activity indicator: an open `--alive` ring that turns continuously (`--motion-duration-activity`, linear), the one continuous motion sanctioned for agent liveness (§5); under `prefers-reduced-motion: reduce` it is the static alive dot. `failed` is a `--danger` diamond (`data-shape="diamond"`, a 7px square turned 45°) so it never differs from needs-you by hue alone (§1); every other state is a round dot (`data-shape="dot"`: `--attention`, `--ink-low`). Callers that show only signal states (working / needs-you / failed) gate rendering themselves (`SIGNAL_STATES` in `shell/sessionStatus.ts`). |
| **FailureGlyph** | none | The `--danger` ✗ that marks something as failed, sized to sit on a line of text. In a tool row it badges the kind icon's bottom-right corner rather than taking an inline seat of its own; in a notification or turn-failure line it leads the text. A widget because `--danger` may only be referenced from an allowlisted widget stylesheet; carries its own accessible name ("Failed") since it is often a row's only failure signal. Passive: no interaction, no focus. |
| **SteeringGlyph** | none | The hollow ◇ that marks a system steering message, drawn as SVG because the subsetted Plex Sans has no U+25xx glyphs. Decorative (`aria-hidden`) — the row's own text says "System steered: …" — and inherits currentColor. |
| **Timestamp** | `{value: number; now: number}` (epoch ms) | A relative time ("5m ago", "now" under 10s or for future/clock-skew values) in a `<time>` whose native `title` carries the absolute instant (time-only same day, date+time across a day boundary) and whose `dateTime` is ISO. Pure render like Cadence and Loader: the caller owns `now`; a NaN `value` or `now` renders nothing. |
| **Meter** | `{label: string; value: number; max: number; tone?: "neutral"\|"attention"\|"alive"\|"danger"; variant?: "bar"\|"ring"}` | `role="meter"` (with `data-variant="bar"\|"ring"`); `label` is required (not optional as an early sketch had it) since role=meter needs an accessible name and a Meter can't ship without one. Default `"bar"` fills across a `--field` track via a `--fill` style custom property, not an inline style rule. `"ring"` renders a 14×14px SVG (`viewBox="0 0 16 16"`, `r=5.7`, `strokeWidth=2.6`, clockwise from 12 o'clock with `stroke-linecap: round`), using `--edge` for the track so it stays distinct against both `--field` and `--surface-1` in both themes, sharing `--meter-tone` with `"bar"`, and hiding the fill stroke (`stroke-opacity: 0`) at 0% (or non-positive `max` / non-finite `value`) so no 12 o'clock cap dot paints. |
| **Skeleton** | `{lines?: number}` (default 3) | Static rounded bars in `--edge`, which reads on the page, the canvas and a `--surface-1` card alike; no shimmer (honest-liveness rule) — announces "Loading" once for AT; bars themselves are decorative. |
| **EmptyState** | `{title: string; hint?: string; action?: ReactNode; size?: "default"\|"display"\|"compact"; reason?: "deleted"\|"unavailable"\|"no-turns"\|"not-built"\|"needs-configuration"\|"no-instances"\|"empty"\|"unsupported"\|"ended"\|"awaiting-reply"\|"version-mismatch"}` | `reason` says why the surface is empty and renders as `data-reason`, so callers and tests tell one empty state from another without reading its copy; it has no loading value. `size="display"` sets the title at `--font-size-display` for the one pane whose empty state IS the page (Welcome); `size="compact"` is the empty message inside a list or section (a settings collection with nothing in it, the activity sidebar's notes, the command palette's "No matches"): left-aligned, the collection row's padding, title in sans `--font-size-ui` `--ink-mid`, hint at caption in `--ink-low`; everything else keeps the centered `--font-size-pane-title` block. `action` is optional (an early plan sketch showed it required; a pane with nothing actionable — e.g. a read-only empty log — is an ordinary case, and every sibling slot-style prop this wave is optional, so this was kept optional as the more consistent, more correct shape). Several actions are a fragment in `action` (the dock and rail chunk-failure fallbacks' Retry + Reload page): the slot is a wrapping flex row with a `--space-2` gap, centered under the default block and start-aligned under `compact`, so callers never space buttons with text nodes. Not a loading state: "Loading…" is `Skeleton`/`Loader`. |
| **DiffTable** | `{columns: {key,label}[]; rows: {key; cells: Record<string,{value; proposed?}>}[]}` | Tabular proposed edits: struck-through old value beside the new one on the neutral `--diff-add-bg` wash — same hue-gate exemption as DiffBlock. Ported from Beautiful UI's Diff Table. |
| **Loader** | `{label?; rail?; startedAt?; now?}` | Indeterminate-wait indicator (pixel grid + mm:ss elapsed); prop-driven like Cadence, no internal timers. Its animation is the sanctioned exception for user-initiated waits — never agent liveness — and lives entirely inside the reduced-motion gate. `rail` seats the grid in the transcript's icon-rail slot (the content-free "Thinking…" row's status glyph). Ported from Beautiful UI's Loading State. |
| **ContextCard** | `{source; snippet; meta?; href?}` | Retrieved-knowledge chunk: inset card, ToolIcon source glyph, 3-line snippet clamp; renders as a link when `href` given. Ported from Beautiful UI's Context Cards. |
| **Card** | `{children: ReactNode; variant?: "flat"\|"outlined"; tone?: "neutral"\|"attention"} & Omit<HTMLAttributes<HTMLDivElement>, "children"\|"className"\|"style">` | `variant="flat"` (default) is the roomy rounded surface for a section of a page: `--surface-1`, `--radius-pane`, `--space-4` padding, and `--shadow-card-ringed`, whose 1px `--edge` ring is drawn in the shadow, so the edge costs no box size. `variant="outlined"` is the same surface with a real border and tighter padding for a block inside a denser flow (an `ask_user` question in the transcript, a pending AskDock batch, the spawn form's access tile and its plugin and advanced-options panels, the provider-connection review summary): 1px `--edge`, `--radius-pane`, `--surface-1`, `--shadow-card`, `--space-3` padding. Pending AskDock batches use this neutral frame with a small `StatusDot` needs-you cue rather than an amber envelope. `tone="attention"` is the "a human is needed right now" envelope (a parked sandbox approval): the outlined geometry without the lift, in `color-mix(--attention 24%, --surface-1)` over a `color-mix(--attention 55%, --edge)` edge, mixed past the `--attention-bg/-edge` token defaults because those barely tint dark's `--surface-1`; it ignores `variant`. Card is on the token-contract `SEMANTIC_USE_ALLOWLIST` for that tone. Spreads native attributes (`role`, `aria-*`, `data-*`, `id`, `tabIndex`, key handlers) onto its `<div>` before `className`, so a caller can make the card a labelled group with a shared keybinding; `className`/`style` are not accepted. Layout of the children (a flex column and its gap) is the caller's, on an inner element. Passive: no focus ring of its own. |
| **PromptCard** | `{field: ReactNode; leading?: ReactNode; actions?: ReactNode; folded?: boolean; foldedCompact?: boolean; controlsTestId?; "data-testid"?; hidden?: boolean}` | The app's one prompt surface — the session composer and the spawn form both render it: a `--radius-panel` `--surface-1` card with a 1px `--edge` border and `--shadow-raised`, holding `field` (a `seamless` autoGrow Textarea) over a control row (`leading` slot, spacer, `actions` cluster). Padding is `--space-3` above the field and `--space-2` at the sides and bottom, with a `--space-2` gap to the control row, with circular icon buttons and capsule labels. The field adds its own `--space-2` inline inset, and the folded one-line card takes `--space-2` above and below. The card owns the border, padding and the `:focus-within` ring (the accent hairline with `--focus-halo` under it), so the field inside must draw neither; no state, no opinion about verbs. The card clips its own overflow, so slot content stays inside its rounded box; anchored popovers mount outside it, as both callers' slash menus do. `folded` puts the field and control row on one line at every card width and animates the height only when folding. Opening uses the full stacked height immediately. Only engaged content (a draft, an attachment) stacks it — width pressure compresses the row instead, and the status row's ladder owns what drops. `foldedCompact` lets a caller that knows its control row is compact use the one-line shape's compact variant (the phone's menu-only resting row). `hidden` also makes the card `inert`. |
| **Input** | `{value: string; onChange; placeholder?; disabled?; required?; autoComplete?; type?: "text"\|"password"\|"email"\|"search"\|"number"\|"tel"\|"url"; id?; name?; "aria-label"?; "aria-describedby"?}` | Controlled only; labeling is the consumer's job via `<label htmlFor>`. `aria-label` names a field with no visible label (the settings filter, an env-add row) in place of a hand-made visually-hidden `<label>`. |
| **Textarea** | `{value: string; onChange; placeholder?; disabled?; autoGrow?: boolean; rows?; minLines?; id?; name?; onKeyDown?; onFocus?; onBlur?; onPaste?; "aria-label"?; seamless?: boolean; monospace?: boolean}` | `forwardRef<HTMLTextAreaElement>`. `autoGrow` measures the rendered `scrollHeight` after each value change (so wrapped lines grow it too), clamped to half the viewport height. `minLines` sets the resting height in lines. `seamless` drops the field's own box and focus ring for a card that draws one (PromptCard), which must then own the focus affordance. `monospace` sets the mono face for text edited as code or config (the AGENTS.md editor, a credential's JSON); only the face changes, so the field keeps its control-size floor on phones. |
| **Select** | `{value: string; onChange; options: {value; label; disabled?: boolean}[]; disabled?; id?; name?}` | Native `<select>`, restyled — no custom listbox (the richer pickers, PathField and ModelCatalog, own their own floating panels). A `disabled` option is listed but cannot be picked; say why in its `label`, since a native option has room for nothing else. |
| **SegmentedControl** | `{label: string; hideLabel?: boolean; value: T; options: readonly {value: T; label; detail?; accessibleLabel?; disabled?}[]; onChange(value: T); disabled?; size?: "sm"\|"md"; fullWidth?; id?; "aria-describedby"?}` (`T extends string`) | Two-to-six concise choices; horizontal radiogroup of native buttons with roving focus, `md` default, and optional full-width track. The track is a sunken `--surface-canvas` pill; the chosen option is a raised `--surface-1` thumb with a `--edge` hairline and `--shadow-card`, a neutral selected state. `hideLabel` drops the visible label and names the group with `aria-label` instead. An option's `detail` is a second, quieter line (`--font-size-caption`, `--ink-mid`, tabular figures, regular weight) under its label; when any option has one the whole control is stacked: the track and thumb retain their capsule ends, each option is a content-height two-row column, and the fixed `sm`/`md` block size no longer applies. In the stacked shape the label takes `--font-size-caption` and the detail takes the same size capped at the unscaled caption size (12px), so a count such as `100/100` stays whole in one of five equal columns on a 320px sidebar at every font-size setting. The chosen thumb travels between options as the Move recipe (recipe 6 in [motion.md](motion.md)). Options without a detail centre their label in the same height. `accessibleLabel` still names the option. |
| **RadioGroup** | `{label: string; value: string; onChange(value: string); options: {value; label; accessibleLabel?; disabled?}[]; disabled?; description?: ReactNode}` | Custom `role="radio"` buttons under an always-visible legend that names the group (required). `description` is help text set under the options and wired to the radiogroup via `aria-describedby`. Roving tabindex keeps the group one Tab stop; arrow keys move focus AND check, wrapping and skipping disabled options (the APG radiogroup bindings, unlike Menu/Tree's move-then-Enter); Home/End jump to the ends. |
| **Disclosure** | `{summary: ReactNode; children: ReactNode; variant?: "default"\|"quiet"\|"rule"; disabled?; "data-testid"?} & ({id: string; defaultOpen?; ignoreBaseline?: boolean; open?: never; onOpenChange?: never} \| {open: boolean; onOpenChange(open: boolean); id?: never; defaultOpen?: never; ignoreBaseline?: never})` | Native `<details>/<summary>` with persistent store-backed or controlled state; the body mounts only while open. Every variant's summary draws the token focus ring inset (`outline-offset: -2px`), so flush rows inside a clipping scroll port keep all four sides. `variant` is reported as `data-variant` on the `<details>`. `variant="quiet"` drops the hover fill, the open-state wash and the summary's inline inset, so the chevron and summary text sit in the content column with the body below; the focus ring stays. Every transcript row uses it except action groups. `variant="rule"` renders the summary as an italic action count centred between two `--edge` hairlines that span the column, with no chevron, hover fill or open wash; the summary stays a keyboard-operable `<summary>` with the token focus ring. Use it to group a run of transcript actions under a divider (TurnBlock's "N actions" intent group); keep the label short, since it is the only affordance. A store-backed click flips the state the reader sees, so it also closes a row the transcript's expand-all baseline is holding open. `ignoreBaseline` keeps a row on `defaultOpen` through expand-all/collapse-all while a reader's click still wins (shared-notes snapshots, steering and memory dividers). Icons and transcript glyphs go inside `summary`. Interactive controls never go there: put them in the body or beside the disclosure. Disabled summaries are inert, removed from the tab order, and attenuated without dimming an open body. |
| **Switch** | `{checked: boolean; onChange: (checked: boolean) => void; pending?; disabled?; label: string; description?: ReactNode}` | `role="switch"` on a real `<button>`, not a styled checkbox; the off track is `--field` with a 1px `--edge-strong` edge so it reads on the page ground in both themes, and the on track is solid `--accent` under an `--on-accent` thumb; `label` is required and always-visible, wired via `aria-labelledby`. `description` is secondary text set under the label (aligned with it, not the track, at every control width) and wired via `aria-describedby`; it is not a click target. `pending` (the switch's own activation started the work) is an `aria-disabled` refusal that keeps focus on the switch; `disabled` is the native attribute, inert and out of the tab order. |
| **FormRow** | `{label: string; htmlFor?: string; help?: string; error?: string; children: ReactNode}` | The standard settings-field row: a label, the caller's control(s) in `children`, then a help line, or instead an `error` line (`role="alert"`, error-state styling). With `htmlFor` it renders `<label htmlFor>` naming the caller's own control, and the messages' ids are `${htmlFor}-help` / `${htmlFor}-error` for the caller to wire `aria-describedby`. Without `htmlFor` it is group mode, for several controls or a composite with no single labelable element (ModelCatalog, a CollectionEditor): the row is `role="group"` named by the label and described by its own help/error line. Not for Switch/RadioGroup, which carry their own visible label. |
| **CollectionEditor** | `{label: string; items: readonly T[]; getKey; renderItem; removeLabel(item); onRemove(item); emptyMessage: string; inheritedItems?; addPlaceholder?; addButtonLabel?; renderAddField?; onAdd(value): CollectionAddResult \| Promise<…>}` (generic over `T`) | The add-row/remove-row list editor for settings lists. `items` is fully caller-owned; the widget owns only the add draft, inline error and busy state. `renderAddField({value, onChange, disabled})` replaces only the built-in text field: the widget still renders the Add submit beside it (disabled while the draft is blank or busy) and gives the field the row's free width, so the caller returns just its field and names it itself. The Add button bottom-aligns with the field, so a field may carry a visible label above it. `onAdd` gets the trimmed non-blank value and resolves `{ok: true}` (clears the field) or `{ok: false, error}` (keeps it, shows the error). `onRemove` fires immediately with no built-in confirm — gate it behind a ConfirmDialog. `inheritedItems` render below as grayed "(default)" rows with no remove button. |
| **PathField** | `{value; onChange; kind?: "dir"\|"file"\|"outputFile" ("dir"); complete(prefix, includeFiles); directory?: {validatePath; createDirectory}; listRecents?; fallbackDir?; onPanelClose?; placeholder?; disabled?; ariaLabel?; id?}` (`directory` required unless `kind` is a file kind) | The closed state is the trigger: a control-shaped button showing the path (or `placeholder`, default "(default)") plus a chevron. `kind="dir"` opens the shared DirectoryPicker dialog; the file kinds open a completion popover that keeps literal-path entry. Wire-free: every filesystem operation is injected. Pass the field's name as `ariaLabel` so the accessible name says which field it is — see "Directory selection" below. |
| **DirectoryPicker** | `{value: string; fallbackDir?; complete(prefix, includeFiles); listRecents?; validatePath(path, kind); createDirectory(path); onPick(path); onClose()}` | The one directory-selection dialog, normally reached through `PathField kind="dir"`. Browsing, typing and New folder change a local draft; only "Use this folder" commits, once, through `onPick`, and only a validated directory can be picked. Callers key it by the committed value. In standalone installs at CSS viewport widths up to `899px` (`@media (max-width: 899px) and (display-mode: standalone)`), `.panel` anchors inside the `100dvh` `.scrim` via `position: absolute` while reserving `env(safe-area-inset-top, 0px)`, horizontal safe gutters (`--home-safe-left` and `--home-safe-right`), and `var(--keyboard-inset, 0px)`; wider standalone viewports such as `951×669` Duo landscape keep the centered, bounded dialog panel. Full contract under "Directory selection" below. |
| **ModelCatalog** (+ **ModelCatalogPanel**) | `{value: string; onChange(qualified); loadCatalog(): Promise<ModelCatalog>; revision?; onPickEntry?(entry); emptyLabel? ("(default)")}`; panel: `{loading; error; catalog; value; onPick(entry); variant?: "default"\|"sheet"}` | The rich model picker. `value` is a qualified `"provider/model"` or `""` for the harness default; `loadCatalog` is injected, so the widget is wire-free. The closed chip is the trigger and opens the panel in a Popover: an ARIA 1.2 combobox whose focus never leaves the search input, over one list of Recent, provider groups, and a dim line per unreachable provider. `ModelCatalogPanel` is the content alone, for a caller with its own trigger; `variant="sheet"` is the mobile bottom-sheet form (no search input, 48px rows). `ModelCatalog` is also the exported catalog shape type. |
| **Dropzone** | `{children: ReactNode; onFiles(files: File[]); disabled?}` | A generic drag-and-drop file target around `children`: calls `onFiles` with every dropped File in order, shows an active state while a drag is over it. No type/count/size opinion — the caller filters. Pointer-only by nature, so every caller must also offer a keyboard-reachable file-picker button. |
| **KeyHint** | `{keys: string[]; compact?: boolean}` | One `<kbd>` per key, "+"-separated, each drawn as a keycap: `--surface-1`, a 1px `--edge` hairline, `--radius-chip`, and a heavier `--edge-strong` foot drawn as a shadow so the cap keeps its box; the literal key name `"Mod"` renders as ⌘ on Apple platforms, `Ctrl` elsewhere. `compact` renders one bare glyph run (⇧↵) for a hint inside another control (a Send button), with the same words visually hidden so the enclosing name is unchanged. `chordLabel(keys)` is exported alongside. |
| **Menu** | `{items: MenuEntry[]; triggerTabIndex?: number; variant?: "default"\|"quiet"} & ({trigger: ReactNode} \| {icon: ReactNode; label: string})` (`MenuEntry` = `{id; label; onSelect; disabled?}` \| `{kind: "separator"; id}`) | Trigger + popup; roving tabindex among items (skipping disabled), no typeahead. The default trigger is a raised control (`--surface-1`, `--edge`, `--shadow-card`); the popup is a `--radius-pane` overlay whose items sit `--space-1` inside its edge and round their own wash. Popup `role="menu"` gets `aria-labelledby` pointing at the trigger `<button>`'s own id (fix-wave — see §4). Traps focus (`FocusScope trap`). `trigger` is visible content that also names the button. The icon-only form takes `icon` (decorative, wrapped `aria-hidden`) and a required `label` that becomes the trigger's `aria-label`; it is square at IconButton's `sm` size (28px) with IconButton's tap floor (≤899px or a coarse pointer), so callers never pad, size or centre the trigger themselves (the rail's row and section "⋯", SessionMenu). `triggerTabIndex={-1}` when nested in a roving-tabindex row; `variant="quiet"` drops the trigger's border for dense rows. An open menu is anchored to its trigger's current position and to its current item set, not to a snapshot taken when something resized: a viewport resize re-anchors the popup and never closes it (closing on one swallowed the tap that opened the menu when that tap dismissed the software keyboard), for as long as its trigger stays mounted - crossing the mobile breakpoint swaps the workspace host, which unmounts the menu with its pane, and no menu can outlive its trigger, re-measuring after layout via the visual viewport's `resize` and `scroll`, and a `ResizeObserver` on the popup's own box and on every ancestor up to `body`, so a trigger that moves later still takes the popup with it. The popup asks for its label's `max-content` width and the visible viewport caps it, so a long label wraps only when the cap is what decided the width - never when the popup had room. When a placement pass shortens that scrollport, the row holding focus is scrolled back by moving the popup's own `scrollTop`, never `scrollIntoView`, which on a zoomed page can pan toward the popup's old coordinates, but only when the pass took visible pixels away from it. A row that was already fully hidden gets no vertical reveal. Keyboard activation resolves against the focused item's stable id, so an entry leaving the list cannot retarget Enter at its neighbour. |
| **Popover** | `{open; onClose; trigger: ReactElement; children; autoFocus? (true); closeOnScroll? (true); stretchTrigger? (false); "data-testid"?}` | The shared floating panel: `trigger` renders in flow and anchors a panel portaled to `document.body` at a fixed position (flip-then-clamp, shared with Menu), so opening never reflows the page. Outside click, Escape, and (unless `closeOnScroll={false}`) scroll or resize call `onClose`; toggling from the trigger is the caller's job. `autoFocus={false}` keeps focus in an anchoring input (the combobox pattern). |
| **Dialog** | `{open; onClose; title; children; footer?; size?: "default"\|"large"}` | Modal: centered, enters and leaves on the Float recipe (§5), Escape/scrim-click close, trapped + restored focus. Shares its whole contract with Sheet via the internal `OverlayPanel`, which portals to the body of its owning document (`usePortalDocument`, `portalDocument.body`, `--z-dialog`) so modals, lightboxes, and sheets stack above docked and mobile sidebars within their own window (including popped-out windows) while `ToastRegion` mounts outside `.shell[data-mobile]` at `--z-toast`. Reserves `--keyboard-inset` and safe-area vertical gutters (`--dialog-vertical-gutters`), and sizes `.scrim` to `100dvh` (`100vh` fallback) under `@media (display-mode: standalone)` so modal backdrops reach the physical bottom edge under iOS `black-translucent`. `size="large"` fills almost the whole viewport for lightbox-style content. |
| **ConfirmDialog** | `{open; title; children; confirmLabel: string; cancelLabel? ("Cancel"); destructive? (true); busy? (false); onConfirm(); onCancel()}` | A Dialog pre-composed for "every destructive action confirms": body copy plus a Cancel / confirm-verb footer, danger-toned unless `destructive={false}` (a consequential but non-destructive action like Install). Controlled — key `open` off one "what's pending" state. Escape and scrim-click call `onCancel`, never `onConfirm`; `busy` disables both buttons against a double submit. |
| **Sheet** | `{side?: "right"\|"bottom"\|"left"; size?: "standard"\|"wide"; open; onClose; title; headerLeading?: ReactNode; headerActions?: ReactNode; hideHeader?: boolean; dismissControl?: SheetDismissControl; children; footer?; panelClassName?; bodyClassName?}` (`SheetDismissControl` = `{placement?: "trailing"\|"leading"; icon?: ReactNode; label?: string}`, barrel-exported) | Same contract as Dialog (shared portaled `OverlayPanel`); edge geometry and the Slide recipe place and animate it. Optional `headerLeading` places decorative content at the far start of `<header>` ahead of any leading dismiss control and `<h2>` title (used by the phone `Sessions` drawer to anchor `EvenerMark` at `x = 16px` on row 1). Optional `headerActions` groups controls with the labelled title, followed by Close in visual and tab order. Without actions, Close keeps its top-right position and comes last in the DOM, so focus can enter the body first. Optional `dismissControl` customizes the header dismiss button (`icon` and `label` apply in either placement and use quiet `md` sizing): when omitted it renders the trailing quiet `xs` `CloseIcon` button named `"Close"`; `placement: "leading"` renders the control at the start of `<header>` (after `headerLeading`, before the `<h2>` title, padded `var(--space-2)` so it aligns with `StackHost`'s `.topBar` when `MobilePanel` owns top safe-area clearance, receiving initial focus as the first tabbable header control), keeps `headerActions` at the trailing end, and omits the trailing Close button and `.closeSeat`; explicit `placement: "trailing"` aligns the custom button to the trailing edge (`var(--space-2)`) after `headerActions`. The non-gutter phone `Sessions` drawer uses `placement: "leading"` (`SidebarIcon`, `"Hide Sessions"`) to match its leading opener on Welcome and ordinary session panes, and `placement: "trailing"` to match its trailing opener on non-session panes that own `Back` (such as Settings and New session). Optional `hideHeader` omits the visible `<header>`, `headerActions`, and dismiss button when an external edge gutter owns navigation and dismiss controls, while keeping the `<h2>` title visually hidden (via `visuallyhidden.module.css`) and wired to `aria-labelledby` so heading rotor navigation and dialog naming stay intact. `bodyClassName` lands on the sheet's own body element, which is how the sessions drawer renders the Rail flush inside the sheet instead of as a bordered box nested in a bordered box. `side="bottom"` keeps its bounded `max-height` (`min(480px, 100vh)`) and anchors via `position: absolute` to the bottom edge of the `100dvh` `.scrim` under `@media (display-mode: standalone)` so bottom pickers align with the physical bottom edge, and dismisses on a downward swipe from the grab pill, the header, or an unscrolled body: the panel follows the finger and the scrim fades with it; a drag past 35% of the panel's height (capped at 160px) or a fast flick (velocity measured over the last 100ms, discarded when the finger rests 80ms before lifting) projected 200ms ahead calls `onClose`, and the slide out continues from the dragged position; a shorter drag snaps back on the spatial exit budget, instantly under reduced motion. A drag never starts on an interactive control (a range, textarea, select or contenteditable in the body, a button or link in the header), and a touch that starts in a scrolled body or nested scroller, or within 180ms of the sheet's last scroll, stays a scroll, so scrolling an inner list to its top does not dismiss the sheet. A bottom sheet shows a decorative grab pill (36×4px) above its header on coarse pointers only (`@media (any-pointer: coarse)`); it carries no role or tab stop, so keyboard and assistive-tech readers keep Escape and the close button. The swipe and the pill are behavior of `side="bottom"` with no separate swipe prop; `side="left"` and `side="right"` sheets do not swipe. |
| **FocusScope** | `{trap?: boolean; autoFocus?: boolean (true); children}` | The focus-management primitive Dialog/Sheet/Menu build on: moves focus in on mount, restores on unmount; traps Tab/Shift+Tab when `trap`. `autoFocus={false}` skips both the move-in and the restore, for a popover whose focus must stay in its anchoring input. Does not (yet) set `inert` on anything outside the scope — see §4. |
| **Tooltip** | `{label: string; children: ReactNode}` | Hover/focus-triggered, 300ms delay, neither triggered on touch (a tap fires both and dismisses neither) and hidden there via CSS. `aria-describedby` wired via `cloneElement` onto a single-element child — works for a native element or any widget that forwards a ref + spreads rest props (Button/IconButton both do, since the fix-wave in §4). |
| **HoverCard** | `{label: ReactNode; children: ReactNode \| (association) => ReactNode; focusTarget?: () => HTMLElement \| null; longPressEnabled?: boolean; sideAnchor?: () => SideAnchor \| null}` (`HoverCardProps`, barrel-exported) | Rich, non-interactive hover/focus description on the shared floating-bubble lifecycle. Use for structured context that would overload a compact surface; function children place `aria-describedby` on the actual trigger, while `focusTarget` can associate and trigger from an owning composite widget. With `longPressEnabled`, a finger hold reveals the card even if the primary pointer can hover. A short tap activates the trigger's own control. Mouse hover and keyboard or assistive-tech focus still reveal the card. `sideAnchor` supplies a caller-measured side placement; without it placement is unchanged. |
| **Toast** + `useToasts()` | `useToasts(): {push: (kind, text) => void}`; `<Toast/>` takes no props | Module-singleton queue (`useSyncExternalStore`), mounted once near the app root. 5s auto-dismiss, true pause/resume on hover (tracks remaining time, doesn't restart the full window — fix-wave, see §4). |
| **Banner** | `{tone: "attention"\|"danger"; message: string; action?: {label; onClick; inFlight?}}` | An overlay status strip for "the connection needs a human" moments (ConnectionBanner composes it): absolutely positioned full-width at the top of its positioning ancestor, so it floats over content instead of shifting layout; the ancestor must establish a positioning context. Top padding reserves `env(safe-area-inset-top, 0px)` so pinned controls clear translucent standalone status bars while the strip's surface paints behind them. A polite `role="status"` live region; `inFlight` disables the action and appends "…" to its label. |
| **PaneScaffold** | `{title?; mobileTitle?; paneId?; publishTabTitle?; focused?; focusSelector?; scaffoldMarker?; cadence?; actions?; footer?; edgeFooter?; bodyScroll? (true); children}` | The standard pane chrome: header (title + cadence slot + actions) + scrollable body + optional padded footer + optional flush `edgeFooter`. `title` is omitted where the host already labels the pane (the cascade's tab); `mobileTitle ?? title` is published to the mobile top bar. `bodyScroll={false}` is for content that scrolls itself, and also drops the body's padding. Neither `footer` nor `edgeFooter` draws a top hairline; the composer card and status strip sit directly on the page ground. The body's bottom inset is end-of-scroll clearance for the pane's own bottom edge, so a pane with any slot below its body (`footer`, or a flush `edgeFooter` alone) hands that edge to that surface and the body drops its bottom inset to meet it; footer-less panes keep the inset to clear a phone's home indicator. Most-copied layout primitive in the app. |
| **CodeBlock** | `{text: string; copyText?; language?: string; ansi?: boolean; showLineNumbers?: boolean; copyLabel?; renderLine?(line, lineNumber); fold? (true)}` | Mono block with a CopyButton inset top-right (`copyLabel` names it, `copyText` overrides what it copies); `renderLine` can style plain lines. Long lines wrap, never scroll sideways. Long content folds to its tail behind a "Show N earlier lines" control unless `fold={false}`, for a block that is the primary thing the reader opened. `ansi` renders SGR styling. |
| **ShellCommandBlock** | `{command: string; copyText?: string; chromeless?: boolean}` | A shell command as a CodeBlock: formatted across lines with indentation and token-kind spans, never tail-folded, with a "Copy command" button that copies the raw `command` (or `copyText`, for a caller that displays a modified command). `chromeless` drops the copy control and fold for non-interactive hosts (a hover-card bubble); pair it with `excerptShellCommand(raw, maxLines)` to bound a long command with a final "⋯ N more lines" line. |
| **Markdown** (+ **MarkdownBubble**) | `{source: string; live?: boolean; ref?: Ref<HTMLDivElement>}`; bubble: `{source; dataTestId?}` | `marked` → DOMPurify-sanitized HTML → `innerHTML`; fenced code renders through CodeBlock's stylesheet; links open in a new tab with no opener access; mermaid fences render through MermaidDiagram. `live` closes constructs left open at a streaming tail so formatting renders mid-stream — settled renders must not pass it. MarkdownBubble wraps a Markdown in a bubble frame. |
| **MermaidDiagram** | `{source: string; renderTimeoutMs?: number (10000)}` (`MermaidDiagramProps`) | Renders one model-authored mermaid diagram inline through the two-layer sanitize in `security.ts`, themed to the resolved scheme. Once rendered the container is a button that opens the fullscreen DiagramViewer; while loading it is an inert box, and a failed or timed-out render falls back to the source in CodeBlock styling plus "Couldn't render this diagram." Exported from the barrel like every other widget; Markdown, a sibling, still imports it from `../mermaid`. |
| **DiffBlock** | `{unified: string}` | Per-line domain notation on already-diffed text (dedicated add/remove tints plus `+`/`−` markers); does not compute a diff itself. |
| **Tree** | `{nodes: T[]; onActivate; onToggle; renderRow; appearance?: "flat"; releaseModifierKeys?: boolean; isSelected?: (node) => boolean \| undefined}` (generic over `T extends {id; children?; expanded?}`) | Keyboard-navigable (`role="tree"`), roving tabindex, Up/Down/Right/Left/Enter. Fully controlled: `renderRow(node, {depth, expanded, hasChildren, focused, toggle, activate})` owns the content; Tree owns its outer box, structure, ARIA and keyboard path. By default the inset, rounded rows and nested `--edge` guides frame the tree; selected rows use the shared ListRow lift. `appearance="flat"` removes the outer inset, guides and rounded lift; selection uses `--hover-1` as a flat tint. Both keep nesting, hover and pressed washes, reduced-motion-aware press and a distinct keyboard ring. A caller styles only the content it supplies: `focused` reflects focus on the treeitem itself, so row content can reveal focus-only affordances. A row keeps focus when it moves to another branch, and focus falls to a neighbour when its row leaves the tree. `isSelected` adds `aria-selected`; `releaseModifierKeys` lets Alt-held arrows and Alt+Home/End through to the desktop global chords. |
| **VirtualList** | `{count; estimateSize; renderRow; dynamic?; getItemKey?; onChange?; onLayout?; anchorToEnd?; followEnd?; ref?: Ref<VirtualListHandle>}` | Wraps `@tanstack/react-virtual`; `ref` exposes `{scrollToIndex, getScrollElement, isLayoutCurrent, getVisibleRange, scrollToOffset?, isMeasurementReady?}` via the React 19 ref-as-prop pattern (not a `forwardRef` wrapper). Sizes come from `estimateSize` alone unless `dynamic` opts in to `measureElement`. `getItemKey` keys rows by identity, needed by any consumer that prepends; `anchorToEnd` keeps a live-append list pinned to its end while the reader is there (requires `getItemKey`). |
| **Chevron** | `{direction?: "right"\|"down"\|"left"\|"up" ("right"); size?: number (14)}` | The app's one chevron: every disclosure triangle, tree twisty and dropdown caret draws from it. A square block-level SVG box, so rotating it in CSS cannot overhang its layout box; a fixed direction draws the family's glyph for that side rather than transforming. Decorative, stroke in currentColor. |
| **ToolIcon** | `{kind: ToolIconKind; size?: number (14); tone?: "alive"\|"attention"\|"danger"}` | The transcript row-kind glyph: one line-art icon per tool family (terminal, file, edit, search, …, with `wrench` for every unregistered or MCP tool), plus `person`/`thought`, the status shapes `check`/`cross`/`alert`/`info`, and two chrome glyphs: `mark`, the evener mark (two level bars) that the rail's brand tile and the agent's SpeakerAvatar both draw, and `shield`, effective access (the New session access tile). They are kinds here so the product mark and the tile glyphs share the family's grid and stroke weight. The same square block box as Chevron, drawn from the icon family's 24-unit grid at the family's one optical stroke weight; single-colour, currentColor. `mark` alone keeps its own two-bar path, because a brand mark must not change when the icon family does. `tone` is for a glyph whose hue IS the state (the activity sidebar's agent and job rows: working, needs you, failed); it is reported as `data-tone` on the `<svg>`. Omitted, the icon inherits the surrounding ink, so a settled row stays in its caller's quiet ink. On the semantic allowlist for its tones. |
| **SpeakerAvatar** | `{speaker: "user"\|"agent"; size?: number (24)}` | The transcript's round speaker tile at exchange-boundary headers, glyph scaled with the tile. The user wears ToolIcon `person` in `--ink-mid` on a hairline-edged tile. The agent wears ToolIcon `mark`, the evener mark (two level bars, an equals sign), in `--on-accent` on a solid `--accent` tile: the product's own sign, the same glyph the rail header leads with. Decorative (`aria-hidden`) because the header beside it names the speaker in words. |
| **SendIcon** | none | Send and Start share the paper airplane across platforms. The decorative stroke inherits the button's text colour, and the glyph's shared action-symbol size matches the Steer wheel and the Stop sign beside it. When the card hides its label, the plane sits in a round button. |
| **VisuallyHidden** | `{children: ReactNode}` | Text for assistive tech only: the accessible name of an icon-only control, or a live-region announcement with no visible twin. Use it instead of a local `.srOnly` recipe. |
| **InlineNotice** | `{tone?: "neutral"\|"danger"; live?: "status"\|"alert"\|"off"; title?: ReactNode; action?: ReactNode; children: ReactNode} & Omit<HTMLAttributes<HTMLDivElement>, "className"\|"role"\|"title"\|"children">` | In-flow status/hint/error message with no box of its own: message wraps, `action` (Retry, Connect, a dismiss IconButton) holds the trailing edge and drops below on narrow rows; `title` heads a list body (Warnings, plugin errors). Ink follows §2: neutral `--ink-mid` (title `--ink-hi`), danger `--danger-ink` — never the bare hue, never `--ink-hi` for an error. `live` defaults by tone (danger → `role="alert"`, neutral → `role="status"`); `"off"` for a notice inside a region that already announces. `forwardRef` + rest-spread like Button (aria-label, data-testid, `tabIndex={-1}` for focus-on-error). No attention tone: no inline site expresses "a human is needed". On the semantic allowlist for its danger tone. Banner stays the overlay strip for connection state. |
| **Eyebrow** | `{as?: "div"\|"span"\|"h3"; children: ReactNode}` | The one eyebrow recipe (§2): `--font-size-caption`, `--font-weight-medium`, `--ink-mid`, uppercase, `--tracking-eyebrow`, at most two words, copy sentence-case in source. Titles a group inside a page, never a pane title. `as="h3"` when the label heads a section readers navigate by heading (cheatsheet groups, rail sections); `"span"` inline beside other text (a hover card's kind label). Layout around it (rules, margins, padding in a list) stays the caller's. |
| **PropertyList** | `{layout?: "inline"; eyebrowLabels?: boolean; rows: {label: string; value: ReactNode; mono?: boolean; tabular?: boolean; wrap?: boolean}[]} \| {layout: "stacked"; rows: {label: string; value: ReactNode; mono?: boolean; tabular?: boolean; help?: ReactNode}[]}` | Read-only label/value facts: §10's meta table idiom as a semantic `<dl>` (one `<div>` per term and its definitions). Values `--font-size-ui` `--ink-hi` in the UI face, `mono` for machine-shaped values (versions, sources, paths). `tabular` keeps an operational figure a reader compares (a timestamp, an age, a count) on the sans face with tabular-nums alignment - the faces law keeps such figures out of `mono`. `label` is the row key and must be unique. **Inline** (default): fixed 96px caption `--ink-mid` label column beside the value; values truncate with an ellipsis, except a row with `wrap`, whose value shows in full, breaking anywhere — for a value the reader is confirming before acting (the hosts deploy plan, the rail's session context card). `eyebrowLabels` sets the label column in §2's eyebrow recipe — uppercase caption, `--tracking-eyebrow`, medium weight — for a fact list that reads as a card's rows (the provider card's access-review Was/Now). **Stacked**: label over value, each value wrapping on its own line, rows further apart, and an optional per-row `help` sentence (caption, `--ink-mid`) under the value as a second `<dd>` of the same term — for settings overview fields (SettingsField and its consumers) and the session DetailsPanel. `help` exists only on stacked rows, `wrap` and `eyebrowLabels` only on inline ones; the union type enforces it. |
| **ShortcutList** | `{items: {keys: string[]; label: ReactNode}[]; layout?: "table"\|"inline"}` | A list of keyboard shortcuts: a `<dl>` whose terms are KeyHint chords and whose definitions are the action, in `--ink-mid`. `layout="table"` (default) is the reference listing: chords right-aligned in a max-content column, definitions at `--font-size-ui`. `layout="inline"` is the aside under a cold start's one action (Welcome and New session's three hints): a centred row of chord-and-definition pairs at caption size that wraps between pairs, never inside one. The layout is reported as `data-layout` on the `<dl>`. One chord per item; the same chord may repeat with different meanings. Not for editable bindings (keybindings settings) or rows with alternative/multi-press chords (cheatsheet). |
| **ListRow** | `{label: ReactNode; leading?: ReactNode; chips?: ReactNode; meta?: ReactNode; variant?: "collection"\|"plain"} & ({onSelect: () => void; disabled?: boolean; trailingAction?: ReactNode; action?: never} \| {onSelect?: undefined; disabled?: never; action?: ReactNode; trailingAction?: never}) & Omit<HTMLAttributes, "children"\|"className"\|"onClick"\|"onSelect">` | The full-width list row. With `onSelect` the row is interactive, in two shapes: without `trailingAction` the whole row is one real `<button>` (§10: one target on desktop and touch); with `trailingAction` it is a container `<div>` that keeps the row frame and the `--hover-1` wash (hover and focus-within), whose main area (`leading`, `label`, `chips`, `meta`) is the `<button>` that runs `onSelect`, and whose trailing slot holds the `trailingAction` followed by the drill-in chevron — no nested buttons, a click on the control never fires `onSelect` (the container carries no click handler), and two tab stops (main, then control) is the accepted keyboard shape. Without `onSelect` the row is a passive `<div>` that may carry ONE trailing `action` (§10 caps a row there; a cluster of row buttons belongs in the item's detail sheet; the interactive arm takes `trailingAction` — `action` is `never` there). Layout: `leading` glyph on the label's line, `label` one truncating line followed by `chips`, `meta` one truncating line under the label. The chips never squeeze the label below a readable floor (12ch): when the label's floor and the chips do not fit on one line the chips wrap under the label (and among themselves), so a narrow phone row keeps its name legible; a short label keeps its chips right beside it. An interactive row gives slightly under a press (`--press-scale-row`, reduced-motion gated). An interactive row that carries `aria-current` is the selected one ("you are here" in a navigation list, the settings nav): its button lifts into the shared selected-row pill (`--surface-1`, `--shadow-card-ringed`, semibold ink — one recipe with Tree's selected row), and the hover wash stays off it. `variant="collection"` (default) is §10's collection row: framed `--surface-1` row, mono `--ink-mid` meta, trailing drill-in Chevron when interactive (after the `trailingAction` slot when one is given). `variant="plain"` is a row inside another surface (a picker's choice, an activity-sidebar entry): no frame, no chevron, denser padding, sans `--ink-low` meta. An interactive row with `aria-disabled="true"` refuses activation the way Button does (`refuseClick`), keeps focus, and is styled like a disabled one. Both: `--hover-1` wash, inset focus ring, `--tap-min` floor on phones and coarse pointers (interactive rows and all collection rows); in the `trailingAction` shape the wash rides the container while the main button keeps the inset ring and the floor, and the frame stays unwashed while that button is refused so the trailing control remains usable. `forwardRef` to the row's focusable control (the whole-row `<button>` when interactive without `trailingAction`, the split row's main `<button>` with it; a read-only row's ref names its container) and rest-spread of native attributes (data-\*, title, handlers) onto the root, with the control-describing ARIA (`aria-label`, `aria-labelledby`, `aria-describedby`, `aria-description`, `aria-disabled`, `aria-expanded`, `aria-controls`, `aria-haspopup`, `aria-current`) on that main button, before its own type/className/onClick/disabled, mirroring Button. Callers own the `<ul>/<li>` and the gap between rows. |
| **CloseIcon** | none | The close ✕ glyph Dialog and Sheet draw in their close button (lives at `src/widgets/dialog/CloseIcon.tsx`), for any other icon-only close or dismiss control (the settings pane's close, Spawn's dismiss, an InlineNotice dismiss action). Decorative (`aria-hidden`), stroke in currentColor; the IconButton's `label` names the action. |
| **DirectoryIcon** | none | The folder glyph DirectoryPicker draws beside folder rows (exported from `src/widgets/directorypicker`), for a control that opens or names a directory (Spawn's working-directory tile): ToolIcon `folder` at 16px, so it shares the icon grammar. Decorative (`aria-hidden`), stroke in currentColor. |
| **DisclosureHeading** | `{level: 2\|3\|4\|5\|6; label: string; open: boolean; onOpenChange(open: boolean); eyebrow?: boolean; action?: ReactNode}` | A heading that folds the group below it: an `<hN>` wrapping an `aria-expanded` button with a trailing Chevron, plus an optional `action` (a section's icon-only Menu) rendered beside the heading, never inside it. Controlled only; the caller renders the group, and only while `open`. The heading's name is the label (the chevron is `aria-hidden`). `eyebrow` sets the label as an Eyebrow group label; leave it off for an authored name that keeps its casing (a pinned section). Inset focus ring; phones and coarse pointers get the 44px tap floor. It is not a Disclosure variant because a heading inside `<summary>` loses its heading role and a summary may not hold the action. Used by the rail's Live, Hosts/Projects, pinned and Archived sections. |
| **ZoomableMedia** | `{label?: string; onOpen(): void; children: ReactNode} & Omit<ButtonHTMLAttributes, "type"\|"onClick"\|"className"\|"aria-label"\|"children"\|"disabled">` | Media that opens a larger view of itself: the whole image or diagram is one block `<button>` with every user-agent control default neutralized, a zoom-in cursor and an inset focus ring (thumbnail tiles clip their overflow). Fills its container's width, and its height when the container has one (a fixed thumbnail tile). `label` becomes `aria-label` ("Zoom image", "View shot.png", "Open diagram fullscreen"); omit it only when the media's own text alternative plus any caption inside already names it (the transcript gallery's thumbnails). The larger view stays the caller's — a single image's `Dialog size="large"`, the gallery's stepping lightbox, the mermaid DiagramViewer — so this owns only the trigger. `forwardRef` + rest-spread (`data-testid`, `data-mermaid-diagram`). Used by ImageThumbnail, DocPane and MermaidDiagram. |
| **ImageThumbnail** | `{src?; alt?; onOpen?; label?; frameClassName?; imageClassName?; caption?; captionClassName?; captionTestId?; width?; height?; loading?; decoding?; onImageError?; overlay?; placeholder?; frameTestId?; triggerTestId?; fill? (true); radius?}` | One image in a framed tile: the caller's frame class around a `ZoomableMedia` trigger, the `<img>` (optional intrinsic box, lazy-decode hints and an error callback), and an optional caption inside the trigger. Two slots keep caller chrome without copying the markup: `overlay` renders in the frame after the trigger (a remove control, dimensions), and `placeholder` replaces the trigger while the image is not ready. The placeholder keeps the frame and overlay at the same positions, so a focused overlay control is updated rather than remounted across the pending-to-settled transition (kata 39xe). The larger view stays the caller's: pair it with MediaLightbox. Used by the transcript's ImageGallery and the composer's AttachmentTile. |
| **MediaLightbox** | `{open; onClose; title; src; alt; caption?; captionTestId?; imageTestId?; children?}` | The one-image lightbox: `Dialog size="large"` around the whole image at the shared lightbox size (`widgets/internal/lightbox.module.css`), with an optional caption line and caller-supplied content below the image (a gallery's Previous/Next). The trigger and any stepping between images stay with the caller. |
| **Tabs** | `{label: string; value: T; options: readonly {value: T; label: string; detail?: string; accessibleLabel?: string}[]; onChange(value: T); panelId?: string; tabDomId?(value: T): string; autoFocusSelected?: boolean; focusTrigger?: unknown}` | Horizontal underline tablist (`role="tablist"` / `role="tab"`, `aria-orientation="horizontal"`) with roving Arrow/Home/End focus (`useRovingRadio`, releasing modifier chords) and optional two-level count details beneath each label. Each tab is one flush rectangular button anchored to the strip's bottom hairline: pointer and touch clicks show only the flat bottom underline with no focus ring, while keyboard focus (`:focus-visible`) paints an inset square focus ring (`outline-offset: -2px`) inside the cell so it never collides with the underline. Enforces the 44px `--tap-min` floor on phones and coarse pointers and scrolls horizontally if zoomed labels exceed the strip. Used by Overview (`ActivitySidebar`). |

**ToolRunGroup is deliberately not a widget.** It lives at
`src/panes/session/transcript/ToolRunGroup.tsx` with its own stylesheet, not under
`src/widgets/`, because it is transcript grammar rather than a reusable primitive: no barrel
entry, no gallery section. It is what finally renders principle 2 of the mockup brief
(`decisions.md`, topic 06 Alt A). The rule, owned by `transcript/toolRuns.ts`: in a SETTLED
turn, three or more consecutive completed, non-failed tool calls whose renderer has opted in
collapse into one `<details>` row labelled `N steps · <last consequential summary>`. The
summary aligns with the tool rows and opens the calls directly below on the same reading
surface. See [Inline tools and delegates](#inline-tools-and-delegates) for appearance. Folding is
opt-in: `fold: "quiet"` (the reads, searches, web fetches, transcript reads) folds and only
counts; `fold: "consequential"` (the edit tools, shell, worktree) folds and is the step the label
names, being a mutation; `fold: "never"` (delegate, ask_user, task_list, use_skill, the `job_*`
tools) and any descriptor with no policy, which is every unregistered or MCP tool, stay on their
own row, because a tool the UI does not know may have had a side effect the reader must see.
Scroll and focus anchors follow the same fold (`foldTurnEntries`): a folded run is one anchor. A live turn never
folds at all, and a failure, a call still in flight, an auto-expanding card or any non-tool entry
breaks the run rather than being spanned by it. Disclosure state goes through the shared
disclosure store, so a reader's choice survives re-projection and the transcript's
expand-all/collapse-all baselines reach it; the body mounts only while open.

**Task status renders through one glyph family, shared by both task surfaces.** `TaskCheck`
(`src/panes/session/transcript/tools/taskCheck.tsx`) is also transcript grammar rather than a
widget, but unlike ToolRunGroup it serves TWO surfaces: the transcript's inline task card
(`tools/taskCard.tsx`) and the tasks pane (`chrome/TasksPanel.tsx`), which the 2026-09
task-rendering rework put on one grammar. It is the family's square box drawn in the same line-art
contract ToolIcon uses (stroke currentColor at the family's one optical weight, round caps/joins), the inner mark naming the
state: plus = added, check = done, ✕ = cancelled, arrow = started, empty box = pending (not
started yet — distinct from cancelled's ✕, so "won't happen" reads differently from "hasn't
happened yet"). The glyph alone carries subtle semantic colour — the one scoped, user-approved
exception to the cards' neutral ground (2026-07-31 tasklist renderer spec): done = `--alive`,
started = `--accent`, added/cancelled/pending = `--ink-mid`. Text stays on the ink scale;
done and cancelled read through strikethrough + low ink, never colour, and a cancelled glyph
stays neutral — the attention hues are off limits for a routine reprioritization.

The inline card is a WINDOW onto the plan, not a changelog (2026-09 rework, Jesse's ruleset):
it settles folded at every verbosity level (descriptor `foldByDefault` — the level's
expand-details default does not open it, only the reader's click does, which then persists
through the shared disclosure store), so a run of task updates reads as quiet one-liners. The
folded summary line names only the most recent update, mark + label (`→ Build the harness`), or
the noted task when the call's only news is a status-less note (`✎ #2`); opening the row swaps
that line for a recap sentence of the call's whole change
(`Completed "Decide the folded line"; started "Build the harness"` — verbs Completed, Started,
Added, Dropped, sentence case) and the body shows at most three slots joined by a hairline
spine: most-recently-settled (done or cancelled; timestamps order it, list position breaks
ties), in-progress, next. A note renders only when THIS call added it, set in the prose face —
the note is the agent's own sentence. The footer keeps the aggregate sentence + meter and
carries the whole-list affordance: an "Open task list" control that opens (and focuses) the
session's Tasks pane and never closes it — an open operation, not the `/tasks` palette
command's toggle — hidden where no session owns the card. An update that changes no task
status renders nothing at all, except that a fresh note on a task whose batch carries no status
word earns its own row (label + note, no state glyph) after the window or the mutation rows. A
note on a task whose batch carries a status word still rides that status row, or stays
suppressed when the status itself earns no row (a reopen or a suppressed reassertion). The
tasks pane keeps its grouped
full-list structure — settled/in-progress/open groups, timestamps, meta, prompt disclosure,
the full notes timeline — but renders its rows on the same TaskCheck family, its live row's
latest note bare in the prose face (the "latest" label chip is gone), and its notes timeline
in the same prose treatment.

---

## Directory selection: one shared interaction

Every web directory field **must use `DirectoryPicker`** from
`src/widgets/directorypicker`, normally through `PathField kind="dir"`.
This includes session start, schema-driven launch options, global/project settings,
plugin and skill directories, In-repo config, and local marketplace sources. Use the same
responsive dialog on desktop and mobile; do not add a directory popover, datalist,
or a feature-local browser. The working example is `/dev/widgets` → DirectoryPicker.

Directory mode requires injected `directory.validatePath` and
`directory.createDirectory` actions plus `complete`; the widget remains wire-free.
The TypeScript `PathFieldProps` contract requires these actions for directory mode.
Use the settings store's `directoryActions` or the caller's existing client closures.
Recent directories are optional and appear only where that history is meaningful.
Pass the field label through `ariaLabel` on labeled `PathField` controls so the
accessible name includes both the field name and selected path; a native label
alone overrides the button contents.

The behavioral contract is:

- Browsing, breadcrumbs, Up, recent locations, and typed paths change a local draft.
  **Go** (or Enter in Path) validates and navigates; **Use this folder** commits once.
  Cancel, Escape, and outside dismissal preserve the committed value.
- **New folder** explicitly creates a child of the viewed directory, displays errors
  inline, and navigates into the result. Creation does not select the directory,
  submit a settings row, save configuration, or start a session.
- Only validated directories can be confirmed. A failed or pending child listing
  does not invalidate a directory. Stale responses cannot overwrite newer navigation.
- External committed-value changes reset the draft. Custom callers key the picker
  by that value; `PathField` does this itself.
- Keep long paths readable by wrapping. Preserve the shared modal focus scope,
  restore focus to the trigger on close, and select Path text on its first focus.
  Opening does not force the mobile keyboard up. Mobile confirmation stays above
  the keyboard inset; desktop uses the roomy dialog.
- Paths belong to the supported Linux/macOS hub filesystem, regardless of browser OS.

`PathField kind="file"` and `kind="outputFile"` retain file completion and literal
file-path entry. Their internal completion panel is not a directory-selection API.
Collection **Add** and form **Save** remain separate actions after directory
confirmation; changing the picker must not bypass their domain validation.

Tests must exercise draft-versus-commit behavior, cancellation, creation/errors,
external value changes, and real browser geometry. Do not encode the retired
browse-immediately-commits behavior in new tests. This contract supersedes older
path-picker behavior in dated plans and legacy parity checklists.

---

## 4. The color-is-attention rule, machine-enforced

**The rule:** chroma is scarce and means something specific. `--attention`/`--alive`/`--danger`
each carry exactly one meaning everywhere in the app (a human is needed / the agent is working /
something failed); reaching for one outside a widget with a genuine matching state is a bug, not
a style choice. `--accent` is different in kind, not degree: it is the brand hue and the
interaction hue (focus, selection, links, the one primary action), never a status — see below.

**Enforcement:** `src/styles/token-contract.test.ts` reads every `.module.css` + `global.css`
under `src/` directly off disk (`node:fs`, not Vite's `?raw` import — see the file's own header
comment for why: under vitest's default config, a `.css?raw` import silently returns an empty
string, a real upstream issue this project works around rather than papering over) and runs
six independent checks:

1. **File naming.** Every stylesheet besides `tokens.css` is named `global.css` or
   `<name>.module.css` — the convention the rest of the contract, and the whole widget
   directory layout, assumes holds.
2. **No chromatic literal outside `tokens.css`.** Two mechanisms: hex / `rgb()` / `hsl()` /
   `oklch()` / `oklab()` / `lab()` / `lch()` scanned across whole files (comments included —
   these forms are distinctive enough not to false-positive on a selector or class name); the
   148 CSS named colors (`red`, `white`, `black`, ...; not `transparent`/`currentColor`, which
   aren't chromatic) scanned only inside extracted declaration *values*, after stripping block
   comments — named colors are ordinary English words that legitimately appear in class names
   and font stacks, so this one has to be scoped narrowly to avoid false positives (a class
   literally named `.red` is not a violation). `color-mix()` composing existing `var(--token)`
   values is never a violation, at any scope — it introduces no new color.
3. **The three attention-family vars stay on a reviewed allowlist.** Currently: `cadence`,
   `button` (danger variant), `chip`/`badge`/`toast` (tone props), `statusdot` (state color),
   `meter` (danger/attention fill), `dialog` (danger footer). A
   widget earns a place on this list only when it has a state that genuinely needs one of the
   three hues — never for decoration. **`--accent` is deliberately exempt from this check
   entirely** — it's interaction chrome by definition (every interactive widget needs an accent
   `:focus-visible` ring; accent also carries selection, links and the primary action's fill),
   so gating it would grow the
   allowlist by one entry per interactive widget forever while protecting nothing. The
   color-is-attention thesis guards the three *attention-class* hues' meanings; focus/selection
   chrome was never the thing it was protecting.
4. **Dark and light blocks declare identical color-token name sets.** A token declared in only
   one theme's block silently breaks the other (falls back to the wrong hue, or resolves to
   nothing) — checked by extracting both blocks via brace-depth counting and diffing their
   declared names.
5. **Z-index values are tokenized.** Every `z-index` declaration uses `var(--z-*)` (from the
   ladder above), `0` (reset), or `auto` (default) — never raw integers. Keeps stacking context
   predictable across the app.
6. **Focus rings use tokens, not hand-rolled geometry.** Every `:focus-visible` outline is
   `var(--focus-ring)` or `var(--focus-ring-danger)`, never an outline shorthand carrying its own
   length + line style (any order, any unit), never the outline longhands, and never the retired
   inset-ring `box-shadow` hack (an inset spread-only shadow in any color, or a shadow colored
   with bare `--accent`/`--danger`; `-bg`/`-edge` mixes in a shadow are tinting and stay legal).
   Two exact-path exceptions: `shell/palette/commandpalette.module.css` keeps a quiet
   `2px var(--accent-edge)` ring for active typing — softer than a full `--focus-ring` but still
   present — and `widgets/dropzone/dropzone.module.css` keeps its dashed accent drag-target
   outline, which is drop-here signage, not a focus ring.
7. **Every `var(--name)` without a fallback resolves to a declaration** somewhere under
   `src/` (tokens.css or a module's own local property). Exempt: dockview's `--dv-*` and the
   runtime-set names JS or an inline style declares (`--keyboard-inset`, `--rail-width`,
   `--tap-min`, `--fill`, `--markdown-ink`, `--prose-ink`,
   `--density-scale`, `--font-scale`). Four undefined tokens had shipped before this check
   (`--radius-sm` twice, `--edge-hi`, `--font-size-title`), each silently falling back to the
   property's initial value.
8. **No literal `font-size` in px outside `tokens.css`.** Only `var(--font-size-*)`, `inherit`,
   and relative units (`em`, `%`) are legal; inline code is sized relative to its line, which
   is why `em` stays.
9. **`letter-spacing` only through the two tracking tokens** (`--tracking-display`,
   `--tracking-eyebrow`), `inherit`, or `normal`.
10. **Uppercase means the eyebrow recipe.** Any rule block with `text-transform: uppercase`
    must also declare `font-size: var(--font-size-caption)` and
    `letter-spacing: var(--tracking-eyebrow)`, and must not set `color: var(--ink-low)`.

Every mechanism above is poison-tested against hand-written snippets proving both what it
catches and what it must not flag (see the test file itself) — not just asserted to work.

**Ruling (Jesse, 2026-07-26, kata 9jew): dedicated diff colors are syntax/domain notation, not
status.** DiffBlock uses exactly `--diff-add-bg` and `--diff-del-bg` in both themes. They are
quiet, conventionally green/rose structural washes, with the `+`/`−` marker carrying the
meaning independently of color; their foregrounds remain the existing neutral ink tokens.
DiffBlock must not expose or reuse `--alive`/`--danger`, and it must not join the semantic
allowlist or create a broader status hue family. This ruling supersedes mockup 19's historical
palette details as an implementation authority: the mockup may show the visual intent, but it
cannot reopen the semantic-color contradiction. Recorded here so the token contract and the
widget stay aligned.

---

## 5. Motion

Motion explains something and never decorates: it acknowledges a control, shows where a
surface came from and went, keeps one object one object across a change, or signals that
the agent's state really changed. Nothing moves on its own, and the screen is still
otherwise. Everything that moves is one of six recipes (Respond, Press, Float, Slide,
Spatial, Move) built from the tokens below; what arrives with motion leaves with motion,
quicker and plainer; and under `prefers-reduced-motion: reduce` every transform, fade and
scroll animation becomes an instant change to the end state.
[motion.md](motion.md) is the reference for the recipes, the reveal and exit rules, the
scrolling rules and the checklist for a change; `src/styles/motion.contract.test.ts`
enforces what can be checked mechanically.

| Token | Value | Use |
|---|---|---|
| `--motion-duration-press` | 90ms | A held control giving under the pointer |
| `--motion-duration-exit` | 80ms | A floating layer leaving |
| `--motion-duration-overlay` | 120ms | A floating layer arriving; a revealed body fading in |
| `--motion-duration-hover` | 150ms | Hover, focus and selection responses; small moves |
| `--motion-duration-spatial-exit` | 180ms | An edge-attached surface leaving |
| `--motion-duration-attention` | 200ms | A state crossing into needs-you |
| `--motion-duration-spatial` | 240ms | An edge-attached surface arriving; user-initiated geometry |
| `--motion-duration-activity` | 800ms | One turn of the working ring |
| `--motion-easing-standard` | `ease-out` | Everything, unless noted |
| `--motion-easing-pop` | `cubic-bezier(0.2, 0.9, 0.3, 1.15)` | A floating layer's entrance only |
| `--motion-easing-exit` | `ease-in` | Every exit |
| `--motion-scale-from` | 0.96 | The scale a floating layer grows from and shrinks to |
| `--press-scale-control` / `--press-scale-row` | 0.97 / 0.985 | How far a pressed button / row gives |

Three animations may run continuously, and only these; each shows a static equivalent under
reduced motion, and each is defined once:

- **The working ring.** Session and agent status is always `StatusDot`, and its `working`
  state is an open alive ring that turns (`--motion-duration-activity`, linear). It plays
  wherever a StatusDot shows `working` (rail rows, while the navigation summary reports
  active work including running jobs or descendants; pane tabs; ancestor spines; the command
  palette; delegate rows) and stops the moment the status authority stops reporting work. It
  communicates state, not frame throughput or percent complete. Needs-you (a solid dot) and
  failed (a diamond) stay static and shape-distinct.
- **The pulsing grid.** At Intent and above, the transcript's compact live "Thinking…"
  summary while the Reasoning content flag is off uses the catalog `Loader`'s pulsing
  pixel grid. Its closed summary renders no reasoning text; the disclosure reveals the
  trace on demand. The grid disappears once the thought is no longer the turn's current
  activity, and is the only animation the transcript itself adds. It is a user-facing wait
  placeholder, not an agent-status indicator, and unlike Cadence it is not activity-gated,
  so it keeps pulsing if the stream stalls; Cadence's decaying trace remains the honest
  liveness signal.
- **The streaming caret.** A blinking bar at the end of text that is still streaming, in
  the surrounding ink; it exists only while the text is live.

Every other idle pulse, shimmer on live data and animation that invents progress is banned.
Data arriving (a job finishing, a watch firing, a new row) never animates geometry: the
attention hues carry that news. User-initiated geometry (the composer fold, a zoom column)
and docked shell edge panes run through the one `src/motion` wrapper, which reads the
tokens; components import the wrapper, never the library.

Docked shell edge panes (the desktop left Sessions rail, the desktop right Overview
sidebar, and the tablet persistent Sessions board column) and edge-attached overlays
follow Slide symmetrically (`-100%` on the left edge, `+100%` on the right edge) on
`--motion-duration-spatial` / `--motion-easing-standard` in and
`--motion-duration-spatial-exit` / `--motion-easing-exit` out, clipped by the shell
container (`overflow-x: clip`), interruptible at any point, `inert` while exiting, and
instant under `prefers-reduced-motion: reduce`. Initial mount and restoration, breakpoint
crossings, data or reconnect updates, and non-edge content swaps (tab switches, dock pane
changes, settings sections) change immediately without sliding.

Each desktop docked rail carries its Hide toggle on the inner seam of its own header beside
the workspace (trailing in the left Sessions rail header, leading in the right Overview's
top chrome row above its scope breadcrumb) and, once hidden, places its matching quiet `md`
Show control inside the workspace's top header/tab chrome row at that corner without reserving
an outer column that squeezes the pane: Show sidebar at top-left for the left rail, Show
Overview at top-right for the right Overview sidebar. Only the screen-edge top header or
visible tab strip reserves corner clearance for a collapsed control while pane borders, bodies,
composers and status bars span full width. The control uses that rail's symbol
(`sidebar.leading` or `sidebar.trailing`), so the inside toggle and the corner control read as
the same control.

---

## 6. Copy rules

Sentence case for all UI copy; no ALL-CAPS **in copy** (button labels, headings, messages,
hints). Active-voice labels ("Save changes", not "Changes saved" or "Save Changes"). Mono is
for machine text only — code, tool output, paths, commands, identifiers — never chrome labels,
captions, or any text a human authored. (This tripped up even this wave's own gallery scaffold
once: three caption labels shipped on `--font-mono` in the foundation task and were caught and
fixed in wave-close review — see git history for `gallery-section.module.css` and
`theme-flip.module.css`. If it happened once, watch for it.)

**The eyebrow recipe (2026-09-06, replacing the 2026-07-24 "section eyebrow" clarification
and the separate micro-label pattern it was distinguished from).** Small-caps *eyebrows* are a
sanctioned pattern, distinct from ALL-CAPS copy: the copy stays sentence-case in the source and
the transform is presentation-only. There is now exactly one recipe, one tracking token and one
size for it: `--font-size-caption`, `--font-weight-medium` (or semibold where a header band
wants more), `--ink-mid` or darker, `text-transform: uppercase`,
`letter-spacing: var(--tracking-eyebrow)` (0.06em, which replaced a spread of
0.02/0.04/0.05/0.08em), and **at most two words**. An eyebrow titles a container INSIDE a page:
existing rail/settings section labels. DiffTable
column labels are sentence-case, not eyebrows. Three-word labels were the tell that the rule was being
broken, so "Agents & models" became **"Agent setup"**.

Never an eyebrow: buttons, sentences, and above all **titles**. A pane title is the page's own
heading, sentence-case in `--font-prose` at `--font-size-pane-title`, semibold, `--ink-hi` (§2); a session title is
the user's own prompt and is never transformed at all. Before this, both rendered as a 12px
uppercase micro-label, which turned a whole prompt into a shouted sentence.

---

## 7. The system voice

Three voices appear in a transcript: the human, the agent, and the system
steering the agent. The first two are marked. This section marks the third.

**The rule: a glyph in the gutter means the agent's instructions changed. An
empty gutter means it is a passive fact.**

The transcript shares one desktop icon rail (`styles/railseat.module.css`) in
the `0–24px` speaker-avatar column above `700px`, collapsing inline below
`700px`. `SteeringDivider` (`.railIcon`) and `SystemNoticeItem` (`.failureIcon`)
compose `.seat` and `.gutterPull` into that column so their text aligns on the
same `34px` reading margin as prose, thoughts, notifications, and tool rows.
This section assigns the system-voice glyphs in that column.

| gutter | member | treatment |
|---|---|---|
| `◇` | **steering** | `SteeringGlyph`, `--ink-mid` for the whole row, kind from the wire, chevron trailing |
| `✗` | **failure** | `FailureGlyph` in `--danger`, text in `--ink-hi` |
| *(empty)* | **lifecycle fact** | `--ink-low` one-liner; a run of 3+ collapses into one disclosure |
| `▸` box | **scaffolding** | hairline-bordered box: the system prompt, compaction summaries, round timings |

Notification cards sit outside the rule — a card is not a row and has no gutter.

**Steering labels come from the wire, never from the text.** `SteeringInjectedData.Kind`
(`agent/events/payloads.go`) is set at each injection site and reaches the
renderer on both the live and reload paths. A steer with no kind renders
`System steered` with no colon: a colon promises a value, and the UI does not
guess at one.

**The two sides cannot drift.** `make generate` emits the Go enum into
`types.gen.ts` as `STEERING_KINDS` plus the union `SteeringKind`, and
`SteeringItem.tsx` types its label map as `Record<LabelledKind, string>` over that
union. Adding a kind in Go and regenerating fails `tsc` with a missing-key error
naming the kind, until it is given a label, suppressed, or routed to a card. This
is the only mechanism enforcing that — deliberately, since a second one covering
the same property would be worse than either alone.

Pattern-matching is the alternative this forecloses. `steeringClassify.ts`
inferred a kind from 8 text patterns, against the seventeen kinds the daemon
actually names today — one pattern matched `/reading without writing/`, a string
that appears nowhere in the Go source, and nothing failed when it went stale.
The file's own header now explains why it stopped inferring one; that silent
gap, a renderer's idea of what the daemon says drifting from what it actually
says, is the failure mode this rule exists to prevent.

**Why `--ink-mid` and not `--ink-low`.** Every other quiet system row uses
`--ink-low`. Measured against `--surface-1` that token is 4.72:1 in dark and
4.76:1 in light since the 2026-09-06 raise (§2), so it clears the 4.5:1 AA
floor it used to sit under, but its role is still placeholder and
hairline-adjacent chrome rather than text a reader is meant to read. A reader
scanning steering is auditing which kind fired, so the kind is the payload rather than furniture, and
it sits one ink step up at 6.51:1 / 5.84:1. That step also separates a steer
from the lifecycle line beneath it by weight as well as by glyph.

**The glyph is a hollow diamond, drawn as SVG rather than set as a character.**
It was first tried as the reference mark ※, but at the row's actual 10px ship
size a faithful ※ collapses into a shape indistinguishable in monochrome from
`FailureGlyph`'s ✗ — a mark that can appear in the very same gutter column, the
two meanings then separated only by hue. A diamond has no such collision at any
size. SVG rather than the character ◇ (U+25C7) because `global.css`'s
`unicode-range` (`global.css:23-24`) subsets IBM Plex Sans to a range with no
U+25xx block at all, so a literal ◇ would be the one glyph in the app rendering
from a system fallback font. `SteeringGlyph` draws it, inherits `currentColor`,
and — unlike `FailureGlyph` — carries no accessible name, because the row's own
text already says "System steered: <kind>".

---

## 8. Known gaps (documented, not fixed — wave-close adjudication)

Two items reviewed at wave-close and deliberately left as documented gaps rather than quick
fixes, because the "quick fix" in both cases risked being wrong in a way that's worse than the
current gap:

- **FocusScope doesn't set `inert` on anything outside the trapped scope.** Tab-trapping
  (`trap=true`) covers keyboard navigation, which is what this project's tests exercise and
  what the large majority of real interaction is. The residual gap is a screen reader's virtual
  cursor (or touch exploration) reaching background content outside the scope that a sighted
  keyboard user would never land on. Dialog, Sheet, and Menu portal their overlay surfaces to
  the owning document's `<body>` (§3), so inerting background siblings still needs to distinguish
  modal overlays from non-modal menus whose trigger button must remain clickable to dismiss the
  menu on a second click. Kept documented until that boundary can be verified with assistive tech.
- **Tooltip's timer and `aria-describedby` wiring stay fully active on touch devices**, even
  though the visual bubble is CSS-hidden there (`@media (hover: none)`, since a tap has no
  `mouseleave` to dismiss an open tooltip with). This looks like wasted work worth suppressing
  via a `matchMedia('(hover: none)')` gate, but doing that would also suppress the
  `aria-describedby` association for a touch/AT user navigating by focus (e.g. VoiceOver swipe
  navigation on a touchscreen) — who would genuinely benefit from the description being
  announced even though they'll never see the visual bubble. Suppressing the "dead" wiring and
  removing a real accessibility benefit for exactly the users who might need it most is a worse
  trade than leaving admittedly-redundant code running. A narrower alternative was considered —
  gate only the mouse path (`onMouseEnter`/`onMouseLeave`, which never fires on a real touch
  device anyway) behind `matchMedia('(hover: none)')` while leaving `onFocus`/`onBlur` fully
  ungated, since Tooltip already wires all four as independent handlers — but it's flagged for
  the same follow-up pass rather than made now, without real-device AT verification that it
  doesn't change touch+AT behavior in some non-obvious way. Left as-is, flagged for a more
  careful pass that can validate actual AT behavior on a real touch+screen-reader device, not
  reasoned about in the abstract.

---

## 9. Command surfaces: palette vs. composer

The [registry](../../cmd/evener-hub/frontend/src/shell/palette/commands.ts)
assigns each built-in a stable ID, title, hint, keywords, scope, and
action. Use `global` for app actions and `session` for actions on the
focused session. A session command can still work after a session ends.
Check its capabilities, current state, and recovery restrictions. Keep
menu actions and keyboard commands on the same stores and AppWire methods.

### Global commands

The [palette](../../cmd/evener-hub/frontend/src/shell/palette/CommandPalette.tsx)
opens with `Mod+K` by default. Search, command filtering, and argument
entry share one dialog. A leading slash selects command filtering in
the keyboard palette. See the touch exception below.

| ID | Result |
| --- | --- |
| `new`, `settings`, `schedules`, `dashboard` | Open the new-session form, settings, schedules, or the root route |
| `spawn` | Collect a prompt and open `/new?prompt=…` with a draft |
| `theme` | Choose Dark or Light and update preferences |
| `help`, `search` | Show shortcuts or return to search without closing |
| `next-needs-you` | Defer the hop until the dialog releases the shared controller |
| `upgrade` | Request an Evener upgrade |

Plain search matches global IDs and titles by prefix. Slash filtering
[ranks](../../cmd/evener-hub/frontend/src/shell/palette/commandScore.ts)
substrings and subsequences across IDs, titles, and keywords. Registry
order breaks ties. With an empty filter, list recent commands once.
[Recents](../../cmd/evener-hub/frontend/src/shell/palette/recentCommands.ts)
keep up to five unique successful command IDs in local storage. Only
commands without arguments that close the dialog qualify.

Selecting `spawn` or `theme` enters argument mode with an empty field.
Collect free text for `spawn`. Filter theme choices by ID or label.
Escape or the back control restores the slash filter (or `/` after a
plain search). Elsewhere Escape closes the dialog. A bare `?` shows
help in the keyboard palette. Typing again restores results. Help has
no active result. Keep `aria-activedescendant` and `aria-selected` in
sync with arrow navigation. Test click and Enter, refusal, focus
restoration on dismissal, and dispatch from the focused pane.

**Prompt and task.** Call the initial message a prompt. The CLI
takes `<prompt>`. The [form](../../cmd/evener-hub/frontend/src/panes/spawn/urlPrefill.ts)
reads `prompt`, `dir`, and `host` from the URL. A nonempty prompt
survives URL decoding with whitespace intact. It can appear in browser
history. [Draft selection](../../cmd/evener-hub/frontend/src/panes/spawn/spawnDrafts.ts)
applies the prompt to the directory's draft. It detaches pending shares
and clears selections, but unrelated attachments survive. Verify both
the editor and the input items sent to `thread/start`.
[Session metadata](../../agent/schema/snapshot.go) uses `original_prompt`.
Keep tasks distinct. They are work items in the session's task list.
Avoid the former `?task=`, `original_task`, and HTTP spawn examples.

### Session commands

A slash typed in the web composer stays in the draft. Its inline menu
combines available built-ins, commands, and user-invocable skills.
Selecting a built-in inserts text. Selecting a skill or command from
the inventory inserts a chip. See [command discovery](../internals/skills.md).

| Built-in | Effect |
| --- | --- |
| `/status`, `/tasks`, `/notes` | Open About, toggle the tasks pane, or toggle shared notes |
| `/copy-id`, `/project`, `/find` | Copy the session ref, reveal the session in the sidebar, or open Find |
| `/goal objective` | Set the goal. An empty argument clears it |
| `/model provider/model`, `/reasoning-effort high` | Request a model or effort change |
| `/steer text`, `/queue text` | Steer a running turn or queue input for a later turn |
| `/drain-as-steer` | Deliver the queued messages as steering |
| `/interrupt`, `/shutdown` | Interrupt the turn or shut down the session |
| `/compact`, `/clear` | Compact the transcript or clear context under the same session ref |
| `/aside` | Fork a side thread. Use the message action to fork at a particular turn |

[Submission](../../cmd/evener-hub/frontend/src/panes/session/composer/useBuiltinSubmission.ts)
checks built-ins on native session drafts without attachments, command
chips, or skill chips. [Matching](../../appwire-client/typescript/builtinInvocation.ts)
requires a leading slash and the exact case-sensitive ID. Separate
arguments with spaces or tabs. Extra nonblank text makes an argumentless
command miss. A missed command can reach the worker as input. Use
introductory prose to quote slash commands.

Check against the full list so an unavailable built-in can explain a
refusal. For choices, match an ID or label ignoring case. The model list
comes from the session's host. An empty effort argument can match the
default option. Check [the runner](../../cmd/evener-hub/frontend/src/panes/session/composer/builtinCommand.ts)
for errors and toasts. Clear only an unchanged draft on success. Nonempty
`/steer` and `/queue` use the composer's submission path.

### From the palette to the composer

A first token that prefixes a session built-in or visible catalog command
offers one **Continue in the composer** row. Match names ignoring case.
A qualified prefix can include the plugin. The palette's catalog differs
from the live inventory. A match does not prove availability. Require a
focused session with a composer for the handoff. Prefix the draft with
the raw query, add a space when needed, and focus the editor. Leave
completion and submission to the user.

In command-filter mode, check the selected row first. Without an activated row,
`enterPressed` can still recognize an exact global ID or a session
prefix. In the ordinary keyboard palette, a nonempty unrecognized
slash token with a focused session can send the entire query as input.
A refused send keeps the palette open. Test this path with a disposable
session. Search-first mode suppresses this send.

**Body, listing and selection.** The palette body is 520px wide
(`commandpalette.module.css` `.palette`, shrinking to the viewport below it). An empty query
is a showcase, not a blank card: needs-you sessions lead (Mod+J's own tree-order list),
then the app-global Commands list. A plain query puts matching commands ahead of
Live, Past, Found in messages, and In session, so typing "settings" finds "Open settings" without the `/` prefix.
The side-effecting `upgrade` and `search` commands stay out of plain search:
`pushCommandMatches` filters them from every plain listing, while a `/`-prefixed
command-filter listing (`filterCommands` direct) still shows them for explicit invocation.
Enter acts on the highlighted row only after the
reader has picked one — arrowed, clicked, or typed a name — and only in the
`/`-prefixed command-filter mode; a bare `/` with the highlight untouched falls
through rather than firing row 0 (`enterPressed`'s `picked` gate). In plain
search mode Enter activates the highlighted row: for a non-empty ordinary search,
`pickDefaultActiveIndex` prefers an exact command match (`id` or `title`), then
the first Live, Past, or In session result, then the first message-only row,
then **Search older messages in this session**. A partial command match
alone leaves selection empty.

Show the newest matching snippet under the title. Highlight the marked
parts. On narrow screens the snippet can hide its opening context to
keep the match in view. Merge message matches into existing session rows
by ref. See [browser search](../product/browser-data-flows.md#finding-a-session)
for grouping and the focused session exception.

**Touch search triggers, inline older-history paging, and Find handoff.** Ordinary touch
layouts (mobile session headers, Welcome/workspace top bars, Duo edge gutters, and native
iPhone `SessionHeader`/`EdgeSessionToolbar`) route their magnifying-glass `Search` trigger
to the command palette in `searchFirst` mode via `openSearchPaletteFromTrigger` /
`openSearchPalette`, preserving trigger focus restoration on WebKit/Safari where button taps
do not move `document.activeElement`. In `searchFirst` mode, unmatched slash paths (such as
`/home/jesse/file`) and bare `?` stay literal search text instead of falling through to
command or help modes. In this mode `pickDefaultActiveIndex` prefers
an In session match, then a direct Live, Past, or message result. It
skips indirect grouping rows in that pass. While hub results are pending,
it waits before falling back to an exact command or older history.
Desktop session headers and single-pane `/thread/{ref}` share links keep direct `Find in
session`.

Inside a focused session, the palette's `In session` section mounts its own standalone
`useTranscriptReader` while `FindBar` uses the conversation pane's existing transcript
reader; both share the `useOlderSearchDemand` loop against the focused session's
`HistoryPaging` owner. The palette offers an inline `Search older messages in this session`
action that pages unloaded older history on demand (across server cursors and bounded local
cache), stopping on recorded-item position/order boundaries (split turns and clipped
job-notification raw disclosures while ignoring live overlay streams). Selecting any
displayed hit Find can land on, or activating the section's `Find in session` header link
(`palette-open-find`), closes the palette and opens `FindBar` on the typed words for
in-transcript stepping. Keyboard-aware `Dialog` and `CommandPalette` CSS keep the search
field and results list inside the visual viewport above `--keyboard-inset`, switching to a
unified `.dialogBody` scroller on short landscape-phone keyboard viewports (`@media
(max-height: 420px)`).

## 10. Collection pages: segmented workspaces and detail sheets

Use a page-level `SegmentedControl` for peer collections. Show one
list at a time and put counts in its segment label where useful.
Opening a row should leave the list in place. Keep the editor in a
`Sheet` on the right on desktop or at the bottom on mobile. Use
`useIsMobile` for that choice and `size="wide"` for a form.

### Choose the target

Use one full-width button per item. Put the name, status, and a short
line of metadata on the row. Keep the actions in its sheet. Use
`aria-current` on the selected opener. Reserve `aria-expanded` and
`aria-controls` for a disclosure that actually expands in the list.
In [Plugins](../internals/plugins.md), for example, **Manage** opens
the marketplace editor, the catalog disclosure expands the list, and
a plugin row opens its own sheet. This keeps browsing and editing at
the same depth even on a narrow screen.

### Edit in the sheet

Prefill editable values in one column. Renaming means editing the name.
Enable **Save** in the footer once the draft has a valid change.
Use a separate dialog for a secret the user can only replace or a flow
with several steps, such as OAuth. A binary setting can use a `Switch`
that writes immediately. Disable competing writes until it settles.
Confirm destructive actions with `ConfirmDialog`.

Use `PropertyList` for read-only facts. The standard layout pairs a
96px label column with a value that truncates with an ellipsis. Use
`mono` for paths, source addresses, and versions. Use `tabular` for
aligned figures such as the marketplace timestamp. Wrap values the
user needs to check in full. The stacked layout puts each value below
its label.

### Keep focus and drafts with their owners

- Stack `OverlayPanel` instances in DOM order. Trap focus in the
  top overlay. Escape should dismiss one layer, consume the event,
  and return focus to the opener if it still exists. Use the portal's
  own document and window. Test the case where a write disables or
  removes the focused control.
- Read the selected item from the store. Preserve unsaved edits on
  a background refresh and surface conflicts before saving. Closing
  the marketplace editor discards its draft. A change of segment
  closes that segment's sheets.
- Close a sheet when an authoritative list drops its item. During
  its own rename, let the editor follow the new name. A failed read
  proves nothing about removal. Distinguish a refused write from a
  successful removal followed by failed cleanup before offering a retry.

## 11. Mobile forms and honest cold starts

Mobile forms use settings-style rows when several related choices must remain
scannable on a narrow screen. A row fills the available width, is at least
48px tall, uses sentence-case sans labels, and truncates its value without
shrinking the label or the hit target. Interactive rows expose the whole row
as one control; read-only facts do not show a misleading caret. A set of rows
is one grouped list: a `--radius-pane` `--surface-1` surface with a 1px
`--edge` border and `--shadow-card`, a hairline between rows and none under
the last, and end rows that follow the group's corners so an inset focus ring
or pressed wash curves with the surface. The surface and its rows rule are
the shared `grouped` and `groupedRows` classes in `styles/surface.module.css`;
the New session settings rows and the phone's settings navigation clusters
both compose them. Use existing surface, edge,
ink, spacing, and tap-size tokens. Do not introduce mobile-only
colors, type tokens, chip backgrounds, or monospace labels.

Editable text is 16px on phones and on any coarse pointer, and it gets there
through the ramp rather than per-field: `tokens.css`'s below-900px block sets
`--font-size-body` to 16px, and the touch block beside `--tap-min` floors
`--font-size-control` at 16px, so iOS Safari has nothing to auto-zoom into on
any touch device — the iPhone Duo's 951pt inner display in landscape crosses
the 899px boundary and still runs iOS Safari. Double-tap and pinch zoom are
gone the same way (Jesse 2026-11-15): `global.css` spends
`touch-action: pan-x pan-y` under `(any-pointer: coarse)`, which blocks both
where touch-action carries the viewport (Chromium, Android). iOS Safari does
not honor touch-action for the viewport pinch — the same accessibility stance
that makes it ignore `maximum-scale` (Jesse's Duo test after the rule first
shipped) — so the app entry point (`main.tsx`) installs the
`shell/pinchVeto.ts` veto, which prevents Safari's non-standard
`gesturestart`/`gesturechange` events. Safari has also been reported to
fire those for desktop trackpad pinches, so the veto installs only where
the coarse query says a touch screen exists, and desktop zoom keeps every
path. The enlargement paths that remain on touch screens are the in-app
font-size preference (S/M/L/XL) and the OS Magnifier; a reader who arrives
already zoomed keeps that zoom and recovers through Safari's Page Zoom
setting, since the veto removes the pinch way back. The viewport meta
itself still never locks zoom: modern iOS ignores `maximum-scale` for
pinch anyway, so a meta lock would add nothing the veto and the coarse
query do not already own, and `src/styles/viewport-pin.test.ts` fails if
it comes back. An auto-growing textarea has a real content-driven
minimum and maximum, keeps the resize behavior accessible, and reserves space
for any pinned actions below it. The field remains the same semantic textarea
and preserves keyboard submission, attachment, paste, and screen-reader
behavior across breakpoints.

Safari's text autosizing is also off: `global.css`'s `body` rule pins
`text-size-adjust: 100%`. While autosizing is active, the engine grows text in
a block whose measured width it judges too narrow, and its choice can outgrow a
title in the same row; the pin stops it app-wide, so a size the ramp authored is
the size that renders. The reader's own scale reaches text through
`var(--font-scale)`, never through the engine's guess, and since the engine
decides per block at layout time the pin is document-wide rather than gated on
the coarse query like the touch rules below. `src/styles/text-autosize.test.ts`
fails if it goes away.

The touch floor query is `@media (max-width: 899px), (any-pointer: coarse)`.
`--tap-min`, 44px (decision 4 of 2026-07-30-mobile-session-layout-design.md),
and the 16px `--font-size-control` floor are declared under it, so both hold
on phones and on any coarse pointer at any width, such as touch laptops and
iPad landscape (Jesse 2026-10-11). Only the floors widen: the 16px body and
phone density stay phone-only. Widgets apply `--tap-min` as
`min-width`/`min-height` under that same query, so desktop sizing never
changes; `src/styles/display-gates.test.ts` fails if a widget's
`var(--tap-min)` — or a `--font-size-control` override — sits under any other
gate.

When a form has one primary completion action, the mobile action band may be
fixed above `var(--dock-clearance)`. It is a raised surface with a top
edge and no shadow; the primary control is at least 52px tall and adjacent
secondary controls are at least 44px. The form body reserves the band's space
so content is never covered, and the desktop action layout remains unchanged.

Mobile choice controls use the existing bottom `Sheet` pattern. Sheet options
are at least 48px tall, expose selected state semantically, restore focus to
the invoking row after Escape or selection, and retain the shared focus trap
and scrim behavior. A feature should reuse its existing catalog/path panel
inside the sheet rather than create a second picker implementation.

New session leads with the task. In order: the question as the page's
display heading, the provider notice when no provider is ready, the task card
(the shared `PromptCard`, raised), then working directory and effective access
as direct rows (quiet rows on the desktop form, grouped settings rows on the
phone), and last the secondary settings as quiet disclosure rows. The directory
row is itself the button that opens the shared directory picker. On the desktop
form the effective-access row is a disclosure whose live region re-announces a
changed access mode; on the phone the grouped Access mode row opens a bottom
`Sheet` for choosing the requested mode.
Advanced options is a `Disclosure`. Three keycap hints sit under the form as a
centred row (`ShortcutList layout="inline"`).

Loading treatment follows the honest-liveness rule. A first-turn skeleton may
reserve the shape of the response only after a send or active first turn and
only until the first authoritative transcript item. It must disappear on an
authoritative frame, terminal/error/cancel state, session change, or pending
failure; it must never appear for an untouched empty session. Reuse the static
`Skeleton` widget, keep its accessible loading status and decorative bars, and
do not add shimmer, pulse, or other motion that implies live data (the one
motion exception, the Reasoning placeholder's `Loader` grid, is recorded in
§5).

### Tablet session board

When `StackHost`'s Board fit criteria hold (see §13 for both the `768×600`
tablet threshold and the installed-workspace native/Home Screen fit rule), the
Sessions rail replaces the drawer with a full-height board beside the
conversation. The list scrolls below the header so focused rows stay visible.
The board shares the desktop sidebar's saved width, 280px by default, and its
drag, keyboard and double-click reset controls. The displayed board width is
at least 256px to fit the header. It leaves at least 392px for the reader, or
408px at large text and 432px at extra-large, so Find has room for the query
and its clear button. The desktop maximum still applies.
Crossing a viewport boundary does not rewrite the saved width.
The Board toggle moves from the board header to the conversation header when
collapsed and keeps keyboard focus. The active conversation stays mounted
when crossing the tablet floor.

Below 700px both speaker rows become a grid rather than a flex row: the avatar
and the speaker header share the first row and the prose spans the full pane
underneath them, instead of being indented into the avatar's column for its
whole height. Measured before this, agent prose got 260px of a 375px screen,
28 characters a line.

**The phone drawer has one heading.** On non-gutter phones, the Sheet's `Sessions` heading
labels the dialog and leads with `EvenerMark` (`headerLeading`), pairing `Hide Sessions`
(`SidebarIcon`, `dismissControl`) with its active top-bar opener (`placement: "leading"` on
Welcome and ordinary session panes, `placement: "trailing"` on non-session panes such as
Settings and New session that own leading `Back`; see §3 and §13) alongside trailing
`Settings` (plus native `Hubs`), with no trailing `Close`; on Duo edge-gutter drawers
(`hideHeader`), the visible header is omitted while keeping the visually-hidden `<h2>` heading
wired to `aria-labelledby`, and `Hide Sessions`, `Settings`, and `New session` sit in the edge
gutter. The drawer omits the rail's brand row. A nonzero needs-you count remains in the body,
and on non-gutter phones `New session` floats as a sticky action button over the bottom-right of
the scrollable list (with no external `Sheet` footer bar).
The Rail fills the Sheet body without a second surface or frame
(`bodyClassName`, §3). Selecting any session closes the drawer, including the
session already being read.

**The tablet board and phone drawer keep the same groups.** Live folds Needs you,
Working and Idle, in that order. Each user-named pin category has its own disclosure
and Rename and Delete actions. There is no umbrella Pinned section. Projects
(or Hosts) and Archived sessions follow.

## 12. Phone session controls

On session-family panes (`session`, `sessionZoom`, `transcript`), scrolling down
past the fold (height of the visible bar and collapsed notes summary, plus
the 12px at-top reveal band, floored at 48px)
trades the solid `StackHost` top bar for floating `--radius-pill` blur capsules
over the transcript while fading the title. Scrolling up 8px, reaching the top,
or changing panes restores the solid bar, with pre-paint scroll compensation so
content stays put and height changes and elastic overscroll rebounds remain
position-neutral. Non-session panes
and the tablet Sessions board always keep a solid header.

Below 900px, ordinary touch session headers carry Search (opening the command
palette in search-first mode, §9) beside Overview as 44px icon buttons, while
desktop headers and single-pane `/thread/{ref}` share links keep direct Find in
session. Overview opens the shared full-screen activity overlay
directly for that session, sharing the same horizontally scrolling underline
tablist (About, Links, Agents, Jobs, Watches, Tasks; never pills) used on
desktop and meeting the 44px tap floor on touch devices. A newly inspected
session opens on About; a revisited session keeps its last tab; drilling while
open keeps the active tab. About renders shared session facts in five calm,
pill-free groups (inline-editable Goal with zero text shift, Usage with the
circular `Meter` ring, Workspace with click-to-copy Directory, Session with one
`StatusDot` and click-to-copy Session ID, and collapsed Launch settings); saved
session links live in the dedicated Links tab (Recent or Grouped, filterable,
hover-underlined labels with hover/focus destination bar and Open beside for
local files) on both desktop and mobile. The overlay's header carries the
trailing-panel Hide Overview control (while the desktop sidebar places Hide
Overview on its inner-left seam beside the workspace); on Duo edge-gutter
layouts (Home Screen PWA and native edge toolbar), the overlay omits its
in-header Hide Overview control and uses the side-edge Overview and reveal
controls defined in §13. Dismissing
Overview returns focus to its opener when it still belongs to that session.

On narrow phones (< 600px wide or < 600px tall, including native iPhone and
the 466×678 Duo exterior cover), the resting composer stays a compact one-line
pill with Attach, Session actions, and Send or Stop; tapping or focusing the
editor or entering content expands the card to reveal the Model and reasoning
effort controls in the status row below the field. Duo inner views (669×951
portrait and 951×669 landscape) and tablets keep the inline status row mounted
at rest on the same one-line folded ladder as desktop (Model visible at rest,
reasoning effort visible at >= 620px card width or on editor focus). The phone
and Duo shell still announces current work to assistive technology without
adding a visible row, and keeps Overview and Settings as the session-facts and
defaults surfaces. The desktop header and pane footer keep their independent
behavior.

The phone composer floats as one card over the transcript with no outer
rectangle or border-top. The card uses `--field` and the desktop card's `--radius-panel` corners
with a 16px backdrop blur and a soft shadow over a transparent gradient scrim.
Content scrolls behind the floating card. At the end, the last turn clears the
card and any floating reading controls. Those controls sit one gutter above the
card, whether a draft grows or the keyboard closes and exposes the home
indicator.

**One search field per Sessions surface.** On mobile and tablet surfaces, the
Sessions drawer and persistent tablet Sessions board render an inline filter
field (`Input type="text" role="searchbox"` with a quiet clear control when
non-empty, avoiding a duplicate browser-native search cancel glyph) directly
below the header; see §13's control placement matrix for when the header
`Search` (`rail-search`) palette trigger also appears on fine-hover pointers
(narrowed fine-pointer windows below 900px also keep compact session rows by
default).
Typing filters sessions in place (case-insensitive substring
match across titles, status/subtitle text, project names, and remote host names),
hides empty sections and groups, auto-expands matching ancestor groups (keeping
matched unloaded projects collapsed and loadable on expand) without mutating
saved disclosure state, and restores prior expansion when cleared.
Pressing `Escape` clears a non-empty query before dismissing the drawer, and
`ArrowDown` moves focus into the filtered tree. Desktop (`>= 900px`) keeps the
header Search palette trigger (`rail-search`) and global `⌘K` shortcut unchanged.

In the mobile workspace, the collapsed whiteboard (session notes) rests as one quiet
centered line above the transcript — an em-dash-framed count in caption ink
with no card chrome, keeping the body's own top spacing and growing to the
44px tap floor on touch. The mobile reader tucks the summary away while
scrolling in the initial reading direction. A deliberate reversal of 8px
returns the summary over the current reading position. While reading, the title
and summary overlay the transcript so its viewport stays fixed as either returns.
When there is room to fold only the summary before reaching the start, the title
stays docked for that reading pass. The summary returns over the transcript.
Continuing in that
direction keeps it in reach. Resuming the initial direction tucks it again.
An upward gesture restores navigation. Reaching the top or explicitly
opening Notes restores both the summary and the solid header. When Find is open
or a sandbox approval awaits a decision, the header stays in flow so the query,
request and controls remain reachable.
Its first-priority content rides the trigger's
accessible name, and expanding opens the header-attached notes card with full
read and edit controls; desktop keeps its collapsed preview card.

## 13. Cross-platform shell navigation and chrome

Every navigation panel across desktop, tablet, phone, and iPhone Duo follows one
toggle contract: one panel-specific icon (`SidebarIcon` for Sessions/Board,
`OverviewIcon` for Overview) both opens and closes its panel without flipping
into an `X` close glyph or jumping to the opposite side of the screen.

### Layout routing, Board fit, and edge-control placement

The routing rules and placement matrix below describe the ordinary workspace.
Single-pane `/thread/{ref}` share links use the same responsive host selection
(`AppShell` desktop vs. `StackHost`), omit `RailHost`, the docked Board, and
the `Sessions` drawer (along with their Search, New session, and Settings
chrome), and retain direct `Find in session`.

Three separate decisions determine the active shell layout and where navigation
chrome sits:

1. **Host routing (`src/shell/useIsMobile.ts`).** `AppShell` mounts **Desktop
   3-Column** (`RailHost`, `DockHost`, and right `ActivitySidebar` in the
   ordinary workspace) at `>= 900px`, except for keyboard-independent
   primary-touch landscape phones matching `LANDSCAPE_PHONE_QUERY` (up to
   `1000x700` with short screen side `<= 700px`) and Home Screen windows whose
   usable width after horizontal safe areas is `< 900px`. Every other viewport
   mounts **`StackHost`**.
2. **Board fit inside `StackHost` (`src/shell/mobile/StackHost.tsx`).** In the
   ordinary workspace inside `StackHost`, the shell renders a **Docked Board
   (Tablet Split)** (`tabletSplit`) when either:
   - `useIsTabletViewport()` holds (`TABLET_QUERY` `>= 768px` wide paired with
     keyboard-independent `useHasTabletHeight()` `>= 600px`, which covers iPads
     and Duo inner landscape `951x669` in Safari and preserves tablets when the
     soft keyboard shrinks viewport height, while keeping short landscape phones
     such as `844x390` single-pane), or
   - an installed workspace (native iPhone host or Home Screen PWA) meets
     `useHasTabletHeight()` and its usable viewport width fits
     `BOARD_MIN_WIDTH` (`SIDEBAR_WIDTH_MIN_TOUCH`, `256px`) plus
     `READER_MIN_WIDTH[fontSize]` (`392px` at `s`/`m` for `648px` total, `408px`
     at `l` for `664px`, `432px` at `xl` for `688px`). This admits the `669x951`
     Duo inner portrait display with a docked Board at `s`/`m`/`l` text sizes
     and falls back to the overlay `Sessions` drawer at `xl`.
   When neither condition holds, `StackHost` runs in **Single-Pane** mode with
   an overlay `Sessions` drawer and full-screen Overview.
3. **Edge-control placement inside `StackHost`.** Independently of whether the
   Board is docked or overlaid, workspace chrome moves into the bottom-anchored
   side gutter (`EdgeGutterRail` or native `EdgeSessionToolbar`) under either of
   two separate conditions: a Home Screen window has a `>= 44px` horizontal safe
   area on one side and `0px` on the opposite side (`useHomeScreenEdge()` in
   `useIsMobile.ts`), or the native iOS host advertises `evenerEdgeToolbar`.
   Edge-gutter chrome pairs with Single-Pane on the Duo cover (`466x678`) and
   with a Docked Board on Duo inner landscape (`951x669`).

### Control placement matrix

| Control | Desktop 3-Column | StackHost: Docked Board (non-gutter) | StackHost: Single-Pane (non-gutter) | StackHost: Edge-Gutter (Duo PWA & Native) |
| --- | --- | --- | --- | --- |
| **Sessions / Board toggle** | Open: Rail header inner-right (`Hide sidebar`). Closed: top-left chip bar (`Show sidebar`) inside top chrome. | Open: Board header inner-right (`Hide Board`). Closed: top-left bar (`Board`, leading beside `Back` when a return destination exists). | Welcome and ordinary sessions: top-left opener (`Sessions`) paired with leading drawer `Hide Sessions` (`SidebarIcon`, `dismissControl` `placement: "leading"`). Non-session panes showing `Back` (Settings, New session): trailing top-bar opener paired with trailing drawer `Hide Sessions` (`placement: "trailing"`). Session panes showing `Back` omit `Sessions`. | Fixed bottom-most slot (`SidebarIcon`). In reader, navigation, and drawer states it toggles `Sessions` (single-pane) or `Board` (split). While Overview is open, activating this slot closes Overview and reveals the Board in split mode (labeled `Board` on Home Screen `EdgeGutterRail`, `Sessions` on native `EdgeSessionToolbar`) or opens the `Sessions` drawer in single-pane mode. |
| **Overview toggle** | Closed: top-right workspace chrome (`Show Overview`). Open: Overview header inner-left seam (`Hide Overview`). | Session top-bar trailing cluster (`Overview`); full-screen Overview header trailing (`Hide Overview`). | Session top-bar trailing cluster (`Overview`); full-screen Overview header trailing (`Hide Overview`). | Stacked directly above the bottom-most `SidebarIcon` slot in conversation and Overview modes; mobile Overview omits its in-header close button. |
| **Settings** | Rail header cluster. | Board header cluster. | Sessions drawer header trailing (`headerActions`). | Single-pane Sessions drawer: edge gutter above `Hide Sessions` (native adds `Hubs` between `New session` and `Settings`). Split landscape: docked Board header. |
| **New session (`+`)** | Sticky floating `.newSessionRow` FAB at bottom-right of Rail scroll body (aligns with docked composer Send on wide iPad). | Sticky floating `.newSessionRow` FAB at bottom-right of Board scroll body, aligned with adjacent composer Send. | Sticky floating `.newSessionRow` FAB at bottom-right of drawer scroll body; rows scroll underneath and clear it at maximum scroll. | Single-pane Sessions drawer: quiet `+` action in the edge gutter above `Settings`/`Hubs` (`hideCreateAction`). Split landscape: floating FAB in docked Board. |
| **Search / Find** | Rail header `Search` (`Mod+K`); session header direct `Find in session` (`Mod+F`). | Inline filter box in Board (plus Board header `Search` `rail-search` on `FINE_HOVER_POINTER_QUERY`); session/workspace top-bar `Search` opens Command Palette (`searchFirst`, §9). | Inline filter box in drawer (plus drawer header `Search` `rail-search` on `FINE_HOVER_POINTER_QUERY`); session/workspace top-bar `Search` opens Command Palette (`searchFirst`, §9). Single-pane `/thread/{ref}` keeps direct `Find in session`. | Edge gutter above `Overview` on conversations (or above `Sessions`/`Board` on Welcome and workspace pages), appearing below `Back` when `Back` is available and opening Command Palette (`searchFirst`, §9). |
| **Back** | Browser history / cascade return. | Pane top-bar leading when a real destination exists (beside `Board` when collapsed). | Pane top-bar leading when a real destination exists: replaces `Sessions` on session panes; coexists with trailing `Sessions` on non-session panes such as Settings and New session. | Edge gutter top slot above `Search` whenever the active pane has a return destination. |
| **Evener mark** | Docked Rail header top-left (`x = 16px`, row 1). Collapsed: leads `Show sidebar` chip at `x = 16px`. | Docked Board header top-left (`x = 16px`, row 1). Collapsed: leads `StackHost` top bar at `x = 16px`. | Leads `StackHost` top bar and native `SessionHeader` at `x = 16px` ahead of controls, and leads the non-gutter `Sessions` drawer via `Sheet` `headerLeading`. | Pinned `.compactBrandBar` above the inline filter inside the headerless edge-gutter drawer; leads `StackHost` top bar whenever the docked Board is hidden. |

### Desktop mirror symmetry and compact-desktop protection

Left and right desktop sidebars mirror one another around the center reading
column: the left Rail places `Hide sidebar` on its inner-right edge beside the
workspace, and the right `ActivitySidebar` places `Hide Overview` on its
inner-left seam beside the workspace. On coarse pointers (`@media (any-pointer:
coarse)`), desktop Overview enforces a 340px width floor
(`OVERVIEW_WIDTH_MIN_TOUCH` vs. 280px fine-pointer `OVERVIEW_WIDTH_MIN`) so its
six underline tabs stay legible without clipping.

When either desktop sidebar collapses, its reopen button (`Show sidebar` with
leading `EvenerMark`, or `Show Overview`) anchors inside the top chrome strip
(`--collapsed-rail-inset`, `--collapsed-overview-inset`,
`--collapsed-chip-inset`) instead of pushing `DockHost` inward. A visible tab
strip reserves that space and clears the insets for the content below it.
`PaneScaffold` marks whether it renders a header. Without tabs, headerless
panes such as Spawn reserve the same space via `.pane:not([data-has-header])::before`
so no content renders beneath the floating chips.

At compact desktop widths (such as `900px` to `1120px`), opening Overview checks
`overviewYieldsRail` using the current Rail width and Overview's pointer-specific
minimum (`280px` fine, `340px` coarse) against the 460px center-column floor
(`DESKTOP_DUAL_SIDEBAR_CENTER_MIN`). When both sidebars fit at Overview's
minimum, both stay open and `overviewWidthMax` caps Overview's displayed width
to preserve the 460px center without modifying its saved width. Only when the
current Rail width plus Overview's pointer-specific minimum leaves less than
460px for the center does `chromeStore.railYieldedForOverview` transiently
collapse the Rail without modifying persisted `prefs.sidebarHidden`; closing
Overview or widening the window restores the Rail in place, and explicitly
reopening the Rail closes Overview so the center column stays readable.

### Duo edge-gutter symmetry

Both the Home Screen PWA (`src/shell/mobile/EdgeGutterRail.tsx`) and the native
iOS host (`EdgeSessionToolbar`, in earlier WebKit iPhone builds)
anchor actions at the bottom of the reserved free side edge with identical slot
order. The `SidebarIcon` control stays stationary in the bottom-most slot across
closed, open drawer, and Overview states: in reader, navigation, and drawer
modes it toggles `Sessions` or `Board`, while in Overview mode it closes
Overview and reveals the Board (labeled `Board` on Home Screen web, `Sessions`
on native) or opens the `Sessions` drawer in single-pane mode. `Overview` stacks
directly above it in conversation and Overview modes, `Search` stacks above
that, and `Back` stacks above `Search` whenever the pane has a return
destination so `Back` and `Search` appear together in the gutter. See
[iPhone Duo support](../design/mobile/iphone-duo.md) for Duo pose coverage,
Home Screen standalone viewport behavior, and native saved-hub integration.

### Overlays, stacking order, touch chrome, and standalone viewport

- **Horizontal safe-gutter clamping.** Floating `Menu`, `Popover`, and
  `HoverCard` panels measure against `visibleViewportBounds`
  (`widgets/internal/visibleViewport.ts`), which subtracts `--home-safe-left`
  and `--home-safe-right` horizontally so floating overlays stay clear of a Duo
  side gutter.
- **Stacking hierarchy.** `OverlayPanel` (`Dialog` and `Sheet`) and `ToastRegion`
  stacking follow §3 (`portalDocument.body` at `--z-dialog`, `ToastRegion`
  outside `.shell[data-mobile]` at `--z-toast`). In Home Screen web installs
  with an `EdgeGutterRail`, mobile Overview portals through
  `MobileOverlayPortalProvider` (`[data-mobile-overlay-host]`) outside
  `.content`'s `overflow-x: clip` and before `CommandPalette`, keeping its fixed
  web edge gutter visible without stacking above the command palette. On the
  native iPhone Duo edge-toolbar path, mobile Overview remains inside the
  WebView (omitting its in-header close control) and delegates its `Hide
  Overview` and `Sessions` edge actions to native `EdgeSessionToolbar` through
  the `IPhoneSessionsToolbar` bridge.
- **Touch reading and navigation chrome.** The conversation reader's native
  `EdgeSessionToolbar` remains mounted while non-modal menus open so reader
  edge actions stay visible on menu tap, whereas `IPhoneSessionsToolbar` (the
  Sessions drawer, Overview, launcher, and navigation edge toolbar) yields its
  native actions while a foreground floating layer such as a session row menu
  or confirmation owns focus and restores them when that layer closes. The
  scroll-revealed `Add a note...` pill carries an opaque surface with a border
  and shadow so transcript text stays clear behind it. Touch Welcome panes omit
  desktop keyboard shortcut hints (`FINE_HOVER_POINTER_QUERY`), and
  coarse-pointer `RepoLocation` links enforce the 44px touch target floor.
- **Standalone iOS `black-translucent` and `100dvh` shell.** Home Screen web
  installs opt into `apple-mobile-web-app-status-bar-style="black-translucent"`
  in `index.html` while keeping `manifest.webmanifest` on `display: "standalone"`.
  Under `@media (display-mode: standalone)`, the mobile shell and mobile
  Overview `.mobilePortal` span `100dvh` (`100vh` fallback), while modal
  `.scrim` backdrops, bounded `side="bottom"` `Sheet` panels, `DirectoryPicker`
  panels, and `Banner` follow §3. Duo inner landscape reclaims the full height
  (`safe-area-inset-top: 0px`), inner portrait paints seamlessly from the
  translucent status cluster down to the physical bottom edge,
  `useKeyboardInset` measures against the rendered mobile shell element, and
  mobile Overview `.head` reserves `env(safe-area-inset-top, 0px)`.

## Lucide icon license notice

From `lucide-react` 1.91.0, distributed unmodified. The web UI renders these
icons through that package (see §Action icons).

```text
ISC License

Copyright (c) 2026 Lucide Icons and Contributors

Permission to use, copy, modify, and/or distribute this software for any
purpose with or without fee is hereby granted, provided that the above
copyright notice and this permission notice appear in all copies.

THE SOFTWARE IS PROVIDED "AS IS" AND THE AUTHOR DISCLAIMS ALL WARRANTIES
WITH REGARD TO THIS SOFTWARE INCLUDING ALL IMPLIED WARRANTIES OF
MERCHANTABILITY AND FITNESS. IN NO EVENT SHALL THE AUTHOR BE LIABLE FOR
ANY SPECIAL, DIRECT, INDIRECT, OR CONSEQUENTIAL DAMAGES OR ANY DAMAGES
WHATSOEVER RESULTING FROM LOSS OF USE, DATA OR PROFITS, WHETHER IN AN
ACTION OF CONTRACT, NEGLIGENCE OR OTHER TORTIOUS ACTION, ARISING OUT OF
OR IN CONNECTION WITH THE USE OR PERFORMANCE OF THIS SOFTWARE.

---

The following Lucide icons are derived from the Feather project:

airplay, alert-circle, alert-octagon, alert-triangle, aperture, arrow-down-circle, arrow-down-left, arrow-down-right, arrow-down, arrow-left-circle, arrow-left, arrow-right-circle, arrow-right, arrow-up-circle, arrow-up-left, arrow-up-right, arrow-up, at-sign, calendar, cast, check, chevron-down, chevron-left, chevron-right, chevron-up, chevrons-down, chevrons-left, chevrons-right, chevrons-up, circle, clipboard, clock, code, columns, command, compass, corner-down-left, corner-down-right, corner-left-down, corner-left-up, corner-right-down, corner-right-up, corner-up-left, corner-up-right, crosshair, database, divide-circle, divide-square, dollar-sign, download, external-link, feather, frown, hash, headphones, help-circle, info, italic, key, layout, life-buoy, link-2, link, loader, lock, log-in, log-out, maximize, meh, minimize, minimize-2, minus-circle, minus-square, minus, monitor, moon, more-horizontal, more-vertical, move, music, navigation-2, navigation, octagon, pause-circle, percent, plus-circle, plus-square, plus, power, radio, rss, search, server, share, shopping-bag, sidebar, smartphone, smile, square, table-2, tablet, target, terminal, trash-2, trash, triangle, tv, type, upload, x-circle, x-octagon, x-square, x, zoom-in, zoom-out

The MIT License (MIT) (for the icons listed above)

Copyright (c) 2013-present Cole Bemis

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
```

The same text ships inside the app under Settings → About, and the package's
license file is copied to `cmd/evener-hub/frontend/LICENSES/lucide.txt`.

## Source Serif 4 license notice

From `@fontsource-variable/source-serif-4` 5.3.0, distributed unmodified.

```text
Google Inc.

This Font Software is licensed under the SIL Open Font License, Version 1.1.
This license is copied below, and is also available with a FAQ at:
http://scripts.sil.org/OFL


-----------------------------------------------------------
SIL OPEN FONT LICENSE Version 1.1 - 26 February 2007
-----------------------------------------------------------

PREAMBLE
The goals of the Open Font License (OFL) are to stimulate worldwide
development of collaborative font projects, to support the font creation
efforts of academic and linguistic communities, and to provide a free and
open framework in which fonts may be shared and improved in partnership
with others.

The OFL allows the licensed fonts to be used, studied, modified and
redistributed freely as long as they are not sold by themselves. The
fonts, including any derivative works, can be bundled, embedded,
redistributed and/or sold with any software provided that any reserved
names are not used by derivative works. The fonts and derivatives,
however, cannot be released under any other type of license. The
requirement for fonts to remain under this license does not apply
to any document created using the fonts or their derivatives.

DEFINITIONS
"Font Software" refers to the set of files released by the Copyright
Holder(s) under this license and clearly marked as such. This may
include source files, build scripts and documentation.

"Reserved Font Name" refers to any names specified as such after the
copyright statement(s).

"Original Version" refers to the collection of Font Software components as
distributed by the Copyright Holder(s).

"Modified Version" refers to any derivative made by adding to, deleting,
or substituting -- in part or in whole -- any of the components of the
Original Version, by changing formats or by porting the Font Software to a
new environment.

"Author" refers to any designer, engineer, programmer, technical
writer or other person who contributed to the Font Software.

PERMISSION & CONDITIONS
Permission is hereby granted, free of charge, to any person obtaining
a copy of the Font Software, to use, study, copy, merge, embed, modify,
redistribute, and sell modified and unmodified copies of the Font
Software, subject to the following conditions:

1) Neither the Font Software nor any of its individual components,
in Original or Modified Versions, may be sold by itself.

2) Original or Modified Versions of the Font Software may be bundled,
redistributed and/or sold with any software, provided that each copy
contains the above copyright notice and this license. These can be
included either as stand-alone text files, human-readable headers or
in the appropriate machine-readable metadata fields within text or
binary files as long as those fields can be easily viewed by the user.

3) No Modified Version of the Font Software may use the Reserved Font
Name(s) unless explicit written permission is granted by the corresponding
Copyright Holder. This restriction only applies to the primary font name as
presented to the users.

4) The name(s) of the Copyright Holder(s) or the Author(s) of the Font
Software shall not be used to promote, endorse or advertise any
Modified Version, except to acknowledge the contribution(s) of the
Copyright Holder(s) and the Author(s) or with their explicit written
permission.

5) The Font Software, modified or unmodified, in part or in whole,
must be distributed entirely under this license, and must not be
distributed under any other license. The requirement for fonts to
remain under this license does not apply to any document created
using the Font Software.

TERMINATION
This license becomes null and void if any of the above conditions are
not met.

DISCLAIMER
THE FONT SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND,
EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO ANY WARRANTIES OF
MERCHANTABILITY, FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT
OF COPYRIGHT, PATENT, TRADEMARK, OR OTHER RIGHT. IN NO EVENT SHALL THE
COPYRIGHT HOLDER BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER LIABILITY,
INCLUDING ANY GENERAL, SPECIAL, INDIRECT, INCIDENTAL, OR CONSEQUENTIAL
DAMAGES, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING
FROM, OUT OF THE USE OR INABILITY TO USE THE FONT SOFTWARE OR FROM
OTHER DEALINGS IN THE FONT SOFTWARE.
```

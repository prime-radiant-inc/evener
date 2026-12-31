# Harbor design system

Harbor governs the web hub, the browser on a phone or tablet, the installed
web app, the documentation site and the examples in the development galleries.
Use this guide for visual and interaction decisions. The
[web guide](README.md) describes the workflows. The
[product guides](../product/README.md) define ownership, recovery and data.
The [Swift design guide](../../ios/design/README.md) covers native iPhone views.

| If you are changing… | Start here |
| --- | --- |
| A layout, a theme or a type style | [Depth](#depth-cues), [shape](#shape-by-role), [spacing](#spacing-and-alignment), [type and color](#type-and-color) |
| A shared control | [Widget directory](#widget-directory), [action icons](#action-icons), [state and focus](#interaction-states) |
| Sessions, Overview or an inspector | [Session navigation](#session-navigation), [Overview](#overview-ownership), [agent cascade](#agent-cascade) |
| A message, a decision or a command | [Conversation display](#conversation-display), [steps and evidence](#inline-tools-and-delegates), [composer](#stop-and-send-placement), [commands](#command-surfaces) |
| A preference, form or picker | [Settings](#settings-navigation), [collections](#collection-pages), [directories](#directory-selection), [touch](#mobile-forms) |
| A review | [Visual checks](#review-before-shipping), [examples](README.md#the-examples-are-the-running-app), [contributor procedure](../developing-evener/design-system.md) |

## Start with the work

A person reading a transcript should be able to tell who spoke, what changed, and whether
anything needs an answer. Twenty sessions can change in the background. Keep the current line,
draft, focused control and intended destination stable through updates.

**Use a shared component before styling a screen.** The source of web token values is [tokens.css](../../cmd/evener-hub/frontend/src/styles/tokens.css). Look first in `src/widgets` for the field, button, select, sheet, popover or row. A local geometry exception needs a reason and a narrow-screen example.

## Depth cues

The desktop transcript is the base surface. Sessions and Overview sit one level above it on the
same paper color. Cast a soft shadow inward from each docked edge with `--shadow-rail` and
`--shadow-overview`. Keep the panel and its shadow together as it moves. Closing a panel
removes the shadow. Docked panels leave the transcript interactive and never dim it.

Menus and popovers use `--shadow-overlay` to float over their anchor. Reserve a scrim for a
layer that blocks interaction behind it. Use indentation, disclosure and named breadcrumbs for
hierarchy within a pane. Selection changes the fill, keyboard focus uses an outline, and
neither raises a row.

## Shape by role

| Family | Radius | Use |
|---|---:|---|
| Chip | 6 px | Keycap, small tag |
| Control | 8 px | Field, list selection, settings action, menu row |
| Pane | 12 px | Popover, code surface, dialog |
| Panel | 16 px | Sheet top, standalone prompt panel |
| Toast | 22 px | Transient message, including a wrapped notice |
| Pill | Half height | Composer actions, combined picker |
| Circle | Half width | Square icon actions with a visible circular face |

Use the corresponding `--radius-*` token. A square hit target may surround a circular icon.
Reserve a pill for compact, frequently repeated actions. In a form, keep Cancel and the primary
action at the same height with the same corner shape.

**Nested edges.** When two arcs should share a center, the outer radius equals the inner radius
plus the distance between the edges. Measure the border too. A 34 px Stop button inside a 9 px
inset gives the composer a 26 px radius. A 44 px phone button inside 6 px gives 28 px. Preserve
that radius as the draft grows. Never make a multiline editor into a full-height capsule.

**Shared surfaces.** On a combined picker, the two outside highlights meet the ends of the
track. Put label padding inside the trigger. At equal heights the highlight and track have
equal radii. If the highlight is inset, use the same inset on every exposed edge. Test the
first and last option, including focus and the open state. Keep the focus ring visible.

## Spacing and alignment

Use 2 px within a tightly coupled detail, 4 px between related controls, 8 px at a group
boundary, 12 px for panel padding and 16 px before a new exchange. Use 24 or 32 px between
larger sections. These are gaps between visible edges. Check the total when line height,
padding and margins meet.

- Align user text, agent prose, progress updates and collapsed step counts on one left edge. Show the agent mark once beside the opening byline. Reserve the leading margin for both speaker icons in desktop transcript panes at least 520px wide, in both Reading and Wide. In narrow panes and on mobile, keep the icons beside the speaker names. Indent the actions inside expanded groups. Keep the user tint on both screen sizes. Align the first text line of a tool intent with its glyph. Put the evidence on the next line.
- Give neighboring fields one label column and one content edge. Keep the text inset stable across rest, hover, focus and validation.
- Keep a chevron next to the label it expands and a pop-out beside its file. Right-align only metadata or actions that have a consistent column across the list.
- Chat, Intent and Tools use the same Steps disclosure. Chat starts collapsed. Intent opens the group to show intent labels. Tools opens it to show the calls as well. A manual collapse survives incoming calls. Keep questions and approval controls outside these groups.
- One tool result gets one surface. Separate command and output with a single internal rule. Keep step counts on a transparent background with no underline.

## Type and color

Use the sans stack for interface and transcript prose. Use the mono stack for code, commands,
paths and literal values. A sentence describing a command is interface text. Respect the user’s
text scale.

| Role | Default size | Purpose |
|---|---:|---|
| Caption | 12 px | Time, secondary metadata |
| UI | 13 px | Controls and compact rows |
| Activity | 14 px | Tool intent |
| Body | 15 px desktop, 16 px phone | Fields and settings values |
| Prose | 17 px desktop, 16 px phone | Messages |
| Pane title | 23 px desktop, 19 px phone | Standalone pane headings |
| Page title | 26 px | Section headings |
| Display | 34 px | Welcome and New session headings |

Keep editable phone controls at least 16 px. Resolve colors through semantic tokens in both
themes. Blue identifies selection, actions and focus. Waiting work uses the same blue with an
explicit label. Danger is for destructive actions or genuine failure. A declined request is a
neutral decision. Pair status color with a label or glyph. Check 4.5:1 contrast for ordinary
text and 3:1 for essential control edges and state indicators.

### Reading size and theme

The default preference follows the system. Review explicit light and dark
choices too. Put the page, Sessions and Overview on `--paper`. Use
`--ink-hi` for body text, `--ink-mid` for supporting text and
`--ink-low` sparingly for metadata. Keep code on an inset surface. A
nested theme root must work independently of the theme around it.

Use the bundled Inter stack for prose and interface text, JetBrains Mono for
evidence. Scale S, M, L and XL from the same base by 0.9, 1, 1.1 and 1.25.
Prose leading starts at 1.55. Phone density can increase it. Honor the
16 px floor for editable controls after scaling. Check both Reading and Wide.
Use regular (400) for intent, medium (500) for a session title, semibold
(600) for unread titles and bold (700) for strong emphasis in prose.

## Action color

Use the same role at every viewport width. Choose the role before choosing the shape. On
desktop and mobile, float New session in the lower-right corner of the Sessions list. Keep its
position stable while scrolling. The [installed drawer](#shell-navigation)
uses the free side edge when available.

| Role | Treatment | Examples |
|---|---|---|
| Primary | Solid `--accent` and `--on-accent` | New session, Start, Send now or queue for later, Send answers |
| Alternative | Accent icon on a transparent surface | Steer to the left of Send |
| Selection | Light accent surface or an accent underline | Current session, active tab, selected answer |
| Keyboard focus | 2 px accent outline | Focused button or field |
| Waiting | Accent with a status label or count | Needs you |
| Stop or failure | Danger ink and a recognizable icon or word | Stop, failed tool |

Keep [Send rightmost while drafting](#stop-and-send-placement). Composer actions use icon buttons with
accessible names and tooltips. Send and Start use the paper plane, Steer uses the wheel, and
Stop uses a red octagon without a tinted fill. Keep targets square at 34 px on desktop and 44
px on touch or in narrow panes.

Use `--accent` for the action, `--on-accent` for its foreground and `--accent-ink` for a
link on paper. Never override the accent with foreground ink inside a component. Secondary
actions stay readable without competing with the primary action. A disabled control retains its
role.

For a palette change, compare the [TypeScript web roles](../../appwire-client/typescript/palette.ts)
and [documentation theme](../../docs-site/.vitepress/theme/style.css) with
the resolved tokens. Check status labels on selected and hovered rows, links
on tinted user turns, and disabled controls. Distinguish a contrast check on
a rendered surface from a comparison of token names.

## Motion and easing

Use the [motion recipes](motion.md) and the values in `src/styles/tokens.css` for both CSS and JavaScript. CSS recipes live in `src/styles/motion.module.css`. The JavaScript bridge in `src/motion` accepts both seconds and milliseconds.

| Interaction | Timing | Behavior |
|---|---|---|
| Hover, selection, focus | 120 ms ease-out | Change color, border or shadow without moving the label. Show the keyboard outline immediately. |
| Press and release | 90 ms ease-out | Scale buttons to 98% and rows to 99.5%. Leave the hit area in place. |
| Menu or popover | 120 ms cubic-bezier(0.2, 0, 0, 1) | Fade in from 98.5% size without overshooting. Use a fade when scaling would move a touch target. |
| Floating layer exit | 80 ms ease-in | Reverse the fade and any scale. Ignore clicks on a departing surface. |
| Inline reveal | 120 ms ease-out | Fade content in at full height. Close immediately. |
| Chevron, switch and selected tab marker | 120 ms ease-out | Rotate or translate the indicator only. |
| Sidebars, sheets and phone navigation | 240 ms ease-out in, 180 ms ease-in out | Travel from the originating edge. Fade an overlay scrim in sync. |
| Editor or pane resize | 240 ms ease-out | Use measured geometry for explicit changes. Follow a drag immediately. |
| Attention | 200 ms ease-out | One status-color change on entry into waiting. |
| Working ring | 800 ms, steps(8) | One turn while the session is working. |
| Loading grid | 1400 ms ease-in-out | Stagger diagonals by 90 ms. Stop when data arrives. |
| Streaming cursor | 1000 ms step-end | Blink only while text streams. |

**Reduced motion.** Changes settle immediately. The three continuous indicators stay static. Do
not rely on an animation event to restore focus, unmount a panel or enable a control. Check the
compiled build with the operating system preference enabled before opening the app.

**Keep the reader in charge.** Background output must not animate the reading position. Keep
the current item anchored when opening a tool or receiving more text. Return to latest
instantly. Float the arrow over the transcript above the composer without resizing the
scrollport. Put the new item count on the arrow. Keep running subagent counts in Agents and
omit the redundant waiting line. A one-line draft uses one line until it wraps.

## Interaction states

- Check resting, hovered, pressed, keyboard-focused, selected, disabled and loading versions side by side. Use the 2 px focus token. A hover must never shift text. A selected row remains identifiable while hovered.
- Use a 44 × 44 px touch target for standalone controls. Check the actual hit area, including adjacent buttons and clipped ancestors. The visible icon can be smaller. On narrow screens, remove optional labels before reducing targets.
- Preserve the current session when opening Overview, a file or a child agent. Keep the parent out of the child stack. Name a file once. Keep Copy, Reload and Download together.
- Keep decisions inline. Hide Needs you during a current decision. Use the same name for the visible and accessible action. Group the action and its chevron inside one capsule alongside Task and Goal. Align the floating New session action with Send and match its diameter. A down arrow only scrolls. With one destination, omit the picker. With several, hold the intended target through pointer, touch and keyboard interaction. Move focus to a valid choice if its row expires.
- Respect reduced motion. Use shared motion tokens for hover and panel transitions. Opening a sidebar must preserve the reading position.
- Use the main pane’s `--paper` background for Sessions and Overview, including the areas behind both toggles. Separate the columns with spacing. Omit rules across the filters, transcript header, tab strip and footer. Keep the active tab underline, input boundaries and focus outlines.
- Place Sessions and Overview at opposite outer edges of the desktop workspace with equal insets, independent of reading width. Tint open panel icons blue without filling their backgrounds. Keep the logo immediately after the Sessions toggle in both states. Neither toggle moves during the slide. Keep the waiting count in the accessible name and inside the list.

## Review before shipping

1. Compare the same component in two different screens. Inspect the computed radius, height, text inset, type token and focus outline.
2. Test 1440 px desktop, a narrow split pane, 390 px touch and 320 px touch. Repeat with long names, increased text size, both themes and reduced motion.
3. Check empty, single and overflowing lists. Pair a long path with a timestamp. Expand a tool and an inline decision. Type enough to wrap the composer.
4. Open and close each overlay by pointer and keyboard. Confirm focus returns, no edge clips and no invisible element intercepts taps.
5. Capture the failing state and its repaired counterpart at the same size. Record the shared component owner and any intentional exception.

## Component checks

Size a control at its source. Use the shared touch floor at every coarse pointer width. Keep
editor minimum lines and focus styling with the editor or its seamless frame. Use semantic
classes for layout. Test IDs and accessible names must not determine styling.

Preserve the signs of a diff for screen readers. Copy the full available source even when the
view is folded. Identify an excerpt when only part of the source is available. Use the same
font and ligature treatment for operators in source and patch views.

**Form state.** Keep unfinished settings edits in memory with the owning client and host.
Restore project overrides by directory, including on Back and Forward. Discard and successful
save clear the corresponding draft. Changing a suggested choice preserves custom answer text.
A recommended choice starts selected and counts as ready. Send it only on
submission. Require text for custom answers. **Skip question** skips a single
unanswered question. The phone’s **Skip for now** defers the decision.

**Text size and spacing.** Use the shared type scale for labels, navigation, controls and
reading text. Detached windows inherit resolved theme, type size, phone density and reading
width immediately. Keep Settings in the main window. Use the shared [selection treatment](#settings-navigation) for Appearance.
Omit success notifications for immediately visible changes. Scale line
heights with the text. Preserve the 16px minimum for touch inputs. Check S through XL, both
phone densities and a 320px viewport. Allow controls to wrap as a group before shrinking their
labels.

**Sidebar tabs.** Use the shared `SidebarTab` in `widgets/tabs` for the Sessions status filters
and Overview panels. Use neutral labels, a two-pixel accent underline on the selected cell, an
inset keyboard focus ring and the shared touch target minimum. Keep counts in the label color.
Let counts wrap together on narrow panels. Avoid a second selected fill or a rule across the
strip.

Left and Right select adjacent visible cells and wrap. Home and End select the first and last.
Selecting the active filter again leaves it selected. Use All to clear it. Sessions uses
pressed buttons in a named group because it filters one list. Overview uses tabs linked to a
panel. Down on Agents enters the tree.

**Search and scope.** Filter sessions narrows the selected list. Clearing text leaves the
status intact. Search across sessions and the keyboard palette share the same transcript scope.
Name the current conversation above local matches and put the default destination first.
Preserve an explicit selection as results arrive. A queue action advances through Needs you,
which is separate from the Waiting filter.

## Session navigation

In All, show live sessions, pinned sections, then Projects or Hosts. Keep individual pin
groups, hosts and projects expandable. Status filters show matching live sessions only. Apply
the chosen session list style to live sessions and project rows alike. Compact live rows use two lines.
Three lines puts the project, remote host and age below the activity in that order. Automatic
uses compact rows on desktop or with a fine hover pointer and three lines on touch layouts.

Keep local sessions unlabeled. Carry remote host names through live search results, single-host
project headings and transcript titles. Animate working rings only on selected, hovered or
focused rows. Omit the Needs you dot in Needs you and the spinner in Working. Keep distinct
signals such as failures beside the activity. In compact rows, place the remote host before the
right-aligned age and align the project below it.

Use the activity size for desktop titles and body size for phone titles. Use medium for titles,
semibold for unread titles and the selection surface for the current row. Use UI size for
status text and caption size for metadata. Use the same neutral intent color in Needs you and
Working. Keep host names medium. Render intent lines and questions at regular weight (400)
across sessions, agents, jobs and the transcript, including selected and unread rows. Keep
projects and ages regular. Scale all four sizes with the font preference. Truncate long text
within its line.

Rows may pass behind New session. Keep row menus aligned and provide enough end padding to
scroll the final menu fully above the button. Avoid a separate footer. Restore the filter and
scroll position together after a detail visit. Reveal an offscreen selection after a search or
deep link. Keep Working identifiable below the group header and use the same word in Overview.
Show the same session title, project and last activity across search and the list. Name the
scope of the search. If two time labels mean different things, label them.

### Form controls and menus

**Forms.** Fields and pickers use the reading surface with a quiet outline, shared control
radius and touch minimum. Strengthen the outline on hover and focus. Reserve the quiet combined
model and effort selector for a prompt. Use one heading per page and one editable control per
value. Distinguish an inherited value from an explicit choice. Show the effective value when
known.

**Menus.** Keep the command name readable before spending space on IDs and hints. Use a shared
row inset, 8 px selection radius and UI label style. Allow a second line for explanatory text.
Keep the first and last visible options legible. A single slash occupies one line in the
editor.

**Evidence.** On mobile, say Open file when a file replaces the transcript. In source views,
preserve line breaks, indentation and literal operators. Long lines scroll inside the source
area. Let wrapped plain output use the available line width below Copy. Preserve whitespace and
raw copied data. Keep a denial aligned with the tool intent. Show the filename first and make
the full path available.

## Overview ownership

Keep one Overview toggle at the top right of the workspace. Keep it there while the selected
agent changes. Put the desktop magnifier in Sessions. Global search includes the focused
transcript. Standalone share links keep direct Find. Align the desktop session, agent and
Overview title bars at 57 pixels. The blue selected state means the sidebar is open. Press it
to close the sidebar regardless of which conversation it shows. Each footer counter opens its
own conversation and tab. Keep the toggle icon-only, with the destination in its tooltip and
accessible name. Use the Agents tab or bracket shortcuts to switch agents. Leave the desktop
agent header free of navigation pickers. With Overview closed, pressing a transcript selects it
for the next open. With Overview open, reading a different transcript leaves the sidebar in
place.

Name the inspected conversation above the tabs. For a nested agent, put the top conversation
and immediate parent names above the current name. Show a shared destination once. Use an
ellipsis only for skipped levels and reveal their names on demand. Keep the tabs in place.
Inset the agent tree inside the sidebar gutter. Left from a child returns to its parent. Right
on a disclosure heading opens the branch, or moves focus to its first child if already open.
Keep counts in the footer and accessible tab names. Omit summary rows above Agents, Jobs,
Watches and Tasks, retaining the task progress bar. Highlight the inspected agent in that tree
and keep its top-level session selected in Sessions. Keep the current path visible through
completion, including when the last agent finishes. All other tabs belong to the named
conversation. Reopening Overview restores its owner and tab while the same conversations are
present. Switching siblings carries the current tab across the comparison. Keep each
conversation’s reading position and disclosure choices separately. Reveal an offscreen
selection inside the tree without moving the surrounding workspace.

On mobile, open the same Overview from the top right. A rightward swipe or browser Back
dismisses it without leaving the transcript. Selecting an agent opens its transcript full
screen. Following a breadcrumb keeps Overview and the selected tab open. Keep keyboard focus
inside the sheet when changing levels. Keep Sessions on the left and Overview on the right,
including in a job log. The log belongs to the conversation that ran the job. Closing and
reopening Overview there keeps that conversation and tab. Both Back controls return to the same
agent. Choosing a session row opens the named conversation. Use the separate Resume shortcut to
return to a nested agent.

Use the same navigation history for the mobile Back arrow and browser Back. Give each job log
its owner’s name in the title, tab and tab picker. On smaller desktops, dock Overview at its
minimum width and move folded agent columns into a branch picker when the inspector is under
420 pixels wide. Sessions may open temporarily over the left edge. Dismiss this drawer when the
URL changes, including on Back or Forward. Keep it open for history changes at the same URL.

### Scope and navigation

- Place the Sessions toggle at the leading edge, followed by the product
  mark. Keep both in order when the sidebar closes. Keep the Overview
  toggle at the trailing edge. Move the content pane with the docking edge.
- In Sessions, group by project or host within All. Indent children without
  vertical rails. Omit a host prefix directly beneath that host. Use the
  same project name as Sessions in the conversation heading. For a remote
  project show `project@host / Title`. Use one baseline and type size with
  even top and bottom padding.
- In Overview, put Notes, the agent’s note and Goal in About. Use the same
  editing and focus treatment. Keep the editor off the transcript. See
  [shared notes](shared-notes.md) for saving and historical entries.
- Links opens grouped by type. Give web links a local globe beside a compact
  title. Opening the list must never contact a saved destination to fetch an
  icon. Keep the destination available without adding a domain line or a URL block.
  Give local files a document icon. Open served files beside the session from
  the row itself. In Grouped and Recent, use `ActivityTime` below the title
  when `addedAt` is set. Omit the time line otherwise.
- The Agents tab keeps the originating tree when the selected agent changes.
  Highlight the selected row. Let its intent use the width left by indentation
  and disclosure. Keep timestamps and branch controls usable at large sizes.
  Jobs, Watches and Tasks follow the inspected conversation.
- Keep the current task, goal and Needs you in a stable desktop footer. A
  task finishing must not hide the goal, replace the queue control or change
  the destination of a press. A phone can float the control over the reader
  with room to scroll the final entry clear. See [attention navigation](../product/attention-navigation.md).

## Conversation display

Use “Conversation display” for both entry points. Explain which layout the choice affects. A
local override offers “Use shared default”. On phones, use the same native picker in Settings
and in the conversation so all six choices are readable at large text sizes.

- Keep the transcript mounted and preserve the reader’s place as choices change. Test rapid Chat and Intent changes with another tab following the same working conversation.
- Let the selected value confirm a successful save. Show pending changes and errors in context. Keep the controls clear of stacked confirmations.
- In Custom, Tool calls can show the operation directly with Tool intent off. Preserve its disclosure and file actions. Keep compact thoughts closed when Reasoning is off, even with a saved preference to open them. Readers can still expand a thought explicitly.
- Keep failed hooks individually visible at every exit setting. Group routine events separately. Use “1 extra” for a single additional detail.
- Render the sample with transcript type and spacing. Use recent relative times and omit unmeasured durations. Include successful and failed hooks so readers can see what each setting changes.

**Step rhythm.** Use one light gray icon per step on the same axis. Center
each connector in the gap between successive icons and leave equal clearance
at both ends, including beside multiline text. Stop at the final icon. Match
the thought bubble, its text and its chevron to the other steps. Group routine
system steering in Steps. A human note keeps its own labelled disclosure.
Messages from a parent or peer remain visible in the conversation.
Avoid elapsed-time captions on finished operations.
Use a compact, unshaded delegate summary. Put detailed counts and history
behind its disclosure. Fade transcript edges only where more content exists.

## Input and shortcuts

Keep the two browser switches together and apply changes in other open tabs. Explain what Enter
and Shift+Enter do with the selected setting. Mention that a running turn can be steered. Give
Hub shortcuts a separate introduction explaining which devices share changes.

Offer the same hardware shortcuts on desktop and phone. A phone uses its session drawer for the
sidebar command and a sheet for help. Search by action or by the shortcut currently displayed,
including remapped keys. Escape clears a nonempty filter first.

Keep each key label intact. Wrap between keys and place instructions below when space is tight.
Bring the complete editor into view on opening. Provide modifiers, a key picker, Save and
Cancel for touch. Name the conflicting shortcut and action in plain language. Restore focus
when the editor reopens.

### Stop and Send placement

The [session composer](../../cmd/evener-hub/frontend/src/panes/session/composer/Composer.tsx)
uses one rightmost position for the primary action. Keep Attach, the picker,
More and the primary action on the bottom line as the draft grows. Shorten
the effort label before shrinking the gap to the edge.

| Session and draft | Rightmost action |
| --- | --- |
| Stoppable turn, empty draft | Stop. Enter in the empty editor never interrupts a turn. |
| Stoppable turn, draft present | Send queues the follow-up when queuing is available. Put Steer to its left when available. Stop remains in the session menu. |
| Other turns | Send. Keep it disabled until the draft can be submitted. |

Whitespace alone leaves the draft empty. An image, even during preparation,
a selected skill or command, or a mention counts as content. A queued
follow-up can still be steered from the session menu when inline Steer is
absent. Explain disabled actions to keyboard and touch users.

When Send becomes Stop, show Stop immediately and guard it against a second
tap for [500 ms](../../cmd/evener-hub/frontend/src/panes/session/composer/useInlineStopReady.ts).
The delay applies only to that change in the same session. An initial Stop
and the menu action have no such delay.

An empty composer rests on one line. Opening a session leaves it folded.
In the [compact layout](../../cmd/evener-hub/frontend/src/shell/useIsMobile.ts),
including panes narrower than 600 px and short phones, tapping or explicitly
focusing the editor expands it to reveal Model and Effort. Wider layouts
show those controls at rest and stay folded on empty focus. A draft expands
either layout. If you clear it while editing, the card stays open until
focus leaves the composer.

## Notifications

When an embedded host exposes device-specific alerts, separate them from browser preferences
with headings. Keep the title count and tab icon independent of the sound and desktop alert
filter. Search should find visible labels, including “Alert for”, plus the earlier “Loud for”
wording.

Show whether desktop alerts can actually fire. When permission is blocked or unavailable, show
an off, disabled switch and explain the reason. If access was revoked, explain when alerts will
resume and offer “Keep off”. Update permission changes without requiring a reload. Describe
background delivery beside both sound and desktop notifications.

Synchronize browser preferences between tabs. Use one tab for sound and system alerts when Web
Locks are available. Verify with two tabs that muting either tab silences the next alert and
that closing the first tab allows the other to take over.

## Settings navigation

The Agents pane lists built-in roles with a short description of each. AGENTS.md
opens personal instructions. Search results distinguish these destinations.
Enter opens an exact section name or an unambiguous keyword match. On a phone,
move focus to the section heading and return it to the same list entry on Back.
Closing Settings returns to the session that opened it.

Keep endpoint and credential drafts separate. Resolve an endpoint edit before
entering a credential. Show the active credential source without the value,
and let addresses wrap on remote hosts. Keep validation next to the affected
control until the user corrects the problem.

**Segmented controls.** Use SegmentedControl for switches between views and RadioGroup for form
preferences. Both share the same selection tokens. Keep the track transparent and mark
selection with a soft fill and semibold text. Reserve the outline for keyboard focus. Theme the
track, selected fill and text through `--segment-track`, `--segment-selected` and
`--segment-ink`.

## Widget directory

Import from [the public barrel](../../cmd/evener-hub/frontend/src/widgets/index.ts).
The links below lead to the declarations for props, defaults and accessibility.
Use [/dev/widgets](README.md#the-examples-are-the-running-app) to try the controls.
A directory can export several components. Give each user-facing state an example
or a concrete place to inspect it in a composed surface.

| Need | Components |
| --- | --- |
| Take an action | [Button](../../cmd/evener-hub/frontend/src/widgets/button/index.tsx), [IconButton](../../cmd/evener-hub/frontend/src/widgets/iconbutton/index.tsx), [CopyButton](../../cmd/evener-hub/frontend/src/widgets/copybutton/index.tsx), [OpenButton](../../cmd/evener-hub/frontend/src/widgets/openbutton/index.tsx), [CountButton](../../cmd/evener-hub/frontend/src/widgets/countbutton/index.tsx) |
| Name an action or identify a speaker | [SendIcon](../../cmd/evener-hub/frontend/src/widgets/sendicon/index.tsx), [OpenIcon](../../cmd/evener-hub/frontend/src/widgets/openbutton/index.tsx), [CloseIcon](../../cmd/evener-hub/frontend/src/widgets/dialog/CloseIcon.tsx), [DirectoryIcon](../../cmd/evener-hub/frontend/src/widgets/directorypicker/index.tsx), [Chevron](../../cmd/evener-hub/frontend/src/widgets/chevron/index.tsx), [ToolIcon](../../cmd/evener-hub/frontend/src/widgets/toolicon/index.tsx), [SpeakerAvatar](../../cmd/evener-hub/frontend/src/widgets/speakeravatar/index.tsx) |
| Write and edit | [Input](../../cmd/evener-hub/frontend/src/widgets/input/index.tsx), [Textarea](../../cmd/evener-hub/frontend/src/widgets/textarea/index.tsx), [PromptCard](../../cmd/evener-hub/frontend/src/widgets/promptcard/index.tsx), [FormRow](../../cmd/evener-hub/frontend/src/widgets/formrow/index.tsx), [CollectionEditor](../../cmd/evener-hub/frontend/src/widgets/collectioneditor/index.tsx) |
| Choose one value, toggle or switch views | [RadioGroup](../../cmd/evener-hub/frontend/src/widgets/radiogroup/index.tsx), [Switch](../../cmd/evener-hub/frontend/src/widgets/switch/index.tsx), [SegmentedControl](../../cmd/evener-hub/frontend/src/widgets/segmentedcontrol/index.tsx), [Select](../../cmd/evener-hub/frontend/src/widgets/select/index.tsx), [PickerTrigger](../../cmd/evener-hub/frontend/src/widgets/internal/pickerTrigger.tsx) |
| Filter Sessions or switch Overview panels | [SidebarTab](../../cmd/evener-hub/frontend/src/widgets/tabs/index.tsx) |
| Switch tab panels elsewhere | [Tabs](../../cmd/evener-hub/frontend/src/widgets/tabs/index.tsx) |
| Choose a model or path | [ModelCatalog](../../cmd/evener-hub/frontend/src/widgets/modelCatalog/index.tsx), [ModelCatalogPanel](../../cmd/evener-hub/frontend/src/widgets/modelCatalog/index.tsx), [PathField](../../cmd/evener-hub/frontend/src/widgets/pathfield/index.tsx), [DirectoryPicker](../../cmd/evener-hub/frontend/src/widgets/directorypicker/index.tsx) |
| Lay out a pane, lists and facts | [PaneScaffold](../../cmd/evener-hub/frontend/src/widgets/panescaffold/index.tsx), [Card](../../cmd/evener-hub/frontend/src/widgets/card/index.tsx), [ListRow](../../cmd/evener-hub/frontend/src/widgets/listrow/index.tsx), [Tree](../../cmd/evener-hub/frontend/src/widgets/tree/index.tsx), [VirtualList](../../cmd/evener-hub/frontend/src/widgets/virtuallist/index.tsx), [PropertyList](../../cmd/evener-hub/frontend/src/widgets/propertylist/index.tsx) |
| Show details or context | [Disclosure](../../cmd/evener-hub/frontend/src/widgets/disclosure/index.tsx), [DisclosureHeading](../../cmd/evener-hub/frontend/src/widgets/disclosureheading/index.tsx), [ContextCard](../../cmd/evener-hub/frontend/src/widgets/contextcard/index.tsx), [HoverCard](../../cmd/evener-hub/frontend/src/widgets/hovercard/index.tsx), [Tooltip](../../cmd/evener-hub/frontend/src/widgets/tooltip/index.tsx) |
| Open a command or a modal surface | [Menu](../../cmd/evener-hub/frontend/src/widgets/menu/index.tsx), [Popover](../../cmd/evener-hub/frontend/src/widgets/popover/index.tsx), [Dialog](../../cmd/evener-hub/frontend/src/widgets/dialog/index.tsx), [Sheet](../../cmd/evener-hub/frontend/src/widgets/sheet/index.tsx), [ConfirmDialog](../../cmd/evener-hub/frontend/src/widgets/confirmdialog/index.tsx), [FocusScope](../../cmd/evener-hub/frontend/src/widgets/focusscope/index.tsx) |
| Read prose and diagrams | [Markdown](../../cmd/evener-hub/frontend/src/widgets/markdown/index.tsx), [MarkdownBubble](../../cmd/evener-hub/frontend/src/widgets/markdown/index.tsx), [MermaidDiagram](../../cmd/evener-hub/frontend/src/widgets/mermaid/index.tsx) |
| Read commands, source or changes | [ShellCommandBlock](../../cmd/evener-hub/frontend/src/widgets/shellcommand/index.tsx), [CodeBlock](../../cmd/evener-hub/frontend/src/widgets/codeblock/index.tsx), [AnsiLineContent](../../cmd/evener-hub/frontend/src/widgets/codeblock/ansiLine.tsx), [DiffBlock](../../cmd/evener-hub/frontend/src/widgets/diffblock/index.tsx), [DiffTable](../../cmd/evener-hub/frontend/src/widgets/difftable/index.tsx) |
| Attach and inspect media | [Dropzone](../../cmd/evener-hub/frontend/src/widgets/dropzone/index.tsx), [ImageThumbnail](../../cmd/evener-hub/frontend/src/widgets/imagethumbnail/index.tsx), [MediaLightbox](../../cmd/evener-hub/frontend/src/widgets/medialightbox/index.tsx), [ZoomableMedia](../../cmd/evener-hub/frontend/src/widgets/zoomablemedia/index.tsx) |
| Distinguish state and activity | [StatusDot](../../cmd/evener-hub/frontend/src/widgets/statusdot/index.tsx), [SubagentDot](../../cmd/evener-hub/frontend/src/widgets/statusdot/index.tsx), [Cadence](../../cmd/evener-hub/frontend/src/widgets/cadence/index.tsx), [Meter](../../cmd/evener-hub/frontend/src/widgets/meter/index.tsx), [Timestamp](../../cmd/evener-hub/frontend/src/widgets/timestamp/index.tsx), [FailureGlyph](../../cmd/evener-hub/frontend/src/widgets/failureglyph/index.tsx), [SteeringGlyph](../../cmd/evener-hub/frontend/src/widgets/steeringglyph/index.tsx) |
| Report progress or a result | [EmptyState](../../cmd/evener-hub/frontend/src/widgets/emptystate/index.tsx), [InlineNotice](../../cmd/evener-hub/frontend/src/widgets/inlinenotice/index.tsx), [Banner](../../cmd/evener-hub/frontend/src/widgets/banner/index.tsx), [Toast](../../cmd/evener-hub/frontend/src/widgets/toast/index.tsx), [Skeleton](../../cmd/evener-hub/frontend/src/widgets/skeleton/index.tsx), [Loader](../../cmd/evener-hub/frontend/src/widgets/loader/index.tsx) |
| Label, annotate and describe shortcuts | [Badge](../../cmd/evener-hub/frontend/src/widgets/badge/index.tsx), [Chip](../../cmd/evener-hub/frontend/src/widgets/chip/index.tsx), [Eyebrow](../../cmd/evener-hub/frontend/src/widgets/eyebrow/index.tsx), [KeyHint](../../cmd/evener-hub/frontend/src/widgets/keyhint/index.tsx), [ShortcutList](../../cmd/evener-hub/frontend/src/widgets/shortcutlist/index.tsx), [VisuallyHidden](../../cmd/evener-hub/frontend/src/widgets/visuallyhidden/index.tsx) |

Use sentence case and short verbs. A status describes what is true now.
An empty filtered list names the missing result once. Keep the filter and
clear action within reach. Write recovery instructions only when the reader
can act. Preserve exact paths, command output, error codes and authored text.

## Action icons

Use one drawing for each action across the web hub and the installed web app.
Import each icon from its own path, such as `lucide-react/icons/plus`. Importing
from `lucide-react` itself makes every unit test file that reaches the icon load
the whole set. Type-only imports from it are fine.

| Action | Shape | Lucide icon |
| --- | --- | --- |
| New session, including within a project | Plus | `plus` |
| Send a message or start a session | Paper airplane | `send` |
| Attach an image | Paperclip | `paperclip` |
| More actions | Three horizontal dots | `ellipsis` |
| Back | Backward chevron | `chevron-left` |
| Show or hide Sessions | Window with the leading sidebar marked | `panel-left` |
| Show or hide Overview | Window with the trailing sidebar marked | `panel-right` |
| Search or find in a session | Magnifying glass | `search` |
| Settings | Gear | `settings` |
| Close a sheet | Cross | `x` |
| Share through the system share sheet | Up arrow emerging from a square | `upload` |

The plus opens a new session form. The plane submits it. Keep action names
on icon-only buttons for assistive technology and in their tooltips. Use the
actual count where it changes the meaning of the action.

Shared web action glyphs use an 18 px canvas on a roomy desktop and a 24 px
canvas on a phone or coarse pointer. Keep a 44 × 44 px touch target for a
standalone icon button. Center the visible strokes on both axes and leave room
for the full stroke, including rounded ends. On a labeled button, center the
glyph in its own slot beside the text. Check the control at its rendered size
in light and dark themes. The **IconButton**, **Menu** and **SendIcon** sections
in `/dev/widgets` render the production drawings.

Every web icon draws a 1.5 CSS px line at every box size. Lucide measures
strokes in viewBox units, so pass `strokeWidth={ICON_STROKE}` with
`nonScalingStroke` to keep the line equally thick on 12 px and 24 px glyphs.
Use the shared weight in `widgets/internal/iconStroke.ts` and leave stroke
width out of stylesheets. The `widgets/toolicon`, `widgets/chevron` and
`panes/session/transcript/tools/taskCheck` tests check the weight and
non-scaling effect on the rendered nodes. The same contract applies to
glyphs that are not actions: `widgets/toolicon` (one glyph per tool family),
`widgets/chevron`, `widgets/dialog/CloseIcon`, `widgets/openbutton`,
`widgets/copybutton`, `widgets/sendicon`, `widgets/steeringglyph`,
`widgets/failureglyph`, and the pane glyphs beside them.

The product mark (`widgets/toolicon`'s `mark` kind), the Forge brand marks
(`panes/session/composer/ForgeMark`), the app mark in
`notifications/favicon.ts`, and the meter and cadence charts keep their own
drawings: a brand mark must not change when the icon family does, and a chart
mark's weight is part of its data.

## Inline tools and delegates

**Tools stay in the conversation.** Use the shared
[ToolRow](../../cmd/evener-hub/frontend/src/panes/session/transcript/ToolRow.tsx)
grammar: authored intent first, then action/target and compact result metadata.
Descriptors supply content and native evidence, not independent row layouts.
Keep disclosure separate from file/transcript opening; retain existing folding and
disclosure persistence. Evidence stays in its native code, diff, output or structured
renderer rather than becoming a second prose summary.

Use regular, upright `--font-size-activity` text for intent. Show the operation
beneath the intent when present. Keep the pop-out immediately after the
filename and the disclosure beside its label, even when a path wraps.
Give them separate hit areas. Keep Open file available after an ordinary
edit failure when the target is known. On touch, each target needs at least 44 px.
Preserve keyboard operation and open state as work streams in. Group the
steps between messages and keep decisions in the reading flow.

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

- An [exit alone](../../appwire-client/typescript/itemFailure.ts) stays in
  the evidence. A probe that returns 1 gets no inline cross. Mark a tool
  error, failed status or interruption separately.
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

Keep the source pane and its reading position. In the inspector, show one
readable conversation. Fold other levels into strips with a runtime indicator
and a button to select that conversation. Preserve each reader and draft.
Keep the footer and activity controls scoped to the selection. Show **Level N
of M** there. With multiple levels in a detached inspector or one under 420 px
wide, offer **Agent path** there instead. On a phone, show the selected
conversation full screen and keep activity controls below its footer.

See [agent cascade behavior](../product/session-activity.md#automatic-agent-cascade)
for subscription ownership and [follow a chain of agents](README.md#follow-a-chain-of-agents)
for navigation.

## Directory selection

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

## Command surfaces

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
|  `/status`, `/tasks` | Open About or toggle the tasks pane |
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

**Search and Find.** Sessions search, mobile search and the corresponding
Home Screen controls open the palette in `searchFirst` mode. Restore focus to
the trigger on dismissal, including on WebKit where tapping a button may leave
focus elsewhere. Standalone share links keep direct Find. In search-first mode,
unmatched slash paths and bare `?` stay literal search text. Prefer a match in
the focused transcript before searching other sessions.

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

## Collection pages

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

## Mobile forms

Prefer a settings row for a related choice. Give it a sentence-case label,
a readable value and a single full-row target. Read-only facts need no
caret. Keep long names and errors readable at larger sizes. Use a sheet for
an editor that needs its own working space and return focus to the launching
row. A cold start keeps the requested identity while content loads. Use a
loading state until the result is known. Keep unavailable data distinct from
an empty result.

## Shell navigation

| Layout | Sessions | Conversation and Overview |
| --- | --- | --- |
| Desktop | Dock at the leading edge. Keep the logo visible when closed. | Keep Overview on the trailing edge. Preserve the reader and draft through resize. |
| Narrow desktop | Allow the rail to yield when both sidebars would crowd the reader. Preserve the saved choice. | Keep both openers reachable and the active panel clear. |
| Touch | Use the drawer or tablet board when space allows. Keep filters and pins available. | Open Overview as a sheet on phones. Restore focus when it closes. |
| Installed web app | Respect the safe area, including a free side edge in landscape. | Keep the last message and primary action above the keyboard. |
| Standalone thread | Keep the shared conversation in view. | Keep direct Find and a usable return path. |

On touch screens the split board ordinarily needs 768 × 600 CSS px. In the
installed app, measure the usable width after safe areas. A 256 px board
needs another 392 px for the reader at S or M, 408 at L and 432 at XL.
Keep the height requirement. Preserve the same session when panes change.

An installed app with at least 44 px of inset on one side and none opposite
uses [edge controls](../../cmd/evener-hub/frontend/src/shell/mobile/EdgeGutterRail.tsx).
Read these slots from the bottom up. Use Board for Sessions in split view.

| Surface | Controls from the bottom |
| --- | --- |
| Welcome | Sessions, Search |
| Workspace page | Sessions, Search, Back when available |
| Conversation | Sessions, Overview, Search, Back when available |
| Overview | Sessions, Overview |
| Sessions drawer | Sessions, Settings, New session |

In that drawer show New session only in the edge controls. The split board
keeps the floating action. In a Safari tab or without a free edge, keep the
navigation controls in the header. See [iPhone Duo verification](../design/mobile/iphone-duo.md).

Use the [workspace geometry](README.md#workspace-geometry) and
[reading-position](README.md#transcript-reading-position) contracts on layout
changes. Let only the lowest visible footer consume a bottom safe area.
Clamp overlays to the visible viewport and keep background content inert
during a modal interaction. A docked sidebar stays nonmodal.

## Provenance

The web interface adapts [Beautiful UI](https://www.beautifului.dev), MIT
License, Copyright (c) 2026 Shane Levine. See the
[attribution](../../cmd/evener-hub/frontend/LICENSES/beautiful-ui.txt).
See also [Inter](../../cmd/evener-hub/frontend/LICENSES/inter.txt) and
[Simple Icons](../../cmd/evener-hub/frontend/LICENSES/simple-icons.txt).
The notices below cover additional bundled assets. For the active type
roles see [Type and color](#type-and-color).

## Lucide icon license notice

From `lucide-react` 1.91.0, distributed unmodified. The web UI renders these
icons through that package. See [Action icons](#action-icons).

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

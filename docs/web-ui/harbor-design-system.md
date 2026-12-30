# Harbor design system

Use these rules for desktop and mobile web layouts together with the [shared widget guide](design-system.md).

## Start with the work

A person reading a transcript should be able to tell who spoke, what changed, and whether anything needs an answer. Twenty sessions can change in the background. Keep the current line, draft, focused control and intended destination stable through updates.

**Use a shared component before styling a screen.** The source of token values is `cmd/evener-hub/frontend/src/styles/tokens.css`. Look first in `src/widgets` for the field, button, select, sheet, popover or row. A local geometry exception needs a reason and a narrow-screen example.

## Depth cues

The desktop transcript is the base surface. Sessions and Overview sit one level above it on the same paper color. Cast a soft shadow inward from each docked edge with `--shadow-rail` and `--shadow-overview`. Keep the panel and its shadow together as it moves. Closing a panel removes the shadow. Docked panels leave the transcript interactive and never dim it.

Menus and popovers use `--shadow-overlay` to float over their anchor. Reserve a scrim for a layer that blocks interaction behind it. Use indentation, disclosure and named breadcrumbs for hierarchy within a pane. Selection changes the fill, keyboard focus uses an outline, and neither raises a row.

## Shape by role

| Family | Radius | Use |
|---|---:|---|
| Chip | 6 px | Keycap, small tag |
| Control | 8 px | Field, list selection, settings action, menu row |
| Pane | 12 px | Popover, code surface, dialog |
| Panel | 16 px | Sheet top, standalone prompt panel |
| Pill | Half height | Composer actions, combined picker |
| Circle | Half width | Square icon actions with a visible circular face |

Use the corresponding `--radius-*` token. A square hit target may surround a circular icon. Reserve a pill for compact, frequently repeated actions. In a form, keep Cancel and the primary action at the same height with the same corner shape.

**Nested edges.** When two arcs should share a center, the outer radius equals the inner radius plus the distance between the edges. Measure the border too. A 34 px Stop button inside a 9 px inset gives the composer a 26 px radius. A 44 px phone button inside 6 px gives 28 px. Preserve that radius as the draft grows. Never make a multiline editor into a full-height capsule.

**Shared surfaces.** On a combined picker, the two outside highlights meet the ends of the track. Put label padding inside the trigger. At equal heights the highlight and track have equal radii. If the highlight is inset, use the same inset on every exposed edge. Test the first and last option, including focus and the open state. Keep the focus ring visible.

## Spacing and alignment

Use 2 px within a tightly coupled detail, 4 px between related controls, 8 px at a group boundary, 12 px for panel padding and 16 px before a new exchange. Use 24 or 32 px between larger sections. These are gaps between visible edges. Check the total when line height, padding and margins meet.

- Align user text, agent prose, progress updates and collapsed step counts on one left edge. Show the agent mark once beside the opening byline. Reserve the leading margin for both speaker icons in desktop transcript panes at least 520px wide, in both Reading and Wide. In narrow panes and on mobile, keep the icons beside the speaker names. Indent the actions inside expanded groups. Keep the user tint on both screen sizes. Align the first text line of a tool intent with its glyph. Put the evidence on the next line.
- Give neighboring fields one label column and one content edge. Keep the text inset stable across rest, hover, focus and validation.
- Keep a chevron next to the label it expands and a pop-out beside its file. Right-align only metadata or actions that have a consistent column across the list.
- Chat, Intent and Tools use the same Steps disclosure. Chat starts collapsed. Intent opens the group to show intent labels. Tools opens it to show the calls as well. A manual collapse survives incoming calls. Keep questions and approval controls outside these groups.
- One tool result gets one surface. Separate command and output with a single internal rule. Keep step counts on a transparent background with no underline.

## Type and color

Use the sans stack for interface and transcript prose. Use the mono stack for code, commands, paths and literal values. A sentence describing a command is interface text. Respect the user’s text scale.

| Role | Default size | Purpose |
|---|---:|---|
| Caption | 12 px | Time, secondary metadata |
| UI | 13 px | Controls and compact rows |
| Activity | 14 px | Tool intent |
| Body | 15 px | Fields and settings values |
| Prose | 17 px desktop, 16 px phone | Messages |
| Pane title | 23 px desktop, 19 px phone | Standalone pane headings |

Keep editable phone controls at least 16 px. Resolve colors through semantic tokens in both themes. Blue identifies selection, actions and focus. Waiting work uses the same blue with an explicit label. Danger is for destructive actions or genuine failure. A declined request is a neutral decision. Pair status color with a label or glyph. Check 4.5:1 contrast for ordinary text and 3:1 for essential control edges and state indicators.

## Action color

Use the same role at every viewport width. Choose the role before choosing the shape. On desktop and mobile, float New session in the lower-right corner of the Sessions list. Keep its position stable while scrolling.

| Role | Treatment | Examples |
|---|---|---|
| Primary | Solid `--accent` and `--on-accent` | New session, Start, Send now or queue for later, Send answers |
| Alternative | Accent icon on a transparent surface | Steer to the left of Send |
| Selection | Light accent surface or an accent underline | Current session, active tab, selected answer |
| Keyboard focus | 2 px accent outline | Focused button or field |
| Waiting | Accent with a status label or count | Needs you |
| Stop or failure | Danger ink and a recognizable icon or word | Stop, failed tool |

Keep the default Send action rightmost while drafting. Composer actions use icon buttons with accessible names and tooltips. Send and Start use the paper plane, Steer uses the wheel, and Stop uses a red octagon without a tinted fill. Keep targets square at 34 px on desktop and 44 px on touch or in narrow panes. When Send changes to Stop, guard against a second tap for 500 ms.
The light theme uses #375FAD for the primary blue and #1A1D23 for strong neutral text. The dark theme uses #A6BDFF for its primary accent. Never override the accent with foreground ink inside a component. Secondary actions stay readable without competing with the primary action. A disabled control retains its role.

## Motion and easing

Use the values in `src/styles/tokens.css` for both CSS and JavaScript. CSS recipes live in `src/styles/motion.module.css`. The JavaScript bridge in `src/motion` accepts both seconds and milliseconds.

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

**Reduced motion.** Changes settle immediately. The three continuous indicators stay static. Do not rely on an animation event to restore focus, unmount a panel or enable a control. Check the compiled build with the operating system preference enabled before opening the app.

**Keep the reader in charge.** Background output must not animate the reading position. Keep the current item anchored when opening a tool or receiving more text. Return to latest instantly. Float the arrow over the transcript above the composer without resizing the scrollport. Put the new item count on the arrow. Keep running subagent counts in Agents and omit the redundant waiting line. A one-line draft uses one line until it wraps.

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

Size a control at its source. Use the shared touch floor at every coarse pointer width. Keep editor minimum lines and focus styling with the editor or its seamless frame. Use semantic classes for layout. Test IDs and accessible names must not determine styling.

Preserve the signs of a diff for screen readers. Copy the full available source even when the view is folded. Identify an excerpt when only part of the source is available. Use the same font and ligature treatment for operators in source and patch views.

**Form state.** Keep unfinished settings edits in memory with the owning client and host. Restore project overrides by directory, including on Back and Forward. Discard and successful save clear the corresponding draft. Changing a suggested choice preserves custom answer text. Recommendations do not signify completion. Require text for custom answers and keep explicit skipping separate.

**Text size and spacing.** Use the shared type scale for labels, navigation, controls and reading text. Detached windows inherit resolved theme, type size, phone density and reading width immediately. Keep Settings in the main window. Mark the selected appearance option with a persistent outline and omit success notifications for immediately visible changes. Scale line heights with the text. Preserve the 16px minimum for touch inputs. Check S through XL, both phone densities and a 320px viewport. Allow controls to wrap as a group before shrinking their labels.

**Sidebar tabs.** Use the shared `SidebarTab` in `widgets/tabs` for the Sessions status filters and Overview panels. Use neutral labels, a two-pixel accent underline on the selected cell, an inset keyboard focus ring and the shared touch target minimum. Keep counts in the label color. Let counts wrap together on narrow panels. Avoid a second selected fill or a rule across the strip.

Left and Right select adjacent visible cells and wrap. Home and End select the first and last. Selecting the active filter again leaves it selected. Use All to clear it. Sessions uses pressed buttons in a named group because it filters one list. Overview uses tabs linked to a panel. Down on Agents enters the tree.

**Search and scope.** Filter sessions narrows the selected list. Clearing text leaves the status intact. Search across sessions and the keyboard palette share the same transcript scope. Name the current conversation above local matches and put the default destination first. Preserve an explicit selection as results arrive. A queue action advances through Needs you, which is separate from the Waiting filter.

**Session navigation.** In All, show live sessions, pinned sections, then Projects or Hosts. Keep individual pin groups, hosts and projects expandable. Status filters show matching live sessions only. Apply the chosen session list style to Live and project rows alike. Compact live rows use two lines. Three lines puts the project, remote host and age below the activity in that order. Automatic uses compact rows on desktop or with a fine hover pointer and three lines on touch layouts. Keep local sessions unlabeled. Carry remote host names through live search results, single-host project headings and transcript titles. Animate working rings only on selected, hovered or focused rows. Omit the Needs you dot in Needs you and the spinner in Working. Keep distinct signals such as failures beside the activity. In compact rows, place the remote host before the right-aligned age and align the project below it. Use the activity size for desktop titles and body size for phone titles. Use medium for titles, semibold for unread titles and the selection surface for the current row. Use UI size for status text and caption size for metadata. Use the same neutral intent color in Needs you and Working. Keep host names medium. Render intent lines and questions at regular weight (400) across sessions, agents, jobs and the transcript, including selected and unread rows. Keep projects and ages regular. Scale all four sizes with the font preference. Truncate long text within its line. Rows may pass behind New session. Keep row menus aligned and provide enough end padding to scroll the final menu fully above the button. Avoid a separate footer. Restore the filter and scroll position together after a detail visit. Reveal an offscreen selection after a search or deep link. Keep Working identifiable below the group header and use the same word in Overview. Show the same session title, project and last activity across search and the list. Name the scope of the search. If two time labels mean different things, label them.

**Forms.** Fields and pickers use the reading surface with a quiet outline, shared control radius and touch minimum. Strengthen the outline on hover and focus. Reserve the quiet combined model and effort selector for a prompt. Use one heading per page and one editable control per value. Distinguish an inherited value from an explicit choice. Show the effective value when known.

**Menus.** Keep the command name readable before spending space on IDs and hints. Use a shared row inset, 8 px selection radius and UI label style. Allow a second line for explanatory text. Keep the first and last visible options legible. A single slash occupies one line in the editor.

**Evidence.** On mobile, say Open file when a file replaces the transcript. In source views, preserve line breaks, indentation and literal operators. Long lines scroll inside the source area. Let wrapped plain output use the available line width below Copy. Preserve whitespace and raw copied data. Keep a denial aligned with the tool intent. Show the filename first and make the full path available.

## Overview ownership

Keep one Overview toggle at the top right of the workspace. Keep it there while the selected agent changes. Put the desktop magnifier in Sessions. Global search includes the focused transcript. Standalone share links keep direct Find. Align the desktop session, agent and Overview title bars at 57 pixels. The blue selected state means the sidebar is open. Press it to close the sidebar regardless of which conversation it shows. Each footer counter opens its own conversation and tab. Keep the toggle icon-only, with the destination in its tooltip and accessible name. Use the Agents tab or bracket shortcuts to switch agents. Leave the desktop agent header free of navigation pickers. With Overview closed, pressing a transcript selects it for the next open. With Overview open, reading a different transcript leaves the sidebar in place.

Name the inspected conversation above the tabs. For a nested agent, put the top conversation and immediate parent names above the current name. Show a shared destination once. Use an ellipsis only for skipped levels and reveal their names on demand. Keep the tabs in place. Inset the agent tree inside the sidebar gutter. Left from a child returns to its parent. Right on a disclosure heading opens the branch, or moves focus to its first child if already open. Keep counts in the footer and accessible tab names. Omit summary rows above Agents, Jobs, Watches and Tasks, retaining the task progress bar. Highlight the inspected agent in that tree and keep its top-level session selected in Sessions. Keep the current path visible through completion, including when the last agent finishes. All other tabs belong to the named conversation. Reopening Overview restores its owner and tab while the same conversations are present. Switching siblings carries the current tab across the comparison. Keep each conversation’s reading position and disclosure choices separately. Reveal an offscreen selection inside the tree without moving the surrounding workspace.

On mobile, open the same Overview from the top right. A rightward swipe or browser Back dismisses it without leaving the transcript. Selecting an agent opens its transcript full screen. Following a breadcrumb keeps Overview and the selected tab open. Keep keyboard focus inside the sheet when changing levels. Keep Sessions on the left and Overview on the right, including in a job log. The log belongs to the conversation that ran the job. Closing and reopening Overview there keeps that conversation and tab. Both Back controls return to the same agent. Choosing a session row opens the named conversation. Use the separate Resume shortcut to return to a nested agent.


Use the same navigation history for the mobile Back arrow and browser Back. Give each job log its owner’s name in the title, tab and tab picker. On smaller desktops, dock Overview at its minimum width and move folded agent columns into a branch picker when the inspector is under 420 pixels wide. Sessions may open temporarily over the left edge. Dismiss this drawer when the URL changes, including on Back or Forward. Keep it open for history changes at the same URL.

## Conversation display

Use “Conversation display” for both entry points. Explain which layout the choice affects. A local override offers “Use shared default”. On phones, use the same native picker in Settings and in the conversation so all six choices are readable at large text sizes.

- Keep the transcript mounted and preserve the reader’s place as choices change. Test rapid Chat and Intent changes with another tab following the same working conversation.
- Let the selected value confirm a successful save. Show pending changes and errors in context. Keep the controls clear of stacked confirmations.
- In Custom, Tool calls can show the operation directly with Tool intent off. Preserve its disclosure and file actions. Keep compact thoughts closed when Reasoning is off, even with a saved preference to open them. Readers can still expand a thought explicitly.
- Keep failed hooks individually visible at every exit setting. Group routine events separately. Use “1 extra” for a single additional detail.
- Render the sample with transcript type and spacing. Use recent relative times and omit unmeasured durations. Include successful and failed hooks so readers can see what each setting changes.

## Input and shortcuts

Keep the two browser switches together and apply changes in other open tabs. Explain what Enter and Shift+Enter do with the selected setting. Mention that a running turn can be steered. Give Hub shortcuts a separate introduction explaining which devices share changes.

Offer the same hardware shortcuts on desktop and phone. A phone uses its session drawer for the sidebar command and a sheet for help. Search by action or by the shortcut currently displayed, including remapped keys. Escape clears a nonempty filter first.

Keep each key label intact. Wrap between keys and place instructions below when space is tight. Bring the complete editor into view on opening. Provide modifiers, a key picker, Save and Cancel for touch. Name the conflicting shortcut and action in plain language. Restore focus when the editor reopens.

## Notifications

Separate in-app alerts on iPhone from browser preferences with headings when both groups appear. Keep the title count and tab icon independent of the sound and desktop alert filter. Search should find visible labels, including “Alert for”, plus the earlier “Loud for” wording.

Show whether desktop alerts can actually fire. When permission is blocked or unavailable, show an off, disabled switch and explain the reason. If access was revoked, explain when alerts will resume and offer “Keep off”. Update permission changes without requiring a reload. Describe background delivery beside both sound and desktop notifications.

Synchronize browser preferences between tabs. Use one tab for sound and system alerts when Web Locks are available. Verify with two tabs that muting either tab silences the next alert and that closing the first tab allows the other to take over.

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

**Segmented controls.** Use SegmentedControl for switches between views and RadioGroup for form preferences. Both share the same selection tokens. Keep the track transparent and mark selection with a soft fill and semibold text. Reserve the outline for keyboard focus. Theme the track, selected fill and text through `--segment-track`, `--segment-selected` and `--segment-ink`.

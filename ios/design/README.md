# The Evener for iPhone design system

## What this is

What the iPhone app does is in [the product docs](../../docs/product/README.md)
and in the app. [The design
spec](../../docs/superpowers/specs/2026-12-01-evener-ios-native-design.md)
is the app's original design and no longer holds where they differ; its
ruling that the transcript has no detail-level setting is one such place,
since the app keeps Transcript verbosity. The boards in
[boards/](boards/) say how it looks. The `EvenerDesign` module
([ios/Packages/EvenerUI/Sources/EvenerDesign/](../Packages/EvenerUI/Sources/EvenerDesign/))
is the look in code. This guide says the boards' rules in words and maps
each board name and value to the code that carries it.

When a board and the code disagree, the board is the intent and the
difference is a gap to close. Every table below shows the board's value
beside the code's, and [Where the code differs](#where-the-code-differs)
lists the gaps found so far. "Not in code" means no `EvenerDesign`
symbol carries the value.

Read this before adding or changing UI. The rules in
[ios/AGENTS.md](../AGENTS.md) ("Look") still apply. Where "Look" says red
marks a destructive action, that red is the system's own, in menus, swipe
actions and dialogs; the app draws no red button. Stopping a running turn
is not one of those actions: Stop keeps its place in the composer's disc
(see [Buttons](#buttons)).

## Terms

- **The Board** (capitalised): the app's home screen, the list of a hub's
  sessions.
- **Board** (lower case): one design file here, such as board 16, which
  draws the Board.
- **Hub:** the Evener server the app pairs with and reads its sessions from.
- **Needs you:** the Board's first section, the sessions waiting on the
  person; also the floating button that opens the next of them.
- **Jump strip:** the row of section counts under the hub's name on the
  Board; each count jumps to its section.
- **Turn:** the agent's work in answer to one message or wake, from its
  start to its end.
- **Stretch:** the work between two things the agent said, inside one turn.
- **Count line:** the row that heads a stretch: "3 actions".
- **Fold row:** a row that opens in place to show more, with a chevron
  after its words.
- **Plain row:** a fold row with nothing behind it; not a button.
- **Link row:** a row that goes to another page (a job, a watch, an agent),
  with a chevron at the trailing edge.
- **Marker:** a 13 pt line that separates: a time, a change of day, unread.
- **Card:** a raised container for something the person acts on.
- **Voice edge, work edge:** the two left edges, 16 and 36 pt in at the
  default text size. At the largest size the work edge is 44 (board 13).
- **Mark column:** the space between the two edges, which holds one mark:
  20 pt at the default text size, growing to 28 (board 13).
- **Levels:** the Transcript verbosity setting in Settings: Chat, Intent,
  Tools, Activity, Full and Custom. See [How the levels
  work](#how-the-levels-work).
- **`Signal`:** the code's three state colours: needs you, working, failed.
- **Token:** a named constant in `EvenerDesign`: a colour role, a spacing
  step, a radius or a text style.
- **Design canvas:** the design tool the boards were drawn in.
- **Today:** on a board, the app as it was when the board was drawn.

## Looking at a board

Each board is one HTML file with its CSS inline. Open it in a browser
straight from disk. Boards are drawn at a fixed width (1320 to 2684 px), so
scroll sideways on a narrow window. A phone on a board is 402 px wide, and
one CSS pixel is one point.

The files in this repository are the source of truth; the design canvas is
not needed to read or change them.
[boards/canvas.json](boards/canvas.json) is the canvas's index: each
board's number, title, size and place. Boards 3 and 4 have dark copies (5
and 6), which sit to their right in the same row. Boards 16 to 21 have dark
copies (22 to 27), which sit under them. Board 28 has a dark copy (29),
which sits under it.

A panel or phone marked "Today" or "Current build" is the before picture.
It does not follow the app.

Two things do not load from disk:

- `./support.js`, the design canvas's own runtime. Every board asks for it.
  The board renders without it.
- The screenshots of the app. Thirteen boards (1, 8, 14, 16, 17, 18, 19, 20,
  21, 22, 24, 28 and 30) show 47 distinct screenshots through addresses of
  the form `/_blob/<id>`. The images exist only inside the design canvas. On
  boards 14, 16 to 22, 24, 28 and 30, each screenshot's panel carries its
  description
  (`role="img"` and `aria-label` on `.cap`) and draws it behind the image,
  so where the image does not load the panel shows what it showed. On
  boards 1 and 8 the image's own `alt` text says what it shows.

The CSS at the top of a board is its specification: sizes, insets and
colours are written there as numbers. The colour values are CSS custom
properties on the classes `.L` (light) and `.D` (dark).

## The boards

| # | Title | File | Dark copy | What it settles |
|---|---|---|---|---|
| 1 | Diagnosis | [Main.dc.html](boards/Main.dc.html) | | Two transcript screens of the app beside the same rows redrawn, and the six problems the row system answers. |
| 2 | Foundations | [Foundations.dc.html](boards/Foundations.dc.html) | | Type, the two left edges, space, radius and vertical rhythm, chevrons, and where colour is allowed. |
| 3 | Rows that open in place | [RowsFold.dc.html](boards/RowsFold.dc.html) | 5 | The five row types, and every transcript event drawn as a fold row or a plain row, folded and opened. |
| 4 | Link rows, markers, cards | [RowsLinks.dc.html](boards/RowsLinks.dc.html) | 6 | Job, watch and agent link rows, the markers between turns, the three cards, and tool glyphs. |
| 5 | Rows that open in place, dark | [RowsFoldDark.dc.html](boards/RowsFoldDark.dc.html) | | Board 3 in dark. |
| 6 | Link rows, markers, cards, dark | [RowsLinksDark.dc.html](boards/RowsLinksDark.dc.html) | | Board 4 in dark. |
| 7 | The agent speaking outside a reply | [Voice.dc.html](boards/Voice.dc.html) | | A quiet note is drawn as a reply in secondary ink; who speaks sets the face and who listens sets the size. |
| 8 | Decided: levels stay, taps as today | [Decided.dc.html](boards/Decided.dc.html) | | The transcript levels in Settings stay, and they set how rows arrive; the taps are the app's existing taps. |
| 9 | Option A: folds only | [OptionA.dc.html](boards/OptionA.dc.html) | | A weighed option with no setting. Not built as drawn. |
| 10 | Option B: one switch | [OptionB.dc.html](boards/OptionB.dc.html) | | A weighed option with one "Show steps" switch. Not chosen. |
| 11 | Option C: three levels | [OptionC.dc.html](boards/OptionC.dc.html) | | A weighed option with three levels in the conversation. Not chosen. |
| 12 | State: what stays put | [State.dc.html](boards/State.dc.html) | | What stays open, what may reset it, and what a stretch of work holds and counts. |
| 13 | Largest text size | [LargestText.dc.html](boards/LargestText.dc.html) | | The transcript rows, a report and a card at the largest accessibility size. |
| 14 | Today beside the proposal | [Compare.dc.html](boards/Compare.dc.html) | | Eight pairs of the app's rows beside the same rows redrawn, and every change in four lists. |
| 15 | Foundations addendum | [FoundationsTwo.dc.html](boards/FoundationsTwo.dc.html) | | Spacing steps, the radius scale, surfaces, the list row, end-of-row marks, titles, buttons, the bottom of a conversation, and marking a match. |
| 16 | The Board | [Board.dc.html](boards/Board.dc.html) | 22 | The Board's rows and cards, the jump strip, the notification offer, empty states, search and archive. |
| 17 | Composer and dock | [Composer.dc.html](boards/Composer.dc.html) | 23 | The composer at rest and focused, completions, attachments, a queued message, the question card and a failed turn. |
| 18 | Conversation frame | [Frame.dc.html](boards/Frame.dc.html) | 24 | The heading, the toolbar's inline title, the liveness line, Jump to latest, and Find. |
| 19 | Evidence pages | [Evidence.dc.html](boards/Evidence.dc.html) | 25 | One shape for every evidence page: title, subject, intent, facts line, labelled blocks. |
| 20 | Session details | [Details.dc.html](boards/Details.dc.html) | 26 | Every list in Session details uses the Board's row; weight means running; Session info's rows. |
| 21 | The Board at the largest text size | [BoardLargest.dc.html](boards/BoardLargest.dc.html) | 27 | Cards and rows on the Board at the largest accessibility size. |
| 22 | The Board, dark | [BoardDark.dc.html](boards/BoardDark.dc.html) | | Board 16's proposed phones in dark. |
| 23 | Composer and dock, dark | [ComposerDark.dc.html](boards/ComposerDark.dc.html) | | Board 17's proposed phones in dark. |
| 24 | Conversation frame, dark | [FrameDark.dc.html](boards/FrameDark.dc.html) | | Board 18's proposed phones in dark. |
| 25 | Evidence pages, dark | [EvidenceDark.dc.html](boards/EvidenceDark.dc.html) | | Board 19's proposed phones in dark. |
| 26 | Session details, dark | [DetailsDark.dc.html](boards/DetailsDark.dc.html) | | Board 20's proposed phones in dark. |
| 27 | The Board at the largest text size, dark | [BoardLargestDark.dc.html](boards/BoardLargestDark.dc.html) | | Board 21's proposed phones in dark. |
| 28 | The message box at the largest text size | [ComposerLargest.dc.html](boards/ComposerLargest.dc.html) | 29 | Typing at accessibility sizes: two lines of the message stay readable, the box stops at the header, and what gives way, in order. |
| 29 | The message box at the largest text size, dark | [ComposerLargestDark.dc.html](boards/ComposerLargestDark.dc.html) | | Board 28's proposed phones in dark. |
| 30 | Typing in landscape | [ComposerLandscape.dc.html](boards/ComposerLandscape.dc.html) | | The toolbar and heading step aside while typing, for a message and for an answer. |

Boards 9, 10 and 11 are a record of what was weighed. Build from the
others. Each screen board (16 to 21) opens with three panels: what changes
and why, what stays and what data the app may not have, and the decisions
and notes for the implementer. Most scenes on those boards put a screenshot
of the app beside the proposed phone. Seven show a box instead that says
why there is no screenshot: none was taken, or the one taken showed a raw
id, a path from the root of the disk, or a row mid-swipe.

## Foundations

The values here come from board 2, from board 15, and from the stylesheet
shared by boards 15 to 30 ([src/shared.css](src/shared.css)). Code symbols
are in [Theme.swift](../Packages/EvenerUI/Sources/EvenerDesign/Theme.swift),
[TextStyle.swift](../Packages/EvenerUI/Sources/EvenerDesign/TextStyle.swift),
[Layout.swift](../Packages/EvenerUI/Sources/EvenerDesign/Layout.swift),
[StatusMark.swift](../Packages/EvenerUI/Sources/EvenerDesign/StatusMark.swift),
[Surfaces.swift](../Packages/EvenerUI/Sources/EvenerDesign/Surfaces.swift)
and [Buttons.swift](../Packages/EvenerUI/Sources/EvenerDesign/Buttons.swift).

### Colour roles

Ink carries everything by default. Red is a failure: never a background,
never a second line, and always with its shape (the diamond). A section
label is never red. Amber is a concern or a decision. Green is only the
working ring. Indigo is only action: the person's bubble, a primary button,
and links. The one other place indigo appears is Find's current match,
which sits on the accent fill on the page surface (board 15). There are no
tinted row titles and no coloured glyphs.

In code, `Theme` holds the page and ink colours, and each `Signal` has a
`mark` colour for its shape and an `ink` colour for its words.

| Board property | Light | Dark | Role on the boards | `EvenerDesign` |
|---|---|---|---|---|
| `--paper` | `#F6F7F9` | `#111214` | The page. Rows sit straight on it. | `Theme.paper` (same) |
| `--raised` | `#FFFFFF` | `#1D2025` | A card. | `Theme.raised` (same) |
| `--inset` | `#F2F4F7` | `#191C21` | A block: what a machine wrote. | `Theme.inset` (same) |
| `--wash` | `#E7EAEF` | `#252931` | The fill of a control you can press, and a selected row. | `Theme.wash` (same) |
| `--hair` | `#D5D9E0` | `#333842` | Hairlines, a card's edge. | `Theme.hairline` (same) |
| `--edge` | `#A7AEBA` | `#4C535F` | A field's outline, the sheet grabber. | `Theme.edge` (same) |
| `--ink` | `#1A1D23` | `#F1F3F6` | Replies, names, code. | `Theme.ink` (same) |
| `--ink2` | `#555B66` | `#B2B7C0` | Quiet notes, asides, a row's words. | `Theme.inkSecondary` (same) |
| `--ink3` | `#5C626D` | `#9AA1AC` | Labels, chevrons, glyphs, output lines under a link row. | `Theme.inkTertiary` (same) |
| `--accent` | `#4F5BF5` | `#8A96FF` | A primary button, the current match in Find. | `Theme.accent` (same) |
| `--onaccent` | `#FFFFFF` | `#111214` | Words on the accent fill. | `Theme.onAccent` (same) |
| `--link` | `#3A44D6` | `#96A1FF` | Links. | `Theme.accentInk` (same) |
| bubble fill | `#4F5BF5` | `#4F5BF5` | The person's message bubble, with white words. | `Theme.accentFill` (same), `Theme.onFill` |
| `--amber` | `#F59E0B` | `#F68F3C` | The needs-you dot. | `Signal.needsYou.mark` (same) |
| `--rim` | `#B36C00` | `#F68F3C` | The needs-you dot's rim. | `Signal.needsYouRim` (same, internal) |
| `--amberink` | `#9C4908` | `#F68F3C` | Amber words: a warning, a card's state word. | `Signal.needsYou.ink` (same) |
| `--green` | `#189A4D` | `#3DBB72` | The working ring and the pulse trace. | `Signal.working.mark` (same) |
| `--red` | `#E3474C` | `#EE5C61` | The failed diamond. | `Signal.failed.mark` (same) |
| `--redink` | `#BD1B21` | `#F17478` | Red words: "failed", "exit 1", "Job failed". | `Signal.failed.ink` (same) |
| `--add` | `#DCEFE4` | `#16261B` | Behind an added diff line. | `Theme.diffAdded` (same) |
| `--del` | `#F3DFE8` | `#261722` | Behind a removed diff line. | `Theme.diffRemoved` (same) |
| `--sel` | `#B1C2FF` | `#454C74` | Behind a matched word. | `Theme.selection` (same) |
| `--glass` | `rgba(255,255,255,.82)` | `rgba(37,41,49,.86)` | What floats over scrolling content. | Not a colour in code: the system's Liquid Glass (`glassEffect`) in `ComposerCapsule`, `AlertBanner` and `GlassIconButton` |
| `--desk` | `#E9ECF1` | `#060607` | The board's own background behind the phones. | Not an app colour |

`Theme` also carries Increase Contrast variants of most roles, and roles the
boards do not draw: `onInk`, `selectedRow`, `cameraBackdrop`,
`destructiveAction`, `secondaryAction`, each `Signal`'s `tint`, and
`Signal.working.ink` (`#0F6E36` light). The boards draw no green words and no
tinted grounds.

### Type

The face says who wrote it: New York for an agent, SF for the app or the
person, SF Mono for what a machine printed. The size says who it is for: 17
is said to someone, 15 is the work, 13 is a label. Sizes are the iOS
defaults at the Large text size, and every style sits on a Dynamic Type text
style.

| Role | Board token | Face | Text style | Size / leading | Weight | Used for | `EvenerDesign` |
|---|---|---|---|---|---|---|---|
| Voice | `prose` | New York | body | 17 / 25.5 | regular | Replies, quiet notes, question prompts. Ink for a reply, `inkSecondary` for a quiet note. | `TextStyle.prose` (same) |
| Aside | `aside` | New York | subheadline | 15 / 21 | regular; italic on a one-line label | An agent's words not addressed to the person: thoughts, intents, reports between agents, notes. | `TextStyle.aside` (regular, 1.4 leading; no italic variant). `TextStyle.rowAside` sets New York on a row's 20 pt line. |
| Person | `message` | SF | body | 17 / 23.5 | regular | What the person wrote: bubbles, the composer. | `TextStyle.message` (same) |
| Row | `row` | SF | subheadline | 15 / 20 | regular | The app's words on a row. Event words in `inkSecondary`, names in `ink`. | `TextStyle.row` (same) |
| Row, strong | `state` | SF | subheadline | 15 / 20 | semibold | The state word that heads a card. Nowhere else in the transcript. | `TextStyle.state` (sets no leading) |
| Label | `caption` | SF, tabular digits | footnote | 13 / 18 | regular; semibold for a field name | Times, counts, field names. Never a sentence. | `TextStyle.caption` (sets no leading) |
| Code | `code` | SF Mono | footnote | 13 / 19.5 | regular | Paths, commands, output, diffs. Follows the code size. | `TextStyle.code` (same) |
| Chevron | `mark` | SF Symbols | footnote | 13 | semibold | Every chevron and row glyph, so it scales with the words beside it. | `TextStyle.mark` (same) |

Titles and labels (board 15):

| Where | Style | `EvenerDesign` |
|---|---|---|
| The hub's name on the Board | New York 34 bold | `TextStyle.largeTitle` |
| A session's or agent's name over its conversation, and on Session info | New York 22 bold; over the conversation, "up to two lines" (board 18) | `TextStyle.heading1`; `ConversationTitle` sets it with `lineLimit(2)` |
| A section of the Board; an empty state's title | New York 20 semibold | `TextStyle.sectionTitle` |
| A page reached by Back; a section of a sheet | The system's inline title, SF 17 semibold. Never a second line under it. | The system's |
| A label over a group inside a page (Output, Activity, Workspace) | SF 13 semibold, secondary ink. Never coloured. | `TextStyle.groupLabel`; in Session details `GroupLabel`, a VoiceOver heading unless `isHeading: false` (a goal's status beside its label) |

New York is for a name someone gave something, at the top of the screen
that is about it. SF is for the app naming its own pages. Headings inside a
reply keep `heading1` to `heading4`.

`SectionHeader` takes an optional count. Board 16 shows no count on the
Board's section headers, because the jump strip carries the counts; search
results keep theirs.

At the default text size the boards use only six sizes: 34, 22, 20, 17, 15
and 13. Board 2 removes five older settings from the transcript: SF at 12
and 11, SF Mono at 12, New York at 13, and SF at 17 for words an agent
wrote.

### Space

Space comes in seven steps. From 4 up they follow a 4 pt grid; the
smallest step is 2.

| Step | Points | Used for | `EvenerDesign` |
|---|---|---|---|
| xxs | 2 | Between the lines of one row (board 15) | `Space.xxs` |
| xs | 4 | Under a section title; between a label and its value (board 15); prose to a row (board 2) | `Space.xs` |
| s | 8 | Between the parts of a card; between cards in the dock; between a mark and words (board 15) | `Space.s` |
| m | 12 | Above and below a row's words; between two buttons (board 15) | `Space.m` |
| l | 16 | The inside of a card, on all four sides (board 15) | `Space.l` |
| xl | 24 | Above a section title (board 15); above a person's message, a time marker, or a new turn's prose (board 2) | `Space.xl` |
| xxl | 32 | Between an empty state and the next group (board 15); a change of day, the unread divider (board 2) | `Space.xxl` |

Board 2 says every step scales with body text and takes the Compact spacing
multiplier. In code `Space` holds fixed numbers.

The inside of a card and the page margin are both 16, but they are
separate measures that may change apart, so each has its own name:
`Space.l` for the card, `Metrics.pageMargin` for the page.

### Fixed measures

What is said starts at the voice edge: prose, headings, markers, cards.
Every row's words, and everything a row opens, start at the work edge (also
called the text edge). The mark column holds at most one mark, a tool glyph
or a status mark, and a mark never pushes words sideways.

| Measure | Board | `EvenerDesign` |
|---|---|---|
| Voice edge, page margin | 16 | `Metrics.pageMargin` 16 |
| Work edge, row text inset | 36, and 44 at the largest text size (board 13) | `Metrics.rowTextInset` 36 |
| Mark column | 20, grows with the text to 28 | `MarkColumn.width` 20, capped at 28 |
| Box a glyph stands in | 14, grows to 20 | `MarkColumn.markSide` 14, capped at 20 |
| Trailing edge | 16. A link chevron's right side sits on it. | Not named (`MarkedRow` pads its trailing edge by `Metrics.pageMargin`) |
| A row's slot | 44 at the default size: 12 + a 20 pt line + 12. Its height follows the lines as they grow or wrap (board 13). | `Metrics.rowLineInset` 12 above and below; `TextStyle.row` line 20 |
| Smallest tap target | 44 | `Metrics.minimumTarget` 44 |
| Room ahead of a bubble | 44 | `BubbleMetrics.leadingRoom` 44 (private to `EvenerUI`'s `MessageBubbles.swift`) |

Board 2 removes three older indents: `Metrics.listMemberIndent` (14),
`StepColumn` (16 + 6), and a 21 pt mark shift. None of them is in
`EvenerDesign`.

Vertical rhythm in the transcript (board 2):

| Between | Value | Why |
|---|---|---|
| Row and row | 0 | Slots touch; the slot's own 12 + 12 is the air. |
| Prose and a row | 4 (`xs`) | With the slot's padding it reads as 16. |
| What a row opens | Starts 4 under the line, ends 12 above the next slot | The opened part belongs to its line. |
| Turn and turn | 24 (`xl`) | Above a person's message, a time marker, or a new turn's prose, measured from words to words: a row on one side supplies 12 of it with its slot. Between two rows it is a gap of 12 between their slots, so a new turn's first row has its words 36 from the words above, where rows of one turn are 24 apart. |
| A change of day, the unread divider | 32 (`xxl`) | The only larger break. |

Markers (board 4): a time has 24 above and 8 below; a
change of day or the unread line has 32 above; a turn's numbers sit 8 under
the turn's last line, and the numbers of a turn that shows nothing else have
a turn's gap above: 12 under the slot of a row, 24 under anything else; a
bubble's own caption sits 4 under the bubble at the trailing edge. Markdown
spacing inside a reply is not set by the boards.

### Radius

All corners are continuous. A shape inside a card uses block or chip, never
the card's own 22.

| Step | Points | Used for | `EvenerDesign` |
|---|---|---|---|
| chip | 8 | Attachment chips and thumbnails, small tags inside a line (board 15) | `Radius.chip` |
| block | 12 | Code, diff and output blocks, images, option rows, a field, a selected row's wash (board 15); an opened row (board 2) | `Radius.block` |
| bubble | 20 | Message bubbles | `Radius.bubble` |
| surface | 22 | Cards, banners, dock cards, the composer (boards 2, 15 and 17) | `Radius.surface` |
| capsule | | "Every button, the liveness line, Jump to latest, Needs you: what floats and stays one line high" (board 15) | `Capsule()` in `InkButtonStyle` and `QuietButtonStyle`; `Circle()` in the round buttons |

Board 17 calls the composer "the one glass capsule" by name, and says "The
capsule's corner is Radius.surface". At rest the composer is 44 pt tall, so
22 draws a capsule; the corner stays 22 as the field grows.

Code outside the `Radius` scale still sets corners as numbers: see [Where
the code differs](#where-the-code-differs).

### Surfaces

Five surfaces, each with one job (board 15). No card sits inside a card.

| Surface | Job | `EvenerDesign` |
|---|---|---|
| Paper | The page. Rows sit straight on it, split by a hairline that starts at the text edge. Lists get no cards and no grouped ground. | `Theme.paper` |
| Raised | A card: something you act on. Hairline edge, `surface` radius, 16 inside. | `Theme.raised`; `NeedsYouCard` |
| Inset | A block: what a machine wrote. `block` radius. It can sit on paper or in a card. | `Theme.inset`; `BlockSurface` |
| Wash | The fill of a control you can press: a quiet button, an option row, a chip, a selected row. | `Theme.wash` |
| Glass | Only what floats over content that scrolls: toolbar buttons, the composer, the liveness capsule, Jump to latest, Needs you, the Find bar. Nothing that scrolls with the page is glass. | The system's `glassEffect` |

The boards add no control the system does not have: sheets, menus, swipe
actions, pickers and search fields stay the system's.

### Status marks and glyphs

A status mark says what state a thing is in. Each has its own shape, so the
marks read apart without colour. The mark column holds one mark. When a row
could carry several, the first that applies wins: failed, needs you,
working, unread, then the row's glyph.

| Mark | Means | Board drawing | `EvenerDesign` |
|---|---|---|---|
| Red diamond | Failed | A 9 pt square turned 45°, corner 1.5, `--red`; 16 pt at the largest size | `StatusMark(.failed)`: square of 0.68 × the mark's side, corner 0.16 × its edge |
| Amber dot | Needs you: a question, an approval, a warning, a report with concerns | 11 pt circle, `--amber`, 1 pt `--rim` inside; 20 pt at the largest size | `StatusMark(.needsYou)`: circle inset 11.5% from a 13 pt side, rim 0.07 × side |
| Green ring | Working | 11 pt ring, 1.8 pt stroke, track at 30% of `--green`, a green arc; 3 pt stroke and 20 pt at the largest size | `StatusMark(.working)`: 13 pt side, stroke 0.155 × side, track at 30%, arc of 0.3 turn, one turn in 2.4 s, still under Reduce Motion |
| Ink dot | Unread | 8 pt circle, `--ink`; 20 pt at the largest size | `UnreadDot`: 8 pt, capped at 12 |
| Empty, half and filled circles | A task's state (Session details) | 13 pt circles, 1.6 pt `--ink2` stroke | Not in `EvenerDesign`. `TaskRow` (`EvenerUI`'s `Overview/OverviewTasks.swift`) sets SF Symbols in `MarkColumn.glyphFont` |
| Tool glyph | The kind of tool call | 14 pt box in `inkTertiary`, masking the group rail behind it; 20 pt at the largest size | `MarkColumn.glyphFont`, sized to `MarkColumn.markSide` |

`StatusMark` is 13 pt at the default text size and stops at 20.

A task's mark stops at 20 pt at accessibility sizes like every mark, so
task titles keep the same text edge as every other section (board 20).

Every tool call has a glyph, from the app's set (board 4 counts nineteen),
including starting an agent and sending a message. Rows that report (a job
finished, a watch matched, an agent reported or finished, hook and goal
notices) are not calls and have none. The line that names the tool, one
tap deeper, has none either. A failed diamond or a working ring takes the
glyph's place.

Only three things move: the working ring, the pulse trace (`PulseTrace`, at
the end of a working row's title line on the Board) and the streaming caret
(`StreamingCaret`). All three stop under Reduce Motion.

### The transcript's rows

Everything in a conversation that is not a chat message is one of five row
types (board 3):

- **Fold row:** what the agent thought or did, or a notice with more to
  say. One line; at accessibility sizes its words wrap to three lines
  before they truncate (board 13).
- **Plain row:** same slot and type as a fold row, no chevron.
- **Link row:** what happened, then the name. One tap, one destination.
- **Marker:** on the voice edge. It is not a row and takes no slot. Markers
  are the only lines in the list that stand on their own at 13 pt; other
  13 pt text (`caption`, `code`) sits inside an opened row or a card. A
  turn's numbers are a marker too.
- **Card:** the only container. It exists while something needs the
  person, then leaves a row behind.

"A stretch is the work between two things the agent said, inside one turn.
Steps, thoughts and mid-turn notices (hook context, nudges, reminders)
belong to it" (board 12), and so do notes handed over. A message to an
agent is a call like any other: a link row inside its stretch, and
counted. "What ends a stretch: the agent's words, a card, a started
agent's row, a row that reports (job, watch, agent), or the end of the
turn" (board 12). Those stay outside the fold, so a report's link row is
never folded away and the calls on either side of it make two stretches.
In code `arrangedRows` (`TranscriptBlocks.swift`) draws the same lines.
Its count line reads "3 actions", with "· 1 failed"
when something failed. Tool calls, hook results and notes handed over are
counted; thoughts, nudges and reminders sit inside uncounted. The count
covers only the rows the stretch opens to at the current level. Chat hides
hook context and handed-over notes, so at Chat they are not counted. A
failed hook is shown and counted at every level. Members stay on the work
edge, joined by a one-hairline **rail** in the mark column. A fold never
hides a failure: the diamond and the failure count come up to the count line. A
running call is in the list from its start, with the working ring, in start
order.

The event words of a row ("Job finished", "Agent reported") never truncate.
An intent is one line, cut at the tail (at accessibility sizes, three
lines; board 13). A path is cut in the middle,
keeping the file name. A job's name and an output line are cut at the tail.
A thought's token count never truncates; its words give way first.

### The list row

The Board, search, and every list in Session details use one row (board
15). It is board 2's row with a title line.

- The mark at 16, the words at 36, the trailing end at 16.
- Lines: a title in `message`, or `rowTitle` when the thing is live, unread
  or needs the person. Then one line in `supporting` and one in `caption`.
  A Recent row's preview of the last reply keeps two supporting lines,
  also at the largest text size (boards 16 and 21).
- A running agent that has gone quiet keeps its quiet line ("Quiet for
  3m") under the description, as the row's caption line (board 20).
- The lines' leading, from `shared.css`: the title 17 on 22, the
  supporting line 15 on 20, the caption 13 on 18.
- The trailing end of the title line holds one short fact in `caption`: an
  age, a count, a state.
- Height: 12 above and below the words, 2 between lines, never under 44.
- No icon inside the words. A glyph goes in the mark column or nowhere.
- On the Board, the density setting makes the space above and below a row
  12 or 8 (board 16).

In code `MarkedRow` places a mark and content this way. The lines are not
named in `EvenerDesign`, and `TextStyle.rowTitle` and `TextStyle.supporting`
set no leading. Session details lays them out in `OverviewRowLines`
(`EvenerUI`'s `Overview/OverviewParts.swift`).

### End-of-row marks

Every end-of-row mark is at the size of `TextStyle.mark` and none is accent
blue: a mark says what a tap does, and the row is the control. Board 15
sets every mark in tertiary ink.

| Mark | Where | Promises | Symbol | `EvenerDesign` |
|---|---|---|---|---|
| Chevron after the words | In the line of text, so it wraps and truncates with the words | Opens here | `chevron.forward` | `TextStyle.mark` |
| The same chevron turned down | In the same place | Open; tap to close | | `TextStyle.mark` |
| Chevron at the trailing edge | On the first line, at the trailing edge | Goes to another page. One destination per row. | `chevron.forward` | `TextStyle.mark`. `NeedsYouCard` draws its chevron in `.caption` semibold. |
| Arrow up and to the right | Trailing edge | Leaves Evener: Safari, another app | `arrow.up.right` | Not in `EvenerDesign` |
| Up-down chevron after a value | After the value | Picks a value in place | `chevron.up.chevron.down` | Not in `EvenerDesign` |
| Down chevron after a title | After the title | The title is a menu. Only the hub's name and an agent's name draw it. | | Not in `EvenerDesign` |
| No chevron | | Nothing more to show. The row is not a button. | | |

A session row on the Board has no chevron: every row there opens its
session. A fold row's words are in secondary ink and its chevron in
tertiary ink. The fold rows boards 16, 19 and 20 add ("Archived sessions",
project rows, "1 finished agent", "Arguments") follow the same rule: "The
words are in secondary ink and the chevron in tertiary."

### Hairlines

A hairline is one pixel in `Theme.hairline` (`Hairline`). Between list rows
it runs from the text edge to the trailing edge, with none above the first
row or under the last (`RowSeparator` starts at `Metrics.rowTextInset`, so
a mark is never underlined). Session details' lists are the system's list:
`overviewRow(textInset:)` starts a row's separator at its text edge, and
`overviewSection()` hides the lines above a section's first row and under
its last. A card has a hairline edge. A stretch's rail is
one hairline in the mark column. The Board's jump strip sits between two
hairlines.

### Cards and rows

A card is for something you act on. In a conversation there are three: a
question, an approval, and a failed turn that can be retried. On the Board,
a failure with Retry and the notification offer are cards. Questions and
approvals in Needs you are rows. Such a row leaves the question's words out
by choice: the Board says which session needs you, and the question is
read where it is answered. The data is there (`BoardRow.question`,
`BoardRow.approval`), so quoting it is a design change (board 16).
Everything else is a row.

A card is raised, with a hairline edge, `surface` radius, 16 inside and 8
between its parts. It sits on the voice edge and opens with a state word in
`state` style and signal ink, beside its status mark. Two cards in a row
keep 8 between them; a card and a row keep the row's own 12. When a card
resolves it leaves a row: an answered question leaves a fold row, an
approval leaves a plain row ("Allowed once · …/billing/v2/invoice.proto"),
and a failed turn leaves a fold row with the diamond.

In code `NeedsYouCard` is the card: raised, a 1 pt hairline edge,
`Metrics.surfaceCorner`, 16 inside, the mark and state word 7 apart, 8
between its header lines and 14 above its actions.

### Inset blocks

What a machine wrote sits in an inset block: `Theme.inset`, `block` radius,
10 above and below and 12 at the sides (`shared.css`). What a long line does
depends on where the block is shown. The block renderers (`MonospacedLines`
in `CodeBlockView.swift`, `DiffView`, `MarkdownTableView`) read the
environment value `wrapsToolContent` (`BlockSurface.swift`): where it is
false a line scrolls sideways, where it is true the line wraps.

- A reply: code and diff blocks keep how they are drawn today (board 14
  lists "Your messages, replies, Markdown and code blocks" as not changed),
  and a long line scrolls sideways.
- An opened tool call's preview: code, diffs and command output are set in
  `code` and cut at the edge, one line each: "code lines are cut at the
  edge and no longer wrap" (board 14). `CallPreviewLinesView` cuts them
  itself and does not read `wrapsToolContent`. Arguments wrap, and a prose
  result is inline Markdown capped at three lines.
- An error's text in an opened call: set in `code`, and "wraps" (board 3).
  Windowing limits how many lines show, not how a long line is drawn.
- An evidence page (board 19): the lines of code, diff and command output
  blocks wrap (`EvidenceView.swift` sets `wrapsToolContent`). The board does
  not rule on a long line; it says only that "here nothing is cut", about
  the lines shown. A diff's header is the exception: its path stays on one
  line and is cut at the front (`BlockLabel`, `BlockSurface.swift`), as it
  is in a reply. The board does not rule on this.

An opened step is one block holding the call's line (kind, target, a file
name in link ink), a short preview, and a "Full details" link row that goes
to the evidence page. The preview stops at six lines and says how many more
("· 1 more line"). Output keeps its last three lines when it is cut. A
result that is prose previews up to three wrapped lines. A patch shows a
diff, and where it touches several files each file's path is one quiet line
between them, with no patch markers.

On an evidence page (board 19), the transcript's line window does not
apply: "The six-line windows are the transcript's; here nothing is cut."
Code, diffs, command output and search results show every line
(`blocksShowEveryLine`, set by `EvidenceView.swift`). Some cuts hold, and
the board does not rule on them. A diff header's path is cut at the front
when it is too long for the line. The "Submitted source" of a file write
shows its first 8,000 characters and says so (`EvidenceBody.swift`). A
working file's text shows its first 512 KB and says so
(`WorkingFileView.swift`).

Two views draw blocks in code. The block a call opens in the transcript is
`BlockUnderRow` in `EvenerUI`'s `Transcript/RowSlot.swift`: `Theme.inset`,
corner 12, 12 at the sides (`Space.m`). Code, diffs and output inside a
reply or on an evidence page sit in `BlockSurface`
(`Markdown/BlockSurface.swift`): `Theme.inset`, corner 12, 14 at the sides,
12 at the top when it has no header, with a copy control and a control that
shows the rest.

### Folds

A tap opens the one row tapped, one step deeper, and never opens or closes
another. Closing a stretch keeps what was open inside it. What the person
opened stays open per conversation on the phone, across leaving, reopening
and a relaunch. A warning the app cannot place in a turn may be folded again
on return. Each notice folds alone. Only a level change made on the phone
resets what is open.

A long notice has the sent message's menu on touch and hold, folded or
opened: Quote in reply, Select text…, Copy, Share. Copy takes the whole
notice, and Select text… opens the sheet where any range can be picked
(board 3). In a read-only transcript of another agent, notices and messages
offer Select text…, Copy and Share, and neither the menu nor the sheet has
Quote in reply: there is no draft to quote into. A tap still folds and opens
the notice.

The taps are: a stretch's count line opens to its intents; an intent opens
its tool call and body together; the "Full details" row opens the evidence
page. The intent row is the step's one fold control, and a file's name
opens the working file. A thought folded shows the hub's preview, else its
last line with words, in italic
New York with its estimated token count ("· ~20 tokens"). Opened, or
before its body has loaded, its line reads "Thought · ~20 tokens", so no
words are shown twice. A thought still being written shows its opening words
where recorded thinking is on, and otherwise that same line without words.

A fold on another page ("Arguments", "Result details", "1 finished agent")
takes the same chevron after the words, at the text edge.

### How the levels work

The level sets how a stretch arrives (board 8):

| Level | A stretch arrives as |
|---|---|
| Chat | Its count line, closed |
| Intent | Its intents |
| Tools | Each intent with its tool call |
| Activity | Each step opened: its call and preview |
| Full | The same, with thoughts opened |
| Custom | What its five switches say |

Custom's switches are rungs of the same ladder: Tool calls is on at Tools,
Activity and Full; Expand tool details at Activity and Full; Reasoning and
Open thinking at Full (board 12). From where a stretch arrives, a tap takes
one row one step deeper.

### Buttons

| Button | Look | When | `EvenerDesign` |
|---|---|---|---|
| Primary | Accent fill, `onAccent` words | It answers something that is waiting: Allow once, Send answer, Retry, New session on an empty Board. One per surface. | `.ink` (`InkButtonStyle`) |
| Quiet | Wash fill, ink words | Everything else, offers included: Deny, Steer now, Turn on notifications | `.quiet` (`QuietButtonStyle`) |
| Option | A full-width row on wash at `block` radius; its mark lines up with the first line of its words | Picking one answer | `.option` (`OptionButtonStyle`, `Radius.block`, 12 at the sides) |

All three are 44 pt high (board 15), and 44 is their least height. Primary
and quiet are capsules that hug their words, 20 at the sides. At
accessibility sizes they take the full width and may wrap, and a wrapped
button grows to hold its lines (board 21; `shared.css` sets its height to
`auto` with a minimum). In code the button face sets
`minHeight: Metrics.minimumTarget`. Two buttons side by side sit at the
trailing end, the primary last; at the largest sizes they stack full
width, the primary first. There is no red button. Destructive actions,
"such as removing a hub or force-stopping a daemon, live in menus, swipe
actions and dialogs, which are the system's and already red" (board 15).
"Stopping a running turn is not one of those. Stop keeps its place in the
composer's disc, one tap away, and in the separate cases board 17 lists"
(board 15); those cases are in [The bottom of a
conversation](#the-bottom-of-a-conversation). No button is drawn as
accent-blue words on the page; words alone that go somewhere are a row with
its mark.

The round buttons are `GlassIconButton` (44 pt glass circle, for controls
that float) and `InkIconButton` (a 34 pt accent disc in a 44 pt target, the
composer's Send and Stop). Both keep their size at every text size and show
the large content viewer on a long press.

### The bottom of a conversation

From the bottom edge up (board 15):

1. The composer.
2. Queued messages, each a dock card, oldest at the top. "They stay here
   under a waiting card."
3. What floats: Jump to latest, centred, and Needs you at the trailing edge.
   On glass, 8 above whatever is under them.

A question card or an approval card is not in this stack: "each is the
transcript's last item and scrolls with it" (board 15). "While one waits
the composer is hidden and nothing takes its place, except the separate
Stop board 17 keeps" (board 15). A long question is read by scrolling, and
the answer field and Send rise with the keyboard; the composer stays hidden
until the last question clears (board 17). In code `TranscriptView` places
`TranscriptApproval` and then `QuestionDock` as the last items of the
transcript's own stack.

Jump to latest steps aside while any of the card is on screen, for an
approval and for the question being answered (boards 17 and 18).

With the composer hidden, Send and the Stop in its disc are away while a
decision is up. At an approval card Deny is the way
out, so no separate Stop takes room, and stopping the turn stays two taps
(board 17). A separate Stop stays "wherever it shows today: reading with
Find or in located history (board 18), when the hub cannot take a Deny,
for a decision with no Deny, and where the dock has its own half of a
divided window" (board 17). In Find, Stop "stays reachable as its own
control in the dock, as today, even with an approval waiting" (board 18).

Bars are the system's: the top in `.toolbar` and `safeAreaBar`, the bottom
in the bottom inset. The composer is `ComposerCapsule`: 44 pt at rest, its
corner 22. Board 17 keeps "the six-line cap" on the draft. In code
`DraftField` (in `ComposerBar.swift`) lets the field grow to `mostLines` lines
and then scroll. That is 6 at ordinary sizes and 3 in a short window; 4 and
2 at accessibility sizes; 3 and 1 at the largest accessibility sizes.
Board 13 leaves the composer out; boards 28 to 30 draw it while typing at
accessibility sizes and in landscape.

### Marking a match

| What | Drawn as | `EvenerDesign` |
|---|---|---|
| A match (Find, Find's results, Board search) | The words on the selection ground, ink unchanged | `Theme.selection` |
| The current match | "The words on the accent fill, in onAccent ink. On the page surface only." | `Theme.accent`, `Theme.onAccent` |
| The current match's block | On wash at `block` radius, so the eye finds the paragraph first. "The block marks only the current match." | `Theme.wash` |
| Any match inside a sent message | "Every mark is reversed, as today: the words on onFill in accentFill ink. Light and dark are the same." The current match gets no second colour there; its block marks it. | `Theme.onFill`, `Theme.accentFill` |

The rows quote board 15; board 18 says the same. In code
`SessionMarkdownText` (`SessionMarkdownLinks.swift`) marks a match in the
person's bubble on `Theme.onFill` in `Theme.accentFill`.

Bold is not a match mark: on the Board, bold means unread.

### Where the code differs

These are the differences found so far. A builder who finds another adds
its row. A change that closes one of these differences removes its row in
the same change.

| Board | Code |
|---|---|
| Spacing scales with body text and the Compact multiplier (board 2) | `Space` holds fixed numbers |
| Corners come from the radius scale | Every corner under `ios/Packages/EvenerUI/Sources` set by a number or a constant outside `Radius` (see the next table) |
| The first time marker of a new day has 32 above it (board 2) | It has 24 (`TranscriptBlockView.swift`): the code does not tell it from any other time marker |
| The current match is marked where it stands, on the accent fill in its block on wash | Only a reply's paragraph or heading, and a sent message with its marks reversed, and only up to 480 characters. Anything else shows the match as a `FindPassage` on the accent fill in a wash block. While Find is not stepping, the passage sits beneath the block, which stays as it was with the other matches marked. While Find steps through plain text (a paragraph without links or styling, code, a message without files) the block's text becomes plain-text fragments with the passage between them. A notification always shows `NotificationFindRows`. A sent message over 480 characters gets a passage on the accent fill, not reversed marks. Other matches inside a code block, a table, a call's text and a notification's text are not marked in place, as on main, though Find counts them: `MarkdownRow.marking(_:)` skips code blocks and tables, and `rowContent` (`TranscriptBlockView.swift`) and `NotificationRow`/`FoldedNotice` (`NoticeViews.swift`) never read the query, so each would have to take it |
| A section header shows no count; the jump strip carries them (board 16, which draws no pinned section) | A pinned section's header shows its count (`BoardPinnedSections` in `BoardSections.swift`), because the strip has no place for pinned sections |
| A block is 12 inside at the sides | `BlockSurface` is 14 (`BlockMetrics.inset`) |
| `aside` is italic on a one-line label | `aside` and `rowAside` are regular |
| `state` on a 20 pt line, `caption` on 18; the list row's title on 22 and supporting line on 20; a group label on 18 (`.lab` in `shared.css`) | `state`, `caption`, `rowTitle`, `supporting` and `groupLabel` set no leading |
| A selected row is wash | `Theme.selectedRow` (`#E1E8FF` light, `#2B3041` dark, mixed 20% with paper). [ios/AGENTS.md](../AGENTS.md) "Look" also gives indigo to selection. |
| No warning chip and no tint grounds (board 2) | `SignalChip` and `Signal.tint` |
| Status marks: dot 11, diamond 9 square, ring 11 with 1.8 stroke | `StatusMark` side 13 with proportional shapes (see the marks table) |
| Unread dot 20 at the largest size | `UnreadDot` capped at 12 |
| Card: 8 between its parts, mark and state word 8 apart | `NeedsYouCard`: 14 above its actions, 7 between mark and state word. `DockCardHeader` (question, approval and harness permission cards): 7 between mark and state word. `TranscriptApproval` and `AcpPermissionDock`: 12 between parts |
| One chevron, `TextStyle.mark` | `NeedsYouCard`'s chevron is `.caption` semibold |
| Primary and quiet buttons take the full width at accessibility sizes | The flat button styles hug their label at every size, so a button is full width only where its call site widens the label. Retry on the Board's failed card (`FailedCard` in `BoardDeck.swift`) is one that still hugs |
| A command on a call's line never shows a character that is not in it | A long word in a command can still be hyphenated when it wraps |
| A long notice has the sent message's menu on touch and hold, folded or opened (board 3) | Only a notice that opens in its own line gets it: `FoldedNotice` (`Transcript/NoticeViews.swift`) attaches `messageMenu` only when `NoticeWords.wholeText` is set. Two kinds get none. A notice whose long text opens beneath a short caption (a compaction summary, handed-over notes, a refreshed memory, a hook's output) opens a body with `textSelection(.enabled)` and no menu, so nothing copies the whole notice. A notification row's folded words (`NotificationRow` in `NoticeViews.swift` calls `FoldedNotice` without `wholeText`) have no menu either |
| An opened call's error wraps (board 3) | `CallPreviewLinesView` sets an error one line each, cut at the edge like output (`InlineToolPreview.errorText`) |
| A message to an agent is a link row (board 4) | `AgentLink` covers `delegate` and `delegate_send` only. A call of the retired `job_send_message` is a step that shows its arguments |
| At accessibility sizes a row's words wrap to three lines before they are cut (board 13) | One of the conversation's own rows does when it opens in place or goes somewhere. A link row inside what another row opened, or on another screen, and a row with nothing to open or go to, show all their words (`DestinationRow.nameLines`, and `FoldLine.text` and `PlainNotice` in `Transcript/`) |
| At accessibility sizes each part of a path on a call's line is cut in the middle if it is too long (ruled while building) | `StepInput` (`Transcript/MachineryLines.swift`) wraps a long part by character and cuts nothing |
| Code in an opened call's preview is cut at the edge (board 14) | A fenced block in a preview that is not compact (an outgoing message, a whiteboard note, a `delegate_send` result) goes through `MarkdownView` and wraps, because `ToolPreviewSection` sets `wrapsToolContent` |
| "Open working file, Agent, Identifiers and Open in Safari all use" the quiet link row (board 19) | The Agent row is `AgentTranscriptRows` (`MachineryLines.swift`) inside `DestinationRow`, in `.supporting` style with the name in ink and no hairline from the mark column. It keeps what `EvidenceLinkRow` has no place for: the id beside agents that share a name, the "Show more" row past 20 agents, and the hint that it opens the agent's conversation |
| Identifiers is a link row (board 19) | `IdentifiersFold` (`EvidenceBody.swift`) opens the ids in place under a fold row (`FoldLine`) |
| A message's subject line is its recipient's name, and a message sent with the retired `job_send_message` is a message like any other (board 19) | `CallSubject` (`EvenerCore/Transcript/CallSubject.swift`) names a message's recipient only through the agent `SessionScope.inlineAgents(for:)` resolves for the call. A `delegate_send` that resolves no agent has no subject line and names its recipient as a "To" title in the body (`EvidenceBody.swift`), which may be an id. `ToolSummary` maps only `delegate_send` to `.message`; `job_send_message` falls to `.job(toolName:operation:)` (its `job_` prefix), so its page is titled "Used a tool" and its subject is the raw tool name, though `InlineAgentResolver` resolves its recipient for the Agent row. A job or watch named by an id outside the first page of the session's jobs, agents or watches gets no subject line: the page reads only what the activity store has loaded and asks for no more pages |
| Every page title is a short past-tense phrase (board 19) | A watch call's page is titled by `WatchToolWords.summary(operation:result: nil)` (`Evidence/EvidenceWords.swift`, `Transcript/WatchToolRows.swift`), which words the call as a request: "Inspect watch", "Clear watch", "List watches", "Create watch", "Job watch". The same words title a watch row still running in the transcript |
| Arrow, up-down and title-menu marks | Not in `EvenerDesign` |
| The list row's lines (title, supporting, caption) | `MarkedRow` places mark and content; lines not named |
| Task marks: 13 pt circles with a 1.6 pt `--ink2` stroke | `TaskRow` sets SF Symbols (`circle`, `circle.lefthalf.filled`, `checkmark.circle.fill`, `xmark.circle`) in `MarkColumn.glyphFont`, in ink, tertiary once finished |
| A failed call's result that is not words shows its first three items and says what was left out (board 3) | Its short form can still hide an error nested inside a list item or inside another object: an item with a title shows only its title and status, and a nested object shows its first field and counts the rest (`ToolValueContent`). The whole result is on Full details |
| A Find query with a space matches a line break drawn as a space (board 18) | It does in a step's intent. Inline code in a sent message also draws a line break as a space, and there Find searches the message as written (`TranscriptRow.searchText`) |
| A long code block that holds a match stays in one piece: a match in sight is marked where it is, and one the block cuts off or hides at its side has its line under the block (board 18) | Stepping through matches can split the block and put the found line between its parts (`matchedRow` in `TranscriptView.swift`) |
| Needs you never covers Retry: with the failed turn's card last and the button floating, the transcript ends higher (board 17) | It does while the card is the transcript's last item. With round timings, token counts or estimated cost shown, the failed turn's numbers come under its card, the transcript ends no higher, and the button rests over the card's lower edge (`TranscriptView.swift`) |
| While typing at accessibility sizes, the heading folds into the toolbar, the model has its own line with effort beside +, attachments are 44 pt, and the box stops at the header (board 28) | The heading folds only when reading back or in Find, effort stacks under the model, attachment thumbnails grow to 96, and the box does not measure its room |
| While typing in landscape, the toolbar and heading step aside, and the question card keeps the question, the answer and Next or Send beside it (board 30) | Neither steps aside; the card keeps its options, with Next or Send under them |

Corners set outside the `Radius` scale (every file under
`ios/Packages/EvenerUI/Sources` that sets one by a number, or by a
constant that is not a `Radius` step):

| File | Corner | Board step |
|---|---|---|
| `EvenerDesign/Markdown/BlockSurface.swift` (`BlockSurface.corner`, also used by `MermaidBlockView`) | 12 | block |
| `EvenerDesign/Layout.swift` (`Metrics.surfaceCorner`, used by `Surfaces.swift`, `DockLayout.swift`, `ConnectionState.swift`, `ComparisonCodeView.swift`, `CodeScanner.swift`, `BoardDeck.swift`) | 22 | surface; board 15 replaces it with `Radius.surface` |
| `EvenerDesign/Gallery/GalleryConversation.swift` | 17 | |
| `EvenerDesign/Gallery/GalleryFrameRecorder.swift` | 14 | block, 12 |
| `EvenerDesign/Gallery/GalleryParts.swift` | 12 and 8 | block for the 12 |
| `EvenerDesign/Gallery/GallerySamples.swift` | 21 | |
| `EvenerUI/Composer/AttachmentChips.swift` | 12 | chip, 8 |
| `EvenerUI/Composer/ComposerBar.swift` (the Steer control) | 17 | capsule: board 15 makes Steer a 44 pt quiet button |
| `EvenerUI/Evidence/EvidenceImages.swift` | 12 | block |
| `EvenerUI/Shell/CommandPalette.swift` | 12 | block |
| `EvenerUI/Transcript/MessageBubbles.swift` (`BubbleMetrics.corner`) | 20 | bubble |
| `EvenerUI/Transcript/RowSlot.swift` (`BlockUnderRow`) | 12 | block |
| `EvenerUI/Transcript/TranscriptImages.swift` | 12 | block |
| `EvenerUI/Transcript/TranscriptMeasure.swift` | 14 | block, 12 |

Board 15 moves every literal 14 and 12 to `block` (except the attachment
chip's 12, which becomes `chip`) and the Steer control's 17 to a capsule.
An empty "Board step" means the boards do not name a step for that value.
Corners computed from a size (a capsule from half the height, the status
mark's diamond, the pulse trace's ticks) are left out.

## Largest text sizes

The app draws text and code no larger than iOS accessibility size 3: body 40,
subheadline 36, footnote 33. A person whose iPhone is set to size 4 or 5 sees
size 3. The cap is one constant, `ReadingPreferences.largestSize`
(`EvenerUI/Shell/ReadingPreferences.swift`). Boards 13, 21, 27, 28 and 29
draw that size. Every role follows its text style, so nothing is a special case in
the type. What changes is layout.

- A row's words wrap to three lines before they truncate. The slot keeps 12
  above and below, and its height follows the lines.
- A fold chevron is part of the text run, so it follows the last word onto
  whatever line that is. A link chevron stays at the trailing edge, on the
  first line.
- A folded thought that has preview words shows them, wrapped and cut as a
  step's intent is, with the chevron after them, and leaves its token count
  for the opened line. One with no preview words keeps the word Thought and
  its count.
- Status marks and tool glyphs grow to 20 pt and stop, so the mark column is
  28 and the work edge 44. The voice edge stays 16, and the rail one
  hairline. In code: `MarkColumn` caps at 28 and 20, `StatusMark` at 20,
  and `Metrics.rowLineInset` stays 12.
- Previews keep their line counts: an agent's words three lines, an output
  line one. So under a notification row that goes somewhere, a job's output
  is one line and a concern two. On the Board, the line of what a session is
  doing stays one line and is cut, and a Recent preview keeps two (board 21).
- In a card, buttons stack full width with the primary first, and a path
  breaks at a slash or a dot, never inside a word.
- On the Board, a row gives its width to its title. The age and the pulse
  trace leave the title line and join the row's last line. A title stops at
  three lines on a card and two on a row, then ends in an ellipsis.
- A card's state line holds only the mark and the state word; the project
  and age move to a line under the reason.
- The Board's jump strip becomes one menu, labelled "Sections".
- An empty state scrolls, so its button is always reachable. The
  notification offer has no icon beside its sentence, and its close control
  becomes a second quiet button with words.
- Toolbar buttons keep their 44 pt size; the system shows them large on a
  long press.
- Feature code switches on `dynamicTypeSize.isAccessibilitySize` and sets no
  point sizes.

## Words

- The app says "agent". An evidence page that starts one is titled "Started
  an agent".
- An evidence page's title is a short past-tense phrase: "Ran a command",
  "Sent a message", "Edited a file", "Read a file", "Searched files". A
  tool the app has no page of its own for is titled "Used a tool". Its raw
  name is a machine's word: it goes in the subject line in SF Mono
  (`EvidenceHead`, `EvenerUI/Evidence/EvidenceHead.swift`, which sets the
  subject, the intent in italic and the facts line), never in a title
  (`EvidenceWords.swift`), and only on that page; it never stands in for a
  missing subject on a page whose title says what the call did. The job's
  page is titled "Job log".
- On a watch's details, the "Notifies" row names the session ("This
  session", or its title). A raw reference id is never shown there; if the
  app cannot name the session, the row is left out.
- A path or command on a call's line never shows a character that is not in
  it. A path is cut in the middle, keeping the file name, and wraps at its
  slashes, never inside a name. The file reader's path reads from the
  session's working directory; a file outside it keeps its full path.
- A caption is never a sentence. A row's event words are in secondary ink
  and the name after them in ink: "Job finished Repeat the dead-letter
  tests".
- A failure is one word on the row ("failed", "exit 1", "Job failed") in
  the failed ink, with the diamond. Never a second line.
- A count line reads "N actions", with "· N failed" when something failed.
- A quiet note has no label. "Ended the turn quietly" is a plain row shown
  only when the agent ended its turn with nothing written.
- "Now" and "Next" in a note are labels, with no accent colour.
- Empty-state prose is in SF: the app is speaking. "Nothing needs you." shows
  when nothing does.
- Evidence section names are Output, Results, Assignment, Result, Recorded
  result, Arguments and Error.

## Settled questions

### Decided by Jesse

- The transcript levels stay, and so does everything under Settings,
  Transcript verbosity: Chat, Intent, Tools, Activity, Full, Custom and its
  five switches, the three scopes, "Use mobile default", editing the hub's
  defaults, and Diagnostics.
- The taps are unchanged: actions open to their intents, an intent opens
  its tool call and body together, and the call opens its full details.
- A tap opens the one row tapped.
- At Tools and deeper a stretch keeps its count line, opened.
- A level change made on the phone applies at once and resets every row. It
  is the only thing that resets what was opened.
- A level change from the hub (the Mobile default saved on another device,
  or the first read after connecting) shows at once and resets nothing.
  Whether another device should move this phone's level at all is still
  open.
- A quiet note is drawn as a reply in `inkSecondary`. Full ink is the
  fallback if it reads too faint.
- A failed turn that can be retried is a card with Retry, because retrying
  is an action.
- Tool glyphs stay on step rows, one per tool call. Starting an agent and
  sending a message carry one.
- A hook that added context, a notes hand-over and a failed hook are counted
  members of their stretch. A failed hook counts as a failure on the count
  line.
- "Started agent" keeps its own row: it ends the stretch before it, is not
  counted, and is hidden at Chat unless it failed. "Message to" is a counted
  member of its stretch.
- There is one standard way to go to a job, a watch or an agent, and it is
  one tap.
- An opened call with no file or command to name (an MCP tool, a job call,
  an unknown tool) shows its arguments, capped at a few lines.

The boards give that standard way its form, following Jesse's suggestion
of "a quietish inline row": the link row. Boards 4 and 14 apply it to
"Started agent" and "Message to": each is one link row with a glyph, one
tap to the agent. How the levels behave is in [How the levels
work](#how-the-levels-work).

### Recommended for boards 16 to 21, accepted as a set

The designer recommended these six choices for the screen boards, and
Jesse accepted them together:

- On the Board, questions and approvals in Needs you are rows; a card is
  kept only for a failure's Retry.
- The Board's jump strip counts are SF.
- A queued message shows once, in the dock. There is no copy in the
  transcript.
- Jump to latest sits centred above the composer, with Needs you alone at
  the trailing edge.
- The evidence page for starting an agent reads "Started an agent".
- At the largest text size a title stops at three lines on a card and two on
  a row, then ends in an ellipsis.

### Ruled while building

The builders and the designer made these calls; most are on no board.

- A match in a Board search preview takes primary ink on the selection
  ground, because secondary ink on that ground is under 4.5:1.
- A stretch counts the rows it opens to under the current level and
  settings. A failure is never hidden by a level or setting: "A hook
  failed" stays in its stretch at Chat and counts as a failure.
- A failed or interrupted call's error is windowed like output when opened:
  six lines of text at most, keeping the last three (a long line is not
  counted again), with terminal escapes not
  shown raw. The whole error is on the details page.
- An opened failed call whose result is not all words keeps the last lines of
  its words by that same rule, and puts the result's own top-level `error`,
  `stderr` and `message` fields first, in that order, with the other fields
  after them in their usual order. The details page keeps its usual order.
- A path or command on a call's line never shows a character that is not in
  it.
- An opened call with no target heads its block with the tool's name alone.
- An opened call's short preview of structured arguments or results ends
  with how many items, fields or results it leaves out, in `caption` and
  tertiary ink. It is not a button.
- An opened call that returns images shows them in the block's preview slot,
  above the "Full details" row, with loading and tap-to-zoom.
- At accessibility sizes a path on a call's line is drawn one part per line,
  each cut in the middle if too long, and VoiceOver reads it whole.
- While a failed turn's card is the transcript's last item and Needs you
  floats over the transcript, the transcript ends higher by the button's
  height and its clearance, so the button rests under the card and never on
  Retry.
- At accessibility sizes a count line's parts wrap whole, and a part that
  starts a line has no dot.
- At accessibility sizes a failed step that does not fit one line gives its
  words the whole width, and its failure takes the line under them with no
  dot. It is laid out the same folded and open.
- At accessibility sizes the line that names a file in a patch's preview is
  the file's name alone, wrapped by character. A deleted file's line keeps
  its mark. VoiceOver reads the path, and touch and hold copies it.
- "A hook failed" inside a stretch carries the red diamond and red words.
- When only one section of the Board has anything in it, the jump strip is
  hidden and no count shows: there is nothing to jump between, and the rows
  are there to count.
- In a read-only transcript of another agent, touch and hold on a message
  or a notice offers Select text… beside Copy and Share, with no Quote in
  reply. Board 3 still says "Copy and Share only" there; the code follows
  this ruling until the board is redrawn.

## Changing the design

A change to the look starts on a board. The checked-in boards and sources
change in the same pull request as the code that builds them.

A token is a colour role, a spacing step, a radius or a text style. Every
token a board names lives in `EvenerDesign` from the change that lands the
board, under the board's name, ahead of its first caller. This is the one
exception to the repository's rule that every production symbol needs a
production caller. Marks, glyphs and line metrics that this guide lists as
not in `EvenerDesign` are not tokens under that rule. The tables in this
guide are updated in the same change.

Boards come two ways:

- **Built from sources:** boards 15 to 30. Edit the files in [src/](src/),
  then rebuild and commit the sources and boards together:

  ```sh
  ios/scripts/build-design-boards.py           # rebuild boards 15 to 30
  ios/scripts/build-design-boards.py --check   # write nothing; name each board that differs
  ```

  CI runs the check. `ios/scripts/build-design-boards.py --help` describes
  the source format: the metadata line at the top of each body, the
  fragments a body pulls in as `@@NAME@@`, and the attributes that keep a
  line out of the light or dark copy. The check cannot see a board whose
  source is gone: removing a `*.body.html`, or setting `dark: no`, means
  deleting the built board, or its dark copy, by hand in the same change.
- **Hand-written:** boards 1 to 14 have no sources. Edit the `.dc.html`
  file itself. Boards 5 and 6 are copies of 3 and 4 with the root class
  `sheet L` changed to `sheet D` and the title and heading marked dark;
  make them again after any edit to 3 or 4.

Every board has an entry in [boards/canvas.json](boards/canvas.json): its
file name, a title that starts with the board's number, its place (`x`,
`y`) and size (`w`, `h`) on the canvas, and its place in `order`.
`ios/scripts/build-design-boards.py --check --check-canvas ios/design/boards/canvas.json`
compares the built boards' sizes with it and writes nothing.

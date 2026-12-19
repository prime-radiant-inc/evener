# iPhone transcript row system: implementation plan

**Goal:** Build the row system Jesse approved in round one of the iPhone
redesign (2026-12-17 and 2026-12-18) into the native app's conversation
transcript.

**Design source:** the round-one design canvas (`Compare`, `Foundations`,
`RowsFold`, `RowsLinks`, `Voice`, `State`, `Decided`, `LargestText`) and the
hand-over note that records each ruling in Jesse's words. Both live outside the
repository. Where a sheet and a ruling disagree, the ruling wins. Where the
design is silent, today's behaviour stays.

**Area:** `ios/Packages/EvenerKit/Sources/EvenerCore/Transcript/`,
`ios/Packages/EvenerUI/Sources/EvenerUI/Transcript/`,
`ios/Packages/EvenerUI/Sources/EvenerDesign/` (tokens only), and
`ios/Packages/EvenerUI/Sources/EvenerUI/Evidence/ToolResultContent.swift`.

## Constraints that hold in every slice

- The taps stay as today: "N actions" opens to its intents, an intent opens its
  tool call and body together, one more tap reaches the full details page.
- The levels (Chat, Intent, Tools, Activity, Full, Custom) and everything under
  Settings, Transcript verbosity, stay.
- A level change made on the phone resets every row. One that comes from the
  hub waits until a conversation is next opened.
- Every tool call row keeps its glyph, in the mark column. The set of glyphs
  does not change.
- Text follows the system text styles and the app's reading scale. Colours and
  type come from `EvenerDesign`; no literals in feature code.
- Tests assert behaviour (frames, counts, identifiers, state), never copy.
- Out of scope: other screens, the hub, the web client, and anything that
  needs data the hub does not send (a thought summary, exact token counts, a
  watch's full note once it ages out).

## The row, in numbers

| Thing | Value |
|---|---|
| Voice edge | 16 (`Metrics.pageMargin`): prose, markers, cards |
| Work edge | 36 (`Metrics.rowTextInset`): every row's words and what a row opens |
| Mark column | the 20 between them; holds one glyph, diamond, dot or ring |
| Slot | 12 + one 20 pt line + 12 = 44; rows touch |
| Prose to row, row to prose | 4 |
| Opened part | starts 4 under the line, ends 12 above the next slot |
| Turn to turn | 24; new day and unread line 32 |
| Row words | SF subheadline 15 on 20, `inkSecondary`; names in `ink` |
| Intent, thought opening | New York subheadline italic 15 on 20 |
| Chevron and glyph | SF footnote semibold, `inkTertiary`; glyph in a 14 pt box |
| Group rail | one hairline in the mark column, ending under the last glyph |
| Opened step block | `Theme.inset`, corner 12, starts 8 in from the voice edge |
| Largest text | marks and glyphs stop at 20, so the mark column is 28 |

## Slices

Each slice is one pull request against `main`, built on the one before it.

1. **Row metrics.** One row primitive (mark column, words on the work edge,
   the slot, fold or link chevron) adopted by the count line, steps, thoughts,
   notices and destination rows. Members of a group lose their indent and gain
   the rail. A status mark sits in the mark column and no longer pushes words.
   A failed step is one line: the diamond takes the glyph's place and the row
   says so in one word. Rows are one line at default text sizes. The gap table
   moves to 0, 4, 24 and 32. What shows and what a tap does are unchanged.
2. **The opened step.** One inset block: the call's line (kind, target, file
   name as a link, change counts), a preview that never wraps code, stops at
   six lines and keeps the last three lines of output, then a "Full details"
   row in place of the magnifier button, carrying the facts (lines left, exit
   status and time, error). A patch previews as a diff. An error is code.
3. **Grouping.** A stretch belongs to one turn. It exists from its first
   action at every level, Custom included, closed at Chat and open elsewhere.
   Every hook result (context added, or a failure) and handed-over notes are
   counted members; thoughts, nudges and reminders are members that are not
   counted. A failure inside a stretch, a failed hook included, shows on its
   count line, and so does running work. A running call is listed from its
   start. A failed member is a step like its neighbours.
4. **Notices, link rows, cards, the agent's voice.** Short notices take the
   slot. A long notice folds behind its own first words. A failed hook is red
   with a diamond. A warning is a row with the needs-you dot. Job, watch and
   agent rows hang their one line of output or three lines of report from the
   work edge. A failed turn that can be retried is a card; an older one is a
   row. A quiet note is a reply in secondary ink with its commentary under it,
   at every level. Chat also keeps decisions, warnings and errors. A turn's
   numbers are a marker. Notes are set in the agent's face.
5. **Taps and state.** Starting an agent and messaging one are link rows.
   Notifications delivered together fold alone. Folds persist with the reading
   position across leaving, reopening and a relaunch. Closing a stretch keeps
   what was open inside it. A level change from the hub waits for the next
   open. "Show more" state lives in the model.
6. **Largest text.** At accessibility sizes a row wraps to three lines before
   it cuts, a fold chevron follows the last word, a link chevron stays on the
   first line, a folded thought leaves its token count for the opened line,
   and a card's buttons stack.

## Cleanups carried into later slices

Slice 1's cleanup review found three places where the code works and a
later slice is the right place to reshape it:

- **Slice 2:** an opened call is one block (`blockUnderRow()`), so
  `underRow()` no longer needs to know whether what a row opens starts with
  controls, and its flag is gone. A container that owns a row and what it
  opens would now wrap four callers of two modifiers and delete nothing, so
  it is not built.
- **Slice 4:** `DestinationRow` takes its frame (the transcript's slot, or
  the target of a row inside another row) from its caller, in place of
  `standsAlone`.
- **Slice 6:** a folded thought cuts its words through `FoldLine`'s `kept`,
  in place of its own ladder of cuts. That moves the cut from a word's end to
  the last character that fits, so it is Jesse's call.

## How each slice is checked

- Logic in `EvenerKit` is test-first with Swift Testing, through the demo hub
  and the fixtures (`ios/scripts/test-kit.sh`).
- Layout is test-first with the UI tests in `ios/UITests/TranscriptTests.swift`
  (`ios/scripts/ui-test.sh`): frames and identifiers on the demo's
  `transcript-rows`, `long`, `working` and `failed` sessions.
- After each slice the app runs in `Evener Native Pro` on the demo
  conversation and the same rows as the before captures are captured at the
  default size in light and dark and at the largest accessibility size.

## Judgement calls to report to Jesse

- A stretch whose only actions are hook results or handed-over notes is still
  a group with a count line, because he ruled they are actions.
- Nudges and reminders inside a stretch are not counted, and hook and
  hand-over rows have no glyph. He was told; he has not objected.
- A folded thought dropping its token count at accessibility sizes was drawn
  but never ruled on.
- Secondary ink for quiet notes is a trial; full ink is the fallback.
- The design cuts a folded row's words at one line and is silent on the open
  row. An open row shows all of its words, as every row does today, so a long
  intent can still be read in place.
- A notice with nothing to open is never cut, because there would be no way
  to read the rest.
- Words a row opens start 4 points under the row's line, inside the row's
  44 point slot. The row keeps its whole slot as its tap target, so the top
  8 points of the first opened line toggle the row. An opened call's block
  starts 4 points inside the slot too, and a link on the call's line moves its
  target down by as much, so it keeps a whole 44 point target.
- An opened call whose call failed keeps today's tool name on its line.
- At accessibility text sizes the call's kind, path and counts each take a
  line of their own.
- An opened MCP, unknown or job call shows the arguments its line does not
  give, as main's list under an "Arguments" caption, inside the block between
  the call's line and the result or error (Jesse's ruling).
- A failed call's error is code: up to six lines whole, the last three of a
  longer one, the rest counted on the details row, its escapes drawn.
- At accessibility sizes a patch's per-file lines are cut in their middle
  like any code line, so two long paths with the same ends can read alike;
  open question.
- An opened read no longer has a "Lines N–M" caption; its lines carry their
  numbers.
- A link row with no destination keeps today's two-line name. No hub frame
  reaches that state, so the demo has none.
- A row's chevron follows the app's reading text size, as its words and its
  glyph do.

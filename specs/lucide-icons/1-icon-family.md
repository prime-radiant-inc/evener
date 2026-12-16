# Spec 1: One Lucide icon family for the hub web UI

Every icon the hub web UI draws becomes a [Lucide](https://lucide.dev) glyph,
rendered through `lucide-react`, at one constant optical stroke weight. The
product mark, the Forge brand marks, and the two chart widgets keep their
purpose-built drawings.

## Problem

The hub's ~45 glyphs were drawn one at a time, each on its own 16-unit grid at
a weight between 1.2 and 2.5, three of them already copies of Lucide paths
(`link`, `wrench`, and the composer's arrow). The result is a set that reads
as seven families rather than one: the rail's gear is three strokes heavier
than the chevron beside it, the copy mark is thinner than the close mark on the
same toolbar, and the entity-link glyph that opened this work was purple because
its colour came from the anchor context rather than from the icon.

Lucide is the same visual language the hand drawings were reaching for: a
24-unit grid, `currentColor` stroke, round caps and joins, `fill: none`, and
2/24 of the box as padding. Adopting it makes the family real and makes every
future glyph a name instead of a drawing.

## Current behavior (grounded at origin/main eae01a0e80)

- **`widgets/toolicon/index.tsx`** holds a `PATHS: Record<ToolIconKind, string>`
  table of 25 hand-drawn paths on a 16-unit grid at `strokeWidth="1.75"`,
  default `size={14}`. `link` and `wrench` are already Lucide path data scaled
  from the 24-unit grid.
- **`shell/rail/railIcons.tsx`** exports nine `16x16` glyphs at `strokeWidth
  1.5` through a shared `ICON`/`STROKE` constant; `shell/rail/RailRow.tsx`
  holds a tenth (`WatchGlyph`) on the same contract.
- **`widgets/chevron`**, **`openbutton`** (`OpenIcon`), **`copybutton`**,
  **`dialog/CloseIcon`**, **`sendicon`**, **`steeringglyph`**,
  **`failureglyph`** each draw privately on the 16-unit grid.
- **`panes/session/composer/{SteerIcon,StopIcon,attachments/AttachIcon}`** draw
  on a 14-unit grid at 1.2-1.6 with `styles/actionSymbol.module.css` owning the
  box.
- **`panes/session/{GoalGlyph}`, `panes/session/transcript/messages/{TurnSeparator,UserMessageItem}`,
  `panes/session/transcript/tools/taskCheck`, `panes/doc/DocPane`,
  `panes/settings/sections/hubUpdates`** each draw their own glyph.
- **`docs/web-ui/design-system.md`** documents the action symbols by Apple SF
  Symbol name (`sidebar.leading`, `magnifyingglass`, `gearshape`, `ellipsis`),
  which the web drawings mirror by hand.

## Behavior

### Dependency and rendering

- Add `lucide-react@^1.91.0` (ISC) to `cmd/evener-hub/frontend/package.json`.
  It is tree-shaken per icon; no other icon package is added.
- Each owning widget imports its glyph and renders it with the widget's own
  existing props: `size`, `className`, `style`, `data-*`, `aria-hidden`,
  `focusable="false"`. No new widget and no new barrel export: the widgets that
  own an icon keep owning it, exactly as today.
- `color` continues to come from the consumer's `currentColor`; no icon carries
  a colour literal.

### Stroke weight

One optical weight across the app: **1.5 CSS px**. Lucide states its stroke in
viewBox units, which thins as the box shrinks, so every glyph passes the
nominal width together with `nonScalingStroke`, which puts
`vector-effect="non-scaling-stroke"` on each drawn node. The painted line stays
1.5 px at 12, 14, 18 and 24 px, whether the size comes from the attribute or
from a call site that scales the box in CSS. `absoluteStrokeWidth` cannot
serve here: it divides by the `size` attribute, so a 16 px glyph painted at
18 px through the composer's `.actionSymbol` would render ~1.69 px.
`widgets/internal/iconStroke.ts` holds the one constant and the props every
glyph passes. This is the calibration the current set lacks: the copy mark
paints ~1.0 px and the rail gear ~2.1 px today.

### Mapping

| Surface | Current drawing | Lucide name |
| --- | --- | --- |
| toolicon `terminal` | prompt chevron in a box | `terminal` |
| toolicon `file` | page with a folded corner | `file-text` |
| toolicon `memory` | ribbon | `bookmark` |
| toolicon `edit` | nib | `pencil` |
| toolicon `search` | lens | `search` |
| toolicon `folder` | folder | `folder` |
| toolicon `globe` | globe | `globe` |
| toolicon `link` | chain (already Lucide) | `link` |
| toolicon `ask` | speech bubble with `?` | `message-circle-question` |
| toolicon `tasks` | checklist | `list-checks` |
| toolicon `delegate` | sparkles | `sparkles` |
| toolicon `transcript` | scroll | `scroll-text` |
| toolicon `job` | pulse | `activity` |
| toolicon `send` | paper plane | `send` |
| toolicon `skill` | open book | `book-open` |
| toolicon `fold` | chevrons down-up | `chevrons-down-up` |
| toolicon `person` | bust | `user` |
| toolicon `wrench` | spanner (already Lucide) | `wrench` |
| toolicon `thought` | bulb | `lightbulb` |
| toolicon `check` | tick | `check` |
| toolicon `cross` | cross | `x` |
| toolicon `alert` | warning triangle | `triangle-alert` |
| toolicon `info` | i in a circle | `info` |
| toolicon `mark` | **product mark** | *kept hand-drawn* |
| toolicon `shield` | shield | `shield` |
| rail `HostGlyph` | server rack | `server` |
| rail `GearIcon` | gear | `settings` |
| rail `PlusIcon` | plus | `plus` |
| rail `SearchIcon` | lens | `search` |
| rail `SidebarIcon` | window, leading panel marked | `panel-left` |
| rail `OverviewIcon` | window, trailing panel marked | `panel-right` |
| rail `MoreIcon` | three dots | `ellipsis` |
| rail `TuneIcon` | staggered sliders | `sliders-horizontal` |
| rail `WatchGlyph` | clock | `clock` |
| chevron | four-sided caret | `chevron-{right,down,left,up}` |
| `OpenIcon` (openbutton) | box with out-arrow | `square-arrow-out-up-right` |
| copybutton copy / copied | two sheets / tick | `copy` / `check` |
| `CloseIcon` | cross | `x` |
| `SendIcon` | paper plane | `send` |
| `SteeringGlyph` | hollow diamond | `diamond` |
| `FailureGlyph` | danger cross | `x` |
| `SteerIcon` | steering wheel | `steering-wheel` |
| `StopIcon` | stop octagon | `octagon` |
| `AttachIcon` | paperclip | `paperclip` |
| `GoalGlyph` | flag | `flag` |
| `UserMessageItem` fork | line-and-node fork | `split` |
| `TurnSeparator` duration | small clock | `timer` |
| `taskCheck` | box + state mark | `square`, `square-plus`, `square-check`, `square-x`, `square-arrow-up` |
| `DocPane` share | arrow out of a tray | `upload` |
| `hubUpdates` external arrow | private box-arrow | `square-arrow-out-up-right`, drawn here (`OpenIcon` takes no size; this box is 11 px) |

### Preserved contracts

- `ToolIcon` keeps its `kind`, `size` (default 14), `tone` and test ids; only
  the drawing changes. `PATHS` stops being exported; the kind union stays
  exported and exhaustive.
- `Chevron` keeps `direction`, `size`, `open` (`data-open` + the CSS rotation).
- Every glyph stays decorative: `aria-hidden="true"`, `focusable="false"`, no
  `<title>`, and the surrounding control keeps the only accessible name.
- Every box stays square. The tool and task glyphs render `display: block`; the
  inline glyphs that sat in a line box before (close, open, failure, steering)
  keep their inline box.
- `actionSymbol.module.css` keeps owning the composer glyphs' responsive box.

### Non-goals

- No layout, spacing, or colour-token change.
- No iOS change: SwiftUI keeps SF Symbols.
- `widgets/meter` (ring), `widgets/cadence` (trace ticks) and
  `notifications/favicon.ts` (app mark) are data marks, not icons.
- `panes/session/composer/ForgeMark.tsx` keeps its CC0 Simple Icons brand
  marks: a brand logo must not be redrawn as a generic glyph.
- The `dev/gallery-sections/*` demo marks and the `mark` product drawing stay
  hand-drawn.

## Recovery and preservation

An icon has no stored state and no migration. If a mapping reads wrong in use,
the widget swaps one import for another; nothing else depends on the drawing.
The old hand-drawn paths remain in git history at `eae01a0e80`.

## Test plan

Red first, then green, per surface:

1. `widgets/toolicon/toolicon.test.tsx` — rewrite the geometry assertions to
   the new contract: square box (`width == height`, `viewBox="0 0 24 24"`),
   `size` sets both dimensions, `display: block`, every kind renders a distinct
   non-empty drawing, each kind's `lucide-<name>` is pinned so a transposition
   fails, decorative attributes, `currentColor` stroke and `fill: none` at the
   root, `tone` reported.
2. `panes/session/transcript/tools/taskCheck.test.tsx` — one glyph per task
   state instead of path data, each state's glyph pinned by name.
3. Every owning widget test asserts the literal `stroke-width` of 1.5 and
   `vector-effect="non-scaling-stroke"` on every drawn node, at 12, 14, 16 and
   24 px.
4. Existing `openbutton`, `copybutton`, `chevron`, `steeringglyph`,
   `failureglyph`, `sendicon`, `dialog` tests keep passing unchanged where they
   assert behavior (label, rotation, copied state); update only assertions that
   named the old geometry.
5. `src/styles/icon-family.contract.test.ts` — source-text contract: no
   declared weight other than `ICON_STROKE`, no icon element without the weight
   and the exemption (a spread counts when the object it names carries both),
   no stylesheet stating a stroke width, and no stale allowlist entry.
6. Visual: `make test-web` plus the gallery at `/dev/widgets` photographed at
   1280×900 and 390×844, light and dark, covering the tool glyphs, chevrons,
   send, copy/open/close, failure and steering glyphs.

## Size

~350 production lines across 21 files (mostly one import and one element swap
per glyph, plus rewritten comments), ~200 test lines, ~80 doc lines. One PR.

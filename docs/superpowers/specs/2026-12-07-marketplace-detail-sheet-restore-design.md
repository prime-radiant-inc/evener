# Marketplace and plugin detail sheets: restore the collection-page idiom

Status: Jesse approved the design on 2026-12-08 ("please build it. kill
marketplace segment."). The marketplaces segment dissolves entirely: the
page's segments become Plugins / Directories, marketplace management lives
only behind each Plugins-segment group header's Manage control, and the
catalog browsing lives behind one fold per marketplace. Implementation
proceeds per the implementation plan once written.

## Intent and why

Jesse called the Settings → Marketplaces & Plugins desktop UI clunky and
off-guideline (2026-12-07). The page's own design law
([docs/web-ui/design-system.md §10](../../../web-ui/design-system.md),
"Collection pages: segmented workspaces and detail sheets") says collection
rows are single tappable targets whose details open a right-side detail
sheet that is also the item's editor. That idiom shipped for this page
(MarketplaceSheet in #1021, PluginDetailSheet in #5973) and then two
changes on 2026-11-11 replaced it with inline expansion: #6097 moved
plugin details inline, and #6132 moved marketplace details inline so the
browse catalog could live inside the management body. The merge of browse
and manage into one screen was the right product call; the inline container
is what feels wrong on desktop, where it nests plugin detail inside
marketplace detail inside the settings content column (capped at 44rem)
and displaces the list on every expansion. The 2026-12-07 mockup rounds
(v2-v4, reviewed by Jesse and a design-critic round plus a fresh-model
round) then reshaped the unified screen further: the catalog leaves the
marketplace sheet, the Installed segment becomes Plugins organized by
marketplace, and the separate marketplaces segment dies (Jesse 2026-12-08).
This design keeps the unified screen and moves it back into the sheet the
law specifies, with the catalog browsed through per-marketplace folds.

## Goals

- Each marketplace group header's explicit quiet Manage control opens the
  right-side MarketplaceSheet on desktop and a bottom sheet on mobile; the
  group header is the credentials picker's group-label shape, not a peer
  row, so a marketplace never wears the same frame as its plugins.
- The MarketplaceSheet is the marketplace's editor only: the prefilled
  editor form, the read-only meta table, and one compact action line
  (Refresh left, dangerQuiet Remove right behind its ConfirmDialog), with
  the dirty-gated Save alone in the footer. The catalog is out of the
  sheet.
- Plugin rows (the installed rows and the folded catalog rows) open the
  restored PluginDetailSheet directly over the page; a catalog row is a
  single target with no Install of its own - the one Install lives in
  that sheet's footer in catalog mode, run through the one shared confirm.
- The Plugins segment's list never shifts when a detail opens; the filter
  keeps find-a-plugin working without stacking bodies down one scroll.
- The design-system §10 law, the 2026-09-07 sheet-editor spec, and the
  2026-10-05 upgrade-only-when-an-update-exists rule all hold without
  amendment.

## Non-goals

- The session launcher (spawn pane) is untouched; it has no plugin detail
  surface today.
- The Directories segment (PluginsDirsSection), the add form, the settings
  shell (nav + content, mobile drill-down), and the wire protocol are
  untouched. The SegmentedControl widget is untouched; the page's options
  become Plugins / Directories.
- No new widget and no widget prop change: the locked widget inventory
  covers everything (Sheet, ListRow, Chip, PropertyList, ConfirmDialog,
  FormRow, Input, Switch, StatusDot, Badge, EmptyState, InlineNotice,
  Loader, SegmentedControl, Disclosure). One flagged exception waits on
  Jesse's ruling: PropertyList has no tabular-figures knob for the
  last-updated timestamp, so the value renders sans without tabular
  figures unless he rules the prop in.

## Anti-goals

- No trailing cluster of small action buttons on a row (§10); a catalog row
  is a single target with no Install of its own.
- No third layout idiom: no in-section two-pane master-detail.
- No dialog for editing a field the sheet can show; a dialog stays reserved
  for write-only secret entry and multi-step flows.
- The filter never auto-opens a sheet; segments own their overlays. A fold
  is the only disclosure a row owns (aria-expanded/aria-controls on the
  fold row alone); a sheet opener carries aria-current instead.

## Constraints

- Palette, space, radius, type, shadow, and motion tokens only; color
  literals fail the token-contract test; the attention hues keep their one
  meaning each (danger = destruction only, so the install confirm passes
  `destructive={false}`).
- The settings content column keeps its 44rem measure (shared with the
  transcript, critique finding 8).
- Behavior tests only: no test asserts human-readable copy, labels, or
  error text (docs/developing-evener/testing.md).
- `node scripts/ds-audit.mjs` (run from `cmd/evener-hub/frontend`) counts
  must not rise; Biome runs from `cmd/evener-hub/frontend`, never the repo
  root; `make test-web` and one final `make lint` before pushing.
- OverlayPanel instances stack in DOM order, each traps and restores focus
  down the stack, and its Escape preventDefault keeps the settings pane's
  own document-level Escape handler from closing the pane under an open
  overlay (§10). A sheet that portals must resolve the realm it rendered
  into (ownerDocumentOf/ownerWindowOf), not module-scope globals.

## Approaches

Four were proposed to Jesse on 2026-12-07:

- **A. Restore the detail sheet (picked).** Rows open the MarketplaceSheet;
  catalog first, then the editor form and meta table; quiet actions; the
  plugin rows open the restored PluginDetailSheet, nested over the
  marketplace sheet when browsed from a catalog. Smallest change that
  restores the law; reuses the credentials InstanceSheet pattern exactly.
- **B. Two-pane master-detail inside the section.** List left, persistent
  detail right, desktop only. Reads desktop-native but invents the third
  layout §10 forbids, needs a measure carve-out, and is the heaviest.
- **C. Keep inline, fix the hierarchy.** Quiet the Remove, drop the bottom
  "Hide details", reorder the body tail. A stopgap that leaves the narrow
  column, the list displacement, and the nested depth.
- **D. Search-first install surface.** A flat cross-marketplace result
  list as the primary control, sources below. Reshapes the segment's job
  toward find-and-install; a bigger product decision, and it composes on
  top of A's sheet if taken later.

Jesse picked A. The v2-v4 mockup rounds then reshaped the segment structure
(2026-12-07): the Installed segment becomes Plugins organized by
marketplace, the catalog leaves the sheet into per-marketplace folds, and
the marketplaces segment dissolves (Jesse 2026-12-08: "kill marketplace
segment"), with management behind each group header's Manage control. D
stays open as a possible follow-up direction, not part of this change.

## The design

### What the restored sheets build on

The sheets are new containers around today's maintained content
compositions, not wholesale revivals: the MarketplaceSheet carries the
content today's MarketplaceDetailBody renders (editor form, meta table,
actions) inside the Sheet container - minus the catalog, which moves to the
Plugins segment's folds - and the PluginDetailSheet wraps the shared
content composition in `panes/plugins/PluginDetail.tsx` (chips,
description, contents, metadata rows, controls). The git-revived sheets
are the wiring references only: #1021's MarketplaceSheet for the store
reads by name, the rename re-select, the side and size, the footer, and
the focus root; #5973's PluginDetailSheet for the installed-vs-catalog
mode wiring. #5973's PluginSheet dependency was deleted in #6097 and is
not revived: its job is today's PluginDetail.tsx.

### Plugins segment (organized by marketplace)

The Installed segment becomes Plugins and organizes by marketplace. Each
marketplace is one group:

- **Group header.** The credentials picker's group-label shape
  (`ProviderInstanceGroups.module.css`): caption-semibold marketplace
  name, the source-kind Chip, the mono source label, closed by a rule
  under the line - and the marketplace's management as one explicit quiet
  Manage control at the line's end (Button takes no className, so the
  alignment rides a wrapper). Manage opens the MarketplaceSheet; the
  control carries aria-current while its sheet is open (the sheet restores
  focus to it on dismiss). No marketplace is a peer of its plugins: the
  header is never a framed ListRow.
- **Installed rows.** Flat under the header, no fold: the shared row
  family's installed variant (StatusDot leading, state chips, version +
  contents-counts meta - no marketplace suffix; the group header names it),
  opening the PluginDetailSheet directly.
- **The fold.** One Disclosure row per marketplace holding the
  uninstalled catalog; the fold row owns the disclosure contract
  (aria-expanded, aria-controls). Skipped for a catalog-less marketplace;
  its summary reads "N more from <name>" only when installed rows sit
  above it, else "Catalog (N)" - "more" implies installed siblings. A
  search query expands every fold.
- **The filter.** Matches marketplace names, installed plugin names, and
  the folded catalog's plugin names and categories; the debounced prefetch
  of unsettled catalogs (from today's MarketplacesSection) keeps
  catalog-content matching working behind the folds. A group with a match
  stays and the rest hide; the compact EmptyState renders only when no
  group matches (one shared predicate the groups and the segment agree
  on, so the EmptyState never renders beside a match). Nothing
  auto-opens.
- **Add.** The quiet "+ Add marketplace" control sits compact at the
  segment's bottom (the page column stretches, so the control opts out in
  its own row) and opens the unchanged inline outlined-Card form.

The marketplaces segment, its row list, and the Installed segment's
onBrowse jump into it are gone: catalog browsing lives in the folds. The
page's SegmentedControl options become `Plugins (<installed count>)` /
`Directories`; the segment's count is the installed plugin count, as
today's Installed count is.

### MarketplaceSheet

A new sheet container for the content today's MarketplaceDetailBody
renders minus the catalog, wired per
`git show e235767de7^:cmd/evener-hub/frontend/src/panes/settings/sections/marketplacesPlugins/MarketplaceSheet.tsx`
(the #1021 shape). `Sheet` with
`side={isMobile ? "bottom" : "right"}`, `size="wide"`, title = the
marketplace name, `open` keyed on the page's `selectedMarketplace`,
`onClose` clearing it. Body order:

1. **Editor form.** Prefilled from the store entry, per the 2026-09-07
   spec §3: Name (Input) and the MarketplaceSourceFields group (source
   kind plus the matching field). The git ref stays unexposed in the
   editor (the 2026-09-07 spec's own rule, and
   marketplaceSourceFields.tsx's "the edit form cannot change a ref"):
   Ref / Pinned to stays a read-only meta row, and a source change drops
   the ref and sha pins exactly as marketplaceEdit.ts does today. A
   source-dirty InlineNotice explains that saving re-fetches. The
   canonical-changed conflict keeps its Reload latest / Keep my edits
   InlineNotice actions. There is no Edit toggle: the sheet is the editor.
2. **Meta table.** The PropertyList idiom: install location, Ref or
   Pinned to, last updated; mono values, truncating with ellipsis. The
   timestamp renders sans; tabular figures need a PropertyList knob the
   widget does not have yet (Jesse's ruling pending; the frontend gates
   require asking before any new widget prop).
3. **Divider, then one action line.** Refresh (quiet, disabled while in
   flight) left and Remove as a quiet danger Button right on one compact
   row under the divider (the v3 body stacked one button per line;
   Button takes no className, so the right alignment rides a wrapper
   span), behind its existing ConfirmDialog, nested over the sheet per
   §10's overlay stacking.
4. **Footer.** Save only (primary, dirty-gated, disabled while its RPC
   or the page read is busy), following the credentials InstanceSheet's
   shape.

The sheet reads its entry from the store by name (not a prop snapshot),
so cross-client changes land while it is open; it closes itself when the
entry vanishes (its own Remove completing, or another client's), except
when the disappearance is its own rename landing, where the page
re-selects the new name so the sheet stays open. A failed Remove keeps
sheet and dialog open for retry. There is no "Hide details": the sheet's
Close control, scrim, and Escape own dismissal, and the OverlayPanel
restores focus to the opener - the group header's Manage control.

### PluginDetailSheet (restored, shared)

A new sheet container wrapping the shared content composition in
`panes/plugins/PluginDetail.tsx` (chips, description, contents,
metadata, controls), wired per
`git show 9c33848b52:cmd/evener-hub/frontend/src/panes/settings/sections/marketplacesPlugins/PluginDetailSheet.tsx`
(the #5973 shape): the Contents block (skills, agents, commands, hooks,
MCP servers: Badge count plus names, "+N more" for long
lists), the Version/Marketplace/Source meta rows, the Enabled-by-default
and Auto-upgrade Switch rows that apply immediately, Upgrade offered only
when `updateAvailable` (2026-10-05 decision), Remove behind its
ConfirmDialog in installed mode, Install in catalog mode - the one
Install in the whole flow, since the catalog row carries none of its
own. The installed segment's rows and the folded catalog rows open it
directly over the page (no nesting: the catalog is out of the
marketplace sheet). PluginDetail.tsx drops its inline-body wiring with
this change (the root keydown's handleDetailEscape, the id for
aria-controls, and the "Hide details" action): the Sheet owns dismissal
and focus restoration.

The shared row family (`panes/plugins/PluginRow.tsx`) gets the same
sheet-opener contract as the group header's Manage control: the catalog
and installed row variants drop the inline-disclosure wiring
(`aria-expanded`, `aria-controls` via detailBodyId, and the
handleRowEscape keydown), and a row whose sheet is open carries
`aria-current`. The catalog row drops its single trailing Install
control (the v4 amendment: the row is a single target - a chevron and an
Install on one row that opens a sheet with the same Install is the same
affordance twice on one flow; §10 keeps a row a single target; the one
Install lives in the PluginDetailSheet's footer, run through the one
shared confirm). The Installed chip still rides a catalog row for an
installed-in-catalog plugin. LauncherPluginRow carries none of the
disclosure wiring, so the edit stays contained. The dev gallery renders
the real shared rows and sheet compositions, so it follows the change;
its comparison notes and any smoke tests pinning the old inline contract
or the split catalog row get updated with it.

### State and wiring

`marketplacesPlugins/index.tsx` replaces `expandedMarketplaces: Set<string>`
with `selectedMarketplace: string | null` and `expanded:
PluginDetailTarget | null` with `selectedPlugin: { plugin: string;
marketplace: string } | null`; the fold's open state is per-group local
(a query forces every fold open). Switching segments clears both the
selected marketplace and plugin, the 2026-09-07 spec's rule: this is a
deliberate behavior change, since today's page preserves marketplace
expansions across segment switches (index.tsx's own comment), and the
tests pinning that survival change to pin the clear. The Installed
segment's onBrowse into the marketplaces segment dies with that segment;
the Plugins segment's folds own browsing. The appliedRemovalGuard stays
keyed as today (host + client + publicationVersion; surface-agnostic).
The one install ConfirmDialog moves to the Plugins-segment level (the
catalog left the sheet), keyed on the one pending-install plugin,
carrying `destructive={false}` so the confirm's Install renders primary,
not danger (ConfirmDialog's own doc names plugin Install as the
canonical non-destructive case; its default true painted it red). Escape
unwinds the overlay stack one level at a time.

### Deletions

- `MarketplaceDetailBody.tsx` and `PluginDetailBody.tsx` and their tests
  (measured 443 + 402 and 234 + 636 lines).
- `MarketplacesSection.tsx` and its test: the segment dies (Jesse
  2026-12-08); its filter and debounced catalog prefetch move to the
  Plugins segment's group composition, and its row list goes with the
  segment.
- `panes/plugins/pluginRowFocus.ts` (124 lines) and its remaining call
  sites: the section files and index lose their rehome hooks with the
  inline bodies, PluginDetail.tsx drops handleDetailEscape, and
  PluginRow.tsx drops handleRowEscape and pluginDetailBodyId with the
  disclosure contract. The OverlayPanel FocusScope owns trap and
  restore, and the collapse-rehome cases vanish with the inline bodies.
  pluginRow.test.tsx's pinned disclosure contracts get rewritten for
  the sheet-opener contract, and the tests that pin focus behavior get
  ported to the sheet surfaces where the contract still holds (a
  switch or action disabling the focused control mid-flight inside an
  open sheet).
- The `detail` and `marketplaceBody` indentation rules in
  `marketplacesPlugins.module.css`; `treeChildren` survives for the
  folds' catalog rows. The sheet's layout lives in a new
  `MarketplaceSheet.module.css` composed from the shared surface recipes,
  and the group composition's layout in the section module (the
  credentials picker's spacing steps: space-5 between groups, space-2
  inside one).

### Testing plan

Behavior tests, no copy assertions:

- Group header: the Manage control opens the MarketplaceSheet; the group
  header stays in place while the sheet is open; the Manage control
  carries aria-current while its sheet is open; Escape, scrim, and Close
  dismiss and restore focus to the Manage control.
- Row family: a plugin row whose sheet is open carries aria-current and
  no disclosure attributes; the catalog row renders identity only - a
  whole-button row with no Install control (the single-target contract);
  the dev gallery's smoke tests follow the contract change.
- Sheet lifecycle: Escape, scrim, and Close dismiss and restore focus to
  the opener; a segment switch closes both sheets; the sheet closes when
  its entry vanishes from the store; a rename keeps the sheet open under
  the new name.
- Editor: Save is disabled until dirty; the conflict actions behave as
  today; a failed save keeps the sheet and its form state.
- Remove: confirm-gated; failure keeps sheet and dialog open; success
  closes the sheet.
- Catalog folds: the fold row owns the disclosure contract and toggles
  its catalog rows; a catalog-less marketplace renders no fold; the fold
  summary renders the count semantics; a folded catalog row opens the
  PluginDetailSheet directly over the page; the sheet's footer Install
  runs the one shared confirm, which renders primary (not danger) and
  unwinds to the opener.
- Installed rows: row tap opens the PluginDetailSheet; switches apply
  immediately; Upgrade appears only with updateAvailable; Remove is
  confirm-gated; the row's meta carries no marketplace suffix (the group
  header names it).
- Segment: the options are Plugins / Directories; a segment switch
  closes both sheets (the 2026-09-07 rule) and clears the filter; the
  segment's count is the installed plugin count; the Add control opens
  the add form and lives only on the Plugins segment.
- Filter: marketplace-name, installed-name, and catalog-content matching
  keep their groups visible; the debounced prefetch settles unsettled
  catalogs; a query expands every fold; the EmptyState renders only when
  no group matches; nothing auto-opens.

## Size

Two new sheet containers (~450 to 650 lines combined, with their module
CSS) wrap today's maintained content compositions, guided by the
git-revived wiring references (measured 832 lines: MarketplaceSheet 526,
PluginDetailSheet 306; references only). Deletions measure 1715 lines
(MarketplaceDetailBody 443 + its test 402, PluginDetailBody 234 + its
test 636) plus pluginRowFocus.ts (124), PluginDetail.tsx's inline
wiring, and MarketplacesSection.tsx + its test (measured 16435 + 37312
bytes; the row list dies with the segment while its filter and prefetch
move). The Plugins segment's grouped composition (group header + flat
installed rows + folds + filter + EmptyState gating + Add control) and
the index's segment rewiring add roughly 250 to 400 lines with tests over
the earlier draft's estimate, so the changed surface is about 1900 to
2400 lines including tests. This is over a default bugfix budget because
it is a UI restoration Jesse picked, not a bugfix; the deletions pay for
the new containers and the grouped segment. The implementation plan
carries the exact per-task numbers.

## What is left to the builder

- The exact CSS module structure for the sheet bodies and the group
  composition (compose from the shared surface recipes; tokens only).
- The test file layout and the mapping of each retiring inline-body test
  to its sheet-surface successor.
- Whether `marketplaceEdit.ts`'s draft helpers need a parameter reshuffle
  when the form moves into the sheet footer (they should not; the draft
  baseline/conflict logic is surface-agnostic).
- The PropertyList tabular-figures knob for the timestamp waits on
  Jesse's ruling; until it lands, the value renders sans without tabular
  figures, and no prop is added without his explicit approval.

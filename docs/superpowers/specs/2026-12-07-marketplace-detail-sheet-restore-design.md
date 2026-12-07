# Marketplace and plugin detail sheets: restore the collection-page idiom

Status: design awaiting Jesse's approval. Nothing gets built until he
approves this document.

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
and manage into one screen was the right product call; the inline
container is what feels wrong on desktop, where it nests plugin detail
inside marketplace detail inside the settings content column (capped at
44rem) and displaces the list on every expansion. This design keeps the
unified screen and moves it back into the sheet the law specifies.

## Goals

- Marketplace rows are single tappable targets that open a right-side
  MarketplaceSheet on desktop and a bottom sheet on mobile.
- The MarketplaceSheet carries the whole unified screen: the plugin
  catalog to install from, the prefilled editor form, the read-only meta
  table, and the quiet actions (Refresh, Remove behind its ConfirmDialog).
- Plugin rows (in the catalog and in the installed segment) open the
  restored PluginDetailSheet; a catalog row's sheet stacks over the open
  MarketplaceSheet.
- The marketplace list never shifts when a detail opens; the filter keeps
  find-a-plugin working without stacking bodies down one scroll.
- The design-system §10 law, the 2026-09-07 sheet-editor spec, and the
  2026-10-05 upgrade-only-when-an-update-exists rule all hold without
  amendment.

## Non-goals

- The session launcher (spawn pane) is untouched; it has no plugin detail
  surface today.
- The directories segment, the add form, the segmented control, the
  settings shell (nav + content, mobile drill-down), and the wire protocol
  are untouched.
- No new widget and no widget prop change: the locked widget inventory
  covers everything (Sheet, ListRow, Chip, PropertyList, ConfirmDialog,
  FormRow, Input, Switch, StatusDot, Badge, EmptyState, InlineNotice,
  Loader, SegmentedControl).

## Anti-goals

- No trailing cluster of small action buttons on a row (§10).
- No third layout idiom: no in-section two-pane master-detail.
- No dialog for editing a field the sheet can show; a dialog stays
  reserved for write-only secret entry and multi-step flows.
- The filter never auto-opens a sheet; segments own their overlays.

## Constraints

- Palette, space, radius, type, shadow, and motion tokens only; color
  literals fail the token-contract test; the attention hues keep their one
  meaning each (danger = destruction only).
- The settings content column keeps its 44rem measure (shared with the
  transcript, critique finding 8).
- Behavior tests only: no test asserts human-readable copy, labels, or
  error text (docs/developing-evener/testing.md).
- `node scripts/ds-audit.mjs` (run from `cmd/evener-hub/frontend`)
  counts must not rise; Biome runs from `cmd/evener-hub/frontend`,
  never the repo root; `make test-web` and one final `make lint` before
  pushing.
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

Jesse picked A. D stays open as a possible follow-up direction, not part
of this change.

## The design

### What the restored sheets build on

The sheets are new containers around today's maintained content
compositions, not wholesale revivals: the MarketplaceSheet carries the
content today's MarketplaceDetailBody renders (catalog, editor form,
meta table, actions) inside the Sheet container, and the
PluginDetailSheet wraps the shared content composition in
`panes/plugins/PluginDetail.tsx` (chips, description, contents,
metadata rows, controls). The git-revived sheets are the wiring
references only: #1021's MarketplaceSheet for the store reads by name,
the rename re-select, the side and size, the footer, and the focus
root; #5973's PluginDetailSheet for the installed-vs-catalog mode
wiring. #5973's PluginSheet dependency was deleted in #6097 and is not
revived: its job is today's PluginDetail.tsx.

### Marketplaces segment (the list)

`MarketplacesSection.tsx` renders one ListRow per marketplace: label =
name, chips = the source-kind Chip, meta = the source label, trailing
chevron, one full-width tap target. The row whose sheet is open carries
`aria-current` (ListRow's own selected look; the in-repo precedents are
the settings nav rows in SettingsNav.tsx and the spawn host selection
in SpawnHostSelection.tsx), and rows lose
`aria-expanded`/`aria-controls` because the sheet is an overlay the
row opens, not a disclosure the row owns. Row tap sets the page-level
`selectedMarketplace`.

The filter keeps its current matching (marketplace name, or any plugin in
its catalog) and its debounced prefetch of unsettled catalogs; the list
keeps every marketplace with a match and hides the rest. With the query
set, an open MarketplaceSheet filters its catalog rows by that query (the
same predicate the list uses). Nothing auto-opens: the prefetch exists so
the list can match against catalog contents, and opening a sheet stays a
person's act.

The add form is unchanged: the quiet "+ Add marketplace" button at the
segment's bottom opens the inline outlined-Card form.

### MarketplaceSheet

A new sheet container for the content today's MarketplaceDetailBody
renders, wired per
`git show e235767de7^:cmd/evener-hub/frontend/src/panes/settings/sections/marketplacesPlugins/MarketplaceSheet.tsx`
(the #1021 shape). `Sheet` with
`side={isMobile ? "bottom" : "right"}`, `size="wide"`, title = the
marketplace name, `open` keyed on the page's `selectedMarketplace`,
`onClose` clearing it. Body order keeps #6132's product intent:

1. **Catalog.** The plugin rows in the shared catalog-row composition
   (single tap target; Installed chip or trailing Install button; a row
   tap opens the PluginDetailSheet in catalog mode, stacked over this
   sheet). The lazy browse cache, its Loader while loading, its
   InlineNotice on browse failure, and its compact EmptyState when the
   catalog has no plugins all stay. The segment's filter query filters
   these rows.
2. **Editor form.** Prefilled from the store entry, per the 2026-09-07
   spec §3: Name (Input) and the MarketplaceSourceFields group (source
   kind plus the matching field). The git ref stays unexposed in the
   editor (the 2026-09-07 spec's own rule, and
   marketplaceSourceFields.tsx's "the edit form cannot change a ref"):
   Ref / Pinned to stays a read-only meta row, and a source change drops
   the ref and sha pins exactly as marketplaceEdit.ts does today. A
   source-dirty InlineNotice explains that saving re-fetches. The
   canonical-changed conflict keeps its Reload latest / Keep my edits
   InlineNotice actions. There is no Edit toggle: the sheet is the editor.
3. **Meta table.** The PropertyList idiom: install location, Ref or
   Pinned to, last updated; mono values, truncating with ellipsis.
4. **Footer.** Save only (primary, dirty-gated, disabled while its RPC
   or the page read is busy), following the credentials InstanceSheet's
   shape.
5. **Actions and danger zone.** Refresh (quiet, disabled while in
   flight) in the body's action row after the meta table; under the
   divider, Remove as a quiet danger Button behind its existing
   ConfirmDialog, nested over the sheet per §10's overlay stacking.

The sheet reads its entry from the store by name (not a prop snapshot),
so cross-client changes land while it is open; it closes itself when the
entry vanishes (its own Remove completing, or another client's), except
when the disappearance is its own rename landing, where the page
re-selects the new name so the sheet stays open. A failed Remove keeps
sheet and dialog open for retry. There is no "Hide details": the sheet's
Close control, scrim, and Escape own dismissal, and the OverlayPanel
restores focus to the opener row.

The install flow keeps one ConfirmDialog, owned by the MarketplaceSheet
(moved with the catalog from the section): the catalog row's trailing
Install and the nested PluginDetailSheet's Install share the one
pending-install confirm, so one flow and one focus recovery.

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
ConfirmDialog in installed mode, Install in catalog mode. The installed
segment's rows open it directly (no nesting); a catalog row inside the
MarketplaceSheet opens it stacked over that sheet. PluginDetail.tsx drops
its inline-body wiring with this change (the root keydown's
handleDetailEscape, the id for aria-controls, and the "Hide details"
action): the Sheet owns dismissal and focus restoration.

The shared row family (`panes/plugins/PluginRow.tsx`) gets the same
sheet-opener contract as the marketplace rows: the catalog and
installed row variants drop the inline-disclosure wiring
(`aria-expanded`, `aria-controls` via detailBodyId, and the
handleRowEscape keydown), and a row whose sheet is open carries
`aria-current`. The catalog row keeps its single trailing Install
control, the one sanctioned trailing action. LauncherPluginRow carries
none of the disclosure wiring, so the edit stays contained. The dev
gallery renders the real shared rows and sheet compositions, so it
follows the change; its comparison notes and any smoke tests pinning
the old inline contract get updated with it.

### State and wiring

`marketplacesPlugins/index.tsx` replaces `expandedMarketplaces: Set<string>`
with `selectedMarketplace: string | null` and `expanded:
PluginDetailTarget | null` with `selectedPlugin: { plugin: string;
marketplace: string } | null`. Switching segments clears both, the
2026-09-07 spec's rule: this is a deliberate behavior change, since
today's page preserves marketplace expansions across segment switches
(index.tsx's own comment), and the tests pinning that survival change
to pin the clear. Escape unwinds the overlay stack one level at a
time.

### Deletions

- `MarketplaceDetailBody.tsx` and `PluginDetailBody.tsx` and their tests
  (measured 443 + 402 and 234 + 636 lines).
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
- The `detail`, `marketplaceBody`, and `treeChildren` indentation rules in
  `marketplacesPlugins.module.css`; the sheet's layout lives in a new
  `MarketplaceSheet.module.css` composed from the shared surface recipes.

### Testing plan

Behavior tests, no copy assertions:

- List: row tap opens the MarketplaceSheet; the list's rows stay mounted
  and in order while the sheet is open; the selected row carries
  aria-current.
- Row family: a plugin row whose sheet is open carries aria-current and
  no disclosure attributes; the dev gallery's smoke tests follow the
  contract change.
- Sheet lifecycle: Escape, scrim, and Close dismiss and restore focus to
  the opener row; a segment switch closes both sheets; the sheet closes
  when its entry vanishes from the store; a rename keeps the sheet open
  under the new name.
- Editor: Save is disabled until dirty; the conflict actions behave as
  today; a failed save keeps the sheet and its form state.
- Remove: confirm-gated; failure keeps sheet and dialog open; success
  closes the sheet.
- Catalog: loader, failure notice, and empty state render their own faces;
  the query filters rows inside the sheet; the row's Install and the
  nested sheet's Install share one confirm; the nested PluginDetailSheet
  stacks and Escape unwinds one level.
- Installed segment: row tap opens the PluginDetailSheet; switches apply
  immediately; Upgrade appears only with updateAvailable; Remove is
  confirm-gated.
- Filter: name and catalog-content matching keep their marketplaces
  visible; the debounced prefetch settles unsettled catalogs; nothing
  auto-opens.

## Size

Two new sheet containers (~450 to 650 lines combined, with their module
CSS) wrap today's maintained content compositions, guided by the
git-revived wiring references (measured 832 lines: MarketplaceSheet 526,
PluginDetailSheet 306; references only). Deletions measure 1715 lines
(MarketplaceDetailBody 443 + its test 402, PluginDetailBody 234 + its
test 636) plus pluginRowFocus.ts (124) and PluginDetail.tsx's inline
wiring. The index state is rewired and the focus, filter, and
row-contract tests are ported. The net diff is neutral to slightly
negative; the changed surface is about 1800 to 2200 lines including
tests, roughly twice the earlier draft's estimate. This is over a
default bugfix budget because it is a UI restoration Jesse picked,
not a bugfix; the deletions pay for the new containers.

## What is left to the builder

- The exact CSS module structure for the sheet bodies (compose from the
  shared surface recipes; tokens only).
- The test file layout and the mapping of each retiring inline-body test
  to its sheet-surface successor.
- Whether `marketplaceEdit.ts`'s draft helpers need a parameter reshuffle
  when the form moves into the sheet footer (they should not; the draft
  baseline/conflict logic is surface-agnostic).

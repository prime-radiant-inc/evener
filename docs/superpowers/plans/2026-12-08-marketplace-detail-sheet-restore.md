# Marketplace and plugin detail sheets: restore the collection-page idiom — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Restore the §10 collection-page idiom to Settings → Marketplaces & Plugins: the marketplaces segment dies, the Installed segment becomes Plugins organized by marketplace (management behind each group header's Manage control, catalog behind one fold per marketplace), and the detail sheets (MarketplaceSheet, PluginDetailSheet) return as the editors.

**Architecture:** Two new Sheet containers wrap today's maintained content compositions (the editor form/meta/actions from MarketplaceDetailBody; the chips/description/contents/metadata/controls from PluginDetail.tsx). The PluginsSection group composition replaces the installed flat list and absorbs the dead MarketplacesSection's filter, debounced catalog prefetch, add form, and install confirm. The page's segment state becomes Plugins / Directories with a selectedMarketplace + selectedPlugin pair replacing the inline expansion sets.

**Tech Stack:** React 18 + TypeScript + CSS Modules (tokens only) + zustand (stores/extensions.ts via hostStore.tsx) + vitest + @testing-library/react (behavior tests only).

**Spec:** [docs/superpowers/specs/2026-12-07-marketplace-detail-sheet-restore-design.md](../../superpowers/specs/2026-12-07-marketplace-detail-sheet-restore-design.md) — the plan argues from the spec; executors read both.

## Global Constraints

- Palette/space/radius/type/shadow/motion tokens only; color literals fail the token-contract test.
- The settings content column keeps its 44rem measure.
- Behavior tests only: no test asserts human-readable copy, labels, or error text.
- `node scripts/ds-audit.mjs` (run from `cmd/evener-hub/frontend`) counts must not rise; Biome runs from `cmd/evener-hub/frontend`, never the repo root; `make test-web` and one final `make lint` before pushing.
- OverlayPanel instances stack in DOM order, each traps and restores focus down the stack, Escape preventDefault keeps the settings pane's own document-level Escape from closing the pane under an open overlay; a portaling sheet resolves its realm (ownerDocumentOf/ownerWindowOf).
- The install confirm carries `destructive={false}` (the widget's default true paints Install danger red; its own doc names plugin Install as the canonical non-destructive case).
- The row-family single-target contract: a catalog row is a whole-button row with no Install of its own and meta = category only (the description lives in the sheet); the installed row's meta drops the `@ <marketplace>` suffix (the group header names it).
- The group header is the credentials picker's group-label shape (`ProviderInstanceGroups.module.css`), never a framed peer row: caption-semibold name, source-kind Chip, mono source label, a rule under the line, and one explicit quiet Manage control (Button takes no className; the alignment rides a wrapper span/div).
- The fold row alone owns the disclosure contract (aria-expanded/aria-controls); a sheet opener carries `aria-current` instead.
- The timestamp renders sans; tabular figures wait on a PropertyList knob Jesse must rule in (no new widget prop without his explicit approval).
- No backward compatibility: no aliases, no legacy-shape reads.

## Review Focus

1. **A rename while its sheet is open (cross-client or own save):** the sheet stays open under the new name; the page re-selects; the open plugin pair's marketplace moves with it. → Task 5.
2. **The marketplace vanishing mid-sheet (its own Remove completing, or another client's):** the sheet self-closes; the group prunes; a selectedPlugin whose marketplace vanished clears. → Tasks 3, 5.
3. **A catalog retired out from under an open fold (another client's marketplace change):** the fold re-asks for its own replacement instead of spinning forever. → Task 4.
4. **The debounced filter prefetch against unsettled catalogs while a query is set:** the Loader shows tree-wide, every fold expands, non-matching groups hide, and the EmptyState renders only on zero group matches. → Task 4.
5. **The appliedRemoval guard across a hub connection swap mid-remove:** the removal landing after its sheet closes leaves a new client unblocked, and the remove's confirm unwinds without a double-submit. → Tasks 3, 5.

---

### Task 1: Row-family sheet-opener contract

**Files:**
- Modify: `cmd/evener-hub/frontend/src/panes/plugins/PluginRow.tsx` (InstalledPluginRow :53-94, CatalogPluginRow :96-138)
- Modify: `cmd/evener-hub/frontend/src/panes/plugins/PluginDetail.tsx` (:40-101)
- Test: `cmd/evener-hub/frontend/src/panes/plugins/pluginRow.test.tsx`

**Interfaces:**
- Consumes: `ListRow` (aria-current support), `Chip`, `StatusDot`; drops `handleRowEscape`/`pluginDetailBodyId`/`handleDetailEscape` imports.
- Produces: `InstalledPluginRow({ entry, components?, selected?: boolean, onOpen })` — the `expanded` prop becomes `selected` (drives aria-current); `CatalogPluginRow({ plugin, installed, installDisabled?, selected?, onOpen })` — drops `detailBodyId`, `expanded`, `onInstall` (the one Install lives in the sheet footer; `installDisabled` stays for the sheet-footer Install's disabled state).

- [ ] **Step 1: Write the failing tests** in `pluginRow.test.tsx`: rewrite the disclosure-contract tests for the sheet-opener contract — `installed row: aria-current when selected, none when not, and no disclosure attributes` (assert `row.getAttribute("aria-expanded") === null` and `aria-controls === null`); `catalog row is a single target: whole-button, no Install control, meta carries the category only` (assert `row.tagName === "BUTTON"`, `within(row).queryByRole("button", { name: "Install" }) === null`, and the meta's text is the category, not the description); `installed row's meta drops the marketplace suffix` (assert the meta text has the version and, when loaded, the counts — and no `@`).

- [ ] **Step 2: Run tests to verify they fail**

Run: `cd cmd/evener-hub/frontend && npx vitest run src/panes/plugins/pluginRow.test.tsx`
Expected: FAIL (the current rows carry the disclosure wiring and the split Install).

- [ ] **Step 3: Implement the contract** in `PluginRow.tsx` and `PluginDetail.tsx`: drop the `pluginRowFocus` imports and the `aria-expanded`/`aria-controls`/`onKeyDown` wiring from both row variants; add `selected?: boolean` rendered as `aria-current={selected ? "true" : undefined}`; drop `CatalogPluginRow`'s `trailingAction` and `onInstall` and set `meta` to the category only; drop `InstalledPluginRow`'s `@ ${entry.marketplace} · ` meta prefix; in `PluginDetail.tsx` drop `id`, `onCollapse`, the root `onKeyDown` (handleDetailEscape), and the "Hide details" action (the Sheet owns dismissal and focus; `children` keeps carrying the caller's contextual controls).

- [ ] **Step 4: Run tests to verify they pass**

Run: `cd cmd/evener-hub/frontend && npx vitest run src/panes/plugins/pluginRow.test.tsx`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add cmd/evener-hub/frontend/src/panes/plugins/PluginRow.tsx cmd/evener-hub/frontend/src/panes/plugins/PluginDetail.tsx cmd/evener-hub/frontend/src/panes/plugins/pluginRow.test.tsx
git commit -m "feat(plugins): sheet-opener contract for the shared row family"
```

### Task 2: PluginDetailSheet

**Files:**
- Create: `cmd/evener-hub/frontend/src/panes/settings/sections/marketplacesPlugins/PluginDetailSheet.tsx`
- Test: `cmd/evener-hub/frontend/src/panes/settings/sections/marketplacesPlugins/PluginDetailSheet.test.tsx`

**Interfaces:**
- Consumes: `Sheet` (`side`, `size="standard"`, `open`, `onClose`, `title`, `footer`), `useIsMobile` (`../../../shell/useIsMobile`), `PluginDetail` + `pluginMetadataRows` (`../../../../plugins/PluginDetail`), `pluginStatusChips` (`../../../../plugins/pluginStatusChips`), `PluginContents`/`hasPresentComponents` (`../../../../plugins/PluginContents`), `pluginComponentsKey` (`@evener/appwire-client/state/extensions`), `useExtensionsHostStore`/`useExtensionsHostState` (`./hostStore`), `ConfirmDialog`, `Button`, `Switch`, `useToasts`, `writeFailureText` (`../../../../plugins/writeFailure`).
- Produces: `PluginDetailSheetProps = { target: PluginDetailTarget; open: boolean; onClose: () => void; installDisabled?: boolean; onInstall?: () => void }` and `export function PluginDetailSheet(props: PluginDetailSheetProps)`. `PluginDetailTarget` moves its home from `./PluginDetailBody` to `PluginDetailSheet.tsx` (or a small shared types module if the index still needs it — decide once: keep the type in `PluginDetailSheet.tsx` and export it; the index imports it from there).

- [ ] **Step 1: Write the failing tests**: `installed mode: opens with the entry's status chips, contents, metadata, switches that apply immediately, and Upgrade only when updateAvailable` (drive the store with `marketplacesTestUtils.ts`'s fake store the existing tests use — today's `PluginDetailBody.test.tsx`'s store fake is the reference; port its assertions for the chips/contents/metadata/switches/Upgrade/Remove); `catalog mode: the one Install lives in the footer, not the body` (assert the footer holds exactly one Install control and the body holds none); `a vanished entry closes the sheet` (drop the pair from the fake store's plugins list / browse cache and assert `onClose` fired); `Remove is confirm-gated` (assert the ConfirmDialog renders behind the Remove control and a confirm runs `store.removePlugin` — port today's remove test's behavior assertions verbatim).

- [ ] **Step 2: Run tests to verify they fail**

Run: `cd cmd/evener-hub/frontend && npx vitest run src/panes/settings/sections/marketplacesPlugins/PluginDetailSheet.test.tsx`
Expected: FAIL (file not found).

- [ ] **Step 3: Implement `PluginDetailSheet`** per the #5973 reference (`git show 9c33848b52:cmd/evener-hub/frontend/src/panes/settings/sections/marketplacesPlugins/PluginDetailSheet.tsx`) and today's `PluginDetailBody.tsx` (its store reads, switches, Upgrade, Remove, and metadata wiring — transplant them verbatim, dropping the inline-body root, the collapse control, and the escape wiring). Derive the mode from the store's `plugins` list (pair membership = installed); read the catalog entry via `browseCatalogs.get(target.marketplace)`; read the components via `pluginComponentsKey(target)`. Render `Sheet` with `side={isMobile ? "bottom" : "right"}`, `size="standard"`, `title = target.plugin`, `open`, `onClose`; body = `PluginDetail` (chips/description/contents/metadata); footer = the mode's actions (installed: Upgrade when `updateAvailable` + Remove behind its own local-state ConfirmDialog; catalog: the one Install, `onClick = onInstall`, `disabled = installDisabled`). Self-close: an effect clears (`onClose`) when the pair vanishes from the store (installed mode: the plugins list; catalog mode: the browse cache entry or the marketplace entry).

- [ ] **Step 4: Run tests to verify they pass**

Run: `cd cmd/evener-hub/frontend && npx vitest run src/panes/settings/sections/marketplacesPlugins/PluginDetailSheet.test.tsx`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add cmd/evener-hub/frontend/src/panes/settings/sections/marketplacesPlugins/PluginDetailSheet.tsx cmd/evener-hub/frontend/src/panes/settings/sections/marketplacesPlugins/PluginDetailSheet.test.tsx
git commit -m "feat(marketplacesPlugins): restored PluginDetailSheet container"
```

### Task 3: MarketplaceSheet

**Files:**
- Create: `cmd/evener-hub/frontend/src/panes/settings/sections/marketplacesPlugins/MarketplaceSheet.tsx`
- Test: `cmd/evener-hub/frontend/src/panes/settings/sections/marketplacesPlugins/MarketplaceSheet.test.tsx`

**Interfaces:**
- Consumes: `Sheet` (`side={isMobile ? "bottom" : "right"}`, `size="wide"`, `open`, `onClose`, `title`, `footer`), `useIsMobile`, `marketplaceDraftFor`/`marketplaceSourceTouched`/`marketplaceDraftIncomplete`/`marketplaceEditParams` (`./marketplaceEdit`), `MarketplaceSourceFields` + `MarketplaceSourceValue` (`./marketplaceSourceFields`), `marketplaceSourceLabel`/`marketplaceSourceTakesRef` (`@evener/appwire-client`), the store's `editMarketplace`/`refreshMarketplace`/`removeMarketplace`/`fetchMarketplaces`, `useToasts`, `writeFailureText`, `InlineNotice`, `Button`, `FormRow`, `Input`, `PropertyList`, and today's `MarketplaceDetailBody.tsx`'s `marketplaceRemovalOutcome` helper + the meta-table/action-row JSX (transplant verbatim from the retiring file; the section module's `sheetForm`/`metaList`/`rowActions`/`sheetDivider` classes are the mock's proven composition).
- Produces: `MarketplaceSheetProps = { marketplaceName: string; open: boolean; onClose: () => void; onRenamed: (oldName: string, newName: string) => void; appliedRemovalNames: ReadonlySet<string>; connectionClient: AppwireClientLike | null; onAppliedRemoval: (name: string, owner: AppwireClientLike | null, publicationVersion: number) => void }` and `export function MarketplaceSheet(props: MarketplaceSheetProps)`.

- [ ] **Step 1: Write the failing tests**: `Save is disabled until dirty and saves the trimmed draft through editMarketplace` (port today's body tests for the seed/dirty/save/canSave wiring, including the canonical-changed conflict's Reload-latest/Keep-my-edits actions); `Refresh runs refreshMarketplace then re-browses the catalog` (assert both store calls in order); `Remove is confirm-gated and the applied-removal guard gates the button` (port the removal tests: `removeDisabled` when `appliedRemovalNames.has(name)` or busy; the confirm's failure paths keep sheet and dialog open, the success path closes); `the sheet re-selects the new name on its own rename` (assert `onRenamed(old, new)` fires and the sheet's `marketplaceName` prop arriving as the new name keeps it open); `the sheet closes itself when its entry vanishes` (drop the name from the fake store's marketplaces list; assert `onClose` fired).

- [ ] **Step 2: Run tests to verify they fail**

Run: `cd cmd/evener-hub/frontend && npx vitest run src/panes/settings/sections/marketplacesPlugins/MarketplaceSheet.test.tsx`
Expected: FAIL (file not found).

- [ ] **Step 3: Implement `MarketplaceSheet`** per the #1021 reference (`git show e235767de7^:cmd/evener-hub/frontend/src/panes/settings/sections/marketplacesPlugins/MarketplaceSheet.tsx`) and today's `MarketplaceDetailBody.tsx` minus the catalog block: read the entry from the store by `marketplaceName` (not a prop snapshot); seed the draft with `marketplaceDraftFor`; keep the conflict/save/refresh/remove handlers verbatim (including `marketplaceRemovalOutcome`, the formError toast wiring, and the busy gating), transplant the editor form (Name Input + `MarketplaceSourceFields` + the source-dirty refetch InlineNotice; no Edit toggle) and the meta table (installLocation, Ref-or-Pinned-to, lastUpdated — the timestamp renders sans, no tabular-nums), then the divider, then ONE action line: Refresh (quiet, `disabled = busy`) left and Remove (quiet danger, `disabled = removeDisabled`) right inside a wrapper span that owns the right alignment; footer = Save alone (primary, `disabled = !canSave`). Self-close on entry-vanish except the rename re-select.

- [ ] **Step 4: Run tests to verify they pass**

Run: `cd cmd/evener-hub/frontend && npx vitest run src/panes/settings/sections/marketplacesPlugins/MarketplaceSheet.test.tsx`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add cmd/evener-hub/frontend/src/panes/settings/sections/marketplacesPlugins/MarketplaceSheet.tsx cmd/evener-hub/frontend/src/panes/settings/sections/marketplacesPlugins/MarketplaceSheet.test.tsx
git commit -m "feat(marketplacesPlugins): restored MarketplaceSheet editor container"
```

### Task 4: PluginsSection (the grouped segment)

**Files:**
- Create: `cmd/evener-hub/frontend/src/panes/settings/sections/marketplacesPlugins/PluginsSection.tsx`
- Create: `cmd/evener-hub/frontend/src/panes/settings/sections/marketplacesPlugins/PluginsSection.test.tsx`
- Modify: `cmd/evener-hub/frontend/src/panes/settings/sections/marketplacesPlugins/marketplacesPlugins.module.css` (add the group-composition classes: `groups` stack5, `group` stack2, `groupHeaderLine`/`groupHeaderName`/`groupHeaderSource`, `actionEnd`, `addActionRow` — copy the v4 mockup's `plugins-mockups.module.css` rules verbatim)

**Interfaces:**
- Consumes: `MarketplaceSheet` (Task 3), `PluginDetailSheet` (Task 2), `InstalledPluginRow`/`CatalogPluginRow` (Task 1), `Disclosure`, `SegmentedControl` (rendered by the index, not here), `Input`, `Button`, `Chip`, `EmptyState`, `Loader`, `InlineNotice`, `Card`, `ConfirmDialog`, `marketplaceMatchesQuery`/`pluginMatchesQuery` (`../../../../plugins/pluginSearch`), `MarketplaceSourceFields` + the add-form wiring from the retiring `MarketplacesSection.tsx`, the store's `browseMarketplace`/`installPlugin`/`addMarketplace`, `useToasts`, `writeFailureText`.
- Produces: `PluginsSectionProps = { selectedMarketplace: string | null; selectedPlugin: PluginDetailTarget | null; onOpenMarketplace: (name: string) => void; onOpenPlugin: (target: PluginDetailTarget) => void; onCloseMarketplace: () => void; onClosePlugin: () => void; onRenamedMarketplace: (oldName: string, newName: string) => void; appliedRemovalNames: ReadonlySet<string>; connectionClient: AppwireClientLike | null; onAppliedRemoval: (name: string, owner: AppwireClientLike | null, publicationVersion: number) => void }` and `export function PluginsSection(props: PluginsSectionProps)`. The one shared install confirm lives here: `pendingInstall: { plugin: string; marketplace: string } | null` + `handleConfirmInstall` (port today's MarketplacesSection wiring verbatim, with `destructive={false}` and the busy gating).

- [ ] **Step 1: Write the failing tests** in `PluginsSection.test.tsx`: `the group header's Manage control opens the MarketplaceSheet and carries aria-current while open` (assert the Manage control's click fires `onOpenMarketplace(name)` and `aria-current` while the sheet's open; the header is not a framed row — assert no `data-kind="marketplace-row"` element); `installed rows sit flat under their group with no marketplace suffix and open the plugin sheet on tap`; `the fold owns the disclosure contract and loads its catalog on first open` (assert the fold row's aria-expanded/aria-controls, and `browseMarketplace(name)` fires exactly once on the first open — port the lazy-catalog tests from today's MarketplacesSection.test.tsx); `the fold is skipped for a catalog-less marketplace and its summary carries the count semantics` (an uncached marketplace's summary renders uncounted, the loaded one's carries `N`; the installed-above case reads the "more" semantics); `the filter expands every fold, hides non-matching groups, and the EmptyState renders only on zero matches` (drive the fake store's catalogs, query, and debounce; port the debounced-prefetch test's Loader/tree-wide assertions); `the Add control opens the add form and lives only on this segment`; `a retired catalog under an open fold re-asks for its own replacement` (drop the browse-cache entry mid-query; assert `browseMarketplace` re-fires rather than spinning); `the one install confirm is shared and renders primary` (assert one ConfirmDialog, its confirm button is not the danger class, and the sheet-footer Install and the row's absence per Task 1).

- [ ] **Step 2: Run tests to verify they fail**

Run: `cd cmd/evener-hub/frontend && npx vitest run src/panes/settings/sections/marketplacesPlugins/PluginsSection.test.tsx`
Expected: FAIL (file not found).

- [ ] **Step 3: Implement `PluginsSection`**: read `marketplaces`/`plugins`/`pluginComponents`/`browseCatalogs`/`hubWriteBusy` from the store; group the marketplaces (one `div.group` per marketplace, inside one `div.groups` stack5): the header line (`span.groupHeaderName` + `Chip` kind + `span.groupHeaderSource` (mono, truncating) + the quiet `Manage` Button right-aligned via the wrapper), the installed rows (`plugins.filter(p => p.marketplace === m.name)` → `InstalledPluginRow` with `components` and `selected`, `onOpen` → `onOpenPlugin(pair)`), the fold (folded = loaded cache's plugins minus the installed pair-matches; `Disclosure` with `open = query !== "" || userOpen`, `onOpenChange` → the local `userOpen` state, and a first-open effect firing `browseMarketplace(m.name)` when uncached; the fold's `ul.treeChildren` renders the Loader while loading, the browse-failure InlineNotice, the no-plugins EmptyState, and the `CatalogPluginRow` list with `installed = isInstalled(...)`, `onOpen` → `onOpenPlugin(pair)`, and no row Install), and the retire-replacement effect (when `query !== "" || userOpen` and the cache entry vanished, re-ask `browseMarketplace`). The filter: port today's `MarketplacesSection.tsx`'s `FILTER_DEBOUNCE_MS`/`filterTouched`/`filterGeneration`/unsettled-wait effect verbatim (the Loader renders tree-wide above the groups while `filterLoading`), plus `groupMatchesQuery(name, installed, catalog, query)` (name via `marketplaceMatchesQuery`; installed plugin names; loaded catalog via `pluginMatchesQuery` on the entries; the category string) gating the visible groups and the EmptyState (which renders only when `trimmedQuery !== ""` and no group matches; the empty-list EmptyState keeps its Browse-free add-one-below action since the marketplaces segment is dead). The Add control: the quiet Button in its own `addActionRow` div at the segment's bottom, opening the transplanted `Card` add form. Render both sheets here (the segment owns its overlays): `<MarketplaceSheet marketplaceName={selectedMarketplace} open={selectedMarketplace !== null} onClose={onCloseMarketplace} onRenamed={onRenamedMarketplace} appliedRemovalNames={...} connectionClient={...} onAppliedRemoval={...} />` and `<PluginDetailSheet target={selectedPlugin} open={selectedPlugin !== null} onClose={onClosePlugin} installDisabled={...} onInstall={...} />`, keyed on the page's selection state (a `null` target renders nothing).

- [ ] **Step 4: Run tests to verify they pass**

Run: `cd cmd/evener-hub/frontend && npx vitest run src/panes/settings/sections/marketplacesPlugins/PluginsSection.test.tsx`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add cmd/evener-hub/frontend/src/panes/settings/sections/marketplacesPlugins/PluginsSection.tsx cmd/evener-hub/frontend/src/panes/settings/sections/marketplacesPlugins/PluginsSection.test.tsx cmd/evener-hub/frontend/src/panes/settings/sections/marketplacesPlugins/marketplacesPlugins.module.css
git commit -m "feat(marketplacesPlugins): Plugins segment organized by marketplace"
```

### Task 5: index rewiring

**Files:**
- Modify: `cmd/evener-hub/frontend/src/panes/settings/sections/marketplacesPlugins/index.tsx`
- Modify: `cmd/evener-hub/frontend/src/panes/settings/sections/marketplacesPlugins/index.test.tsx` (map per the rules below)

**Interfaces:**
- Consumes: `PluginsSection` (Task 4), `PluginsDirsSection`, `SegmentedControl`, the store's `marketplaces`/`marketplacesPublicationVersion`/`fetchMarketplaces`.
- Produces: `SegmentId = "plugins" | "directories"`; page state `selectedMarketplace: string | null` + `selectedPlugin: PluginDetailTarget | null` replacing `expandedMarketplaces`/`expandedPair`; `handleSegmentChange` clears both selections.

- [ ] **Step 1: Rewrite the failing tests** in `index.test.tsx` per this mapping (read the file first; keep every removal-guard/conflict test, rewrite the rest): (a) the expansion-accordion and marketplace-expansion-survival tests → the selected-sheet tests (a row/Manage tap opens its sheet; a second tap or Escape closes it; a segment switch clears both selections — the 2026-09-07 rule); (b) the browse-jump test (`onBrowse`) dies with the marketplaces segment; (c) the vanish-prune tests → `selectedMarketplace`/`selectedPlugin` cleanup when their marketplace vanishes; (d) the rename tests → the open pair and selection move with the new name; (e) the removal-guard and publication-version tests port verbatim (surface-agnostic); (f) add: the segment options are Plugins/Directories and the segment's count is the installed plugin count.

- [ ] **Step 2: Run tests to verify they fail**

Run: `cd cmd/evener-hub/frontend && npx vitest run src/panes/settings/sections/marketplacesPlugins/index.test.tsx`
Expected: FAIL (the current index carries the old segments/state).

- [ ] **Step 3: Rewire `index.tsx`**: swap the state (`selectedMarketplace`/`selectedPlugin`), the `SegmentId` union and the `SegmentedControl` options (`Plugins (<pluginCount>)` / `Directories`), the segment bodies (`PluginsSection` replaces InstalledSection+MarketplacesSection), `handleSegmentChange` (clear both selections; the filter state lives inside PluginsSection), the vanish-prune effect (prune the selections when their marketplace vanishes), the rename handler (`selectedPlugin`'s marketplace moves with the rename; `selectedMarketplace` re-selects the new name so the sheet stays open), and drop `usePluginRowFocusRehome`/`samePluginTarget`/`collapseMarketplace`/`toggleDetail` and their imports; keep the `appliedRemovalGuard` wiring, the help paragraph, and the load-error notices verbatim.

- [ ] **Step 4: Run tests to verify they pass**

Run: `cd cmd/evener-hub/frontend && npx vitest run src/panes/settings/sections/marketplacesPlugins/index.test.tsx`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add cmd/evener-hub/frontend/src/panes/settings/sections/marketplacesPlugins/index.tsx cmd/evener-hub/frontend/src/panes/settings/sections/marketplacesPlugins/index.test.tsx
git commit -m "feat(marketplacesPlugins): Plugins / Directories segments with sheet selection state"
```

### Task 6: Retire the dead files

**Files:**
- Delete: `cmd/evener-hub/frontend/src/panes/settings/sections/marketplacesPlugins/MarketplaceDetailBody.tsx` + `.test.tsx`, `PluginDetailBody.tsx` + `.test.tsx`, `MarketplacesSection.tsx` + `.test.tsx`, `InstalledSection.tsx` + `.test.tsx`
- Delete: `cmd/evener-hub/frontend/src/panes/plugins/pluginRowFocus.ts`
- Modify: `cmd/evener-hub/frontend/src/panes/settings/sections/marketplacesPlugins/marketplacesPlugins.module.css` (drop the `detail` and `marketplaceBody` rules; keep `treeChildren` for the folds)

- [ ] **Step 1: Verify every caller is gone**

Run: `cd cmd/evener-hub/frontend && rg -l "MarketplaceDetailBody|PluginDetailBody|MarketplacesSection|InstalledSection|pluginRowFocus" src/panes src/widgets src/dev`
Expected: only the files being deleted (plus any test-utils imports that move — port `marketplacesTestUtils.ts`'s fakes forward first if they still serve the new tests).

- [ ] **Step 2: Delete the files and the dead CSS rules**

- [ ] **Step 3: Run the full frontend suite**

Run: `cd cmd/evener-hub/frontend && npm run typecheck && npx vitest run src/panes src/dev`
Expected: PASS (typecheck clean; the ported/rewritten tests green).

- [ ] **Step 4: Commit**

```bash
cd cmd/evener-hub/frontend && git status --short src/panes
git add src/panes/settings/sections/marketplacesPlugins src/panes/plugins
git commit -m "chore(marketplacesPlugins): retire the inline detail bodies and the dead segment"
```

### Task 7: Dev gallery + mockups sync

**Files:**
- Modify: `cmd/evener-hub/frontend/src/dev/PluginsMockups.tsx` (+ its earlier sections' shipped-shape demos)
- Modify: `cmd/evener-hub/frontend/src/dev/PluginsMockups.test.tsx`
- Modify: any gallery surface demoing the old row contract (search `rg -l "aria-expanded|trailingAction" src/dev`)

**Interfaces:** Consumes the Task-1 row contract and the Task-2/3 sheets.

- [ ] **Step 1: Update the shipped-shape demos**: the earlier sections that demo today's inline-disclosure rows and the split catalog row now demo the shipped sheet-opener contract (the identity-only catalog row; the installed row's sans-suffix meta; the sheet compositions replace the inline bodies); update the comparison notes to name the new contract (the sheet owns dismissal; the row owns nothing but its target).
- [ ] **Step 2: Rewrite the smoke tests**: the split-row test ("the mockup's split catalog row operates its Install control without collapsing the pair") dies with the split row — replace it with the whole-row single-target assertions against the new shipped shape (the existing third test already pins the proposed row; extend it or fold it into the shipped-row demo's test).
- [ ] **Step 3: Run the gallery tests**

Run: `cd cmd/evener-hub/frontend && npx vitest run src/dev`
Expected: PASS.

- [ ] **Step 4: Commit**

```bash
git add cmd/evener-hub/frontend/src/dev
git commit -m "dev(mockups): the shipped row contract follows the sheet restore"
```

### Task 8: Gates and PR

**Files:** none (verification).

- [ ] **Step 1: Run the frontend gates**

Run: `cd cmd/evener-hub/frontend && npm run typecheck && node scripts/ds-audit.mjs && npx biome check src/panes src/dev`
Expected: PASS.

- [ ] **Step 2: Run the repo gates**

Run: `make test-web && make lint`
Expected: PASS.

- [ ] **Step 3: Push and shepherd** per [docs/developing-evener/pr-shepherding.md](../../developing-evener/pr-shepherding.md): run `/simplify-code` on the change, push the branch, open the PR, then `/shepherd-pr` with the merge queue (`scripts/ops/merge-enqueue.sh`); one `make merge-approval-gate` only if reproducing a CI failure locally.

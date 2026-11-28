# Session Summary Hover Card Aligned with Overview About Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Extract Overview About's reusable layout, Goal, Usage, metric-grid, and session-fact components into a shared module and compose both `DetailsPanelBody` and the sidebar `SessionContextCard` hover card from them, rendering instant rail facts immediately and progressively hydrating lean `ThreadModel` metadata while the hover card is open.

**Architecture:** Extract the shared hairline-divided section stack, Goal header and read-only group, Usage ring and 2x2 metric grid, property-list row builder, and `State`/`Host`/`Model` value renderers from `DetailsPanel.tsx` and `detailspanel.module.css` into `SessionAboutParts.tsx` and `sessionaboutparts.module.css`. Keep dependency flow one-way: `DetailsPanelBody` composes the shared parts alongside its interactive Goal editor, CopyButtons, and Launch settings disclosure, while `SessionContextCard` in `RailRow.tsx` composes the same shared parts with instant rail data (`RailSession`, `useSessionHost`, `useSessionActivityRead`, `useRailNow`) plus progressive metadata-only hydration (`useHoverThreadModel` reusing `threadsStore.threads` / `watchedThreads` or running one content-excluded `thread/read` through `acquireThreadSubscription` released on settle).

**Tech Stack:** React 19, TypeScript (strict), CSS Modules with design tokens (`tokens.css`, `tone.module.css`), Vitest + Testing Library, Biome, Chrome CDP `shellguard`.

**Spec:** `docs/superpowers/specs/2026-11-28-session-hover-card-about-design.md`

## Global Constraints

- Hover card data model: rail facts render immediately with zero extra RPCs; an already-open or already-watched session supplies its `ThreadModel` directly with zero RPCs; an eligible unopened session runs one metadata-only `thread/read` (`includeTurns: false` with all transcript content categories and diagnostics excluded) through the shared subscription lease, releasing the lease as soon as the snapshot lands and holding the snapshot only in local card state (skipped when disconnected, offline, or while a row dialog is open).
- `HoverCard` remains non-interactive (`pointer-events: none`), portaled to `document.body`, `max-width: min(320px, calc(100vw - var(--space-4)))`, preserving `aria-describedby` and `shellguard` hover-card placement/resize/long-press invariants; on short viewports (`max-height: 860px`), the card trims secondary accounting/identity rows and clamps long status intents, and on very short viewports (`max-height: 560px`, such as landscape phones) it keeps only title, status (2-line clamped), context ring, and core workspace/session facts inside the viewport while Overview About keeps full details.
- No widget API changes in `src/widgets`; import widgets only from the barrel `src/widgets` (and `requireClass` from `widgets/internal/requireClass`).
- CSS token and `ds-audit` compliance: zero raw color literals, zero non-zero literal `px` in spacing/font-size/weight/radius/line-height, semantic tones composed from `src/styles/tone.module.css` (never raw `--attention-ink`/`--danger-ink` outside allowlisted files), and zero class names matching `ds-audit`'s widget-concept prefix regex (`*Card`, `*Badge`, `*Chip`, etc.).
- Testing rules (`docs/developing-evener/testing.md`): assert behavior, semantic roles, structured data attributes (`data-testid`, `data-state`, `data-hue`, `data-online`, `data-status-kind`), and caller-supplied sentinel values rather than hardcoded UI copy phrases. Preserve all existing `DetailsPanelBody` test IDs (`session-details-*`) and `rail-context-status`.
- Production code budget: ~150-200 net production lines across `SessionAboutParts`, `DetailsPanel`, `useSessionHost`, and `RailRow`.

## Review Focus

1. **Multi-line working intent beside `StatusDot`:** A long working tool intent wraps cleanly across the full card width under the title with `StatusDot` aligned to line 1 and `rail-context-status.textContent` containing only the status text (pinned in Task 1 and Task 3).
2. **Single-host local omission vs multi-host offline recovery:** Single-host local sessions omit the `Host` row just like About, while multi-host sessions show the manifest `host.label` and About's danger `offline` indicator (`data-testid="session-details-host-state"`, `data-online="false"`) across manifest revalidation, clearing it when online (pinned in Task 3).
3. **Minimal quiet session omits empty groups:** A session without running jobs, subagents, watches, branch, model, pin section, or non-current tier drops the `Activity` region and any empty `PropertyList` group with no empty `<dl>` or stray hairlines (pinned in Task 1 and Task 3).
4. **Disconnected hub marks multi-host sessions offline while still hiding single-host local:** When `connectionStore` is not `"ready"`, `useSessionHost` reports a known multi-host session as offline (matching About) while single-host local sessions still omit the `Host` row (pinned in Task 3).
5. **Dual-surface parity and About non-regression:** `DetailsPanelBody` keeps every existing `session-details-*` test ID, region label (`Goal`, `Usage`, `Workspace`, `Session`, `Launch settings`), single decorative `StatusDot`, `CopyButton`, and `Meter` ring unchanged while rendering through `SessionAboutParts` (pinned in Task 2).

---

### Task 1: Create shared `SessionAboutParts` module and stylesheet

**Files:**
- Create: `cmd/evener-hub/frontend/src/panes/session/chrome/sessionaboutparts.module.css`
- Create: `cmd/evener-hub/frontend/src/panes/session/chrome/SessionAboutParts.tsx`
- Create: `cmd/evener-hub/frontend/src/panes/session/chrome/SessionAboutParts.test.tsx`

**Interfaces:**
- Consumes: `PropertyList`, `type PropertyListRow`, `StatusDot`, `type CadenceState` from `../../../widgets`; `requireClass` from `../../../widgets/internal/requireClass`; `type SessionHost` from `@evener/appwire-client`; `toneAttention`, `toneDanger` from `../../../styles/tone.module.css`.
- Produces (exported from `SessionAboutParts.tsx`):
  - `SessionAboutStack({ compact?: boolean; dataState?: CadenceState; children: ReactNode })`
  - `SessionAboutGroup({ label: string; children: ReactNode })`
  - `SessionAboutPropertyGroup({ label: string; rows: readonly (PropertyListRow | null | undefined | false)[] })`
  - `export interface SessionMetricItem { key: string; label: string; value: ReactNode; testId?: string; scope?: string; capitalizeLabel?: boolean }`
  - `SessionMetricGrid({ items: readonly (SessionMetricItem | null | undefined | false)[] })`
  - `sessionDetailRow(label: string, value: ReactNode, options?: { testId?: string; mono?: boolean; wrap?: boolean; copyAction?: ReactNode; title?: string }): PropertyListRow`
  - `SessionStateValue({ state: CadenceState; text: ReactNode; testId?: string; statusKind?: string; tone?: "attention" | "danger"; muted?: boolean })`
  - `SessionHostValue({ host: SessionHost })`
  - `SessionModelValue({ label: string; effort?: string | null })`
  - `SessionAboutHeader({ title: string; state: CadenceState; statusText: ReactNode; statusKind?: string; statusTestId?: string; statusTone?: "attention" | "danger" })`
  - `SESSION_ABOUT_GROUP_CLASS: string` (so `DetailsPanel.tsx`'s interactive `GoalSection` `<section ref={groupRef}>` shares the exact same `.group` hairline class without duplicating CSS).

- [ ] **Step 1: Write failing unit tests in `SessionAboutParts.test.tsx`**

Write tests in `cmd/evener-hub/frontend/src/panes/session/chrome/SessionAboutParts.test.tsx` covering:
- `SessionAboutPropertyGroup` drops empty/falsy row lists (renders no `region`) and renders an inline `PropertyList` inside `role="region"` with `aria-label` when rows exist.
- `SessionMetricGrid` returns `null` for an empty/falsy list and renders each present item's `<dt>` and `<dd>` with `data-testid` and `data-scope`.
- `SessionStateValue` renders a single decorative `StatusDot` (`aria-hidden="true"`, matching `data-state`) with zero added `textContent` on the `testId` node, sets `data-status-kind` and `data-hue`, and keeps `role="img"` count at 0 (decorative).
- `SessionHostValue` renders the manifest host label without `session-details-host-state` when `online` is `true` or `null`, and renders `data-testid="session-details-host-state"` with `data-online="false"` when `online === false`.
- `SessionModelValue` renders the model sentinel alone when `effort` is absent and appends `data-testid="session-details-effort"` when `effort` is present.
- `SessionAboutHeader` renders a `Summary` region containing the full untruncated title sentinel and the shared `SessionStateValue` with its single decorative `StatusDot` and `statusTestId`/`statusKind`/`statusTone`.
- `SessionAboutStack` applies compact mode when `compact` is true and sets `data-state` when provided.

- [ ] **Step 2: Run the test to verify it fails**

Run from `cmd/evener-hub/frontend`:
`npx vitest run src/panes/session/chrome/SessionAboutParts.test.tsx`
Expected: FAIL because `SessionAboutParts.tsx` does not exist yet.

- [ ] **Step 3: Create `sessionaboutparts.module.css` and `SessionAboutParts.tsx`**

Create `cmd/evener-hub/frontend/src/panes/session/chrome/sessionaboutparts.module.css` with:
- `.stack` (`display: flex; flex-direction: column;`) and `.compact` (`min-width: 220px; max-width: 296px;` with `.compact > .group:first-child { padding-top: 0; }` and `.compact > .group:last-child { padding-bottom: 0; }`).
- `.group` (`display: flex; flex-direction: column; gap: var(--space-2); padding: var(--space-3) 0;`, `:first-child { padding-top: var(--space-1); }`, `.group + .group { border-top: 1px solid var(--edge); }`).
- `.headerTitle` (`color: var(--ink-hi); font-size: var(--font-size-ui); font-weight: var(--font-weight-semibold); line-height: var(--line-height-ui); overflow-wrap: anywhere;`).
- `.stateValue` (`display: inline-flex; align-items: flex-start; gap: var(--space-2); min-inline-size: 0; overflow-wrap: anywhere;`), `.stateDot` (`display: inline-flex; align-items: center; flex: none; min-block-size: 1lh;`), `.stateMuted` (`color: var(--ink-mid);`), `.stateAttention` (`composes: toneAttention from "../../../styles/tone.module.css"; color: var(--tone-ink);`), `.stateDanger` (`composes: toneDanger from "../../../styles/tone.module.css"; color: var(--tone-ink);`).
- `.metricGrid`, `.metricCell`, `.metricLabel`, `.metricLabelCapitalize`, `.metricValue` matching `detailspanel.module.css`.
- `.value`, `.wrapValue`, `.copyableValue`, `.effortInline`, `.hostOffline` matching `detailspanel.module.css`.
- Verify zero `ds-audit` widget-concept class prefixes (`*Card`, etc.) and zero literal colors or non-zero spacing/type `px` literals (note: `min-width`/`max-width` are allowed by `ds-audit`, matching existing `RailRow.module.css`).

Create `cmd/evener-hub/frontend/src/panes/session/chrome/SessionAboutParts.tsx` implementing every exported component and helper in the Interfaces block above.

- [ ] **Step 4: Run tests, token contract, typecheck, and Biome**

Run from `cmd/evener-hub/frontend`:
`npx vitest run src/panes/session/chrome/SessionAboutParts.test.tsx src/styles/token-contract.test.ts`
`npm run typecheck`
`npx biome check --write src/panes/session/chrome/SessionAboutParts.tsx src/panes/session/chrome/SessionAboutParts.test.tsx src/panes/session/chrome/sessionaboutparts.module.css`
Expected: all tests PASS, typecheck exits 0, Biome clean.

- [ ] **Step 5: Commit Task 1**

```bash
git add cmd/evener-hub/frontend/src/panes/session/chrome/SessionAboutParts.tsx cmd/evener-hub/frontend/src/panes/session/chrome/SessionAboutParts.test.tsx cmd/evener-hub/frontend/src/panes/session/chrome/sessionaboutparts.module.css
git commit -m "feat(web): extract shared SessionAboutParts building blocks

Co-authored-by: Evener 563832c (vertex-arc/gemini-4-neon) <0355FNoJoPX2lgucRgpU3S@magic-kingdom>"
```

---

### Task 2: Refactor `DetailsPanelBody` and `useSessionHost` to compose `SessionAboutParts`

**Files:**
- Modify: `cmd/evener-hub/frontend/src/panes/session/chrome/useSessionHost.ts`
- Modify: `cmd/evener-hub/frontend/src/panes/session/chrome/DetailsPanel.tsx`
- Modify: `cmd/evener-hub/frontend/src/panes/session/chrome/detailspanel.module.css`
- Modify: `cmd/evener-hub/frontend/src/panes/session/chrome/DetailsPanel.test.tsx`

**Interfaces:**
- Consumes: all exports from `./SessionAboutParts` created in Task 1.
- Produces:
  - `useSessionHost(ref: string, explicitHostId?: string): SessionHost | null` (resolves `explicitHostId || hostIdOf(ref)` so both `DetailsPanelBody` and `SessionContextCard` share the exact single-host-omission and manifest-label logic).
  - `DetailsPanelBody` preserving its exact public props (`DetailsPanelBodyProps`), regions (`Goal`, `Usage`, `Workspace`, `Session`, `Launch settings`), and `session-details-*` test IDs while delegating shared rendering to `SessionAboutParts`.

- [ ] **Step 1: Add failing test for `useSessionHost` explicit host override and `DetailsPanelBody` shared-part parity**

In `cmd/evener-hub/frontend/src/panes/session/chrome/DetailsPanel.test.tsx`, add a test verifying:
- `DetailsPanelBody` renders `SessionStateValue` inside `session-details-state` with exactly one decorative `StatusDot` (`aria-hidden="true"`, matching `data-state`) and no duplicate `StatusDot` across the panel.
- `useSessionHost("local:a", "buildbox")` resolves `"buildbox"` from the manifest when `explicitHostId` is provided, and returns `null` when `explicitHostId` is `"local"` on a single-host hub.

- [ ] **Step 2: Run the test to verify it fails**

Run from `cmd/evener-hub/frontend`:
`npx vitest run src/panes/session/chrome/DetailsPanel.test.tsx`
Expected: FAIL on the `useSessionHost` 2-arg call (`explicitHostId` not yet supported).

- [ ] **Step 3: Update `useSessionHost.ts`, `DetailsPanel.tsx`, and `detailspanel.module.css`**

- In `useSessionHost.ts`: accept optional `explicitHostId?: string` and compute `const hostId = explicitHostId || hostIdOf(ref);`.
- In `DetailsPanel.tsx`:
  - Replace local `detailRow` with `sessionDetailRow` from `./SessionAboutParts`.
  - Replace `<div className={CLASS.root}>` with `<SessionAboutStack>`.
  - Use `SESSION_ABOUT_GROUP_CLASS` on `GoalSection`'s `<section ref={groupRef}>` and `<SessionAboutGroup label="Usage">` / `<SessionAboutGroup label="Launch settings">`.
  - Replace the inline `<dl className={CLASS.metricGrid}>` block with `<SessionMetricGrid items={usageMetrics} />` (setting `capitalizeLabel: true` on the tokens metric).
  - Replace Workspace and Session `<section>` + `<PropertyList>` blocks with `<SessionAboutPropertyGroup label="Workspace" rows={workspaceRows} />` and `<SessionAboutPropertyGroup label="Session" rows={sessionRows} />`.
  - Render Host with `<SessionHostValue host={host} />`, State with `<SessionStateValue state={cadenceStateFor(model.status.type, { askPending: model.askPending })} text={model.status.type} />`, and Model with `<SessionModelValue label={modelLabel(model.modelProvider, model.model)} effort={effort} />`.
- In `detailspanel.module.css`: remove rules now owned by `sessionaboutparts.module.css` (`.root`, `.group`, `.metricGrid`, `.metricCell`, `.metricLabel`, `.metricLabelCapitalize`, `.metricValue`, `.value`, `.wrapValue`, `.copyableValue`, `.effortInline`, `.hostOffline`), keeping only Goal, Context readout (`.contextRow*`, `.dim`), and `.launchTitle`.

- [ ] **Step 4: Run tests, typecheck, and Biome**

Run from `cmd/evener-hub/frontend`:
`npx vitest run src/panes/session/chrome/DetailsPanel.test.tsx src/panes/session/chrome/SessionAboutParts.test.tsx src/shell/activitybar/AboutTab.test.tsx src/dev/SurfaceGallery.test.tsx src/styles/token-contract.test.ts`
`npm run typecheck`
`npx biome check --write src/panes/session/chrome/useSessionHost.ts src/panes/session/chrome/DetailsPanel.tsx src/panes/session/chrome/detailspanel.module.css src/panes/session/chrome/DetailsPanel.test.tsx`
Expected: all tests PASS, typecheck exits 0, Biome clean.

- [ ] **Step 5: Commit Task 2**

```bash
git add cmd/evener-hub/frontend/src/panes/session/chrome/useSessionHost.ts cmd/evener-hub/frontend/src/panes/session/chrome/DetailsPanel.tsx cmd/evener-hub/frontend/src/panes/session/chrome/detailspanel.module.css cmd/evener-hub/frontend/src/panes/session/chrome/DetailsPanel.test.tsx
git commit -m "refactor(web): compose DetailsPanelBody from SessionAboutParts

Co-authored-by: Evener 563832c (vertex-arc/gemini-4-neon) <0355FNoJoPX2lgucRgpU3S@magic-kingdom>"
```

---

### Task 3: Migrate `SessionContextCard` in `RailRow` to `SessionAboutParts` and verify end-to-end

**Files:**
- Modify: `cmd/evener-hub/frontend/src/shell/rail/RailRow.tsx`
- Modify: `cmd/evener-hub/frontend/src/shell/rail/RailRow.module.css`
- Modify: `cmd/evener-hub/frontend/src/shell/rail/RailRow.test.tsx`

**Interfaces:**
- Consumes: `SessionAboutStack`, `SessionAboutHeader`, `SessionAboutGroup`, `SessionAboutPropertyGroup`, `SessionMetricGrid`, `sessionDetailRow`, `SessionHostValue`, `SessionModelValue` from `../../panes/session/chrome/SessionAboutParts`, and `useSessionHost` from `../../panes/session/chrome/useSessionHost`.
- Produces: `SessionContextCard` rendered inside `SessionTitle`'s `<HoverCard>` with:
  1. `SessionAboutStack compact dataState={state}`
  2. `SessionAboutHeader` (`title={session.title}`, `state={state}`, `statusText={status.text}`, `statusKind={status.kind}`, `statusTestId="rail-context-status"`, `statusTone={state === "needs-you" ? "attention" : state === "failed" ? "danger" : undefined}`)
  3. `Activity` group (`SessionAboutGroup label="Activity"` wrapping `SessionMetricGrid` for `Jobs`, `Subagents`, `Watches`; omitted when all three are empty)
  4. `Workspace` group (`SessionAboutPropertyGroup label="Workspace"` with `Project` (`session.project`), `Branch` (`session.branch`, mono), `Host` (`useSessionHost(session.ref, session.host_id)` rendered via `<SessionHostValue host={host} />`, omitted on single-host local hubs))
  5. `Session` group (`SessionAboutPropertyGroup label="Session"` with `Model` (`session.model_name || session.model` via `<SessionModelValue>`, mono), `Pinned` (`pinSection`), `Tier` (non-`"current"` `session.tier`), `Updated` (`relativeAge(session.updated_at, now)`))

- [ ] **Step 1: Write failing tests in `RailRow.test.tsx` for the About-aligned hover card**

Update and add tests in `cmd/evener-hub/frontend/src/shell/rail/RailRow.test.tsx`:
- Update `"hovering the title opens the session context panel"` (lines 644-671): replace the superseded uppercase eyebrow check `within(panel).getByText("Session")` with semantic About region checks (`Summary`, `Activity`, `Workspace`, `Session`), verify `Activity` renders `<dl>` metric items, verify exactly one decorative `StatusDot` (`[data-state="working"][aria-hidden="true"]`) inside `rail-context-status`, and keep the sentinel value checks (title, project, host, branch, jobs, subagents, watches, tier, relative age).
- Update `"the context panel marks an offline host"` and `"the open context panel keeps an offline host during manifest revalidation"` (lines 941-986): seed `connectionStore.setState({ state: "ready" })` (matching `DetailsPanel.test.tsx`'s `seedHosts`) and assert About's shared `SessionHostValue` contract (`within(panel).getByTestId("session-details-host")` contains the manifest label and `within(panel).getByTestId("session-details-host-state").getAttribute("data-online")` is `"false"` while offline/revalidating, then absent when back online).
- Add new behavior tests pinning every remaining Review Focus case:
  1. Single-host local session omits `Host` in the hover card (matching About), even when `connectionStore` is disconnected.
  2. Multi-host session when `connectionStore` is disconnected marks the host offline via `data-testid="session-details-host-state"` (`data-online="false"`), matching About.
  3. Minimal quiet session (no jobs, subagents, watches, branch, model, pin section, non-current tier) omits the `Activity` region completely while keeping `Summary` and `Workspace`.
  4. `model_name` (e.g. `"gemini-4-neon"`) renders inside the `Session` region via `SessionModelValue` with mono styling, and is omitted when absent.
  5. Working session with a multi-line tool intent keeps `rail-context-status` `textContent` equal to the intent text alongside the single decorative `StatusDot` (`data-state="working"`).

- [ ] **Step 2: Run the test to verify it fails**

Run from `cmd/evener-hub/frontend`:
`npx vitest run src/shell/rail/RailRow.test.tsx`
Expected: FAIL on the new region, `StatusDot`, `Model`, single-host omission, and `session-details-host-state` assertions.

- [ ] **Step 3: Migrate `SessionContextCard` in `RailRow.tsx` and clean up `RailRow.module.css`**

- In `RailRow.tsx`:
  - Import `SessionAboutGroup`, `SessionAboutHeader`, `SessionAboutPropertyGroup`, `SessionAboutStack`, `SessionHostValue`, `SessionMetricGrid`, `SessionModelValue`, `sessionDetailRow` from `../../panes/session/chrome/SessionAboutParts`, and `useSessionHost` from `../../panes/session/chrome/useSessionHost`.
  - Remove unused `Eyebrow`, `PropertyList`, `type PropertyListRow` imports from `../../widgets` (keep only imports still referenced in `RailRow.tsx`).
  - Remove dead `useHostOnline` helper, dead `contextRow` helper, and dead `CLASS.contextCard` / `contextHead` / `contextStatus` / `contextSummary` entries.
  - Rewrite `SessionContextCard` to compose `SessionAboutStack` (`compact`, `dataState={state}`), `SessionAboutHeader`, optional `Activity` `SessionAboutGroup` with `SessionMetricGrid`, `Workspace` `SessionAboutPropertyGroup` (using `useSessionHost(session.ref, session.host_id)` + `SessionHostValue`), and `Session` `SessionAboutPropertyGroup` (`Model` via `SessionModelValue` from `session.model_name || session.model`, `Pinned`, `Tier`, `Updated`).
- In `RailRow.module.css`:
  - Delete `.contextCard`, `.contextHead`, `.contextStatus`, `.contextSummary`, and `.contextStatus[data-hue="attention"]` / `.contextStatus[data-hue="danger"]` (keeping `.whyReason[data-hue="attention"]` and `.whyReason[data-hue="danger"]` intact!).

- [ ] **Step 4: Run tests, token contract, `ds-audit`, typecheck, and Biome**

Run from `cmd/evener-hub/frontend`:
`npx vitest run src/shell/rail/RailRow.test.tsx src/shell/rail/Rail.test.tsx src/shell/rail/Rail.statusJourney.test.tsx src/panes/session/chrome/DetailsPanel.test.tsx src/panes/session/chrome/SessionAboutParts.test.tsx src/styles/token-contract.test.ts`
`npm run typecheck`
`node scripts/ds-audit.mjs`
`npx biome check --write src/shell/rail/RailRow.tsx src/shell/rail/RailRow.module.css src/shell/rail/RailRow.test.tsx`
Expected: all tests PASS, typecheck exits 0, Biome clean, `ds-audit` shows reduced widget-concept classes (`.contextCard` removed) and zero new literal bypasses.

- [x] **Step 5: Commit Task 3**

```bash
git add cmd/evener-hub/frontend/src/shell/rail/RailRow.tsx cmd/evener-hub/frontend/src/shell/rail/RailRow.module.css cmd/evener-hub/frontend/src/shell/rail/RailRow.test.tsx
git commit -m "feat(web): align session summary hover card with Overview About components

Co-authored-by: Evener 563832c (vertex-arc/gemini-4-neon) <0355FNoJoPX2lgucRgpU3S@magic-kingdom>"
```

---

### Task 4: Extract shared `SessionGoalReadOnlyGroup`, `SessionUsageGroup`, header detail excerpt, and compact line clamping into `SessionAboutParts` and `DetailsPanel`

**Files:**
- Modify: `cmd/evener-hub/frontend/src/panes/session/chrome/sessionaboutparts.module.css`
- Modify: `cmd/evener-hub/frontend/src/panes/session/chrome/SessionAboutParts.tsx`
- Modify: `cmd/evener-hub/frontend/src/panes/session/chrome/SessionAboutParts.test.tsx`
- Modify: `cmd/evener-hub/frontend/src/panes/session/chrome/DetailsPanel.tsx`
- Modify: `cmd/evener-hub/frontend/src/panes/session/chrome/detailspanel.module.css`
- Modify: `cmd/evener-hub/frontend/src/panes/session/chrome/DetailsPanel.test.tsx`

**Interfaces:**
- Consumes: `Meter` from `../../../widgets`; `formatTokenCount`, `type ThreadModel` from `@evener/appwire-client`; `sessionTokens`, `tokenUnitLabel` from `./detailsAccounting`; `assumedWindowMark`, `contextTone`, `effectiveContextStatus`, `formatWorkDuration`, `totalWorkMillis` from `./statusFormat`.
- Produces (additional/updated exports from `SessionAboutParts.tsx`):
  - `SessionGoalHeader({ status?: string })` — renders `.goalHead` (`Goal` label + optional exception/terminal status badge with `data-testid="session-details-goal-status"` and `data-state={statusKey}`, suppressing `"active"`).
  - `SessionGoalReadOnlyGroup({ objective: string; status?: string; clamp?: boolean })` — returns `null` when `objective.trim()` is empty; otherwise renders `<SessionAboutGroup label="Goal">` with `<SessionGoalHeader status={status} />` and `<p data-testid="session-details-goal">` (applying 3-line clamp when `clamp` is true).
  - `SessionUsageGroup({ model: ThreadModel; now: number })` — exact Usage section extracted from `DetailsPanelBody`: circular `<Meter variant="ring" />` context readout (`data-testid="session-details-context"`, omitted for ended/closed or `ceiling <= 0`) + 2x2 `<SessionMetricGrid>` (Cost, Work time, Tokens, Failed tools, Queue); returns `null` when neither context nor metrics exist.
  - `SessionAboutHeader` gains optional `detail?: ReactNode` and `detailTestId?: string` (rendered below `SessionStateValue` via `SessionAboutCaption` with 2-line clamp), and composes `<SessionAboutGroup label="Summary">` instead of duplicating `<section className={CLASS.group}>`.
  - `SessionAboutCaption({ children: ReactNode; testId?: string; clamp?: boolean })` — quiet caption line (`--font-size-caption`, `--ink-mid`, `--line-height-ui`, `overflow-wrap: anywhere`, optional 2-line clamp) shared by `SessionAboutHeader`'s contextual detail and `SessionContextCard`'s active `taskLine`.
  - `SESSION_ABOUT_DIM_CLASS: string` — exported so `DetailsPanel.tsx` shares `.dim` without duplicating it in `detailspanel.module.css`.
  - `sessionDetailRow` gains optional `clampLines?: 2` in `options` (applies `.clampTwoLines` on the value wrapper so long machine-shaped values in non-scrollable hover cards stay bounded to 2 lines without dropping wrapping on ordinary values).
  - `SessionStateValue` makes `tone` and `muted` mutually exclusive (`tone` wins; `.stateMuted` applies only when `muted && !tone`).

- [ ] **Step 1: Write failing unit tests in `SessionAboutParts.test.tsx`**

Add tests covering:
- `SessionGoalReadOnlyGroup` returns `null` when objective is empty/whitespace; renders `Goal` region with `session-details-goal`, suppresses `"active"` status, shows exception status (`blocked` -> `data-state="blocked"`), and applies clamp class when `clamp` is true.
- `SessionUsageGroup` returns `null` when ended with no metrics; renders `Usage` region with `session-details-context` (`Meter` ring), `session-details-cost`, `session-details-work-time`, `session-details-tokens` (with `data-scope`), `session-details-failed-tool-calls`, and `session-details-queue` when present, omitting `session-details-context` for ended sessions while keeping persisted metrics.
- `SessionAboutHeader` renders optional `detail` with `detailTestId` when provided and omits it when absent.
- `sessionDetailRow` with `clampLines: 2` applies the clamp class to the value span.
- `SessionStateValue` with both `muted` and `tone="danger"` applies only the danger tone class (not `stateMuted`).

- [ ] **Step 2: Run the test to verify it fails**

Run from `cmd/evener-hub/frontend`:
`npx vitest run src/panes/session/chrome/SessionAboutParts.test.tsx`
Expected: FAIL because `SessionGoalReadOnlyGroup` and `SessionUsageGroup` do not exist yet.

- [ ] **Step 3: Move Goal header/read-only and Usage group into `SessionAboutParts` and compose them in `DetailsPanel.tsx`**

- In `sessionaboutparts.module.css`:
  - Move `.goalHead`, `.goalLabel`, `.goalBlocked`, `.goalNote`, `.goalReadOnly`, `.contextRow`, `.contextLead`, `.contextGauge`, `.contextPercent`, `.contextRemaining`, and `.dim` from `detailspanel.module.css`.
  - Add `.headerDetail` (2-line clamp, `color: var(--ink-mid); font-size: var(--font-size-caption); line-height: var(--line-height-ui); overflow-wrap: anywhere;`), `.goalReadOnlyClamp` (3-line clamp), and `.clampTwoLines` (2-line clamp with `overflow-wrap: anywhere;`).
  - Zero raw colors, zero literal px in spacing/type/radius/weight, zero `ds-audit` widget-concept class names.
- In `SessionAboutParts.tsx`:
  - Implement `SessionGoalHeader`, `SessionGoalReadOnlyGroup`, `SessionUsageGroup`, `SessionAboutHeader` detail prop + `<SessionAboutGroup label="Summary">` composition, `sessionDetailRow` `clampLines`, and `SessionStateValue` mutually exclusive `tone` vs `muted`.
- In `DetailsPanel.tsx` and `detailspanel.module.css`:
  - Compose `SessionGoalHeader` inside `GoalSection` (and use `SessionGoalReadOnlyGroup` or shared `.goalReadOnly` class when `!canEdit`).
  - Replace the entire inline Usage computation and JSX in `DetailsPanelBody` with `<SessionUsageGroup model={model} now={now} />`.
  - Delete moved CSS classes from `detailspanel.module.css` (keep `.dim` only if still referenced in `DetailsPanel.tsx`, or export/use a small `SessionDimText` / shared class from `SessionAboutParts`).

- [ ] **Step 4: Run tests, token contract, `ds-audit`, typecheck, and Biome**

Run from `cmd/evener-hub/frontend`:
`npx vitest run src/panes/session/chrome/SessionAboutParts.test.tsx src/panes/session/chrome/DetailsPanel.test.tsx src/shell/activitybar/AboutTab.test.tsx src/dev/SurfaceGallery.test.tsx src/styles/token-contract.test.ts`
`npm run typecheck`
`node scripts/ds-audit.mjs`
`npx biome check --write src/panes/session/chrome/SessionAboutParts.tsx src/panes/session/chrome/SessionAboutParts.test.tsx src/panes/session/chrome/sessionaboutparts.module.css src/panes/session/chrome/DetailsPanel.tsx src/panes/session/chrome/detailspanel.module.css src/panes/session/chrome/DetailsPanel.test.tsx`
Expected: all tests PASS, typecheck exits 0, Biome clean, `ds-audit` adds zero bypasses/literals.

- [ ] **Step 5: Commit Task 4**

Commit only the 6 owned files with your standard commit provenance trailer.

---

### Task 5: Enrich `SessionContextCard` with all instant rail fields, metadata-only hover hydration, and evergreen doc update

**Files:**
- Modify: `cmd/evener-hub/frontend/src/shell/rail/RailRow.tsx`
- Modify: `cmd/evener-hub/frontend/src/shell/rail/RailRow.test.tsx`
- Modify: `docs/product/session-activity.md`

**Interfaces:**
- Consumes: `SessionAboutStack`, `SessionAboutHeader`, `SessionAboutGroup`, `SessionAboutPropertyGroup`, `SessionAboutCaption`, `SessionMetricGrid`, `SessionGoalReadOnlyGroup`, `SessionUsageGroup`, `sessionDetailRow`, `SessionHostValue`, `SessionModelValue` from `../../panes/session/chrome/SessionAboutParts`; `useSessionHost` from `../../panes/session/chrome/useSessionHost`; `formatTimestamp` from `../../panes/session/chrome/detailsAccounting`; `modelLabel` from `../../panes/session/chrome/statusFormat`; `effortReadout`, `sessionEffortLevels`, `taskSettledCount` from `@evener/appwire-client`; `taskLine` from `@evener/appwire-client/state/navigation`; `threadsStore`, `useThreadsStore` from `../../stores/threads`; `useConnectionStore` from `../../stores/connection`.
- Produces:
  - `useHoverThreadModel(ref: string, enabled: boolean): ThreadModel | undefined` (local to `RailRow.tsx` or clean helper): reads `threads.get(ref) ?? watchedThreads.get(ref)` synchronously; when `enabled && client && !hasStoreModel`, acquires `acquireThreadSubscription(client, ref)`, performs one metadata-only `lease.read(...)` with `includeTurns: false` and all transcript content categories and diagnostics excluded, hydrates into local card state only, and releases the lease immediately in `.finally()` and cleanup.
  - Enriched `SessionContextCard` rendering:
    1. `SessionAboutHeader`: `title`, `SessionStateValue` (`rail-context-status`), and contextual `detail` (`rail-context-detail`: pending `question.text`, pending `approval_tool` + `approval_target`, `failure.title`, or idle/finished `last_message`).
    2. `SessionGoalReadOnlyGroup` (`clamp`, when hydrated and objective non-empty).
    3. `SessionUsageGroup` (when hydrated).
    4. `Activity` `SessionAboutGroup`: `SessionMetricGrid` (`Jobs`, `Subagents`, `Watches`, `Tasks` as `${taskSettledCount(session.tasks)} / ${session.tasks.total}` with `testId: "rail-context-tasks"`) + optional `taskLine(session)` caption (`data-testid="rail-context-current-task"`).
    5. `Workspace` `SessionAboutPropertyGroup`: `Directory` (`hydrated?.cwd`, mono, `clampLines: 2`, `testId: "session-details-cwd"`), `Project`, `Branch` (`hydrated?.gitBranch || session.branch`, mono, `clampLines: 2`, `testId: "session-details-branch"`), `Host` (`useSessionHost(session.ref, session.host_id)` + `SessionHostValue`, `testId: "session-details-host"`).
    6. `Session` `SessionAboutPropertyGroup`: `Model` (hydrated `modelLabel` + inline `effort`, else rail `model_name || model`, mono, `clampLines: 2`, `testId: "session-details-model"`), `Session ID` (`hydrated?.threadId || session.session_id`, mono, `clampLines: 2`, `testId: "session-details-id"`), `Role` (`Manager` when `hydrated?.manager`, `testId: "session-details-manager"`), `Pinned`, `Tier`, `Started` (`formatTimestamp(hydrated?.createdAt || session.created_at)`, `testId: "session-details-created"`), `Updated` (live `relativeAge(session.updated_at, now)`).

- [ ] **Step 1: Write failing tests in `RailRow.test.tsx`**

Add behavior tests covering:
- **Instant rail fields (disconnected / zero extra RPCs):**
  - `Tasks` (`rail-context-tasks`: settled / total) and in-progress `taskLine` (`rail-context-current-task`) render inside `Activity` region.
  - Contextual `rail-context-detail` renders pending `question.text` (when `ask_pending`), pending `approval_tool`/`approval_target` (when `approval_pending`), `failure.title` (when `errored`), and `last_message` (when idle/ended, omitted when working).
  - `Session ID` (`session-details-id`) and `Started` (`session-details-created` from `created_at`) render inside `Session` region from rail data alone.
- **Metadata-only hover hydration (no turns, no transcript content, no diagnostics):**
  - Hovering an unopened session while `connectionStore` is `"ready"` calls `thread/read` with `includeTurns: false`, progressively renders About's `Goal` (`session-details-goal`), `Usage` (`session-details-context`, `session-details-cost`, `session-details-tokens`), `Directory` (`session-details-cwd`), `Model` + inline `effort` (`session-details-effort`), and `Role` (`session-details-manager`), and releases the watched model (`watchedThreads.has(ref) === false`) when hover ends.
  - Hovering a session already open in `threadsStore.threads` displays its Goal and Usage immediately with zero `thread/read` RPCs.
  - Hovering an offline remote session skips `thread/read` and keeps instant rail fields intact; a rejected `thread/read` degrades silently with zero errors while keeping instant rail fields visible.

- [ ] **Step 2: Run the test to verify it fails**

Run from `cmd/evener-hub/frontend`:
`npx vitest run src/shell/rail/RailRow.test.tsx`
Expected: FAIL on the new instant rail fields and lean hydration assertions.

- [ ] **Step 3: Implement rich rail fields, `useHoverThreadModel` hydration, and update `docs/product/session-activity.md`**

- Update `RailRow.tsx` as specified in the Interfaces block.
- Keep `SessionContextCard` clean and readable; reuse `taskSettledCount`, `taskLine`, `formatTimestamp`, `modelLabel`, `effortReadout`, `sessionEffortLevels`, `SessionGoalReadOnlyGroup`, `SessionUsageGroup`, and `SessionAboutParts` without duplicating any formatting or CSS.
- Update `docs/product/session-activity.md` lines 4-10 to describe the full set of instant navigation summary fields plus the lean `thread/read` (`includeTurns: false`) hydration while the hover card is open.

- [ ] **Step 4: Run tests, token contract, `ds-audit`, typecheck, and Biome**

Run from `cmd/evener-hub/frontend`:
`npx vitest run src/shell/rail/RailRow.test.tsx src/shell/rail/Rail.test.tsx src/shell/rail/Rail.statusJourney.test.tsx src/panes/session/chrome/DetailsPanel.test.tsx src/panes/session/chrome/SessionAboutParts.test.tsx src/styles/token-contract.test.ts`
`npm run typecheck`
`node scripts/ds-audit.mjs`
`npx biome check --write src/shell/rail/RailRow.tsx src/shell/rail/RailRow.test.tsx`
Expected: all tests PASS, typecheck exits 0, Biome clean, `ds-audit` shows zero new bypasses/literals.

- [ ] **Step 5: Commit Task 5**

Commit only `RailRow.tsx`, `RailRow.test.tsx`, and `docs/product/session-activity.md` with your standard commit provenance trailer.

---

### Final Verification Gate (after all tasks pass review)

- [ ] Run whole-branch final review (`lunaroute/glm-5.3` or `lunaroute/deepseek-4.1-flash` — read-only diff review, zero duplicate full-suite runs!).
- [ ] Run `make test-web` from the repository root (full frontend typecheck, Biome CI, and unit test suite).
- [ ] Run real Chrome `npm run shellguard` (verifying `checkSessionHoverCards` with hydrated `thread/read` passes dark/light/mobile viewport bounds) AND inspect a realistic populated-session screenshot!
- [ ] Run `/simplify-code` pass before finishing/PR.

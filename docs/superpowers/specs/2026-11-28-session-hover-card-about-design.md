# Session Summary Hover Card Aligned with Overview About

## Intent and why

The sidebar's session summary hover card (`SessionContextCard` in `cmd/evener-hub/frontend/src/shell/rail/RailRow.tsx`) should match the Overview panel's About pane (`DetailsPanelBody` in `cmd/evener-hub/frontend/src/panes/session/chrome/DetailsPanel.tsx`) and actually share its components, so both surfaces feel like one consistent UI and hovering a sidebar session surfaces rich, useful context immediately and progressively.

## Goals

- Extract About's reusable section, goal, usage (circular `Meter` ring + 2x2 metric grid), metric-grid, and metadata-row building blocks into `SessionAboutParts.tsx` and `sessionaboutparts.module.css` so `DetailsPanelBody` and `SessionContextCard` render through the exact same components and stylesheet.
- Show rich rail data instantaneously on hover (zero extra RPCs): full title, single-`StatusDot` live status/intent, contextual detail excerpt (`question.text`, `approval_tool`/`approval_target`, `failure.title`, or `last_message`), Activity metrics (`Jobs`, `Subagents`, `Watches`, `Tasks` + current `taskLine`), Workspace (`Project`, `Branch`, `Host` via `useSessionHost`), and Session (`Model`, `Session ID`, `Pinned`, `Tier`, `Started`, live `Updated`).
- Hydrate lean `ThreadModel` metadata on hover (reading already-open `threadsStore.threads` or already-watched `threadsStore.watchedThreads` immediately with zero RPC, or performing one metadata-only `thread/read` with `includeTurns: false` and all transcript content categories and diagnostics excluded via `acquireThreadSubscription`, releasing the lease immediately as soon as the snapshot lands and holding the snapshot only in local card state) to progressively enrich the hover card with About's read-only `SessionGoalReadOnlyGroup`, `SessionUsageGroup` (context ring + Cost / Work time / Tokens / Failed tools / Queue), `Directory`, hydrated `Branch`, `Model` + inline effort, and `Role`.
- Keep the non-scrollable hover card cleanly bounded even on long paths, branches, goals, or IDs by clamping long hover values (2 lines on long machine-shaped rows and excerpts, 3 lines on Goal) while preserving full wrapping in the scrollable About pane.
- Keep evergreen docs (`docs/product/session-activity.md`) in sync with the hover card's fields and lean read lifecycle.

## Non-goals

- Transferring transcript turns on hover (`includeTurns` remains `false`).
- Making `HoverCard` interactive (`pointer-events: none` stays unchanged; no copy buttons, inline Goal editor, or collapsible Launch settings disclosure in hover).
- Changing transcript `EntityRef` hover cards (jobs, delegates, watches) or adding new widget APIs in `src/widgets`.

## Anti-goals

- Duplicating About's hairline dividers, Goal header, Usage ring/metric grid, `StatusDot` state row, or offline host styling in rail stylesheets.
- Rendering more than one `StatusDot` in the hover card, letting failed/offline metadata reads emit unhandled rejections or break instant rail fields, streaming transcript updates or growing `threadsStore` watch maps on hover, or letting long hydrated strings overflow the viewport in `shellguard`.
- Regressing existing `DetailsPanelBody` test IDs, hover-card placement/resize/long-press behavior, `ds-audit`, or `token-contract`.

## Constraints

- `HoverCard` remains non-interactive (`pointer-events: none`), portaled to `document.body`, `max-width: min(320px, calc(100vw - var(--space-4)))`, preserving `aria-describedby` and `shellguard` hover-card geometry invariants (re-measuring cleanly via `HoverCard`'s existing `ResizeObserver` when hydrated sections appear).
- Compose strictly from existing `src/widgets` barrel exports (`PropertyList`, `StatusDot`, `Meter`, `HoverCard`) and shared CSS tokens/recipes (`src/styles/tone.module.css`).
- Skip the metadata read when `connectionStore.state !== "ready"`, when `threadsStore.threads.has(ref)` or `threadsStore.watchedThreads.has(ref)` already holds a model, or when the session/host is known offline.

## Approaches

1. **Shared About building blocks + progressive metadata-only hydration (selected):** Extract reusable presentational components from `DetailsPanel.tsx` and `detailspanel.module.css` into `SessionAboutParts.tsx` and `sessionaboutparts.module.css` (`SessionAboutStack`, `SessionAboutGroup`, `SessionAboutPropertyGroup`, `SessionMetricGrid`, `SessionGoalHeader`, `SessionGoalReadOnlyGroup`, `SessionUsageGroup`, `sessionDetailRow`, `SessionStateValue`, `SessionHostValue`, `SessionModelValue`, `SessionAboutHeader`). `DetailsPanelBody` composes them alongside its interactive Goal editor, CopyButtons, and Launch Disclosure; `SessionContextCard` renders instant rail facts immediately through the same components and progressively adds hydrated Goal, Usage, Directory, effort, and Role from an existing store model or one content-excluded metadata read via `acquireThreadSubscription` released as soon as the snapshot lands.
2. **Rail data only without hover hydration (superseded after visual review):** Instant and compact, but left Goal, context ring, Cost, Work time, Tokens, and Directory absent even when hovering sessions in the sidebar.
3. **One unified `SessionAboutView` with adapters (not selected):** Adds adapter indirection to carry About's interactive controls alongside read-only hover slots.

## Decided layout and behavior

Card structure inside `SessionAboutStack compact`, separated by `1px solid var(--edge)` hairlines (empty groups omitted):

1. **Summary (`SessionAboutHeader`):** Full untruncated `session.title`, `SessionStateValue` (single decorative `StatusDot` + live status/intent carrying `data-testid="rail-context-status"`), and optional 2-line-clamped contextual detail excerpt (`question.text`, `approval_tool` + `approval_target`, `failure.title`, or `last_message` on idle/finished/ended sessions; `data-testid="rail-context-detail"`).
2. **Goal (`SessionGoalReadOnlyGroup`, when hydrated and non-empty):** About's Goal header (suppressing `"active"`, styling exception/terminal states) + 3-line-clamped objective (`data-testid="session-details-goal"`).
3. **Usage (`SessionUsageGroup`, when hydrated and context or metrics exist):** About's exact circular `Meter variant="ring"` context readout + 2x2 `SessionMetricGrid` (Cost, Work time, Tokens, Failed tools, Queue).
4. **Activity (`SessionAboutGroup` + `SessionMetricGrid`, instant from rail when present):** `Jobs`, `Subagents`, `Watches`, `Tasks` (`settled / total`), plus optional current `taskLine` caption (`data-testid="rail-context-current-task"`).
5. **Workspace (`SessionAboutPropertyGroup`):** `Directory` (when hydrated, mono, 2-line clamp), `Project`, `Branch` (hydrated or rail, mono, 2-line clamp), and `Host` (`useSessionHost(session.ref, session.host_id)` via `SessionHostValue`).
6. **Session (`SessionAboutPropertyGroup`):** `Model` (hydrated `modelLabel` + inline effort via `SessionModelValue`, else rail `model_name`/`model`, mono, 2-line clamp), `Session ID` (hydrated `threadId` or rail `session_id`, mono, 2-line clamp), `Role` (`Manager` when hydrated), `Pinned`, `Tier`, `Started` (`formatTimestamp(hydrated?.createdAt || session.created_at)`), and live ticking `Updated` (`relativeAge`).

## Left to the builder

- Exact `useHoverThreadModel` hook placement and clean subscription teardown.
- Capturing realistic populated-session dark/light screenshots alongside `shellguard` verification so the enriched density can be visually verified end to end.

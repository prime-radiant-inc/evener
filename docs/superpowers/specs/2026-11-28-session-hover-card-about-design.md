# Session Summary Hover Card Aligned with Overview About

## Intent and why

The sidebar's session summary hover card (`SessionContextCard` in `cmd/evener-hub/frontend/src/shell/rail/RailRow.tsx`) should match the Overview panel's About pane (`DetailsPanelBody` in `cmd/evener-hub/frontend/src/panes/session/chrome/DetailsPanel.tsx`) and actually share its components, so both surfaces feel like one consistent UI and hovering a sidebar session surfaces rich, useful context immediately.

## Goals

- Extract About's reusable section, goal, usage (circular `Meter` ring + 2x2 metric grid), metric-grid, and metadata-row building blocks into `SessionAboutParts.tsx` and `sessionaboutparts.module.css` so `DetailsPanelBody` and `SessionContextCard` render through the exact same components and stylesheet.
- Show rich rail data instantaneously on hover (zero extra RPCs): full title, single-`StatusDot` live status/intent, contextual detail excerpt (`question.text`, `approval_tool`/`approval_target`, `failure.title`, or `last_message`), Activity metrics (`Jobs`, `Subagents`, `Watches`, `Tasks` + current `taskLine`), Workspace (`Project`, `Branch`, `Host` via `useSessionHost`), and Session (`Model`, `Session ID`, `Pinned`, `Tier`, `Started`, live `Updated`).
- Reuse already-open or already-watched `ThreadModel` state from `threadsStore` (`threads.get(ref) ?? watchedThreads.get(ref)`) with zero additional RPCs, and for unopened online sessions issue one non-subscribing `evener/thread/metadata/read` snapshot (holding the hydrated model only in local card state until unmount) to enrich the hover card with About's read-only `SessionGoalReadOnlyGroup`, `SessionUsageGroup` (context ring + Cost / Work time / Tokens / Failed tools / Queue), `Directory`, hydrated `Branch`, `Model` + inline effort, and `Role`.
- Keep the non-scrollable hover card cleanly bounded even on long paths, branches, goals, or IDs by clamping long hover values (2 lines on Branch, Model label, and Goal; 3 lines on status intent; 1 line on Directory, Session ID, and compact captions, tightening Branch to 1 line and status to 2 lines below 560px) while preserving full untruncated titles and full wrapping in the scrollable About pane.
- Keep evergreen docs (`docs/product/session-activity.md`) in sync with the hover card's fields and non-subscribing metadata read lifecycle.

## Non-goals

- Starting `thread/read` subscriptions or transferring transcript turns/diagnostics on hover.
- Making `HoverCard` interactive (`pointer-events: none` stays unchanged; no copy buttons, inline Goal editor, or collapsible Launch settings disclosure in hover).
- Changing transcript `EntityRef` hover cards (jobs, delegates, watches) or adding new widget APIs in `src/widgets`.

## Anti-goals

- Duplicating About's hairline dividers, Goal header, Usage ring/metric grid, `StatusDot` state row, or offline host styling in rail stylesheets.
- Rendering more than one `StatusDot` in the hover card, issuing `thread/read` RPCs when hovering unopened sessions, or letting long enriched strings overflow the viewport in `shellguard`.
- Regressing existing `DetailsPanelBody` test IDs, hover-card placement/resize/long-press behavior, `ds-audit`, or `token-contract`.

## Constraints

- `HoverCard` remains non-interactive (`pointer-events: none`), portaled to `document.body`, `max-width: min(320px, calc(100vw - var(--space-4)))`, preserving `aria-describedby` and `shellguard` hover-card geometry invariants (re-measuring cleanly via `HoverCard`'s existing `ResizeObserver` when hydrated sections appear).
- Compose strictly from existing `src/widgets` barrel exports (`PropertyList`, `StatusDot`, `Meter`, `HoverCard`) and shared CSS tokens/recipes (`src/styles/tone.module.css`).
- Zero `thread/read` subscriptions on hover: `SessionContextCard` reads `threadsStore.threads.get(ref) ?? threadsStore.watchedThreads.get(ref)` synchronously, and only calls non-subscribing `evener/thread/metadata/read` when no store model exists and the session and host are online.

## Approaches

1. **Shared About building blocks + non-subscribing metadata hydration (selected):** Extract reusable presentational components from `DetailsPanel.tsx` and `detailspanel.module.css` into `SessionAboutParts.tsx` and `sessionaboutparts.module.css` (`SessionAboutStack`, `SessionAboutGroup`, `SessionAboutPropertyGroup`, `SessionMetricGrid`, `SessionGoalHeader`, `SessionGoalReadOnlyGroup`, `SessionUsageGroup`, `sessionDetailRow`, `SessionStateValue`, `SessionHostValue`, `SessionModelValue`, `SessionAboutHeader`). `DetailsPanelBody` composes them alongside its interactive Goal editor, CopyButtons, and Launch Disclosure; `SessionContextCard` renders instant rail facts immediately through the same components, reuses already-open or already-watched `ThreadModel` state from `threadsStore` with zero RPCs, and hydrates unopened online sessions via non-subscribing `evener/thread/metadata/read`.
2. **Rail data only without hover hydration (superseded after visual review):** Instant and compact, but left Goal, context ring, Cost, Work time, Tokens, and Directory absent even when hovering sessions in the sidebar.
3. **One unified `SessionAboutView` with adapters (not selected):** Adds adapter indirection to carry About's interactive controls alongside read-only hover slots.

## Decided layout and behavior

Card structure inside `SessionAboutStack compact`, separated by `1px solid var(--edge)` hairlines (empty groups omitted):

1. **Summary (`SessionAboutHeader`):** Full untruncated `session.title`, `SessionStateValue` (single decorative `StatusDot` + live status/intent clamped to 3 lines on desktop and 2 lines below 560px, carrying `data-testid="rail-context-status"`), and optional single-line compact contextual detail excerpt (`question.text`, `approval_tool` + `approval_target`, `failure.title`, or `last_message` on idle/finished/ended sessions; `data-testid="rail-context-detail"`).
2. **Goal (`SessionGoalReadOnlyGroup`, when hydrated and non-empty):** About's Goal header (suppressing `"active"`, styling exception/terminal states) + clamped objective (2 lines on desktop, 1 line below 860px; `data-testid="session-details-goal"`).
3. **Usage (`SessionUsageGroup`, when hydrated and context or metrics exist):** About's exact circular `Meter variant="ring"` context readout + 2x2 `SessionMetricGrid` (Cost, Work time, Tokens, Failed tools, Queue).
4. **Activity (`SessionAboutGroup` + `SessionMetricGrid`, instant from rail when present):** `Jobs`, `Subagents`, `Watches`, `Tasks` (`settled / total`), plus optional compact `taskLine` caption (`data-testid="rail-context-current-task"`).
5. **Workspace (`SessionAboutPropertyGroup`):** `Directory` (when hydrated, mono, 1-line clamp), `Project`, `Branch` (hydrated or rail, mono, 2-line clamp on desktop and 1-line below 560px), and `Host` (`useSessionHost(session.ref)` via `SessionHostValue`).
6. **Session (`SessionAboutPropertyGroup`):** `Model` (hydrated `modelLabel` + inline effort via `SessionModelValue` with a 2-line label clamp keeping effort visible, else rail `model_name`/`model`, mono), `Session ID` (hydrated `threadId` or rail `session_id`, mono, 1-line clamp), `Role` (`Manager` when hydrated), `Pinned`, `Tier`, `Started` (`formatTimestamp(hydrated?.createdAt || session.created_at)`), and live ticking `Updated` (`relativeAge`).

## Left to the builder

- Capturing realistic populated-session dark/light screenshots alongside `shellguard` verification so the enriched density can be visually verified end to end.

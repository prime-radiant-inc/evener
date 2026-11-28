# Session Summary Hover Card Aligned with Overview About

## Intent and why

The sidebar's session summary hover card (`SessionContextCard` in `cmd/evener-hub/frontend/src/shell/rail/RailRow.tsx`) currently renders its own bespoke header and flat property list, visually and structurally separate from the Overview panel's About pane (`DetailsPanelBody` in `cmd/evener-hub/frontend/src/panes/session/chrome/DetailsPanel.tsx`). Both surfaces describe the same session at the same `320px` width. Extracting About's shared layout and value components and composing the hover card from them gives users one consistent visual language and eliminates duplicated session-fact rendering.

## Goals

- Extract About's reusable section, metric-grid, and metadata-row building blocks so `DetailsPanelBody` and `SessionContextCard` render through the same components and stylesheet.
- Keep hover instant by rendering strictly from rail data already in memory (`RailSession`, `useNavigationStore`, `useSessionHost`, `useSessionActivityRead`, `useRailNow`) with zero extra `thread/read` RPCs.
- Match About's calm, pill-free, hairline-divided layout in the hover card: full-width title and single-`StatusDot` live status at the top, 2x2 metric grid for live rail activity, Workspace group, and Session group.
- Match About's host behavior through `useSessionHost`: omit `Host` on single-host local hubs, use manifest host labels, and show About's danger `offline` indicator when offline.

## Non-goals

- Hydrating `ThreadModel` on hover. Goal, context ring, cost, work time, tokens, directory, session ID, role, and launch settings stay in Overview About.
- Making `HoverCard` interactive. `HoverCard` stays `pointer-events: none` with no copy buttons, inline Goal editor, or collapsible disclosures.
- Changing transcript `EntityRef` hover cards (jobs, delegates, watches) or adding new widget APIs in `src/widgets`.

## Anti-goals

- Duplicating About's hairline dividers, 2x2 metric grid, `StatusDot` state row, or offline host styling in rail stylesheets.
- Rendering more than one `StatusDot` in the hover card or truncating the session title or live status inside the card.
- Regressing existing `DetailsPanelBody` test IDs, hover-card placement/resize/long-press behavior, `ds-audit`, or `token-contract`.

## Constraints

- `HoverCard` remains non-interactive (`pointer-events: none`), portaled to `document.body`, `max-width: min(320px, calc(100vw - var(--space-4)))`, preserving `aria-describedby` and `shellguard` hover-card geometry invariants.
- Compose strictly from existing `src/widgets` barrel exports (`PropertyList`, `StatusDot`, `HoverCard`) and shared CSS tokens/recipes (`src/styles/tone.module.css`).
- Size budget: small change (~150-200 production lines across shared About parts, `DetailsPanel`, and `RailRow`, plus tests).

## Approaches

1. **Shared About building blocks (selected):** Extract reusable presentational components from `DetailsPanel.tsx` and `detailspanel.module.css` into `cmd/evener-hub/frontend/src/panes/session/chrome/SessionAboutParts.tsx` and `sessionaboutparts.module.css` (`SessionAboutStack`, `SessionAboutGroup`, `SessionAboutPropertyGroup`, `SessionMetricGrid`, `sessionDetailRow`, `SessionStateValue`, `SessionHostValue`, `SessionModelValue`). `DetailsPanelBody` and `SessionContextCard` each compose those directly. This keeps dependency direction clean (rail imports shared About components; About stays unaware of rail state) and keeps interactive About controls (Goal editor, `CopyButton`, Launch `Disclosure`) local to `DetailsPanelBody` without a heavy view-model adapter.
2. **One unified `SessionAboutView` with adapters (not selected):** Normalize `ThreadModel` and `RailSession` into one view-model rendered by a single shell component. Guarantees section order structurally, but adds adapter indirection to carry About's interactive sections alongside read-only hover slots.

## Decided layout and behavior

- **Data depth:** rail data only (no `watchThread` or `thread/read` on hover).
- **Card structure** (top to bottom inside `SessionAboutStack`, separated by `1px solid var(--edge)` hairlines; empty groups are omitted):

```text
Fix Memory Extraction For AI Colleagues
● Updating whiteboard while 9-episode
  EmbeddingGemma 2 pipelined backfill runs
------------------------------------------
Jobs                 Subagents
1 running            2 failed, 10 done
------------------------------------------
Project     sen2
Branch      main
Host        buildbox  offline      (multi-host only)
------------------------------------------
Model       gemini-4-neon
Pinned      Client                 (when pinned)
Tier        live                   (when non-current)
Updated     1m
```

1. **Header group:** Full untruncated `session.title` at the top (replacing the uppercase `SESSION` eyebrow), with `SessionStateValue` (`<StatusDot decorative />` + `status.text`, carrying `data-testid="rail-context-status"` and `data-status-kind`) wrapping across the full card width directly underneath. Attention and danger states apply semantic text tone through `tone.module.css` (and `data-hue`).
2. **Activity group (when present):** `SessionMetricGrid` (the 2x2 `<dl>` grid About uses for Usage metrics) displaying `Jobs` (`N running`), `Subagents` (`N running, N failed, N done`), and `Watches` (`watchCountLabel(...)`).
3. **Workspace group (`SessionAboutPropertyGroup`):** `Project` (`session.project`), `Branch` (`session.branch`, mono), and `Host` (`useSessionHost(session.ref)` rendered with `SessionHostValue`).
4. **Session group (`SessionAboutPropertyGroup`):** `Model` (`session.model_name` via `SessionModelValue`, mono, when present), `Pinned` (top-level pin section name, when present), `Tier` (when present and not `"current"`), and `Updated` (live ticking `relativeAge(session.updated_at, now)`).

## Left to the builder

- Card-edge spacing adjustments (e.g. `compact` padding mode on `SessionAboutStack` so outer groups inside `HoverCard`'s `--space-3` padding have balanced vertical margins) and top-line alignment of `StatusDot` next to multi-line wrapped status text.
- Exact TypeScript interfaces and CSS class names (avoiding `ds-audit` widget-concept class prefixes such as `*Card`).
- Updating `DetailsPanel.test.tsx`, `RailRow.test.tsx` (including aligning the offline-host hover tests with About's `SessionHostValue` and ready connection state), and verifying with `make test-web`, `ds-audit`, and `shellguard` hover-card checks.

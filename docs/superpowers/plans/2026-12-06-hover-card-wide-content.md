# Hover Card Wide-Content Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Let hover cards grow to 560px wide so long job commands and session facts read in wide lines instead of a narrow column.

**Architecture:** Three CSS max-width caps move together: the shared hover-card bubble (320px → 560px) and the two inner content stacks it wraps (296px → 536px = 560 − 2 × 12px bubble padding). No component, prop, or layout-logic changes.

**Tech Stack:** CSS modules in `cmd/evener-hub/frontend/src`; Vitest for the untouched suites; visual review per the web-testing playbook (CSS tweaks get no automated width tests).

**Spec:** [docs/superpowers/specs/2026-12-06-hover-card-wide-content-design.md](../specs/2026-12-06-hover-card-wide-content-design.md)

## Global Constraints

- Per `docs/developing-evener/web-testing.md` §"cardinal rule": no new automated test for a CSS tweak; verification is the existing suites staying green plus visual review against the running app or the dev gallery. jsdom evaluates no cascade, so no computed-geometry assertions in Vitest.
- Never run `npx biome` from the repo root; run Biome from `cmd/evener-hub/frontend`.
- The two inner caps must land at 536px (560 − 2 × `--space-3`), or the bubble's padding silently re-clamps the content.
- Commit message ends with the Evener co-author trailer.

## Review Focus

- Phone/tight viewport: the 560px constant must stay inside `min()` with the `--home-safe-left/right` and `--space-4` gutter math, so the card can never exceed the safe width. (No automated test per the playbook; the calc's shape is unchanged, so `make test-web` staying green plus visual review covers it.)
- Short content: cards must stay content-sized; `width: max-content` is untouched, so no step changes it — verified in visual review.
- Rail session card (`sideAnchor` placement): a wider card extends further over the transcript; the placement math already clamps to the viewport, and `RailRow.test.tsx`'s hover-card placement tests stay green.
- Long mono command in a job card: at 536px the `Command` row reads in a handful of lines; visual review screenshot of the entity-card demo (or a real populated job card) shows wide lines.
- Missed inner cap: if either 296px survives, content still wraps narrow; the task names all three files, and visual review reads the computed `max-width` on both the bubble and the inner card.

---

### Task 1: Raise the three hover-card width caps

**Files:**
- Modify: `cmd/evener-hub/frontend/src/widgets/hovercard/hovercard.module.css:30`
- Modify: `cmd/evener-hub/frontend/src/panes/session/transcript/entityref.module.css:34`
- Modify: `cmd/evener-hub/frontend/src/panes/session/chrome/sessionaboutparts.module.css:13`

**Interfaces:**
- Consumes: none (CSS-only).
- Produces: `.bubble` max-width `min(560px, …)`; `.card` and `.stack.compact` max-width `536px`. No selector, prop, or component-signature changes.

- [ ] **Step 1: Edit the three caps**

In `hovercard.module.css`, replace the `.bubble` rule's `max-width: min(320px, calc(100vw - var(--home-safe-left, 0px) - var(--home-safe-right, 0px) - var(--space-4)))` with the same expression at `560px`. In `entityref.module.css` and `sessionaboutparts.module.css`, replace each `max-width: 296px` with `max-width: 536px`.

- [ ] **Step 2: Run the targeted Vitest suites that exercise these components**

Run: `cd cmd/evener-hub/frontend && npx vitest run src/widgets/hovercard/hovercard.test.tsx src/panes/session/transcript/EntityRef.test.tsx src/panes/session/chrome/SessionAboutParts.test.tsx src/shell/rail/RailRow.test.tsx`
Expected: PASS (these suites assert structure, placement, and association, not CSS pixel values).

- [ ] **Step 3: Run Biome from the frontend directory**

Run: `cd cmd/evener-hub/frontend && npm run lint`
Expected: PASS with no new findings.

- [ ] **Step 4: Visual review against the dev gallery**

Serve the worktree's frontend (`vite dev` from `cmd/evener-hub/frontend`, on all interfaces), open the hover-card gallery section, hover the entity-card trigger, and read `getComputedStyle` on the bubble (`max-width: 560px`) and the inner card (`max-width: 536px`); capture a screenshot of the card for Jesse.

- [ ] **Step 5: Commit**

```sh
git add cmd/evener-hub/frontend/src/widgets/hovercard/hovercard.module.css \
        cmd/evener-hub/frontend/src/panes/session/transcript/entityref.module.css \
        cmd/evener-hub/frontend/src/panes/session/chrome/sessionaboutparts.module.css
git commit -m "fix(web): let hover cards grow to 560px so long content reads wide"
```

- [ ] **Step 6: Full frontend gate before pushing**

Run: `make test-web` from the repo root (one heavy gate at a time).
Expected: PASS.

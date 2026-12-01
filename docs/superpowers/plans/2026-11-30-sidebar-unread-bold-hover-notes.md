# Sidebar unread bold titles and hover-card notes — implementation plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Replace the rail's blue unread dot with semibold session titles (every session row, one shared unread rule) and show the human and agent whiteboard notes in the session hover card.

**Architecture:** All work is `cmd/evener-hub/frontend`. The unread verdict is stamped on the row node at build time (`node.unseen`) in every placement: `Rail` builds one verdict function with `railUnreadClassifier` and hands it to the project and pin builders, and the row renders a weight rung keyed on `data-unread` instead of a dot. The hover card already hydrates a thread model once per open (`useHoverThreadModel` → `evener/thread/metadata/read`); that response already carries `humanNote`/`agentNote`, so the notes are a rendering change only.

**Tech Stack:** React 19 + TypeScript, vitest + testing-library (jsdom), CSS modules with design tokens, Biome for formatting.

**Spec:** `docs/superpowers/specs/2026-11-30-sidebar-unread-bold-and-hover-notes-design.md`

## Global Constraints

- Work in the worktree at `/home/jesse/.local/state/evener/projects/home-jesse-git-prime-radiant-inc-evener-88XN49DJLY/worktrees/home-jesse-git-prime-radiant-inc-evener-88XN49DJLY/sidebar-unread-bold-hover-notes` (branch `sidebar-unread-bold-hover-notes`). Every command below runs from that root unless it says otherwise.
- No test may assert that copy matches a hardcoded phrase; assert structure, testids, data attributes, and roles. (Asserting a testid exists is fine; asserting the words inside it is not.)
- Production styling uses tokens: the bold rule is `font-weight: var(--font-weight-semibold)`. New CSS classes must be consumed via the file's `requireClass` table (`CLASS` in RailRow.tsx), which fails at import time if the class is missing from the CSS module.
- Before every commit, format the touched frontend files: `cd cmd/evener-hub/frontend && npx biome check --write <touched paths>`. Never run `npx biome` from the repo root.
- Frontend test command: `cd cmd/evener-hub/frontend && npx vitest run <file>`. Typecheck before claiming done: `npm run typecheck` in `cmd/evener-hub/frontend`.
- Comments state the invariant, not history. No sprint/round labels in test names.
- Only the files a task names are in scope; everything else found along the way gets reported, not fixed.

## Review Focus

Failure modes the tasks' tests must pin:

1. A read session must not bold: the stamped verdict comes from the same rule and store revision the Live bands read, and the converted tests cover the read row in both Compact and flat layouts. — Task 1 tests.
2. A session needing attention that has been read keeps its needs-you signal dot and gains no bold. — Task 1 converted test.
3. The shared rule's suppressions must hold for section rows too: archived, dormant, offline (shutDown), and not-live rows never bold; a working row only reads the hub's turn-end word, never device marks. — Task 1 section-node test using the real `rowClassifier`.
4. Notes must follow the shared-notes read capability: no capability means no notes group at all (no blank reader). — Task 2 tests.
5. Blank notes never paint: whitespace-only or absent notes drop their row, and both-blank drops the group. — Task 2 tests.

---

### Task 1: Semibold unread titles; the accent dot is removed everywhere

**Files:**

- Modify: `cmd/evener-hub/frontend/src/shell/rail/RailRow.tsx`
- Modify: `cmd/evener-hub/frontend/src/shell/rail/RailRow.module.css`
- Modify: `cmd/evener-hub/frontend/src/shell/rail/Rail.tsx`
- Modify: `cmd/evener-hub/frontend/src/shell/rail/RailRow.test.tsx` (the `describe("unread marker")` block around line 3172)
- Modify: `cmd/evener-hub/frontend/scripts/layoutguard/cases/rail-live-band-rows/harness.html` (and `assert.mjs` in the same directory only if it references the dot)
- Modify: `docs/web-ui/design-system.md` (the unread-dot sentence around line 592)

**Interfaces:**

- Consumes (already exported): `rowClassifier` from `@evener/appwire-client/state/navigation`; `railUnreadClassifier` from `./liveBands`; `useSessionSeen` from `../../stores/readProgress`; `NavigationSessionSummary` from `@evener/appwire-client`.
- Produces (the sole unread source): the build-time stamp `node.unseen`. `Rail.tsx` builds one verdict function with `railUnreadClassifier(resources.needsYou, seen.isSeen)` and passes `(row) => classify(row).unseen === true` to `projectsTierFor`, `PinnedRailSection`, and the filter path; the row builders stamp the verdict onto each session node. No context exists. Authority: the "Unread verdict stamped on the row node" paragraph of the design's Approaches considered, and its Decisions bullets.
- Produces (row contract for Task 2 and tests): when a session row is unread, its title button (`data-testid="rail-row-title"`) carries `data-unread="true"`; the title's weight comes from rules keyed on that attribute (semibold, one rung above the layout's baseline); a visually-hidden `<span data-testid="rail-row-unread-label">Unread</span>` sits inside the button (inside the title's text span in the stacked layout). The elements `UnreadMarker`, `data-testid="rail-row-unread"`, and the CSS class `.unreadDot` no longer exist.
- Produces (classifier shape): `rowClassifier(needsYouSection, isSeen, movedSinceSeen)` returns `(row) => { row, state, unseen }` — `unseen` is the unread verdict.

- [ ] **Step 1: Write the failing tests**

Convert the `describe("unread marker")` block in `RailRow.test.tsx` to `describe("unread title")` and rewrite its tests, keeping the same fixtures (`sessionRailNode(apiNode(...), { unseen: true })`, `RailFlatContext.Provider` rerender pattern). The stamp is the row's only unread input, so the shared-rule tests build their nodes through the real builders rather than through a context. All tests assert structure only:

- "an unread session renders a semibold title instead of a dot in Compact and flat": render the unseen node; assert `rail-row-title` has `data-unread="true"`, `rail-row-unread-label` exists inside it, and `queryByTestId("rail-row-unread")` is null; rerender flat and assert the same facts plus that the label sits inside the title's text span, not in the button's grid.
- "a session with nothing new to read shows no unread title": read node; assert `rail-row-title` has no `data-unread` attribute and no `rail-row-unread-label`, and `rail-row-unread` is null.
- "a row that needs you but has been read shows the needs-you dot and no unread title": assert `rail-row-signal` still holds the needs-you img (existing assertion) plus no `data-unread`.
- "a finished row with new replies shows the unread title and no status dot": unseen idle node; assert `data-unread="true"` and `rail-row-signal` is null.
- "a section row the shared rule reads as unread bolds too": build the node through the real `sessionNodes` with the real rule's verdict (`rowClassifier([], () => false, () => false)` mapped to `unseen`) and no Live stamp; the builder stamps `node.unseen`, and the row reads it for `data-unread="true"`.
- "the shared rule never bolds archived, dormant, or working-without-turn-end rows": one test building three rows through the same real rule with `isSeen: () => false` — a row with `archived: true`, a row with `dormant: true`, and a row with `state: "active"` and no `turn_ended_at` — asserting none carries `data-unread`.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `cd cmd/evener-hub/frontend && npx vitest run src/shell/rail/RailRow.test.tsx`
Expected: the new describe's tests FAIL (no `data-unread`, `rail-row-unread` still present, no `rail-row-unread-label`).

- [ ] **Step 3: Implement**

In `RailRow.tsx`:

- Delete the `UnreadMarker` function, its `CLASS.unreadDot` entry, and both render sites (`const unread = ...` in `SessionRow` and the `{unread}` in the flat `metadata` and desktop `right` slots).
- In `SessionRow`: `const unread = !notStarted && node.unseen === true;`. Pass `unread` to `SessionTitle` as a new prop.
- In `SessionTitle`'s button: `data-unread={unread ? "true" : undefined}`, and render the visually-hidden span inside the button when unread (inside the title's text span in the stacked layout, so it adds no grid track). Reuse the shared recipe by importing `widgets/visuallyhidden/visuallyhidden.module.css` and its `.visuallyHidden` class the way `widgets/dialog/OverlayPanel.tsx` does; give the span `data-testid="rail-row-unread-label"`. Its text is the word `Unread` (the fact the removed dot's `aria-label` used to carry; no test asserts the text).
- Add the weight rules in `RailRow.module.css` where `.unreadDot` was (delete `.unreadDot`), keyed on the title button's `data-unread`: semibold on Compact, and one rung up (`var(--font-weight-bold)`) wherever the layout's baseline is already semibold (flat rows, phone width); a comment states that the delta, not the absolute rung, names unread.

In `Rail.tsx`:

- Build the verdict function per the Interfaces block with `railUnreadClassifier` and pass it to `projectsTierFor`, `PinnedRailSection`, and the filter path; the builders stamp `node.unseen`. No provider wrap.

In `scripts/layoutguard/cases/rail-live-band-rows/harness.html`:

- Remove the `<span class="unreadDot"></span>` from the reproduced row markup (line ~49). Grep the case's `assert.mjs` for `unreadDot`: if it asserts the dot's geometry, update that assertion to the dot-free row; if it does not mention it, leave `assert.mjs` alone.

In `docs/web-ui/design-system.md`:

- Replace the sentence "When a session has unread replies, the accent dot sits to the left of the age (and to the left of the metadata line in Three lines) so timestamps stay right-aligned." with one that states the new invariant: an unread session's title reads one weight rung above the row's baseline (semibold on Compact, bold where the baseline is already semibold), the row carries no unread glyph, and timestamps stay right-aligned. Keep the surrounding paragraphs intact.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `cd cmd/evener-hub/frontend && npx vitest run src/shell/rail/RailRow.test.tsx src/styles/token-contract.test.ts`
Expected: PASS (token-contract covers the CSS-module change).

- [ ] **Step 5: Format, typecheck, commit**

Run: `cd cmd/evener-hub/frontend && npx biome check --write src/shell/rail/RailRow.tsx src/shell/rail/RailRow.module.css src/shell/rail/Rail.tsx src/shell/rail/RailRow.test.tsx && npm run typecheck`
Then from the worktree root: `git add cmd/evener-hub/frontend/src/shell/rail/RailRow.tsx cmd/evener-hub/frontend/src/shell/rail/RailRow.module.css cmd/evener-hub/frontend/src/shell/rail/Rail.tsx cmd/evener-hub/frontend/src/shell/rail/RailRow.test.tsx cmd/evener-hub/frontend/scripts/layoutguard/cases/rail-live-band-rows/ docs/web-ui/design-system.md docs/superpowers/ && git commit -m "feat(web): bold unread session titles in the rail instead of the accent dot"`

### Task 2: The hover card shows the human and agent whiteboard notes

**Files:**

- Modify: `cmd/evener-hub/frontend/src/shell/rail/RailRow.tsx` (`SessionContextCard`, and the `sessionDetailRow` helper it already uses)
- Modify: `cmd/evener-hub/frontend/src/shell/rail/RailRow.test.tsx` (the `detailedThread` fixture near line 1113 and the card describes)

**Interfaces:**

- Consumes (all already exported): `hydrated` (the `ThreadModel` already computed in `SessionContextCard` via `useHoverThreadModel`); `canReadSharedNotes` from `@evener/appwire-client`; `hasNoteText` from `../../panes/session/chrome/NotesPanel`; `.proseLines` from `../../styles/text.module.css`; `SessionAboutPropertyGroup` already imported in the card.
- Produces (card contract): when the hydrated model allows shared notes and at least one note has text, the card renders a `SessionAboutPropertyGroup label="Notes"` (a `role="region"` named Notes) holding up to two `sessionDetailRow` rows: label "Your note" with `testId: "rail-context-human-note"` and label "Agent note" with `testId: "rail-context-agent-note"`. Each row's value is the note text wrapped in a `<span>` carrying the `proseLines` class, with `clampLines: 2` in the row opts. Suppressed when `tightViewport` is true. A blank note (per `hasNoteText`) drops its row; both blank drops the group.

- [ ] **Step 1: Write the failing tests**

Add to the card tests (mirror the existing harness: `client.on("evener/thread/metadata/read", ({ ref }) => detailedThread(ref))`, then `hoverForTooltip(...)` and assert `within(panel)`):

- Extend `detailedThread` so its `thread.evener` carries `humanNote: "ship the rail change\nthen the card"`, `agentNote: "bold titles landed"`, and a `capabilities` object with `sharedNotes: true` (check how `activityDetailsThread` builds `evener.capabilities` and keep its other fields; if the base fixture has no `capabilities`, add the field the wire type expects — the real hub always sends one).
- "the hover card lists the human and agent notes": assert the Notes region exists (`within(panel).getByRole("region", { name: "Notes" })`), that `rail-context-human-note`'s text content contains both note lines (the text is fixture data, not copy under test), and `rail-context-agent-note` likewise.
- "a session without the shared-notes capability shows no notes group": fixture variant whose capabilities lack `sharedNotes`; assert `queryByRole("region", { name: "Notes" })` is null.
- "blank notes drop the group": fixture variant with both notes whitespace-only; assert no Notes region.
- "an agent-only note renders one row": fixture variant with only `agentNote` set; assert `rail-context-agent-note` exists and `rail-context-human-note` is null.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `cd cmd/evener-hub/frontend && npx vitest run src/shell/rail/RailRow.test.tsx`
Expected: FAIL (no Notes region renders).

- [ ] **Step 3: Implement**

In `SessionContextCard`:

- Compute `const notesReadable = hydrated !== undefined && canReadSharedNotes(hydrated);` then `const humanNote = notesReadable && hasNoteText(hydrated.humanNote) ? hydrated.humanNote : "";` and the same for `agentNote` (hydrated narrowed after the first check).
- Render, after the `hydrated ? (...) : null` block that holds the goal and usage groups, a `!tightViewport && (humanNote !== "" || agentNote !== "")` guard wrapping a `SessionAboutPropertyGroup` with `label="Notes"` and rows per the Interfaces block. Import `canReadSharedNotes`, `hasNoteText`, and the `proseLines` class (via `requireClass` on the text module, matching how this file consumes its own CSS module).

- [ ] **Step 4: Run the tests to verify they pass**

Run: `cd cmd/evener-hub/frontend && npx vitest run src/shell/rail/RailRow.test.tsx`
Expected: PASS.

- [ ] **Step 5: Format, typecheck, commit**

Run: `cd cmd/evener-hub/frontend && npx biome check --write src/shell/rail/RailRow.tsx src/shell/rail/RailRow.test.tsx && npm run typecheck`
Then: `git add cmd/evener-hub/frontend/src/shell/rail/RailRow.tsx cmd/evener-hub/frontend/src/shell/rail/RailRow.test.tsx && git commit -m "feat(web): show the session whiteboard notes in the rail hover card"`

### Task 3: Flat session rows show the "..." menu without hover

Added 2026-12-01 from Jesse's follow-up request: "Make the desktop three line session row layout match the phone version." Recon established the two shapes already render identical DOM and heights (the flat harness measures byte-identical rows at 1024px and 360px); the visible difference is the actions menu, which the phone keeps always visible (its <900px fallback) while wide-desktop flat rows only reveal it on hover. Jesse confirmed the menu is the gap ("Desktop doesn't get the always visible menu"). Tap-floor trigger sizing stays pointer-keyed: this change is visibility, not touch sizing.

**Files:**

- Modify: `cmd/evener-hub/frontend/src/shell/rail/RailRow.module.css`
- Modify: `cmd/evener-hub/frontend/src/shell/rail/RailRow.test.tsx`
- Modify: `docs/web-ui/design-system.md` (the Three-lines paragraph in the Rail rows section)

**Interfaces:**

- Produces: a `.flatSession .actions` rule placed AFTER the hover/focus reveal rules in `RailRow.module.css` that sets `opacity: 1; visibility: visible; transition-delay: 0s;` (flat session rows carry the always-visible menu on every surface); the `.actions` comment block states the flat exception beside the hover-reveal design bar; a cssBlock source pin asserting the rule exists with `opacity: 1` and `visibility: visible`; the doc sentence stating the Three-lines row menu is always visible, matching the phone drawer.

- [ ] **Step 1: Write the failing source-pin test**

In `RailRow.test.tsx`, beside the "unread title weight" source-pin describe: a test asserting `topRuleBlock(RAIL_CSS, ".flatSession .actions")` contains `opacity: 1` and `visibility: visible` (jsdom evaluates no cascade; the pin is on the source).

- [ ] **Step 2: Run it to verify it fails**

Run: `cd cmd/evener-hub/frontend && npx vitest run src/shell/rail/RailRow.test.tsx`
Expected: FAIL (no `.flatSession .actions` rule exists).

- [ ] **Step 3: Implement**

In `RailRow.module.css`, after the `.railRow:hover .actions` reveal block: `.flatSession .actions { opacity: 1; visibility: visible; transition-delay: 0s; }` with a one-line invariant comment (a Three-lines row keeps its menu visible like the phone drawer; hover never gates it). Update the `.actions` comment's design-bar paragraph to name the flat exception. In `docs/web-ui/design-system.md`, extend the Three-lines paragraph ("The menu and disclosure remain separate controls.") to state the menu is always visible in Three lines, matching the phone drawer.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `cd cmd/evener-hub/frontend && npx vitest run src/shell/rail/RailRow.test.tsx src/styles/token-contract.test.ts`
Expected: PASS.

- [ ] **Step 5: Format, typecheck, commit**

Run: `cd cmd/evener-hub/frontend && npx biome check --write src/shell/rail/RailRow.module.css src/shell/rail/RailRow.test.tsx && npm run typecheck`
Then: `git add cmd/evener-hub/frontend/src/shell/rail/RailRow.module.css cmd/evener-hub/frontend/src/shell/rail/RailRow.test.tsx docs/web-ui/design-system.md && git commit -m "feat(web): keep the flat session row's menu visible like the phone"`


# Web transcript spacing implementation plan

> **For agentic workers:** Use `superpowers:executing-plans` or `superpowers:subagent-driven-development` task by task. Steps use checkbox (`- [ ]`) syntax.

**Goal:** Fit more conversation and tool activity on screen while keeping speaker changes clear and controls easy to hit.

**Architecture:** Use the transcript's existing four rhythm tokens for conversation. Let each activity row own the height its text and controls need. Test the production `TranscriptBody` in Chrome through the existing layoutguard runner.

**Tech stack:** React, CSS Modules, Vitest and Chrome layoutguard. Paths below are relative to `cmd/evener-hub/frontend/` unless marked repository root.

**Spec:** [A tighter web transcript](../specs/2026-11-29-web-transcript-spacing-design.md).

## Global constraints

- Web transcript only, including the iPhone web view. Keep text, leading, column width, filled-bubble padding, composer, panels and native controls unchanged.
- Use the first preview for conversation: **2/4/8/16 CSS px**. Use the tighter preview for the two-line activity repeat: **132–136 CSS px** between divider centers at default size, down from about 166. These are not maximum content heights.
- On a narrow screen or coarse pointer, each disclosure and Open control keeps its own **44px** target. Keep inline prose links inline. No new widget, preference, persisted data or migration.

## Review focus

1. A continuation and the opening of the next exchange need distinct spacing.
2. A single action still has a divider; expanding it must not add a second gap before the call.
3. A tap near a wrapped Open control must not toggle the neighboring disclosure.
4. Small and enlarged text must keep its reading edge and fit in both phone densities and themes.
5. Opening evidence and remeasuring the transcript must preserve the disclosure choice and reading position.

### Task 1: Message spacing and the type specimen

**Files:** `src/styles/tokens.css`, `src/dev/TypeSpecimen.tsx`, `src/dev/TypeSpecimen.test.tsx`, and `docs/web-ui/design-system.md` (repository root). Measure the real renderer and specimen in `src/dev/surface-sections/transcript-spacing-guard.tsx`, launched by `scripts/layoutguard/cases/transcript-spacing/{case.json,harness.html,assert.mjs}`. Existing `editorial-transcript-390/harness.html` shows how a case mounts real components.

**Interface:** Preserve `--rhythm-line`, `--rhythm-item`, `--rhythm-group` and `--rhythm-exchange`. Task 2 consumes their new values; general `--space-*` tokens stay unchanged.

- [ ] Mount a user opener, agent reply, continuation and next exchange with no calls. Record their before heights on phone and desktop. Measure the four actual specimen bars in each theme: `heights.join('/') === '2/4/8/16'`. Check the opener's 16px margin, continuation's 4px margin, unchanged filled-bubble padding and text line height in the transcript itself.
- [ ] Run `node scripts/layoutguard/run.mjs transcript-spacing` before editing CSS. The existing bars are 4/8/16/24. Confirm the failure is the geometry, not a missing element or font. Also record the divider interval for Task 2's two-line repeat on this untouched renderer: the tool insets inherit a message token.
- [ ] Map the four rhythm tokens to `--space-half`, `--space-1`, `--space-2`, `--space-4`. Keep the specimen and guide in step. Four existing Vitest label assertions explicitly require the old sizes; replace that stale expectation with coverage that both themes show all four steps and that the printed sizes agree with the measured bars. Preserve unrelated assertions.
- [ ] Rerun the browser case. Compare the same conversation before and after. Run `npx vitest run src/dev/TypeSpecimen.test.tsx src/styles/rhythm.test.ts` and commit the message changes with their proof.

### Task 2: Tighter action and Thought rows

**Files:** `src/widgets/disclosure/disclosure.module.css` (rule variant), `src/panes/session/session.module.css` (group), `src/styles/surface.module.css` (tool inset), `src/panes/session/transcript/{toolcallitem,toolrungroup}.module.css` (tool controls) and `src/panes/session/transcript/messages/thinkblock.module.css` (Thought). Extend Task 1's browser case.

**Interface:** Keep `ProjectedIntentGroup`'s one-action disclosure, item anchors, disclosure IDs and tool actions. Independent controls get space in their own layout boxes; an absolute trigger stays inside its owning box.

- [ ] Use two one-action dividers separated by a collapsed Thought and a two-line tool intent at the screenshot's 350px column. Confirm the intent wraps to two lines before checking `132 <= nextCenter - center && nextCenter - center <= 136`. Compare with the untouched baseline; the screenshot target reclaims at least 30px per repeat. Add adjacent calls and a wrapped failed call with evidence to the interaction check.
- [ ] In the rule variant, use 2px vertical padding per edge and no gap above the open body. Remove the extra group inset. Let the call or Thought reserve the height of its control, including any separate control on a second line. Preserve horizontal indents, first-line icon alignment, the full-width evidence band and content-driven growth.
- [ ] Measure again on the same fixture. Hit-test 1px inside both vertical edges of each neighboring control, including Open; activate by tap and keyboard. Confirm only the intended control acts, focus stays visible, failure evidence is reachable and expanded content pushes the next row down. Record a failing mutation and restore it before the green run.
- [ ] Check 382px touch, both sides of 700px, 951px coarse and desktop fine pointer. Check small/default/enlarged text, compact/comfortable phone density and light/dark. Verify no page overflow, and keep the disclosure choice and reading anchor through remeasurement.
- [ ] Run `node scripts/layoutguard/run.mjs toolcard-corner-clip-phone`, `npm run overflowguard` and `npm run transcriptscrollguard`. Format touched sources from the frontend directory. Run `make test-web`, `make test-web-browser` and `make lint` separately at the repository root. Commit the activity changes and report the before/after measurements, independent review and CI on the final revision.

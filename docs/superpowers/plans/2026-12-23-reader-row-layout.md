# Live transcript row updates and layout Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Display fresh live rows without measuring the list on every update.

**Architecture:** The pane owns one prepared transcript. Feed content to the mounted rows separately from the ordered list keys, reading intent and measured geometry. Keep the existing virtualizer and its live geometry checks.

**Tech Stack:** TypeScript, React, Vitest, Playwright. Paths below start at `cmd/evener-hub/frontend/src/`; run Vitest from its parent directory.

**Spec:** [Live transcript row updates and layout](../specs/2026-12-23-reader-row-layout-design.md)

## Global Constraints

Fresh content reaches mounted rows in the same presentation. Preserve stream keys through settlement and use current anchors, bodies, callbacks and trailing content. Standalone surfaces still prepare their own view. Retain only bounded or weakly held derivations. No new source of truth, widget API, dependency, timer, server read or visual change.

## Review Focus

- Replacement and eviction must invalidate affected bodies, including on retained turns.
- Same-count reordering, grouping or a divider must refresh anchors and keys.
- A real resize still adjusts the live end or keeps the reading line.
- A hidden boundary can advance without adding a row.
- Find, disclosure changes, draft focus and pending content remain live.

---

### Task 1: Preserve unrelated hydrated history

**Files:** `stores/bodyHydrator.ts`, `stores/bodyHydrator.test.ts`.

**Interfaces:** Keep `BodyHydrator.layerTurns(turns: readonly TurnModel[]): TurnModel[]` and all notifications unchanged.

- [ ] Extend the streaming-history fixture. After admission for a different turn, require `expect(next[0]).toBe(previous[0])` and `expect(priorItemReads).toBe(0)` on the retained turn. Check latest body, replacement and eviction with real data.
- [ ] Run `npx vitest run src/stores/bodyHydrator.test.ts` and confirm the unrelated read or identity failure.
- [ ] Invalidate affected cached layers on all mutations. Preserve key/version matching, pins and LRU order. Avoid retaining obsolete turns or an unbounded key index.
- [ ] Repeat the suite and check `bodyHydrator` and outline-cache tests together.
- [ ] Review the scoped diff and commit the cache change with its tests.

### Task 2: Keep stable anchor inputs for content-only updates

**Files:** `panes/session/transcript/transcriptRows.ts`, `panes/session/transcript/transcriptRows.test.ts`, `panes/session/ConversationBody.tsx` (anchor derivation only).

**Interfaces:** Add `createTranscriptAnchorPlanner(): typeof transcriptAnchorEntriesForRows` alongside the existing row planner. Use one planner per pane and session.

- [ ] Use the existing projected rows fixture. For a text delta require `expect(plan(changedRows)).toBe(first)` with no reread of an unchanged historical entry. Compare to `transcriptAnchorEntriesForRows` after reorder, changes in source identity, grouping and divider insertion.
- [ ] Run `npx vitest run src/panes/session/transcript/transcriptRows.test.ts` and observe the work on the current pure derivation before adding the planner.
- [ ] Reuse the prior anchor array only when its complete inputs still agree. Share the reference derivation and conservatively rebuild for uncertain group changes. Do not retain past projections beyond the last inputs.
- [ ] Rerun the same suite and the mounted session tests. Check types.
- [ ] Review and commit just the planner, call site and tests.

### Task 3: Separate the mounted window from content

**Files:** `panes/session/ConversationBody.tsx`, `panes/session/transcript/{TranscriptBody.tsx,bodyHydration.tsx}`, `panes/session/{Session.test.tsx,transcript/TranscriptBody*.test.tsx}` and the product subsystem and session activity guides.

**Interfaces:** Keep `TranscriptBody(props: TranscriptBodyProps)` as the entry point. Use its complete prepared view for a pane and the current standalone derivation elsewhere. Keep `VirtualList` unchanged.

- [ ] Count real sizer scans for a no-op handoff, streamed text and a resident body change. Assert `expect(scans).toBe(0)` for unchanged geometry, fresh content and preserved focus. Exercise an observed resize and changed row order. Check visible range and Find behavior.
- [ ] Run `npx vitest run src/panes/session/{Session.test.tsx,transcript/TranscriptBody*.test.tsx}` and confirm excess scans before changing production.
- [ ] Give mounted rows current render inputs through a pane-local React provider. Keep the list element stable for equal ordered keys and placement inputs. Separate viewport body demand from measured-position reporting, and keep registration and measurement callbacks current.
- [ ] Rerun the mounted tests and the reader, Find, scroll, placement and cache suites. Run `npm run typecheck`.
- [ ] Update product contracts, review and commit. Run `make test-web`, `make test-web-browser`, `make docs-check` and `make lint` serially. Compare 100 live updates over 50 and 850 active items at the end and while reading back. Check output, expansion, anchors and real browser interaction. Report native CPU only after a verified hub update.

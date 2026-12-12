# Live session updates implementation plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Avoid inspecting unrelated queues, questions and titles during streaming.

**Architecture:** Reuse the notification reducer’s changed refs during the matching store update. Subscribe the dock to names rather than thread objects.

**Tech Stack:** TypeScript, Zustand, React, Vitest.

**Spec:** [Live changes](../specs/2026-12-12-web-live-change-work-design.md)

## Global Constraints

Keep all Live transcripts current. No API or layout changes. Paths below are relative to `cmd/evener-hub/frontend/src`; run commands in `cmd/evener-hub/frontend`.

## Review Focus

Preserve multi-ref events, independent mutation authority changes, late question bodies, subsequent foreign replies and restored tab names.

---

### Task 1: Limit the two store listeners

- [ ] Extend `panes/session/composer/queue/pendingTurnsStore.readCount.test.ts` with the real Ask subscriber and a cold sibling. Check `expect(siblingReads).toBe(0)` during accepted reply chunks and retain the positive queue-revision control.
- [ ] Run `./node_modules/.bin/vitest run --maxWorkers=2 pendingTurnsStore.readCount` and confirm the sibling is visited.
- [ ] In `stores/threads.ts` expose `changedThreadRefs(state: ThreadsStoreState, previous: ThreadsStoreState): readonly string[] | undefined` only for an exact notification transition. In `pendingTurnsStore.ts` preserve authority checks. In `panes/session/composer/askDock/askDockStore.ts` deliver only changed pairs, maintaining hydrated priors and cleaning up on removal.
- [ ] Run the read-count, `askDockStore`, `threads.notificationRouting`, `threads.resumeFences` and `backgroundTranscripts` suites. Require zero unrelated visits, correct queue delivery, late bodies and replies, and unchanged routing and ownership. Review and commit.

### Task 2: Keep tab titles reactive without per-chunk navigation work

- [ ] In `shell/DockHost.test.tsx`, extend the live rename case with an unrelated update. Verify `expect(navigationReads).toBe(0)` for the update before the rename. Run the tab-title cases and confirm the update triggers lookup on the base.
- [ ] In `shell/DockHost.tsx`, select live names with `refParam` and `useShallow`. Resolve loaded navigation lazily when a live name is absent. Keep saved labels.
- [ ] Rerun the dock tests including rename and navigation fallback, then `npm run typecheck` and Biome from the frontend. Review and commit.

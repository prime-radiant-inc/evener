# Live Reader Presentation Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Reduce per-update work in the active reader toward under 5% CPU in foreground Safari while making interaction smoother.

**Architecture:** Keep the existing incremental projector, pane and virtual list. Preserve unchanged derivations and separate unrelated publication sources. Profile the combined result before any more optimization.

**Tech Stack:** TypeScript, React, Vitest, WebKit, Chromium.

**Spec:** docs/superpowers/specs/2026-12-23-live-reader-presentation-design.md

## Global Constraints

No change to visual design, network, cadence, order, scroll or resize guarantees. No widget API changes. Do not compare UI copy or mock internals. Verify against full results and mounted behavior. Keep work bounded to current inputs, without a global unbounded cache. No new public API. Read AGENTS.md and required guides before editing. Reproduce on the measured base and record file:line before production changes. Run focused tests with `npx vitest run --maxWorkers=2` and scoped `npx biome check --write` from `cmd/evener-hub/frontend` after `make web-preflight`. Review staged diffs and commit owned paths only. Parent owns docs and full gates.

## Review Focus

- Late/interleaved items may change earlier global ranks.
- Round keys and disclosure anchors must survive streaming and settlement.
- A quiet group or intent stretch may span the changed boundary.
- Navigation can change the title of an unhydrated session.
- Visible time must advance while genuine layout changes still reach scroll handling.

---

### Task 1: Retain unaffected projection contributions

Files: `appwire-client/typescript/transcriptProjector.ts` and `transcriptProjector.incremental.test.ts` there. Interface: existing `TranscriptProjector.project(model, config): TranscriptProjection`.

- [ ] Extend real incremental fixtures for a tail append and subsequent edit. Assert `expect(next.turns[0]).toBe(previous.turns[0])` on a settled prefix and `expect(next).toEqual(projectThread(model, CONFIG))`. Prove interleaved/reordered, duplicate identity and shifted rank controls stay correct.
- [ ] Run the incremental test; witness lost reuse on append.
- [ ] Retain unchanged contributions when ranks remain valid. Use existing rank authority and round-key checks; avoid walking settled items on payload-only updates. Preserve conservative fallback on uncertainty.
- [ ] Run both projector test files and commit the scoped change.

### Task 2: Keep time and navigation updates local

Files: `cmd/evener-hub/frontend/src/panes/session/{Session.tsx,Session.test.tsx,ConversationBody.tsx,chrome/SessionChrome.tsx,chrome/SessionChrome.test.tsx}`. Interfaces: keep existing session props, visible intervals and status consumers. Only touch time ownership in ConversationBody; the parent owns row wiring.

- [ ] Extend the mounted session test. On an unrelated navigation publication and a visible clock tick, assert `expect(scans).toBe(0)` using the existing counter and verify actual advancing time and live title/status. Preserve resize and composer controls.
- [ ] Run the mounted test, observe redundant scans before fixing.
- [ ] Select the resolved title, and move visible ticks down to the consumers or a provider with stable children. Keep session time available to all of its current readers, with no per-row intervals or cadence changes. Move header work time off unrelated controls.
- [ ] Check Session, SessionChrome and StatusRow tests, and commit the scoped change.

### Task 3: Reuse independent row plans

Files: `cmd/evener-hub/frontend/src/panes/session/transcript/{transcriptRows.ts,transcriptRows.test.ts}`. Interface: preserve `transcriptRowsForProjection(projection, showSeenDividerTurnId?)` and its result semantics. If needed, introduce a per-pane factory `createTranscriptRowPlanner()` returning that same callable; parent wires it immediately in ConversationBody. Prefer a simpler local solution if sufficient.

- [ ] Extend row fixtures: stable prior rows during a changing tail (`expect(after[0]).toBe(before[0])`); compare each result with fresh derivation, including cross-turn action groups, hidden or quiet turns, divider and metadata changes.
- [ ] Run the row tests, observe lost reuse before fixing.
- [ ] Reuse work on independent immutable turns when complete inputs match. Keep grouping logic authoritative for cross-turn cases. Do not cache on row ID, assume every prior row is independent, or duplicate layout rules. Preserve updated source items for retry, anchors and hydration.
- [ ] Run the row test suite and commit the scoped change.

### Task 4: Integrate and measure

Files: `cmd/evener-hub/frontend/src/panes/session/ConversationBody.tsx`, `transcript/TranscriptBody.tsx` and mounted transcript tests, plus owning product guides. Consume the row interface from task 3. No new widget API.

- [ ] Wire pane reuse if needed. Reproduce unchanged mounted content work alongside a changing tail, check updated body/status, and avoid rerendering when complete inputs are stable. Preserve real geometry validation.
- [ ] Run focused and integrated tests, production builds, scoped formatting and typechecks. Replay fixed inputs, compare visible active/settled WebKit clients and exercise typing and scroll restoration. Report actual outcomes and failures.
- [ ] Update evergreen guides, review and commit verified changes. Review the whole diff and run repo gates before PR. Verify native results on deployed assets separately.

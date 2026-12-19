# Windowed Browser Transcripts Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Keep confirmed conversation history current in IndexedDB while doing display work only for the part someone is reading.

**Architecture:** First, use the reducer's existing object reuse to skip unchanged messages (#2). Then read and retain bounded outline pages, and let the existing viewport request bodies (#1). The hub remains authoritative; one session can serve several independent readers.

**Tech Stack:** TypeScript, React, IndexedDB, Vitest, Playwright.

**Spec:** [Browser transcript cache](../specs/2026-12-10-incremental-browser-transcript-cache-design.md), [history and Find](../../product/history-content.md#browser-transcript-cache), [browser ownership](../../product/browser-data-flows.md). Motivation: [long conversations slow down the web client](https://github.com/prime-radiant-inc/evener/issues/9040).

## Global Constraints

- Publish live changes immediately. Streaming text and running tool output stay in RAM. Batch confirmed writes by key; never wait for disk to paint a live change.
- Keep one full copy of confirmed chat on disk: inline through 16 KiB, otherwise a preview of up to 512 bytes plus the received text separately. Persist optional tool detail on demand.
- Keep the 50 ms online cache budget, 512 MiB soft target per origin and per-session body budget of 200 items or 16 MiB. Honor existing pins.
- Preserve Live subscriptions, shared ownership, reconnect, offline reading, Find and scroll behavior. No new protocol, database, index, worker, dependency, rendering framework or native-client work.
- Use deterministic operation counts in CI. Measure typing and paint in Safari separately. Never assert on UI copy.

## Review Focus

1. An unrelated edit after eviction must leave cold messages cold. A real same-version fill must show up (task 2).
2. A temporary row can be its turn's only item. Remove it on history advance without disturbing a running overlay (task 1).
3. A tail page can look complete while an older row is missing or identity-only. It cannot certify the whole snapshot (task 3).
4. A late result, Clear, quota failure or replacement must never resurrect stale content or lose a live edit (tasks 3 and 4).
5. Two panes, a Find jump and a live append must not move each other's reading positions (task 4).

---

```mermaid
flowchart LR
  Hub[Hub updates] --> Merge[Existing reducer]
  Merge -->|accepted changes| Batch[Existing keyed write batch] --> Disk[(IndexedDB)]
  Merge -->|live tail| View[Reader window]
  Disk -->|nearby outline pages| View
  View -->|visible, nearby or explicitly requested| Bodies[BodyHydrator]
  Bodies -->|cache first, then hub on miss| View
```

**Files and checks.** `A/` = `appwire-client/typescript/`. Under `cmd/evener-hub/frontend/src/`, `S/` = `stores/`, `P/` = `panes/session/`, `T/` = `panes/session/transcript/`. Extend the named files and tests in place. Read the [product guide](../../product/README.md), [subsystems](../../product/subsystems.md), [session activity](../../product/session-activity.md), [testing](../../developing-evener/testing.md), [web tests](../../developing-evener/web-testing.md), [frontend gates](../../developing-evener/frontend-gates.md) and [design system](../../developing-evener/design-system.md) before implementation.

Run `make web-preflight` at the root. Run each Vitest command below from `cmd/evener-hub/frontend`. Run it once after writing the regression and again after the change. For each commit, stage only the task's files and review the staged diff.

## Milestone A: Process accepted changes only (#2)

On the measured 2,829-message fixture, replacing the last message revisited 2,828 unchanged messages in both cleanup and capture. Capture offered 2,629 unchanged bodies back to the hydrator. Fix these two loops first. This step still keeps the outline in RAM and can walk turn references and the edited turn.

### Task 1: Skip cleanup on known-clean item lists

**Files:** `A/transcriptHistory.ts`, `A/reducer.ts` (caller); `A/reducer.history.test.ts`, `A/transcriptHistory.test.ts`.

**Interface:** Keep `withoutEphemeralFlushRows(turns: TurnModel[]): TurnModel[]` and `applyHistoryUpdated`'s length-advance condition.

- [ ] **Red.** Warm several immutable turns, then append twice through the real reducer. Count reads of `ephemeralFlush` on unchanged arrays after warm-up: `expect(cleanItemChecks).toBe(0)`. Include a replaced array containing a temporary row, an all-temporary turn and a running overlay. Assert removal only on advance, surviving item identities and correct overlay placement.
- [ ] Run `./node_modules/.bin/vitest run reducer.history.test.ts transcriptHistory.test.ts`. Confirm the repeated inspection fails.
- [ ] **Green.** Remember clean immutable item arrays in a `WeakSet` local to cleanup. Scan unknown arrays once, remember the cleaned result and preserve untouched references. Keep the existing rule for dropping emptied turns. No per-message index or notification API change.
- [ ] Rerun both suites. Require zero repeat checks on clean arrays and passing cleanup, stale-frame and overlay tests.
- [ ] Commit: `Skip temporary-row checks on unchanged transcript item lists`.

### Task 2: Separate accepted history from body residency

**Files:** `S/outlineTranscriptSync.ts`, `S/threads.ts` (both notification paths), `S/bodyHydrator.ts`; `S/threads.outlineCache.test.ts`, `S/bodyHydrator.test.ts`, `S/transcriptCachePort.test.ts`.

**Interface:** Keep `captureOutlineHistory(ref: string, model: ThreadModel, previous?: ThreadModel, queueLiveWrites = false): ThreadModel`. Compare the two accepted models. Never re-interpret the wire notification.

- [ ] **Red.** At 199, 200, 201, 2,829 and 9,000 inline messages (16 per turn), warm, replace the last item, append, then replay. During capture count old item accesses outside changed turns and unchanged keys passed to the real `remember`: `expect(untouchedItemVisits).toBe(0); expect(unchangedAdmissions).toBe(0)`. Assert the latest text and version after reopen. Separately evict unpinned bodies. Replace the cold-body readmission expectation with inline readability and recovery of omitted detail on explicit demand.
- [ ] Run `./node_modules/.bin/vitest run threads.outlineCache.test.ts bodyHydrator.test.ts transcriptCachePort.test.ts`. Confirm the old capture walks unchanged turns and readmits cold bodies.
- [ ] **Green.** Index previous turns by ID for this call. Skip shared turns and shared item arrays, checking turn scalars independently. Only index prior item keys within edited turns. Skip identical items regardless of `residentCovers`. Preserve initial capture, normalization, header and snapshot updates even when no item changed.
- [ ] Feed accepted changes through `pending.items`, `pending.turns` and `flushLiveWrite`. Remove the strict version-increase gate for genuine fills. Reuse `outlineRowOf`, `turnScalarOf` and `A/transcriptCachePlanners.ts`: identity-to-outline or omitted-to-complete upgrades can win at the same version. Preserve new same-version display evidence. Never let a preview or stale replay downgrade complete text.
- [ ] Render inline chat directly. Keep demanded bodies and live-write pins current; don't fill the hydrator with offscreen copies. A later request reads the exact key and version from the existing cache, then the hub on miss. Keep incomplete skeletons out of the resident body cache.
- [ ] Rerun the three suites. Include a scalar-only change, late tool result, same-version fill and stale replay. At 10 and 100 rows verify actual IndexedDB operations: zero accesses per streamed token, no unrelated row reads or writes for a delta or body lookup, and no duplicate item write on replay.
- [ ] Update the residency rule in `docs/product/history-content.md`. Commit: `Capture only changed transcript rows and hydrate bodies on demand`.

**Checkpoint:** Record the 2,829 and 9,000 message counts. Ship #2 independently when both loops skip unchanged item lists and admit zero unchanged bodies. If they still grow with old messages, fix that before windowing can hide it.

## Milestone B: Keep local history current and window the reader (#1)

### Task 3: Open and page through IndexedDB without loading the transcript

**Files:** `S/transcriptCachePort.ts`, `S/indexedDBTranscriptCache.ts`, `S/outlineTranscriptSync.ts`, `S/threads.ts`, `S/entryTranscriptRoutes.ts`, `A/model.ts`, `A/transcriptCachePlanners.ts`, `T/useTranscript.ts`; `S/transcriptCachePort.test.ts`, `S/threads.outlineCache.test.ts`, `T/useTranscript.test.ts`.

**Interface:** Add one optional IndexedDB read to `TranscriptCachePort`. An absent boundary reads the tail. `more` means more local rows in the requested direction, never a hub cursor.

```ts
readOutlineWindow?(
  hubScope: string, ref: string, limit: number,
  edge?: { before: ThreadItemPosition } | { after: ThreadItemPosition },
  readerOpened?: boolean,
): Promise<{ fence: CacheFence; window?: CachedSessionOutline; more: boolean }>;
```

- [ ] **Red.** Seed over three pages including a split turn, subpositions, an item before its turn metadata, an empty active turn and a long chat. Exercise the real cached open and both directions. Assert `expect(outlineRowsRead).toBeLessThanOrEqual(limit + 1); expect(fullBodyReads).toBe(0)`. Page back and forward and compare exact ordered keys and versions. Put an identity-only row outside the first window and verify it cannot certify a hit.
- [ ] Run `./node_modules/.bin/vitest run transcriptCachePort.test.ts threads.outlineCache.test.ts useTranscript.test.ts`. Confirm the current open enumerates the full outline.
- [ ] **Green.** Share `getSessionByRef`'s ref, metadata, alias fence and foreground-recency transaction. Seek the existing `[cacheKey, posEntry, posItem, posSub]` primary key, exclusive of the full boundary. Read backwards for tail/older and forwards for newer, return at most `limit` rows chronologically. Read scalar rows by distinct turn ID. Preserve scalar-only turns in the cached metadata as IDs until their first item arrives; use the existing provisional turn when an item arrives first.
- [ ] Keep disk coverage separate from the visible first/last positions. Set `CachedSessionMeta.outlineValidated?: boolean` on validated replacement; carry it forward only for contiguous writes free of identity-only rows. `outlineComplete` still means the start was reached. Never infer either fact from `window.items`. No store migration or full scan on the opening path.
- [ ] In `openCachedOutline`, request the newest `TRANSCRIPT_ITEM_PAGE_SIZE` (40) rows from IndexedDB. Leave other ports alone. Recheck scope, alias fences, incarnation and reader ownership. Offer a held snapshot only for a proven committed range with its matching tail. Otherwise show intact rows as a preview and request a bounded authoritative page. Keep the online timeout.
- [ ] Keep older rows reachable on the first bounded open. Gate local paging on reader visibility and ownership, not connectivity. While local rows remain, return a scheduling key based on the oldest loaded position even if `olderCursor` is absent. Try the local page before `requireReadyClient`; merge it with `mergeTranscriptReaderWindow(model, turns)`. Use the hub path for missing ranges only. This step may still accumulate pages as the reader scrolls.
- [ ] In `commitOutlineReadNow`, retain valid older pages on same-cut confirmation; replace on explicit replacement or incarnation change. A gap triggers repair from the last proven cut. Keep terminal errors readable without retry loops. A late page cannot cross Clear/delete, a changed generation or a fresher hub answer.
- [ ] Rerun all three suites, including delayed/aborted writes, missing predecessors, same-cut reopen, mixed placeholder rows, alias deletion, quota denial and fence-preserving reset. Require bounded reads, offline paging with no socket and no lost older coverage.
- [ ] Commit: `Read fenced transcript windows from the existing IndexedDB order`.

### Task 4: Bound the model before hydration and projection

**Files:** `S/threads.ts`, `S/entryTranscriptRoutes.ts`, `S/outlineTranscriptSync.ts`, `P/ConversationBody.tsx`, `P/find/useFindInSession.ts`, `T/{useTranscript.ts,transcriptPaging.ts,TranscriptBody.tsx,bodyHydration.tsx}`, `T/flow/{LoadOlderRow.tsx,transcriptViewRegistry.ts}`. Change only consumers that currently assume the whole outline is resident.

**Tests:** `S/threads.{outlineCache,backgroundOwners}.test.ts`, `T/{useTranscript.test.ts,TranscriptBody.test.tsx,TranscriptBody.hydration.test.tsx}`, `T/flow/{LoadOlderRow.test.tsx,transcriptViewRegistry.test.ts}`, `P/Session.{find,lifecycle}.test.tsx`, `A/historyPaging.test.ts`.

**Interfaces:** Key local requests by the existing `viewId` and that view's boundary. Use task 3's read and merge. Keep `HistoryPaging`, `olderTranscriptPageKey(ref)` and `loadOlderTurns(ref: string): Promise<void>` shared for hub demand. A local scheduling key never goes on the wire.

- [ ] **Red.** Open two panes on a long Live thread. Scroll one back three pages, keep the other at the tail, edit an old row and append live text. Assert `expect(anchorAfter).toEqual(anchorBefore)` for item and pixel offset, the updated old row on return, correct tail, and bounded item counts **at the projector input**. Close both, update in the background and reopen offline. Assert the current version without an accumulated display model.
- [ ] Run `./node_modules/.bin/vitest run threads.outlineCache threads.backgroundOwners useTranscript.test TranscriptBody.test TranscriptBody.hydration LoadOlderRow transcriptViewRegistry Session.find Session.lifecycle historyPaging`. Confirm projection or retention grows with traversed pages.
- [ ] **Green.** Keep the newest `TRANSCRIPT_ITEM_PAGE_SIZE` (40) outline items warm per Live session. For each readable view retain its current outline chunk plus the adjacent chunk being crossed, each capped by `OUTLINE_ITEM_LIMIT` (1,000). Share row references. Keep the view contiguous; never splice a distant tail beside scrollback. Preserve the boundary turn's identity and grouping. Release a view's pages and pins on close, leaving other owners intact.
- [ ] Capture accepted live changes before trimming. Patch older stored positions through the same keyed writer, even outside the visible page. Update any reader holding that position. Keep pending changes ahead of older disk reads. Trim only recoverable rows after commit; on failure retain the live view, mark disk coverage uncertain and use existing repair. Never write a display slice as a replacement or use it to infer absence, authorize mutations or advance replay.
- [ ] Reuse midpoint prefetch. Recheck owner and generation before publishing. Page forward symmetrically, restore the same anchor across trimming, and jump to the warm tail on return to Live. Preserve short pages that add no visible height, seen state and inactive-pane suppression.
- [ ] Pass the bounded model into `useHydratedThreadModel` **before** building rows and anchors. Reuse the virtual list's visible and overscan requests, disclosure pins and Find's existing transient sweep. Typing in Find or the palette reads no bodies. An explicit step across a page loads in search order and pins only the selected match. Cancel on query change or close.
- [ ] Rerun the suite. Cover reverse scrolling, split turns, late tool results, offline older pages, a competing Find reader, reconnect and final-owner release. After writes settle, check `residentOutlineItems <= 40 + 2 * 1000 * readableViews` apart from explicit pins. No outstanding page may repopulate a closed pane.
- [ ] Update `docs/product/history-content.md` and `docs/product/browser-data-flows.md` with the reader and recovery contracts. Commit: `Keep transcript display work within the active reader windows`.

## Final verification

- [ ] From `cmd/evener-hub/frontend`, run `npx biome check --write` with the touched TypeScript paths, then `npm run typecheck`. From the root run `make test-web` and `make test-web-browser` serially. Require clean results. Inspect the diff for redundant full reads, copies, cache layers and new tuning knobs.
- [ ] Compare Safari traces on the same machine, thread and input before #2, after #2 and after #1. Hold Live membership fixed while typing, streaming, switching panes and scrolling. Record input-to-next-paint, scripting, layout/paint and retained memory after settling. Then vary Live membership 5 → 14 → 5 separately. Expect bounded retained rows and no growth across repeated visits at fixed membership. Report measured latency separately from operation counts; if typing still stalls, identify the remaining work in the trace before proposing another change.

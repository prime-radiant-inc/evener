# Incremental browser transcript cache implementation plan

> **For agentic workers:** Use `superpowers:subagent-driven-development` or `superpowers:executing-plans`. Steps use checkboxes for tracking.

**Goal:** A streaming reply does no disk work; the cost of recording one change under budget is independent of the rest of the cache.

**Architecture:** Project durable notices at the live/cache boundary. Let the shared write planner produce row updates. Commit those updates, session sizes, and the browser-wide byte total in one fenced IndexedDB transaction.

**Tech stack:** TypeScript, IndexedDB, Vitest, `fake-indexeddb`, and the existing memory and SQLite adapters. No new dependencies.

**Spec:** [Incremental browser transcript cache](../specs/2026-12-10-incremental-browser-transcript-cache-design.md)

## Global constraints

- Fresh offline opens show recorded history and durable notices. Keep volatile output in memory. Preserve live render and automatic source recovery.
- Retain the 256 MiB / quarter-quota budget, 30-day archived TTL, active-outline protection, and existing ordering of victims. Never deserialize unrelated bodies for eviction.
- Reset only reconstructible browser transcript rows. Retain Clear and deletion fences. Do not migrate, deploy, or clear a running browser.
- Proposed budget: 250 added or substantially rewritten production lines across the three tasks. Measure the diff, excluding tests and docs; stop before growing the scope. No native storage redesign.

## Review focus

1. A durable notice and live text changing in the same frame must not persist the text (task 1).
2. A replayed row can be richer at equal version; a prepend can overlap the existing cut (task 2).
3. Two tabs can write different rows or clear while a write is pending (task 3).
4. A growing replacement can be refused after evicting other bodies; a shrinking replacement must release bytes (task 3).
5. A schema reset must preserve fences and leave unrelated databases alone (task 3).

All web paths below are relative to `cmd/evener-hub/frontend`; run its commands from there. Run native commands from `mobile-native` and `make` from the repository root.

### 1. Keep live output out of the cache

**Files:** `src/stores/outlineTranscriptSync.ts`, `src/stores/threads.ts`, `src/stores/threads.outlineCache.test.ts`.

- [ ] Extend the existing cold-open and held-overlay cases. After warming the cache, append streaming text across flushes: the open model must advance and `expect(committedWrites).toBe(0)`. Force a durable notice or history write, then cold open: the notice survives, the partial reply does not. Keep the same-tab reopen assertion for the running reply.
- [ ] Run `./node_modules/.bin/vitest run --maxWorkers=2 src/stores/threads.outlineCache.test.ts`; observe the unwanted write or persisted partial reply.
- [ ] Share the existing `filterOverlayNotices` helper between the two callers without importing `threads.ts` from the sync. Apply it in `displayHeader(model, ref, now)` before comparing or storing a header. Leave live rendering and write scheduling for recorded changes intact.
- [ ] Rerun the test file, inspect the focused diff, and commit the green change.

### 2. Apply only the changed history rows

**Files:** `../../../appwire-client/typescript/transcriptCachePlanners{,.test}.ts`, `src/stores/{indexedDBTranscriptCache,transcriptCachePort,transcriptCachePort.test}.ts`, `../../../mobile-native/src/hubWeb/hubTranscriptCache{,.test}.ts`.

- [ ] Extend the existing port and planner tests. Preload 10 and 100 item/turn pairs, then record actual IDB operations during a header change and a one-item delta. Assert `historyDeletes === 0` for both; `historyPuts === 0` and `historyPuts === 1` respectively; no all-history reads. Reopen and check positions, values, turns, aliases, and snapshot length. Pin older/equal versions, the equal-version placeholder upgrade, and an overlapping prepend that must not move the oldest position forward.
- [ ] Run `./node_modules/.bin/vitest run --maxWorkers=2 transcriptCachePlanners.test.ts transcriptCachePort.test.ts`; observe unchanged history being read and rewritten.
- [ ] Change `planOutlineWrite(input: OutlineWritePlanInput): OutlineWritePlan` to return only winning `items` and `turns`. For delta/prepend, `storedItems` and `storedTurns` need only cover incoming keys. Charge the UTF-8 JSON size of each changed row, minus the prior row's charge, against the committed session total. For `replace`, charge the new set from zero. Compare prepended positions against the saved cut; retain version, authority, gap and fence rules. Keep same-incarnation body bytes.
- [ ] In the browser port, point-read incoming positions/turn IDs and apply upserts; reset history rows only for `replace`. Apply the same planner result in memory and SQLite. Do not change the bridge protocol. Maintain ref binding when aliases change owners.
- [ ] Rerun the red tests and `./node_modules/.bin/vitest run --maxWorkers=1 src/hubWeb/hubTranscriptCache.test.ts` in native. Inspect and commit.

### 3. Enforce the size budget without loading message bodies

**Files:** `src/stores/{sessionCacheSchema,indexedDBTranscriptCache,transcriptCachePort.test}.ts`, `../../../appwire-client/typescript/transcriptCachePlanners{,.test}.ts`, `../../../docs/{product/history-content,web-ui/README}.md`.

- [ ] Extend the IDB operation test across different counts of unrelated sessions and existing bodies. An ordinary outline or body update must neither enumerate unrelated rows nor load body payloads to count bytes. Check the independently recounted byte totals after grow, shrink, duplicate versions in one batch, rejected replacement, eviction, incarnation reset, alias deletion, one-hub Clear, a transaction abort, and reopening from two ports. Extend the predecessor fixture with populated v5 content and nonzero fences. Cover a refreshed archive at the strict TTL boundary under headroom.
- [ ] Run `./node_modules/.bin/vitest run --maxWorkers=2 transcriptCachePort.test.ts transcriptCachePlanners.test.ts transcriptCacheEviction.test.ts`; observe full-store reads, byte drift for repeated keys, or the unsupported schema.
- [ ] Bump `SESSION_CACHE_DATABASE_VERSION` to 6. Recreate the transcript content stores and add a database-wide total, a sparse index of archived access times, and a body eviction index exposing size and access time without loading the payload. Preserve the fence stores.
- [ ] For `planBodyWrite(input: BodyWritePlanInput)`, coalesce the highest eligible version per key before computing its signed size change. Point-read distinct body keys. In the transaction, account for expired sessions, actual evictions and committed replacements or deletions exactly once. On body admission failure, retain its old version and account for any committed evictions. Use the existing `planEviction` on metadata only when over budget; never walk unrelated histories on an under-budget write.
- [ ] Rerun the red tests. Update the owning guides with offline behavior, incremental writes, and the distinction between the accounting budget and physical disk space. Commit after inspecting the diff.
- [ ] Run Biome on the touched paths, web typecheck, the native cache tests and native lint, then `make test-web`. Verify the 10- and 100-pair operation counts. Report the counts separately from real Safari CPU/typing measurements. Remove this plan in the change that completes it.

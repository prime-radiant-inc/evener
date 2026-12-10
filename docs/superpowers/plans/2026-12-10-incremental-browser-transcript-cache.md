# Incremental browser transcript cache implementation plan

**Goal:** Confirmed conversation survives ordinary cache pressure; browser storage never competes with live typing or prevents the hub answering a session open.

**Spec:** [Browser transcript cache](../specs/2026-12-10-incremental-browser-transcript-cache-design.md).

## Global constraints

TDD against real cache and store behavior. Keep existing scope/authority/fence and partial-window rules. No native storage redesign, new dependency, migrations, deployment, unrelated edits or changes to drafts/outbox. The 475-line production ceiling includes changed-row deltas, retention of verified older pages, and terminal-error recovery; tests/docs are excluded. Report out-of-scope defects. Run the four existing cache suites and web gates, and verify real browser behavior separately from Safari CPU measurements.

### Task 1: Open without waiting for disk

Own `cmd/evener-hub/frontend/src/stores/threads.ts` opening/foreground paths and focused tests. A ready hub must start its bounded read even while the local lookup or unrelated writes have not settled. Keep offline and early disk paint, and never let a late cache result regress live or deleted state. A disk-only snapshot may not be sent as a held baseline before it is actually available. Test stalled lookup, delayed disk after authoritative response, explicit clear/deletion, same-tab return and partial-window reconciliation. Remove foreground waits rather than replacing them with another timeout. Budget: 55 added/substantially rewritten production lines; report everything else, do not fix it.

### Task 2: Persist confirmed changes, not transient payloads

Own `outlineTranscriptSync.ts` and the live/merge cache tests. Filter volatile overlays at every durable-header construction; reuse the notice projection. A streamed token changes the displayed model but never initiates a disk operation. Pass complete confirmed chat to the store once, including long messages. Don't enqueue it again or persist closed-tool bodies as optional writes. Test live delivery, offline reopen, page read/refresh and open tool demand. Keep the native wire unchanged; the web cache may reset. Prefer deletions; report everything else.

### Task 3: Change only touched IndexedDB records

Own the shared planner and IndexedDB adapter's write path and tests. Point-read changed keys; apply versioned writes and keep full same-version chat across refresh. Store ordinary chat inline, and keep a long message's preview separate from its single retained full text. Optional tool detail remains separate. Header changes must not rewrite history, rebind unchanged refs, read unrelated bodies or compute global totals. Verify actual IndexedDB calls and held rows at 10 and 100 pairs, replacement/prepend, local hydration, and cross-tab fences. Keep the SQL and memory contracts where possible; exact backend eviction parity is not required. Report unrelated work.

### Task 4: Reclaim cold detail off the write path

Own the web IndexedDB housekeeping, schema, tests and owning docs. Use a 512 MiB soft target, hourly-or-less ordinary idle work after writes, approximate per-session sizes, coarse user-open recency, grouped optional-body deletion, and quota-driven whole-session eviction/backoff. Reads of bodies never write timestamps. Reset only reconstructible cache stores on upgrade; retain clear/delete fences and other site data. Replace obsolete expiry and exact-victim assertions with checks of bulk retention, pressure, quota failure and live/clear behavior. Budget: 75 production lines (delete the per-write sweep); report everything else. Run scoped Vitest, Biome, typecheck, web lint/test and any specifically affected native tests. Recheck the complete change and measure its size.

# Archive and history stalls implementation plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Stop unrelated sidebar and search work from holding up archive and history.

**Architecture:** Keep the existing archive receipt, resource revisions, roster callback and search repair path. Narrow their inputs and separate freshness from successful storage.

**Tech Stack:** Go, SQLite, TypeScript, React, Vitest.

**Spec:** [Archive and history stalls](../specs/2026-12-14-archive-and-history-stalls-design.md)

## Global Constraints

Keep the 16-slot wait and request ordering unchanged. Aim for 200 production lines total. No new polling, retry workers, wire changes or live deployment. Use separate lanes under `cmd/evener-hub/` (paths below relative to it), then verify one integrated PR.

## Review Focus

- A receipt overlaps its broadcast: no repeated write or permanently hidden row.
- A project overrides unarchive: stale placement must not overwrite the cache.
- Unknown placement or concurrent unrelated change: preserve the correct fallback.
- Duplicate or incomplete remote evidence: no false ownership.
- A suffix changes while updates overlap: no stale search hits or unnecessary full rebuild.

---

### Task 1: Confirm the saved session (web)

- [ ] Extend `frontend/src/shell/rail/Rail.test.tsx` and `frontend/src/panes/session/chrome/SessionChrome.test.tsx` with a successful receipt followed by a failed read. Exercise real navigation state, a later successful refresh, rejection and project override. Run `npx vitest run src/shell/rail/Rail.test.tsx src/panes/session/chrome/SessionChrome.test.tsx` from `frontend`; reproduce the false failure.
- [ ] Reuse `setArchived` and `applyNavigationMutation` in `shell/rail/actions.ts`, `Rail.tsx` and `SessionChrome.tsx` under `frontend/src`. Separate rejection from refresh errors; release the hide after settlement or error. Sync cache only from reliable placement.
- [ ] Hold a read across an earlier broadcast followed by an empty receipt, and separately a deferred receipt. Neither proves fresh placement. Exercise a bounded error exit. Do not retry the archive or permanently retain a reader.
- [ ] Rerun both suites: one write, no stranded hide or false write error, rejected writes still surface. Commit the web fix.

### Task 2: Limit archive notifications (hub)

- [ ] Extend `web_api_navigation_convergence_test.go` with a known session under the real change hook. Run `go test . -run 'Archive.*Navigation|Navigation.*Archive'`: observe the extra wildcard on a known change.
- [ ] In `app_archive.go`, `hub_startup.go` and `navigation_service.go`, reuse indexed placement and the fingerprint delta for both receipt and publication. Keep `AllLoadedProjects` for unknown placement and independent changes requesting it.
- [ ] Test local and remote sessions, an isolated unknown session with no delta, and an unknown session with a real change published before the handler refresh. Inspect broadcasts and receipts independently across flights. Commit the scoped invalidation.

### Task 3: Check remote membership once (sidebar)

- [ ] Extend `navigation_pin_subagent_test.go` or `web_api_tree_gaps_test.go` for complete, missing and conflicting source membership. Use the isolated `TestNavigationCaptureGap` as the before/after work probe. Confirm the nested scan at 262, 525 and 1,050 rows.
- [ ] In `web_api_tree.go`, build source-qualified membership from complete source rows once per snapshot for `favoriteSessionSourceQuality`. Retain ownership and incompleteness checks.
- [ ] Run `go test . -run 'Favorite|ReferencedAuthority|NavigationCaptureGap'`. Check both quality and scaling, keep only deterministic regressions and commit.

### Task 4: Separate roster completion from search (history)

- [ ] Run `go test ./internal/hubcore -run 'RosterOwnership|RosterCompletion|FTS'`. Reproduce blocking at SQLite open in `roster_completion_refresh_test.go` and overlapping writers decoding unrelated files in `past_search_mirror_test.go`.
- [ ] In `internal/hubcore/past.go` and `main_background.go`, refresh resident status and signal navigation without waiting for search. Let `ensureFTSFresh` catch up from the committed baseline; keep stale generations unreadable. Compare full prompts, including skipped updates.
- [ ] Exercise the production roster adapter and the disk-only saved fallback in `app_threadread.go` while the writer is held. Keep ordinary `Find` publication intact. Check subsequent search, a rename across query and result assembly, and skipped updates without unrelated metadata reloads.
- [ ] Rerun with `-race`, including prompt suffix, failed publication, foreign replacement and dormancy controls. Commit the search fix.

### Task 5: Integration

- [ ] Update `docs/product/{attention-navigation,browser-data-flows,subsystems}.md` from the repo root. Run affected Go and web suites, typecheck and Biome. Inspect the combined diff and retire this checklist per `docs/superpowers/README.md`.
- [ ] Review, simplify, run `make lint` once, publish and follow CI and both reviews to an ordinary queue merge. Verify main. Leave the dispatcher issue open.

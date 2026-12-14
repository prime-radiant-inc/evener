# Session search SQL implementation plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Avoid two full FTS traversals on replacement and one redundant sort on reads.

**Architecture:** Associate SQLite rowids with the existing serialized publication. Retain the current search join and repair path.

**Tech Stack:** Go, database/sql, modernc SQLite FTS5.

**Spec:** [Session search SQL work](../specs/2026-12-14-session-search-sql-design.md)

## Global Constraints

Keep generation fences, immediate transactions and the existing on-disk schema. No durable-state changes.

## Review Focus

Keep row identity after moves, update the same session twice, retain missing-row repair, reject restored files and order matches before paging.

---

### Task 1: Mirror queries

**Files:** `cmd/evener-hub/internal/hubcore/past.go` and `past_search_mirror_test.go` in the same directory.

**Interfaces:** Preserve `rewriteFTSDelta` and `searchFTS`. Store `ftsRowIDs []int64` under `ftsMu` in published order.

- [ ] Exercise the existing count, single deletion and MATCH with SQLite EXPLAIN. Verify repeated edits, ordering and repair against a temporary mirror.
- [ ] Run `go test ./cmd/evener-hub/internal/hubcore -run TestFTS` and see two virtual scans and one sorter.
- [ ] Bind rowids recorded on insert, count the document-size table and omit SQL ordering.
- [ ] Run the hubcore tests including scenario seeds, then the focused race suite. Check the stale-file, restored-file and incremental rank scenarios.
- [ ] Commit the tested change and retire this plan.

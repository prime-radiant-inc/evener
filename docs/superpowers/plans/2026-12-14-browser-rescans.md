# Browser Rescans Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Bound repeated resource and identity reads as projects and items grow.

**Architecture:** Share one page index across a rail projection and one seen-key set per catalog. Keep item lookups local to each merge and turn.

**Tech Stack:** TypeScript, Vitest.

**Spec:** [Browser rescans design and baseline](../specs/2026-12-14-browser-rescans-design.md)

## Global Constraints

- At most 150 added production lines. Preserve APIs, wire data, dependencies, visibility and cache policy. Report unrelated findings only.
- After approval, the assigned subagent runs each check from `cmd/evener-hub/frontend` with `./node_modules/.bin/vitest run --configLoader runner --maxWorkers=2` followed by the test path below. Count reads, never elapsed time.

## Review Focus

Check first-wins catalog overlap, scoped `no-project` keys, fallback page order and graph identity, tied or missing positions, and repeated identities across turns.

---

### 1. Project pages and catalog keys

**Files:** `cmd/evener-hub/frontend/src/shell/rail/railResources.ts` and adjacent `railResources.test.ts`. Keep `railResources(state, options)` unchanged for callers.

- [ ] Test `bounds page and catalog key reads on a warm projection`: prime 32 decoded roots and pages. Count page `projectKey` and cached project `key` getters separately; for each, `expect(reads).toBeLessThanOrEqual(8 * n)`. Check object reuse, first-wins overlap, catalog scope and fallback page offsets.
- [ ] Run `src/shell/rail/railResources.test.ts`; confirm both counts exceed the bound.
- [ ] Group valid pages once by `projectDisplayKey`, pass the groups through `projectsFor` to `projectFromGraph`, and filter each group by the answering root's sort before the existing ordering and dependency checks. Use a `Set<string>` in each `projectsFor` call.
- [ ] Rerun the file and require all tests to pass.
- [ ] Review and commit the rail pair.

### 2. History item lookup

**Files:** `appwire-client/typescript/transcriptHistory.ts` and adjacent `transcriptHistory.test.ts`. Keep `mergeHistory(turns, fragment, heldOnly, fullBodyView)` unchanged for callers.

- [ ] Test `bounds identity reads on hydration and replay`: on 32 same-turn items, each pass must satisfy `expect(reads).toBeLessThanOrEqual(4 * n)` and `expect(replay).toBe(held)`. Check mixed-turn inserts, ties, missing positions, replacements, placeholder and evidence fills, and `heldOnly` against the existing merge rules.
- [ ] Run `../../../appwire-client/typescript/transcriptHistory.test.ts`; expect the fresh and replay counts to exceed the bound.
- [ ] Index first item slots per turn. Append new slots and use `itemsBefore` for insertion order; materialize any separate order once per changed turn. Keep version decisions in `mergeTranscriptItemVersioned`.
- [ ] Rerun both files and require all tests to pass.
- [ ] Check the production diff against the budget, review and commit the history pair.

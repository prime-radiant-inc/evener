# Composer Queue Reads Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Update streamed reply text with no durable mutation reads.

**Architecture:** Keep durable changes on the existing commit feed. In the singleton thread observer, distinguish a new session or changed queue inputs from a changed overlay. Keep UI subscriptions and recovery fences intact.

**Tech Stack:** TypeScript, Zustand, Vitest, IndexedDB.

**Spec:** [When the web composer reads its queue](../../product/message-recovery.md#when-to-read-the-browser-queue)

## Global Constraints

No new polling, cache, wire fields, storage format, or browser settings. Only the composer queue's unnecessary reads are in scope.

## Review Focus

First acquisition without pending rows; reply deltas with a pending send; authoritative queue changes when the composer is unmounted; loss or replacement of session identity/authority; and receipts or broadcasts that change durable rows. Reuse the existing behavior suites for covered cases.

### Task 1: Narrow the queue refresh trigger

**Files:** `cmd/evener-hub/frontend/src/panes/session/composer/queue/pendingTurnsStore.ts`, `pendingTurnsStore.readCount.test.ts` beside it, and `cmd/evener-hub/frontend/src/stores/threads.resumeFences.test.ts`. Update the owning product guide.

- [x] Drive real `overlay/delta` notifications through the store and observe the production mutation adapter. After setup, assert `{ idle: 0, oneChunk: 0, tenChunks: 0 }` and that eleven characters arrived, with and without a pending message. On unmodified main the valid chunks with an empty outbox produced five and fifty transactions.
- [x] In the existing singleton `threadsStore.subscribe`, compare only state that justifies refreshing this ref. Keep the explicit persistence feed. Check the first-acquisition, changed-queue and changed-admission cases above.
- [x] Run the read-count, pending-entry, outbox, receipt and reconnect tests. Verify a parked queue entry dispatches exactly once when the hub resumes its session. An implementation that never updates a queue must fail a positive control.
- [x] Run the frontend typecheck and pinned formatter on changed files.
- [ ] Review, run repository lint once, open a focused PR and merge through the normal queue. Verify the GitHub snapshot's `version.txt` includes the merge and hand the release link to the person measuring. Leave their running hub untouched.

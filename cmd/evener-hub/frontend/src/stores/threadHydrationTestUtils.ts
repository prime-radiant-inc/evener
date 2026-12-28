import {
  acquireThreadSubscription,
  type ThreadReadResponse,
  type ThreadSubscriptionLease,
} from "@evener/appwire-client";
import type { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { cleanup } from "@testing-library/react";
import "fake-indexeddb/auto";
import { IDBFactory, IDBKeyRange } from "fake-indexeddb";
import { afterEach, beforeEach, expect, vi } from "vitest";
import { resetPendingTurnsStoreForTests } from "../panes/session/composer/queue/pendingTurnsStore";
import { resetSubagentModuleStoreForTests } from "../panes/session/transcript/tools/subagentModuleStore";
import { resetWorkspaceStoreForTests } from "../shell/workspace";
import { type TestThreadOverrides, testThread } from "../threadTestUtils";
import { resetConnectionStoreForTests } from "./connection";
import { IndexedDBTranscriptCachePort } from "./indexedDBTranscriptCache";
import { deleteMutationDatabase } from "./mutationOutboxTestUtils";
import { setTranscriptCachePortForTests } from "./outlineTranscriptSync";
import { installHydrationRetrySchedulerForTests, resetThreadsStoreForTests, threadsStore } from "./threads";

// The arrays below are module state. Vitest's vmThreads pool gives every test
// file its own module registry, so each importing file has its own copy, as it
// did when each file declared them itself.

export function readResponse(ref: string, overrides: TestThreadOverrides = {}): ThreadReadResponse {
  return { thread: testThread(ref, overrides) };
}

/** A ThreadReadResponse carrying the versioned-history baseline —
 * bootGeneration "1", epoch 1, and the inc-1 snapshot — that every
 * history/updated push in a suite's fixtures assumes. A read that omits
 * `snapshot` hydrates a pre-v6, unversioned model instead, and the first live
 * push then reads as an incarnation change (classifySignal calls that
 * "invalidate", not "apply"), so the pushed item never merges. requestGeneration
 * defaults to 1, the first generation.
 */
export function versionedReadResponse(
  ref: string,
  overrides: TestThreadOverrides = {},
  requestGeneration = 1,
): ThreadReadResponse {
  return {
    ...readResponse(ref, overrides),
    bootGeneration: "1",
    epoch: 1,
    snapshot: { incarnation: "inc-1", length: 0 },
    requestGeneration,
  };
}

/** Every membership establishMembership acquired; the importing file's
 * teardown releases them. */
export const establishedMemberships: ThreadSubscriptionLease[] = [];

export async function establishMembership(fake: FakeClient, ref = "ref_a"): Promise<void> {
  fake.on("thread/read", () => readResponse(ref));
  const lease = acquireThreadSubscription(fake, ref);
  establishedMemberships.push(lease);
  await lease.ensure();
  fake.calls.length = 0;
}

export interface ScheduledHydrationRetry {
  attempt: number;
  retry: () => void;
  cancelled: boolean;
}

/** The retries the importing file's injected hydration retry scheduler
 * captured; the file empties it before each test. */
export const scheduledHydrationRetries: ScheduledHydrationRetry[] = [];

export interface ThreadsStoreLifecycle {
  /** The transcript cache port the lifecycle installed for the current test. */
  readonly cache: IndexedDBTranscriptCachePort;
}

/** Registers the store reset, retry scheduler, transcript cache and teardown
 * hooks shared by the threads store suites. `beforeCleanup` runs at the start
 * of each after-each, before the cleanup. */
export function installThreadsStoreLifecycle(beforeCleanup?: () => void): ThreadsStoreLifecycle {
  let cache: IndexedDBTranscriptCachePort | undefined;
  let restoreHydrationRetryScheduler: (() => void) | null = null;

  beforeEach(async () => {
    resetConnectionStoreForTests();
    resetThreadsStoreForTests();
    resetPendingTurnsStoreForTests();
    resetWorkspaceStoreForTests();
    resetSubagentModuleStoreForTests();
    scheduledHydrationRetries.length = 0;
    restoreHydrationRetryScheduler = installHydrationRetrySchedulerForTests((attempt, retry) => {
      const scheduled: ScheduledHydrationRetry = { attempt, retry, cancelled: false };
      scheduledHydrationRetries.push(scheduled);
      return () => {
        scheduled.cancelled = true;
      };
    });
    // The original mutation-database reset runs only on this imported fake IDB.
    expect(indexedDB).toBeInstanceOf(IDBFactory);
    await deleteMutationDatabase();
    cache = new IndexedDBTranscriptCachePort({
      indexedDB: new IDBFactory(),
      keyRange: IDBKeyRange,
      databaseName: `session-actions-entry-${crypto.randomUUID()}`,
    });
    setTranscriptCachePortForTests(cache);
  });

  afterEach(() => {
    beforeCleanup?.();
    cleanup();
    restoreHydrationRetryScheduler?.();
    restoreHydrationRetryScheduler = null;
    resetThreadsStoreForTests();
    cache?.close();
    cache = undefined;
    vi.restoreAllMocks();
  });

  return {
    get cache(): IndexedDBTranscriptCachePort {
      if (!cache) throw new Error("threads store lifecycle cache is only available while a test runs");
      return cache;
    },
  };
}

// runScheduledHydrationRetry invokes exactly one scheduled retry, proving first
// that it exists and was not cancelled - a cancelled entry that still fires
// would make every "release/swap cancels the retry" assertion vacuous.
export function runScheduledHydrationRetry(index = 0): void {
  const scheduled = scheduledHydrationRetries[index];
  expect(scheduled, `no hydration retry scheduled at index ${index}`).toBeDefined();
  expect(scheduled?.cancelled).toBe(false);
  scheduled?.retry();
}

/** `response` with an `olderCursor` getter that sets `cut.reached`: hydration
 * reads it after the response arrives and before the snapshot publishes. */
export function markResponseCut(response: ThreadReadResponse, cut: { reached: boolean }): ThreadReadResponse {
  return {
    ...response,
    get olderCursor(): string | undefined {
      cut.reached = true;
      return response.olderCursor;
    },
  };
}

/** Waits for the cut markResponseCut armed, proves the snapshot has not
 * published yet, then calls `emit` inside that window. */
export async function emitAtResponseCut(
  cut: { reached: boolean },
  ref: string,
  emit: () => void,
  published: () => boolean = () => threadsStore.getState().threads.has(ref),
): Promise<void> {
  for (let i = 0; i < 20 && !cut.reached; i += 1) await Promise.resolve();
  expect(cut.reached, "the response cut never ran: hydrateThread no longer reads olderCursor").toBe(true);
  expect(published(), "the snapshot published before the cut window was reached").toBe(false);
  emit();
}

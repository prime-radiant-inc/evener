import "fake-indexeddb/auto";
import type { ThreadReadResponse } from "@evener/appwire-client";
import type { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, waitFor } from "@testing-library/react";
import { IDBFactory, IDBKeyRange } from "fake-indexeddb";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import {
  refreshPendingTurnsProjection,
  resetPendingTurnsStoreForTests,
} from "../panes/session/composer/queue/pendingTurnsStore";
import { resetSubagentModuleStoreForTests } from "../panes/session/transcript/tools/subagentModuleStore";
import { resetWorkspaceStoreForTests } from "../shell/workspace";
import { connectionStore, resetConnectionStoreForTests } from "./connection";
import { IndexedDBTranscriptCachePort } from "./indexedDBTranscriptCache";
import { MutationOutboxIndexedDB } from "./mutationOutboxIndexedDB";
import { deleteMutationDatabase } from "./mutationOutboxTestUtils";
import { setTranscriptCachePortForTests } from "./outlineTranscriptSync";
import {
  acquireBackgroundThread,
  installHydrationRetrySchedulerForTests,
  installResumeRetrySchedulerForTests,
  removeQueuedMutation,
  resetThreadsStoreForTests,
  setMutationStorageForTests,
  threadsStore,
} from "./threads";
import {
  connectMutationClient,
  flushIndexedDBUntil,
  flushMicrotasks,
  readResponse,
} from "./threadsSessionActionsTestUtils";
import { trackScheduledResumeRetries } from "./threadsStopDurabilityTestUtils";

interface ScheduledHydrationRetry {
  attempt: number;
  retry: () => void;
  cancelled: boolean;
}

let scheduledHydrationRetries: ScheduledHydrationRetry[] = [];

let restoreHydrationRetryScheduler: (() => void) | null = null;

let cache: IndexedDBTranscriptCachePort;

beforeEach(async () => {
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  resetPendingTurnsStoreForTests();
  resetWorkspaceStoreForTests();
  resetSubagentModuleStoreForTests();
  scheduledHydrationRetries = [];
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
  cleanup();
  restoreHydrationRetryScheduler?.();
  restoreHydrationRetryScheduler = null;
  resetThreadsStoreForTests();
  cache.close();
  vi.restoreAllMocks();
});

// A drive that never reached the hub - no ready client - checked nothing: the
// failure publishes, but no second request goes out.
test("a resume failure that never reached the hub sends no second request", async ({ onTestFinished }) => {
  const restoreResumeScheduler = installResumeRetrySchedulerForTests(() => () => undefined);
  onTestFinished(restoreResumeScheduler);
  const ref = "local:uncertain-unreached-resume";
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const row = await storage.enqueueIntent({
    targetRef: ref,
    threadId: `thr_${ref}`,
    method: "turn/queue",
    payload: { ref, input: [{ type: "text", text: "fate unknown" }] },
    attachments: [],
    optimisticDisplay: { text: "fate unknown" },
  });
  await storage.markAttempted(row.clientMutationId);
  await storage.markUnknown(row.clientMutationId, "blockedUnknown");
  const fake = connectMutationClient();
  fake.on("thread/read", () => {
    const response = readResponse(ref);
    response.thread.evener.mutationStateAuthoritative = false;
    return response;
  });
  await threadsStore.getState().ensureThread(ref);
  await refreshPendingTurnsProjection(ref);
  await flushIndexedDBUntil(() => false);
  // With the hub reachable, the drive's resume request goes out and the hub
  // refuses it.
  fake.on("thread/resume", () => {
    throw new Error("rendezvous timed out");
  });
  await threadsStore.getState().resumeSession(ref);
  // The hub-reachable failure published.
  expect(threadsStore.getState().resumeFailures.has(ref)).toBe(true);
  // Then, with no ready client, a later drive fails before any request goes out,
  // and no second resume request exists.
  connectionStore.setState({ state: "idle", serverInfo: undefined, client: null });
  await threadsStore.getState().resumeSession(ref);
  expect(threadsStore.getState().resumeFailures.has(ref)).toBe(true);
  expect(fake.calls.filter((call) => call.method === "thread/resume")).toHaveLength(1);
});

// A drive whose client died mid-reconnect - after readiness, before any resume
// request left - issued nothing: the connection's death is not a retry.
test("a resume drive whose reconnect dies before its request issues nothing", async ({ onTestFinished }) => {
  const scheduledResumeRetries = trackScheduledResumeRetries(onTestFinished);
  const ref = "local:dead-reconnect-counts-nothing";
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const row = await storage.enqueueIntent({
    targetRef: ref,
    threadId: `thr_${ref}`,
    method: "turn/queue",
    payload: { ref, input: [{ type: "text", text: "fate unknown" }] },
    attachments: [],
    optimisticDisplay: { text: "fate unknown" },
  });
  await storage.markAttempted(row.clientMutationId);
  await storage.markUnknown(row.clientMutationId, "blockedUnknown");
  let releaseHeldPreCapture!: () => void;
  const heldPreCapture = new Promise<void>((resolve) => {
    releaseHeldPreCapture = resolve;
  });
  let epochReads = 0;
  const realReadStopEpoch = storage.readStopEpoch.bind(storage);
  storage.readStopEpoch = async (targetRef: string) => {
    epochReads += 1;
    const value = await realReadStopEpoch(targetRef);
    if (epochReads === 1) await heldPreCapture;
    return value;
  };
  const fake = connectMutationClient();
  fake.on("thread/read", () => {
    const response = readResponse(ref, { status: { type: "notLoaded" } });
    response.thread.evener.resumeRequired = true;
    response.thread.evener.mutationStateAuthoritative = false;
    return response;
  });
  await threadsStore.getState().ensureThread(ref);
  await flushIndexedDBUntil(() => false);
  // The press drive begins and parks on its pre-capture read, ready and
  // inside the client's resume: releasing lets it into the fake's reconnect
  // stand-in, and the close staged in that same turn rejects it there,
  // before its request - the hub never hears anything.
  const drive = threadsStore.getState().resumeSession(ref);
  await waitFor(() => expect(epochReads).toBe(1));
  // Release the pre-capture read and let exactly the drive's microtask chain
  // reach the fake's one-microtask reconnect stand-in - past the call-time
  // state check, before the post-await closure check - then close the client
  // inside that window, as a dead reconnect would.
  releaseHeldPreCapture();
  await null;
  await null;
  act(() => {
    fake.close();
  });
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  await drive;
  await waitFor(() => expect(scheduledResumeRetries).toHaveLength(1));
  expect(fake.calls.filter((call) => call.method === "thread/resume")).toHaveLength(0);
});

// The armed retry must also honor a Stop this page never saw: another tab's
// force-stop bumps the ref's DURABLE stop epoch - the same write that cancels
// the parked rows - not this page's Stop generations, so the fire-time
// page-local checks alone would re-drive the resume and restart the daemon
// the other tab's user just stopped. The armed retry carries the epoch it
// was armed under and retires when it moved.
test("a durable Stop from outside this page retires the pending resume retry", async ({ onTestFinished }) => {
  const scheduledResumeRetries: { attempt: number; fire: () => void; cancelled: boolean }[] = [];
  const restoreResumeScheduler = installResumeRetrySchedulerForTests((attempt, retry) => {
    const scheduled = { attempt, fire: retry, cancelled: false };
    scheduledResumeRetries.push(scheduled);
    return () => {
      scheduled.cancelled = true;
    };
  });
  onTestFinished(restoreResumeScheduler);
  const ref = "local:cross-tab-stop-epoch";
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  fake.on("thread/read", () => {
    const response = readResponse(ref, { status: { type: "notLoaded" } });
    response.thread.evener.resumeRequired = true;
    response.thread.evener.mutationStateAuthoritative = false;
    return response;
  });
  fake.on("thread/resume", () => {
    throw new Error("rendezvous timed out");
  });
  await threadsStore.getState().ensureThread(ref);
  await flushIndexedDBUntil(() => false);
  await threadsStore.getState().resumeSession(ref);
  await waitFor(() => expect(scheduledResumeRetries).toHaveLength(1));
  expect(threadsStore.getState().restartBlockingObligations.has(ref)).toBe(true);
  // Another tab force-stops the session: its cancellation write bumps the
  // durable stop epoch in the shared store, invisible to this page's Stop
  // generations.
  const otherTab = new MutationOutboxIndexedDB();
  await otherTab.cancelUnattempted(ref);
  otherTab.close();
  // The fired retry finds the epoch moved and retires without re-driving: no
  // second resume reaches the hub and no replacement retry is armed. The
  // entry's cancel handle was already consumed by the fire itself, so the
  // retirement is observed through what does not happen next - settled through
  // the epoch read the fire performs and, had it driven, the failure and
  // re-arm that would follow.
  act(() => {
    scheduledResumeRetries[0]?.fire();
  });
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  expect(scheduledResumeRetries).toHaveLength(1);
  expect(fake.calls.filter((call) => call.method === "thread/resume")).toHaveLength(1);
});

// A Stop from another tab can land WHILE a resume attempt is in flight - the
// force-stop kills the daemon the resume reaches, so the attempt fails as a
// plain transport failure and the page-local baselines are unmoved. The armed
// retry must carry the epoch from BEFORE the attempt: one armed with the
// post-Stop epoch adopts that Stop as its baseline and, once the stop drain
// settles, restarts the session the other tab's user stopped.
test("a durable Stop from outside this page mid-attempt retires the armed retry at fire", async ({
  onTestFinished,
}) => {
  const scheduledResumeRetries: { attempt: number; fire: () => void; cancelled: boolean }[] = [];
  const restoreResumeScheduler = installResumeRetrySchedulerForTests((attempt, retry) => {
    const scheduled = { attempt, fire: retry, cancelled: false };
    scheduledResumeRetries.push(scheduled);
    return () => {
      scheduled.cancelled = true;
    };
  });
  onTestFinished(restoreResumeScheduler);
  const ref = "local:mid-attempt-cross-tab-stop";
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  fake.on("thread/read", () => {
    const response = readResponse(ref, { status: { type: "notLoaded" } });
    response.thread.evener.resumeRequired = true;
    response.thread.evener.mutationStateAuthoritative = false;
    return response;
  });
  let rejectResume!: (error: Error) => void;
  const heldResume = new Promise<ThreadReadResponse>((_, reject) => {
    rejectResume = reject;
  });
  fake.on("thread/resume", () => heldResume);
  await threadsStore.getState().ensureThread(ref);
  await flushIndexedDBUntil(() => false);
  const drive = threadsStore.getState().resumeSession(ref);
  // The attempt's resume RPC is on the wire, so the attempt (and the durable
  // epoch it must capture) has fully begun.
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/resume")).toHaveLength(1));
  // Another tab force-stops the session: the cancellation write bumps the
  // durable stop epoch; this page's Stop generations are unmoved.
  const otherTab = new MutationOutboxIndexedDB();
  await otherTab.cancelUnattempted(ref);
  otherTab.close();
  // The Stop killed the daemon the resume reached: the attempt fails as a
  // plain transport failure, and the failure arms the paced retry.
  rejectResume(new Error("connection reset by peer"));
  await drive;
  await waitFor(() => expect(scheduledResumeRetries).toHaveLength(1));
  // The armed retry carries the attempt's pre-Stop epoch: firing it finds the
  // epoch moved and retires without re-driving, so no second resume reaches
  // the hub and no replacement retry is armed.
  act(() => {
    scheduledResumeRetries[0]?.fire();
  });
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  expect(scheduledResumeRetries).toHaveLength(1);
  expect(fake.calls.filter((call) => call.method === "thread/resume")).toHaveLength(1);
});

// A Stop can land while a fired retry's epoch read is still pending: the read
// opened its transaction before the Stop's cancellation write, so it resolves
// with the pre-Stop snapshot and the epoch comparison alone passes. The fire
// must re-decide at the point it acquires the drive - the entry may already be
// retired, or a newer owner may have replaced it - or it waits out the Stop's
// drain and resumes the session the user just stopped.
test("a force-stop landing while the fired retry's epoch read is pending retires it without driving", async ({
  onTestFinished,
}) => {
  const scheduledResumeRetries: { attempt: number; fire: () => void; cancelled: boolean }[] = [];
  const restoreResumeScheduler = installResumeRetrySchedulerForTests((attempt, retry) => {
    const scheduled = { attempt, fire: retry, cancelled: false };
    scheduledResumeRetries.push(scheduled);
    return () => {
      scheduled.cancelled = true;
    };
  });
  onTestFinished(restoreResumeScheduler);
  const ref = "local:fire-read-racing-stop";
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  fake.on("thread/read", () => {
    const response = readResponse(ref, { status: { type: "notLoaded" } });
    response.thread.evener.resumeRequired = true;
    response.thread.evener.mutationStateAuthoritative = false;
    return response;
  });
  fake.on("thread/resume", () => {
    throw new Error("rendezvous timed out");
  });
  fake.on("evener/thread/forceStop", () => ({}));
  await threadsStore.getState().ensureThread(ref);
  await flushIndexedDBUntil(() => false);
  await threadsStore.getState().resumeSession(ref);
  await waitFor(() => expect(scheduledResumeRetries).toHaveLength(1));
  // Fire and force-stop in the same synchronous block: the fire's epoch read
  // issues its transaction first, so the read resolves with the pre-Stop
  // snapshot while the Stop retires the armed retry and bumps the page's
  // own generations.
  act(() => {
    scheduledResumeRetries[0]?.fire();
    void threadsStore.getState().forceStop(ref);
  });
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  // The fire consumed the entry's cancel handle before the Stop ran, so
  // retirement is observed through what does not happen: the fired wake does
  // not wait out the stop drain and drive a second resume.
  expect(fake.calls.filter((call) => call.method === "thread/resume")).toHaveLength(1);
});

// A fired retry whose drive cannot even begin - the hub is gone, so the
// readiness check throws before the attempt captures anything - must re-arm
// carrying the SAME durable fence the fired entry was armed with. An arm with
// no fence drops the epoch comparison for the whole backoff chain, so a
// force-stop from another tab during that window would be ignored and the next
// retry, once the hub is back, restarts the session the user stopped.
test("a disconnected retry's re-arm keeps the durable fence for a later foreign Stop", async ({ onTestFinished }) => {
  const scheduledResumeRetries: { attempt: number; fire: () => void; cancelled: boolean }[] = [];
  const restoreResumeScheduler = installResumeRetrySchedulerForTests((attempt, retry) => {
    const scheduled = { attempt, fire: retry, cancelled: false };
    scheduledResumeRetries.push(scheduled);
    return () => {
      scheduled.cancelled = true;
    };
  });
  onTestFinished(restoreResumeScheduler);
  const ref = "local:offline-retry-keeps-fence";
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const readFenced = (target: FakeClient) => {
    target.on("thread/read", () => {
      const response = readResponse(ref, { status: { type: "notLoaded" } });
      response.thread.evener.resumeRequired = true;
      response.thread.evener.mutationStateAuthoritative = false;
      return response;
    });
    target.on("thread/resume", () => {
      throw new Error("rendezvous timed out");
    });
  };
  const first = connectMutationClient();
  readFenced(first);
  await threadsStore.getState().ensureThread(ref);
  await flushIndexedDBUntil(() => false);
  await threadsStore.getState().resumeSession(ref);
  await waitFor(() => expect(scheduledResumeRetries).toHaveLength(1));
  // The hub goes away: the fired retry's drive fails the readiness check
  // before the attempt captures anything, and its re-arm inherits the fired
  // entry's durable fence.
  first.close();
  act(() => {
    scheduledResumeRetries[0]?.fire();
  });
  await flushMicrotasks();
  await waitFor(() => expect(scheduledResumeRetries).toHaveLength(2));
  // Another tab force-stops the session while this page is still offline.
  const otherTab = new MutationOutboxIndexedDB();
  await otherTab.cancelUnattempted(ref);
  otherTab.close();
  // The hub is back; the next retry fires and the inherited fence must find
  // the bumped epoch and retire without re-driving the stopped session.
  const second = connectMutationClient();
  readFenced(second);
  act(() => {
    scheduledResumeRetries[1]?.fire();
  });
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  expect(second.calls.filter((call) => call.method === "thread/resume")).toHaveLength(0);
  expect(first.calls.filter((call) => call.method === "thread/resume")).toHaveLength(1);
});

// The FIRST drive can fail before it ever reaches the hub: no ready client,
// so the attempt throws at the readiness check having issued nothing. That
// failure still arms the retry owner, and the arm must carry the ref's
// durable stop fence read from storage even though the drive never connected
// - an arm with no fence can never mismatch at fire, so a force-stop another
// tab lands while this page waits would be invisible, and the retry would
// re-drive the resume once connectivity returns, restarting the session the
// other tab stopped.
test("a drive that never reached the hub still arms with the durable fence", async ({ onTestFinished }) => {
  const scheduledResumeRetries = trackScheduledResumeRetries(onTestFinished);
  const ref = "local:offline-first-arm-keeps-fence";
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  fake.on("thread/read", () => {
    const response = readResponse(ref, { status: { type: "notLoaded" } });
    response.thread.evener.resumeRequired = true;
    response.thread.evener.mutationStateAuthoritative = false;
    return response;
  });
  fake.on("thread/resume", () => {
    throw new Error("rendezvous timed out");
  });
  await threadsStore.getState().ensureThread(ref);
  await flushIndexedDBUntil(() => false);
  // The hub is unreachable before the first drive ever begins: the drive
  // fails the readiness check without issuing anything, and its failure arms
  // the retry owner.
  fake.close();
  await threadsStore.getState().resumeSession(ref);
  await waitFor(() => expect(scheduledResumeRetries).toHaveLength(1));
  // Another tab force-stops the session while this page is still offline.
  const otherTab = new MutationOutboxIndexedDB();
  await otherTab.cancelUnattempted(ref);
  otherTab.close();
  // Connectivity returns and the retry fires: the arm's fence must find the
  // bumped epoch and retire without re-driving the stopped session.
  const back = connectMutationClient();
  back.on("thread/read", () => {
    const response = readResponse(ref, { status: { type: "notLoaded" } });
    response.thread.evener.resumeRequired = true;
    response.thread.evener.mutationStateAuthoritative = false;
    return response;
  });
  back.on("thread/resume", () => {
    throw new Error("rendezvous timed out");
  });
  act(() => {
    scheduledResumeRetries[0]?.fire();
  });
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  expect(back.calls.filter((call) => call.method === "thread/resume")).toHaveLength(0);
  // The fired entry retired without re-arming: a re-drive's failure would
  // have scheduled a second entry.
  expect(scheduledResumeRetries).toHaveLength(1);
});

// A press can join a drive a Stop is about to cancel, and which way the
// pressed work goes depends on the order of the two: a press that arrived
// AFTER the Stop is fresh intent - the user pressed Send on an already-stopped
// session, asking for a resume of its own - so its row must not park forever
// just because it rode the doomed drive; a press that arrived BEFORE the Stop
// was superseded by it and stays canceled.
test("a Send pressed after the Stop that canceled the in-flight drive starts its own drive", async ({
  onTestFinished,
}) => {
  const scheduledResumeRetries = trackScheduledResumeRetries(onTestFinished);
  const ref = "local:post-stop-press-restarts";
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  let resumeAttempts = 0;
  let releaseHeldResume!: (response: ThreadReadResponse) => void;
  const heldResume = new Promise<ThreadReadResponse>((resolve) => {
    releaseHeldResume = resolve;
  });
  fake.on("thread/read", () => {
    const response = readResponse(ref, { status: { type: "notLoaded" } });
    response.thread.evener.resumeRequired = true;
    response.thread.evener.mutationStateAuthoritative = false;
    return response;
  });
  fake.on("thread/resume", () => {
    resumeAttempts += 1;
    if (resumeAttempts === 1) throw new Error("rendezvous timed out");
    return heldResume;
  });
  fake.on("thread/shutdown", () => ({}));
  await threadsStore.getState().ensureThread(ref);
  await flushIndexedDBUntil(() => false);
  // The first press fails at the hub and arms the paced retry.
  await threadsStore.getState().resumeSession(ref);
  await waitFor(() => expect(scheduledResumeRetries).toHaveLength(1));
  // The retry's drive is in flight, holding its resume RPC on the wire.
  act(() => {
    scheduledResumeRetries[0]?.fire();
  });
  await waitFor(() => expect(resumeAttempts).toBe(2));
  // The user force-stops the session while that drive is still in flight.
  await act(async () => {
    await threadsStore.getState().shutdown(ref);
  });
  // Then presses Send: the press joins the doomed in-flight drive.
  const joined = threadsStore.getState().resumeSession(ref);
  // The held RPC answers; the drive meets the Stop at its fence and cancels.
  await act(async () => {
    releaseHeldResume(readResponse(ref, { status: { type: "idle" } }));
  });
  await flushMicrotasks();
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  await joined;
  // The post-Stop press is fresh intent: its own drive starts once the
  // canceled one settles, and asks the hub to resume again.
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  expect(resumeAttempts).toBe(3);
  // The press's own drive landed, and its success retires the canceled
  // drive's failure record: nothing of the press stays parked or toasting.
  expect(threadsStore.getState().resumeFailures.has(ref)).toBe(false);
});

test("a Send pressed before the Stop that canceled the drive stays canceled", async ({ onTestFinished }) => {
  const scheduledResumeRetries = trackScheduledResumeRetries(onTestFinished);
  const ref = "local:pre-stop-press-stays-canceled";
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  let resumeAttempts = 0;
  let releaseHeldResume!: (response: ThreadReadResponse) => void;
  const heldResume = new Promise<ThreadReadResponse>((resolve) => {
    releaseHeldResume = resolve;
  });
  fake.on("thread/read", () => {
    const response = readResponse(ref, { status: { type: "notLoaded" } });
    response.thread.evener.resumeRequired = true;
    response.thread.evener.mutationStateAuthoritative = false;
    return response;
  });
  fake.on("thread/resume", () => {
    resumeAttempts += 1;
    if (resumeAttempts === 1) throw new Error("rendezvous timed out");
    return heldResume;
  });
  fake.on("thread/shutdown", () => ({}));
  await threadsStore.getState().ensureThread(ref);
  await flushIndexedDBUntil(() => false);
  await threadsStore.getState().resumeSession(ref);
  await waitFor(() => expect(scheduledResumeRetries).toHaveLength(1));
  act(() => {
    scheduledResumeRetries[0]?.fire();
  });
  await waitFor(() => expect(resumeAttempts).toBe(2));
  // The press joins FIRST; the user's Stop is the later, superseding word.
  const joined = threadsStore.getState().resumeSession(ref);
  await act(async () => {
    await threadsStore.getState().shutdown(ref);
  });
  await act(async () => {
    releaseHeldResume(readResponse(ref, { status: { type: "idle" } }));
  });
  await flushMicrotasks();
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  await joined;
  // No drive of its own starts: the press stays canceled with the drive it
  // joined, and no third resume request exists.
  expect(resumeAttempts).toBe(2);
  expect(scheduledResumeRetries).toHaveLength(1);
});

// The drive a post-Stop press joins can abort BEFORE its resume ever
// answers: the Stop trips one of the drive's own fences - the page-local
// baseline or a durable epoch re-read - so the drive never adopts an
// identity and its catch sees no resumed ref. That must not strand the
// press either: the join still arrived after the Stop, so the press is
// still fresh intent and its own drive still starts.
test("a Send pressed after the Stop that aborted the drive before its request starts its own drive", async ({
  onTestFinished,
}) => {
  const scheduledResumeRetries = trackScheduledResumeRetries(onTestFinished);
  const ref = "local:post-stop-press-aborted-drive";
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  let resumeAttempts = 0;
  // The epoch reads this scenario rides on, in order: the first press's
  // pre-capture read, the fire's re-check, the fired drive's pre-capture,
  // and the fired drive's reconnect-hook revalidation - the fourth is held so
  // the Stop and the press can land while the drive is mid-hook, before its
  // request and before any resume answer could name an identity.
  let epochReads = 0;
  let releaseHeldEpochRead!: () => void;
  const heldEpochRead = new Promise<void>((resolve) => {
    releaseHeldEpochRead = resolve;
  });
  const realReadStopEpoch = storage.readStopEpoch.bind(storage);
  storage.readStopEpoch = async (targetRef: string) => {
    epochReads += 1;
    const value = await realReadStopEpoch(targetRef);
    if (epochReads === 4) await heldEpochRead;
    return value;
  };
  fake.on("thread/read", () => {
    const response = readResponse(ref, { status: { type: "notLoaded" } });
    response.thread.evener.resumeRequired = true;
    response.thread.evener.mutationStateAuthoritative = false;
    return response;
  });
  fake.on("thread/resume", () => {
    resumeAttempts += 1;
    throw new Error("rendezvous timed out");
  });
  fake.on("thread/shutdown", () => ({}));
  await threadsStore.getState().ensureThread(ref);
  await flushIndexedDBUntil(() => false);
  // The first press fails at the hub and arms the paced retry.
  await threadsStore.getState().resumeSession(ref);
  await waitFor(() => expect(scheduledResumeRetries).toHaveLength(1));
  // The fired drive reaches its hook's revalidation read and holds there.
  act(() => {
    scheduledResumeRetries[0]?.fire();
  });
  await waitFor(() => expect(epochReads).toBe(4));
  // The user force-stops - the generations move - and then presses Send,
  // which joins the still-in-flight drive after the Stop.
  act(() => {
    void threadsStore.getState().shutdown(ref);
  });
  const joined = threadsStore.getState().resumeSession(ref);
  // The held read resolves with its pre-Stop snapshot, so the hook's own
  // comparison passes; the page-local fence re-check that follows is what
  // meets the Stop. The drive aborts having never issued its request or
  // adopted any identity.
  await act(async () => {
    releaseHeldEpochRead();
  });
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  await joined;
  // The press's own drive issues the request the aborted drive never did.
  expect(resumeAttempts).toBe(2);
  // Await its failure's arm so this test ends with the whole catch tail
  // settled rather than leaving the next test to observe it.
  await waitFor(() => expect(scheduledResumeRetries).toHaveLength(2));
});

// The join-survival snapshot is page-local, but a Stop from ANOTHER tab
// leaves this page's generations untouched: it is visible only in the ref's
// durable epoch. A press that joined BEFORE such a foreign Stop must not be
// mistaken for fresh intent - the Stop is the user's last word - or the
// restart would resume the session the other tab just stopped.
test("a Send pressed before a foreign Stop that canceled the drive stays canceled", async ({ onTestFinished }) => {
  const scheduledResumeRetries = trackScheduledResumeRetries(onTestFinished);
  const ref = "local:pre-foreign-stop-press-stays-canceled";
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  let resumeAttempts = 0;
  let releaseHeldPreCapture!: () => void;
  const heldPreCapture = new Promise<void>((resolve) => {
    releaseHeldPreCapture = resolve;
  });
  let epochReads = 0;
  const realReadStopEpoch = storage.readStopEpoch.bind(storage);
  storage.readStopEpoch = async (targetRef: string) => {
    epochReads += 1;
    const value = await realReadStopEpoch(targetRef);
    if (epochReads === 3) await heldPreCapture;
    return value;
  };
  fake.on("thread/read", () => {
    const response = readResponse(ref, { status: { type: "notLoaded" } });
    response.thread.evener.resumeRequired = true;
    response.thread.evener.mutationStateAuthoritative = false;
    return response;
  });
  fake.on("thread/resume", () => {
    resumeAttempts += 1;
    throw new Error("rendezvous timed out");
  });
  fake.on("thread/shutdown", () => ({}));
  await threadsStore.getState().ensureThread(ref);
  await flushIndexedDBUntil(() => false);
  // The first press fails at the hub and arms the paced retry.
  await threadsStore.getState().resumeSession(ref);
  await waitFor(() => expect(scheduledResumeRetries).toHaveLength(1));
  // The fired drive parks on its pre-capture epoch read; a press joins the
  // in-flight drive while it holds.
  act(() => {
    scheduledResumeRetries[0]?.fire();
  });
  await waitFor(() => expect(epochReads).toBe(3));
  const joined = threadsStore.getState().resumeSession(ref);
  // Another tab force-stops: the durable epoch moves, this page's own Stop
  // generations do not.
  const otherTab = new MutationOutboxIndexedDB();
  await otherTab.cancelUnattempted(ref);
  otherTab.close();
  // The drive wakes, meets the foreign Stop at its hook's durable
  // revalidation, and aborts without ever issuing its request.
  await act(async () => {
    releaseHeldPreCapture();
  });
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  await joined;
  // No drive of the press's own starts: the press joined before the Stop and
  // is superseded by it, whatever the page's own generations say.
  expect(resumeAttempts).toBe(1);
});

// The fired retry of an identity-changing arm carries the resumed identity's
// fences, but a press joining it BEFORE adoption snapshots only the original
// ref. A Stop on the inherited identity then cancels the drive before any
// resume answer - and the press must not read as fresh intent through the
// original ref's untouched fences: the Stop on that identity was the user's
// last word.
test("a Send pressed before a Stop on the inherited identity stays canceled", async ({ onTestFinished }) => {
  const scheduledResumeRetries = trackScheduledResumeRetries(onTestFinished);
  const ref = "local:pre-inherited-stop-press-stays-canceled";
  const resumedRef = "local:pre-inherited-stop-press-stays-canceled-2";
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  const { rejectHydration } = stageResumedIdentityFailure(fake, ref, resumedRef);
  fake.on("thread/shutdown", () => ({}));
  await threadsStore.getState().ensureThread(ref);
  await threadsStore.getState().ensureThread(resumedRef);
  const owner = acquireBackgroundThread(resumedRef);
  await owner.ready;
  await flushIndexedDBUntil(() => false);
  const drive = threadsStore.getState().resumeSession(ref);
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/resume")).toHaveLength(1));
  rejectHydration(new Error("connection reset by peer"));
  await drive;
  await waitFor(() => expect(scheduledResumeRetries).toHaveLength(1));
  // The fired drive parks on its pre-request read of the INHERITED identity's
  // epoch (the fire's own re-check reads both refs first); the press joins it
  // there, before it could adopt the inherited identity.
  let releaseHeldResumedRead!: () => void;
  const heldResumedRead = new Promise<void>((resolve) => {
    releaseHeldResumedRead = resolve;
  });
  let epochReads = 0;
  const realReadStopEpoch = storage.readStopEpoch.bind(storage);
  storage.readStopEpoch = async (targetRef: string) => {
    epochReads += 1;
    const value = await realReadStopEpoch(targetRef);
    if (epochReads === 4) await heldResumedRead;
    return value;
  };
  act(() => {
    scheduledResumeRetries[0]?.fire();
  });
  await waitFor(() => expect(epochReads).toBe(4));
  const joined = threadsStore.getState().resumeSession(ref);
  // The user shuts the INHERITED session down from another pane of this page.
  await threadsStore.getState().shutdown(resumedRef);
  await act(async () => {
    releaseHeldResumedRead();
  });
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  await joined;
  // No drive of the press's own starts: the Stop on the inherited identity
  // supersedes it.
  expect(fake.calls.filter((call) => call.method === "thread/resume")).toHaveLength(1);
  await owner.release();
});

// A joined Send survives a durable Stop only when its snapshots agree with
// the reads that decide the restart. Those reads are awaited, and a Stop this
// page lands while they are in flight moves only the generations - computing
// the generation comparison BEFORE them misses it, and the restart drive
// captures the newer Stop as its own baseline and resumes over it.
test("a same-page Stop during the surviving join's epoch reads keeps the press canceled", async ({
  onTestFinished,
}) => {
  const scheduledResumeRetries = trackScheduledResumeRetries(onTestFinished);
  const ref = "local:join-epoch-window-stop";
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  fake.on("thread/read", () => {
    const response = readResponse(ref, { status: { type: "notLoaded" } });
    response.thread.evener.resumeRequired = true;
    response.thread.evener.mutationStateAuthoritative = false;
    return response;
  });
  fake.on("thread/resume", () => {
    throw new Error("rendezvous timed out");
  });
  fake.on("thread/shutdown", () => ({}));
  let epochReads = 0;
  let releasePreCapture!: (epoch: number) => void;
  let releaseRevalidate!: () => Promise<void>;
  let releaseCatchRead!: (epoch: number) => void;
  const realReadStopEpoch = storage.readStopEpoch.bind(storage);
  storage.readStopEpoch = async (targetRef: string) => {
    epochReads += 1;
    if (epochReads === 3) {
      // The fired attempt's pre-capture, parked while another tab
      // force-stops: it resolves with its pre-Stop snapshot.
      return new Promise<number>((resolve) => {
        releasePreCapture = resolve;
      });
    }
    if (epochReads === 4) {
      // The attempt's beforeRequest revalidation read, parked: the press
      // joins the drive while it is in flight.
      return new Promise<number>((resolve) => {
        releaseRevalidate = async () => resolve(await realReadStopEpoch(targetRef));
      });
    }
    if (epochReads === 6) {
      // The restart decision's own read, parked: the user force-stops this
      // page's session while it is in flight.
      return new Promise<number>((resolve) => {
        releaseCatchRead = resolve;
      });
    }
    return realReadStopEpoch(targetRef);
  };
  await threadsStore.getState().ensureThread(ref);
  await flushIndexedDBUntil(() => false);
  await threadsStore.getState().resumeSession(ref);
  await waitFor(() => expect(scheduledResumeRetries).toHaveLength(1));
  act(() => {
    scheduledResumeRetries[0]?.fire();
  });
  await waitFor(() => expect(epochReads).toBe(3));
  const otherTab = new MutationOutboxIndexedDB();
  await otherTab.cancelUnattempted(ref);
  otherTab.close();
  // The pre-capture resolves with its pre-Stop snapshot, so the fired
  // attempt's own revalidation is the check that finds the other tab's Stop.
  act(() => {
    releasePreCapture(0);
  });
  await waitFor(() => expect(epochReads).toBe(4));
  // The Send pressed before the restart decision joins the doomed drive; its
  // snapshot reads the durable epoch the other tab's Stop already wrote.
  const joined = threadsStore.getState().resumeSession(ref);
  await act(async () => {
    await releaseRevalidate();
  });
  await waitFor(() => expect(epochReads).toBe(6));
  // The user force-stops the same session from this page while the restart
  // decision's epoch reads are in flight: the generations move now, the
  // durable write lands later.
  const preStopEpoch = await realReadStopEpoch(ref);
  await threadsStore.getState().shutdown(ref);
  act(() => {
    releaseCatchRead(preStopEpoch);
  });
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  await joined;
  // The joined press no longer restarts anything: the page's Stop is the
  // user's last word, and the restart would have captured it as its baseline.
  expect(fake.calls.filter((call) => call.method === "thread/resume")).toHaveLength(1);
});

// The fire-time comparison reads the epoch, and the attempt it wakes reads it
// AGAIN before its request goes out. A Stop from another tab can land between
// those two reads: the fire's snapshot predates the bump and passes, and an
// attempt that adopts the bumped value as its own baseline never sees the
// Stop - it proceeds to resume the session the user stopped, and its re-arm
// would keep that Stop as the baseline for every retry after it.
test("a foreign Stop between the fire's read and the attempt's read aborts the attempt", async ({ onTestFinished }) => {
  const scheduledResumeRetries: { attempt: number; fire: () => void; cancelled: boolean }[] = [];
  const restoreResumeScheduler = installResumeRetrySchedulerForTests((attempt, retry) => {
    const scheduled = { attempt, fire: retry, cancelled: false };
    scheduledResumeRetries.push(scheduled);
    return () => {
      scheduled.cancelled = true;
    };
  });
  onTestFinished(restoreResumeScheduler);
  const ref = "local:two-read-window-stop";
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  fake.on("thread/read", () => {
    const response = readResponse(ref, { status: { type: "notLoaded" } });
    response.thread.evener.resumeRequired = true;
    response.thread.evener.mutationStateAuthoritative = false;
    return response;
  });
  fake.on("thread/resume", () => {
    throw new Error("rendezvous timed out");
  });
  // Hold the FIRED retry's own epoch read - the second read the store makes
  // (the first is the failing attempt's capture): another tab force-stops
  // while it is in flight, so its snapshot predates the bump and the
  // fire-time comparison passes against the armed epoch.
  const realReadStopEpoch = storage.readStopEpoch.bind(storage);
  let epochReads = 0;
  let releaseFireRead!: (epoch: number) => void;
  storage.readStopEpoch = async (targetRef: string) => {
    epochReads += 1;
    if (epochReads !== 2) return realReadStopEpoch(targetRef);
    return new Promise<number>((resolve) => {
      releaseFireRead = resolve;
    });
  };
  await threadsStore.getState().ensureThread(ref);
  await flushIndexedDBUntil(() => false);
  await threadsStore.getState().resumeSession(ref);
  await waitFor(() => expect(scheduledResumeRetries).toHaveLength(1));
  act(() => {
    scheduledResumeRetries[0]?.fire();
  });
  await waitFor(() => expect(epochReads).toBe(2));
  // The other tab force-stops while the fire's read is still in flight.
  const otherTab = new MutationOutboxIndexedDB();
  await otherTab.cancelUnattempted(ref);
  otherTab.close();
  // The fire's read resolves with the pre-Stop snapshot, so the comparison
  // passes and the attempt begins - and its OWN read must find the bump and
  // abort instead of adopting it.
  releaseFireRead(0);
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  expect(fake.calls.filter((call) => call.method === "thread/resume")).toHaveLength(1);
  expect(scheduledResumeRetries).toHaveLength(1);
});

// The reconnect resumeThread itself forces is one more window the attempt's
// own reads cannot see: the replacement connection is being admitted after
// the attempt's epoch read already passed, and a Stop from another tab can
// land inside it. That Stop moves only the DURABLE epoch - this page's Stop
// generations cannot see another tab - and a connection admitted after the
// Stop passes the hub's freshness guard, so the request would restart the
// session the other tab's user just stopped. The resume's own hook runs in
// exactly that gap, after the reconnect settles and before the request: the
// revalidation there cancels the attempt before anything reaches the hub.
test("a foreign Stop landing inside the attempt's reconnect aborts the attempt before its request", async ({
  onTestFinished,
}) => {
  const scheduledResumeRetries = trackScheduledResumeRetries(onTestFinished);
  const ref = "local:reconnect-window-stop";
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  fake.on("thread/read", () => {
    const response = readResponse(ref, { status: { type: "notLoaded" } });
    response.thread.evener.resumeRequired = true;
    response.thread.evener.mutationStateAuthoritative = false;
    return response;
  });
  fake.on("thread/resume", () => {
    throw new Error("rendezvous timed out");
  });
  // The other tab force-stops INSIDE the second resumeThread call - the
  // automatic attempt's, after its own epoch read, while the replacement
  // connection that call forces is being admitted, before its request. The
  // first call is the press that armed the retry and must not see any bump.
  const realResume = fake.resumeThread.bind(fake);
  let resumeCalls = 0;
  fake.resumeThread = async (targetRef: string, options?: { beforeRequest?: () => void | Promise<void> }) => {
    resumeCalls += 1;
    if (resumeCalls === 2) {
      const otherTab = new MutationOutboxIndexedDB();
      await otherTab.cancelUnattempted(targetRef);
      otherTab.close();
    }
    return realResume(targetRef, options);
  };
  await threadsStore.getState().ensureThread(ref);
  await flushIndexedDBUntil(() => false);
  await threadsStore.getState().resumeSession(ref);
  await waitFor(() => expect(scheduledResumeRetries).toHaveLength(1));
  act(() => {
    scheduledResumeRetries[0]?.fire();
  });
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  // The attempt's request was the Stop's to cancel: no second resume reaches
  // the hub, no replacement retry is armed, and the surfaced failure records
  // the Stop - so nothing will re-drive the session the other tab stopped.
  expect(fake.calls.filter((call) => call.method === "thread/resume")).toHaveLength(1);
  expect(scheduledResumeRetries).toHaveLength(1);
  expect(threadsStore.getState().resumeFailures.get(ref)?.stopCanceled).toBe(true);
});

// An automatic attempt's own epoch read can fail - the durable store wedged
// mid-read - and that failure is not a Stop: treating the unread epoch as
// "moved past the fence" cancels the attempt, arms nothing, and strands the
// session even once storage recovers. The unread attempt keeps the inherited
// fence, drives, and re-arms.
test("an automatic attempt whose own epoch read fails keeps the inherited fence and the retry chain", async ({
  onTestFinished,
}) => {
  const scheduledResumeRetries = trackScheduledResumeRetries(onTestFinished);
  const ref = "local:unread-attempt-keeps-retry";
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  fake.on("thread/read", () => {
    const response = readResponse(ref, { status: { type: "notLoaded" } });
    response.thread.evener.resumeRequired = true;
    response.thread.evener.mutationStateAuthoritative = false;
    return response;
  });
  fake.on("thread/resume", () => {
    throw new Error("rendezvous timed out");
  });
  await threadsStore.getState().ensureThread(ref);
  await flushIndexedDBUntil(() => false);
  await threadsStore.getState().resumeSession(ref);
  await waitFor(() => expect(scheduledResumeRetries).toHaveLength(1));
  // The FIRED attempt's own epoch read fails: the store is momentarily
  // unreadable. That is not a Stop - the attempt must drive and re-arm
  // carrying the inherited fence, not cancel itself stranded.
  const realReadStopEpoch = storage.readStopEpoch.bind(storage);
  let epochReads = 0;
  storage.readStopEpoch = async (targetRef: string) => {
    epochReads += 1;
    if (epochReads === 2) throw new Error("storage wedged mid-read");
    return realReadStopEpoch(targetRef);
  };
  act(() => {
    scheduledResumeRetries[0]?.fire();
  });
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  expect(fake.calls.filter((call) => call.method === "thread/resume")).toHaveLength(2);
  await waitFor(() => expect(scheduledResumeRetries).toHaveLength(2));
});

// An identity-changing resume arms its retry under the ORIGINAL ref while the
// user's work moved to the resumed one, so a Stop naming the resumed ref must
// still retire that retry: a shutdown from another pane of this page moves the
// resumed identity's page-local Stop generation, and without the retirement
// the fired retry re-drives the original alias and restarts the session the
// user shut down.
function stageResumedIdentityFailure(
  fake: FakeClient,
  ref: string,
  resumedRef: string,
): {
  rejectHydration: (error: Error) => void;
} {
  let resumedReads = 0;
  let rejectHeldRead!: (error: Error) => void;
  const heldRead = new Promise<ThreadReadResponse>((_, reject) => {
    rejectHeldRead = reject;
  });
  fake.on("thread/read", (params) => {
    if (params.ref === resumedRef) {
      // The resumed identity's first read is its own ensure; the second is the
      // resume drive's hydration, held on the wire so the failure lands after
      // the drive has adopted the identity.
      resumedReads += 1;
      if (resumedReads === 1) return readResponse(resumedRef, { status: { type: "idle" } });
      return heldRead;
    }
    const response = readResponse(ref, { status: { type: "notLoaded" } });
    response.thread.evener.resumeRequired = true;
    response.thread.evener.mutationStateAuthoritative = false;
    return response;
  });
  fake.on("thread/resume", () => readResponse(resumedRef, { status: { type: "idle" } }));
  return { rejectHydration: rejectHeldRead };
}

test("a shutdown of the resumed identity after the arm retires the armed retry", async ({ onTestFinished }) => {
  const scheduledResumeRetries = trackScheduledResumeRetries(onTestFinished);
  const ref = "local:resumed-shutdown-retires-retry";
  const resumedRef = "local:resumed-shutdown-retires-retry-2";
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  const { rejectHydration } = stageResumedIdentityFailure(fake, ref, resumedRef);
  fake.on("thread/shutdown", () => ({}));
  await threadsStore.getState().ensureThread(ref);
  // The resumed identity is already tracked and owned, so the drive's
  // hydration of it genuinely runs - and is the read the failure lands on.
  await threadsStore.getState().ensureThread(resumedRef);
  const owner = acquireBackgroundThread(resumedRef);
  await owner.ready;
  await flushIndexedDBUntil(() => false);
  const drive = threadsStore.getState().resumeSession(ref);
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/resume")).toHaveLength(1));
  rejectHydration(new Error("connection reset by peer"));
  await drive;
  await waitFor(() => expect(scheduledResumeRetries).toHaveLength(1));
  // The user shuts the RESUMED session down from another pane of this page.
  await threadsStore.getState().shutdown(resumedRef);
  expect(scheduledResumeRetries[0]?.cancelled).toBe(true);
  act(() => {
    scheduledResumeRetries[0]?.fire();
  });
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  expect(fake.calls.filter((call) => call.method === "thread/resume")).toHaveLength(1);
  await owner.release();
});

// The same retirement must hold for a Stop this page never sees: another
// tab's force-stop of the resumed identity bumps only that ref's durable stop
// epoch, so the armed retry's fire-time comparison over the resumed fence is
// the only thing that can catch it.
test("a durable Stop of the resumed identity from another tab retires the armed retry", async ({ onTestFinished }) => {
  const scheduledResumeRetries = trackScheduledResumeRetries(onTestFinished);
  const ref = "local:resumed-foreign-stop-retires-retry";
  const resumedRef = "local:resumed-foreign-stop-retires-retry-2";
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  const { rejectHydration } = stageResumedIdentityFailure(fake, ref, resumedRef);
  await threadsStore.getState().ensureThread(ref);
  await threadsStore.getState().ensureThread(resumedRef);
  const owner = acquireBackgroundThread(resumedRef);
  await owner.ready;
  await flushIndexedDBUntil(() => false);
  const drive = threadsStore.getState().resumeSession(ref);
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/resume")).toHaveLength(1));
  rejectHydration(new Error("connection reset by peer"));
  await drive;
  await waitFor(() => expect(scheduledResumeRetries).toHaveLength(1));
  // Another tab force-stops the RESUMED identity: its cancellation write bumps
  // the resumed ref's durable stop epoch, invisible to this page entirely.
  const otherTab = new MutationOutboxIndexedDB();
  await otherTab.cancelUnattempted(resumedRef);
  otherTab.close();
  act(() => {
    scheduledResumeRetries[0]?.fire();
  });
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  expect(fake.calls.filter((call) => call.method === "thread/resume")).toHaveLength(1);
  await owner.release();
});

// The fire-time comparison reads the resumed identity's epoch, and the attempt
// it wakes reads it again at adoption: a Stop of the resumed identity from
// another tab can land between those two reads. The attempt must find the bump
// and abort instead of adopting it as its own baseline.
test("a foreign Stop of the resumed identity between the fire's read and its adoption aborts the attempt", async ({
  onTestFinished,
}) => {
  const scheduledResumeRetries = trackScheduledResumeRetries(onTestFinished);
  const ref = "local:resumed-two-read-window-stop";
  const resumedRef = "local:resumed-two-read-window-stop-2";
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  const { rejectHydration } = stageResumedIdentityFailure(fake, ref, resumedRef);
  await threadsStore.getState().ensureThread(ref);
  await threadsStore.getState().ensureThread(resumedRef);
  const owner = acquireBackgroundThread(resumedRef);
  await owner.ready;
  await flushIndexedDBUntil(() => false);
  const drive = threadsStore.getState().resumeSession(ref);
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/resume")).toHaveLength(1));
  rejectHydration(new Error("connection reset by peer"));
  await drive;
  await waitFor(() => expect(scheduledResumeRetries).toHaveLength(1));
  // Hold the fire's read of the RESUMED identity's epoch while another tab
  // force-stops the resumed identity.
  const realReadStopEpoch = storage.readStopEpoch.bind(storage);
  let resumedEpochReads = 0;
  let releaseFireRead!: (epoch: number) => void;
  storage.readStopEpoch = async (targetRef: string) => {
    if (targetRef !== resumedRef) return realReadStopEpoch(targetRef);
    resumedEpochReads += 1;
    // The wrapper installs after the failing attempt's own adoption capture,
    // so the FIRST read it sees is the fire's own check - the one to hold
    // while the other tab force-stops - and the attempt's pre-request check
    // reads after the bump.
    if (resumedEpochReads !== 1) return realReadStopEpoch(targetRef);
    return new Promise<number>((resolve) => {
      releaseFireRead = resolve;
    });
  };
  act(() => {
    scheduledResumeRetries[0]?.fire();
  });
  await waitFor(() => expect(resumedEpochReads).toBe(1));
  const otherTab = new MutationOutboxIndexedDB();
  await otherTab.cancelUnattempted(resumedRef);
  otherTab.close();
  // The fire's read resolves with the pre-Stop snapshot, so its comparison
  // passes and the attempt begins - and its OWN adoption read must find the
  // bump and abort instead of adopting it.
  releaseFireRead(0);
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  expect(fake.calls.filter((call) => call.method === "thread/resume")).toHaveLength(1);
  await owner.release();
});

// An automatic attempt that fails before any resume answer - the hub went
// away, so the readiness check throws before adoption - re-arms with the
// fences it carried, not none: the resumed identity its inherited arm named
// is still the identity a Stop must fence. Dropping the inherited resumed
// fence at re-arm would leave a later Stop of that identity invisible, and
// the next retry would restart the session the user stopped.
test("an offline re-arm keeps the resumed identity's fence for a later foreign Stop", async ({ onTestFinished }) => {
  const scheduledResumeRetries = trackScheduledResumeRetries(onTestFinished);
  const ref = "local:offline-rearm-keeps-resumed-fence";
  const resumedRef = "local:offline-rearm-keeps-resumed-fence-2";
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  const { rejectHydration } = stageResumedIdentityFailure(fake, ref, resumedRef);
  await threadsStore.getState().ensureThread(ref);
  await threadsStore.getState().ensureThread(resumedRef);
  const owner = acquireBackgroundThread(resumedRef);
  await owner.ready;
  await flushIndexedDBUntil(() => false);
  const drive = threadsStore.getState().resumeSession(ref);
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/resume")).toHaveLength(1));
  rejectHydration(new Error("connection reset by peer"));
  await drive;
  await waitFor(() => expect(scheduledResumeRetries).toHaveLength(1));
  // The hub goes away: the fired retry's drive fails the readiness check
  // before it can adopt anything, and its re-arm must keep the resumed fence
  // the fired entry carried.
  fake.close();
  act(() => {
    scheduledResumeRetries[0]?.fire();
  });
  await flushMicrotasks();
  await waitFor(() => expect(scheduledResumeRetries).toHaveLength(2));
  // Another tab force-stops the RESUMED identity while this page is offline.
  const otherTab = new MutationOutboxIndexedDB();
  await otherTab.cancelUnattempted(resumedRef);
  otherTab.close();
  // The hub is back; the next retry fires and the inherited resumed fence
  // must find the bumped epoch and retire without re-driving.
  const second = connectMutationClient();
  second.on("thread/resume", () => {
    throw new Error("rendezvous timed out");
  });
  act(() => {
    scheduledResumeRetries[1]?.fire();
  });
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  expect(second.calls.filter((call) => call.method === "thread/resume")).toHaveLength(0);
  expect(scheduledResumeRetries).toHaveLength(2);
  await owner.release();
});

// The revalidation hook runs the page-local fence before its durable reads
// and must run it again after them: a same-page shutdown can commit while
// the hook's epoch read is in flight, and a read snapshotted before the
// Stop's own durable write passes the epoch comparison. Without the second
// check the request follows the shutdown and restarts the daemon the user
// just stopped.
test("a same-page shutdown landing during the reconnect revalidation aborts the attempt before its request", async ({
  onTestFinished,
}) => {
  const scheduledResumeRetries = trackScheduledResumeRetries(onTestFinished);
  const ref = "local:shutdown-during-revalidation";
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  fake.on("thread/read", () => {
    const response = readResponse(ref, { status: { type: "notLoaded" } });
    response.thread.evener.resumeRequired = true;
    response.thread.evener.mutationStateAuthoritative = false;
    return response;
  });
  fake.on("thread/resume", () => {
    throw new Error("rendezvous timed out");
  });
  fake.on("thread/shutdown", () => ({}));
  // Hold the HOOK's own read of the ref's epoch - the fourth read the store
  // makes (the press's capture, the fire's check, the attempt's capture,
  // then this one) - while the page's own shutdown commits.
  const realReadStopEpoch = storage.readStopEpoch.bind(storage);
  let epochReads = 0;
  let releaseHookRead!: (epoch: number) => void;
  storage.readStopEpoch = async (targetRef: string) => {
    epochReads += 1;
    if (epochReads !== 4) return realReadStopEpoch(targetRef);
    return new Promise<number>((resolve) => {
      releaseHookRead = resolve;
    });
  };
  await threadsStore.getState().ensureThread(ref);
  await flushIndexedDBUntil(() => false);
  await threadsStore.getState().resumeSession(ref);
  await waitFor(() => expect(scheduledResumeRetries).toHaveLength(1));
  act(() => {
    scheduledResumeRetries[0]?.fire();
  });
  await waitFor(() => expect(epochReads).toBe(4));
  // The user shuts the session down from this page while the hook's read is
  // still in flight; the read resolves with its pre-Stop snapshot, so the
  // epoch comparison alone cannot see the Stop.
  await threadsStore.getState().shutdown(ref);
  releaseHookRead(0);
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  // The shutdown's own generation is the evidence: the attempt's request was
  // the Stop's to cancel, so no second resume reaches the hub.
  expect(fake.calls.filter((call) => call.method === "thread/resume")).toHaveLength(1);
  expect(scheduledResumeRetries).toHaveLength(1);
  expect(threadsStore.getState().resumeFailures.get(ref)?.stopCanceled).toBe(true);
});

// An automatic attempt that adopts the SAME resumed identity it inherited can
// have its adoption epoch read fail - the store wedged mid-read - and an
// unread store is not a Stop: the arm this attempt leaves must keep the
// inherited identity's KNOWN epoch rather than replace it with unread, or a
// later Stop from another tab finds no fence to compare at the next fire and
// the retry restarts the session it stopped.
test("an adoption whose epoch read fails keeps the inherited resumed epoch for the arm", async ({ onTestFinished }) => {
  const scheduledResumeRetries = trackScheduledResumeRetries(onTestFinished);
  const ref = "local:unread-adoption-keeps-epoch";
  const resumedRef = "local:unread-adoption-keeps-epoch-2";
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  const { rejectHydration } = stageResumedIdentityFailure(fake, ref, resumedRef);
  await threadsStore.getState().ensureThread(ref);
  await threadsStore.getState().ensureThread(resumedRef);
  const owner = acquireBackgroundThread(resumedRef);
  await owner.ready;
  await flushIndexedDBUntil(() => false);
  const drive = threadsStore.getState().resumeSession(ref);
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/resume")).toHaveLength(1));
  rejectHydration(new Error("connection reset by peer"));
  await drive;
  await waitFor(() => expect(scheduledResumeRetries).toHaveLength(1));
  // The fired attempt adopts the same resumed identity, but its ADOPTION
  // epoch read fails: the store is momentarily unreadable. The reads this
  // wrapper sees for that identity, in order, are the fire's own check, the
  // attempt's pre-request check, the reconnect hook's revalidation, then
  // the adoption capture - the one that fails.
  const realReadStopEpoch = storage.readStopEpoch.bind(storage);
  let resumedEpochReads = 0;
  storage.readStopEpoch = async (targetRef: string) => {
    if (targetRef !== resumedRef) return realReadStopEpoch(targetRef);
    resumedEpochReads += 1;
    if (resumedEpochReads !== 4) return realReadStopEpoch(targetRef);
    throw new Error("storage wedged mid-read");
  };
  act(() => {
    scheduledResumeRetries[0]?.fire();
  });
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  // The attempt drove, adopted, and failed at its hydration: the arm it
  // leaves carried the inherited resumed epoch.
  await waitFor(() => expect(scheduledResumeRetries).toHaveLength(2));
  // Another tab force-stops the resumed identity. The re-armed entry must
  // find the bump through its carried epoch and retire without re-driving.
  const otherTab = new MutationOutboxIndexedDB();
  await otherTab.cancelUnattempted(resumedRef);
  otherTab.close();
  act(() => {
    scheduledResumeRetries[1]?.fire();
  });
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  // The press and the attempt each drove once (2); the re-armed entry found
  // the bump through its carried epoch and retired without a third.
  expect(fake.calls.filter((call) => call.method === "thread/resume")).toHaveLength(2);
  await owner.release();
});

// A press that arrives while an older backoff stands brings this page's live
// intent: its failure must arm with ITS OWN fences, superseding the standing
// entry - or the old arm's pre-Stop epoch retires the new Send's recovery at
// the next fire and the pressed row waits for another user action.
test("a press that fails while an older backoff stands supersedes its fences", async ({ onTestFinished }) => {
  const scheduledResumeRetries = trackScheduledResumeRetries(onTestFinished);
  const ref = "local:press-supersedes-stale-arm";
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  fake.on("thread/read", () => {
    const response = readResponse(ref, { status: { type: "notLoaded" } });
    response.thread.evener.resumeRequired = true;
    response.thread.evener.mutationStateAuthoritative = false;
    return response;
  });
  fake.on("thread/resume", () => {
    throw new Error("rendezvous timed out");
  });
  await threadsStore.getState().ensureThread(ref);
  await flushIndexedDBUntil(() => false);
  await threadsStore.getState().resumeSession(ref);
  await waitFor(() => expect(scheduledResumeRetries).toHaveLength(1));
  // Another tab force-stops while the first backoff stands.
  const otherTab = new MutationOutboxIndexedDB();
  await otherTab.cancelUnattempted(ref);
  otherTab.close();
  // The user presses again: the press adopts the bumped epoch as its own
  // baseline and fails at the hub, so its arm must supersede the stale one.
  await threadsStore.getState().resumeSession(ref);
  await waitFor(() => expect(scheduledResumeRetries).toHaveLength(2));
  act(() => {
    scheduledResumeRetries[scheduledResumeRetries.length - 1]?.fire();
  });
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  // The press's own fences held: each press drove once (2), and the next
  // fire re-drove the resume (3) instead of retiring on the old pre-Stop
  // epoch.
  expect(fake.calls.filter((call) => call.method === "thread/resume")).toHaveLength(3);
});

// The complaint this answers: an uncertain message sat at the head with no way
// to clear it. It is local work like any other row, so Remove reaches it and the
// ref can send again.
test("removing an uncertain head frees the ref again", async ({ onTestFinished }) => {
  trackScheduledResumeRetries(onTestFinished);
  const ref = "local:remove-uncertain";
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  fake.on("thread/read", () => readResponse(ref, { status: { type: "idle" } }));
  fake.on("turn/start", (params) => ({
    receipt: {
      clientMutationId: params.clientMutationId,
      threadId: `thr_${ref}`,
      disposition: "applied",
      projectionState: "notProjected",
    },
    turn: { id: "turn_after_remove", status: "inProgress", itemsView: "" },
  }));
  await threadsStore.getState().ensureThread(ref);
  await flushIndexedDBUntil(() => false);
  const blocked = await storage.enqueueIntent({
    targetRef: ref,
    threadId: `thr_${ref}`,
    method: "turn/start",
    payload: { ref, input: [{ type: "text", text: "uncertain" }] },
    attachments: [],
    optimisticDisplay: { text: "uncertain" },
  });
  await storage.markAttempted(blocked.clientMutationId);
  await storage.markUnknown(blocked.clientMutationId, "blockedUnknown");

  expect(await removeQueuedMutation(blocked.clientMutationId, ref)).toBe(true);
  expect(await storage.getOutbox(blocked.clientMutationId)).toBeUndefined();

  // The ref is free again: the next press goes out.
  const sentTexts = () =>
    fake.calls
      .filter((call) => call.method === "turn/start")
      .map((call) => (call.params as { input?: Array<{ text?: string }> }).input?.[0]?.text);
  await threadsStore.getState().send(ref, "after");
  await flushIndexedDBUntil(() => false);
  await flushMicrotasks();
  await flushIndexedDBUntil(() => false);
  expect(sentTexts()).toContain("after");
});

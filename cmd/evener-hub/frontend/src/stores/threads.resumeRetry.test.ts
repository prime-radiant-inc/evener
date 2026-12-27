import { deferred } from "@evener/appwire-client/testing/deferred";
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
import { readResponse as sessionReadResponse } from "../panes/session/sessionTestUtils";
import { resetSubagentModuleStoreForTests } from "../panes/session/transcript/tools/subagentModuleStore";
import { resetWorkspaceStoreForTests } from "../shell/workspace";
import { connectReadyFakeClient } from "../testing/connectionTestUtils";
import { connectionStore, resetConnectionStoreForTests } from "./connection";
import { IndexedDBTranscriptCachePort } from "./indexedDBTranscriptCache";
import { MutationOutboxIndexedDB } from "./mutationOutboxIndexedDB";
import { deleteMutationDatabase } from "./mutationOutboxTestUtils";
import { setTranscriptCachePortForTests } from "./outlineTranscriptSync";
import {
  acquireBackgroundThread,
  installHydrationRetrySchedulerForTests,
  removeQueuedMutation,
  resetThreadsStoreForTests,
  sendResumesModel,
  setMutationStorageForTests,
  threadsStore,
} from "./threads";
import {
  connectMutationClient,
  flushIndexedDBUntil,
  flushMicrotasks,
  mutationReceipt,
  readResponse,
} from "./threadsSessionActionsTestUtils";
import { trackScheduledResumeRetries } from "./threadsStopDurabilityTestUtils";

let restoreHydrationRetryScheduler: (() => void) | null = null;

let cache: IndexedDBTranscriptCachePort;

beforeEach(async () => {
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  resetPendingTurnsStoreForTests();
  resetWorkspaceStoreForTests();
  resetSubagentModuleStoreForTests();
  restoreHydrationRetryScheduler = installHydrationRetrySchedulerForTests(() => () => undefined);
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

function resumeRequiredResponse(ref: string): ThreadReadResponse {
  const response = readResponse(ref, { status: { type: "notLoaded" } });
  response.thread.evener.resumeRequired = true;
  response.thread.evener.mutationStateAuthoritative = false;
  return response;
}

async function foreignStop(ref: string): Promise<void> {
  const otherTab = new MutationOutboxIndexedDB();
  await otherTab.cancelUnattempted(ref);
  otherTab.close();
}

// The first press fails at the hub and arms the paced retry.
async function stageArmedResumeRetry(options: {
  ref: string;
  onTestFinished: (teardown: () => void) => void;
  configure?: (fake: FakeClient, storage: MutationOutboxIndexedDB) => void;
  beforePress?: (fake: FakeClient, storage: MutationOutboxIndexedDB) => void | Promise<void>;
}): Promise<{
  storage: MutationOutboxIndexedDB;
  fake: FakeClient;
  scheduledResumeRetries: ReturnType<typeof trackScheduledResumeRetries>;
}> {
  const { ref, onTestFinished, configure, beforePress } = options;
  const scheduledResumeRetries = trackScheduledResumeRetries(onTestFinished);
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  fake.on("thread/read", () => resumeRequiredResponse(ref));
  fake.on("thread/resume", () => {
    throw new Error("rendezvous timed out");
  });
  configure?.(fake, storage);
  await threadsStore.getState().ensureThread(ref);
  await flushIndexedDBUntil(() => false);
  await beforePress?.(fake, storage);
  await threadsStore.getState().resumeSession(ref);
  await waitFor(() => expect(scheduledResumeRetries).toHaveLength(1));
  return { storage, fake, scheduledResumeRetries };
}

// A drive that never reached the hub - no ready client - checked nothing: the
// failure publishes, but no second request goes out.
test("a resume failure that never reached the hub sends no second request", async ({ onTestFinished }) => {
  trackScheduledResumeRetries(onTestFinished);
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
  const heldPreCapture = deferred<void>();
  let epochReads = 0;
  const realReadStopEpoch = storage.readStopEpoch.bind(storage);
  storage.readStopEpoch = async (targetRef: string) => {
    epochReads += 1;
    const value = await realReadStopEpoch(targetRef);
    if (epochReads === 1) await heldPreCapture.promise;
    return value;
  };
  const fake = connectMutationClient();
  fake.on("thread/read", () => resumeRequiredResponse(ref));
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
  heldPreCapture.resolve();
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
  const ref = "local:cross-tab-stop-epoch";
  const { fake, scheduledResumeRetries } = await stageArmedResumeRetry({ ref, onTestFinished });
  expect(threadsStore.getState().restartBlockingObligations.has(ref)).toBe(true);
  // Another tab force-stops the session: its cancellation write bumps the
  // durable stop epoch in the shared store, invisible to this page's Stop
  // generations.
  await foreignStop(ref);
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
  const scheduledResumeRetries = trackScheduledResumeRetries(onTestFinished);
  const ref = "local:mid-attempt-cross-tab-stop";
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  fake.on("thread/read", () => resumeRequiredResponse(ref));
  const heldResume = deferred<ThreadReadResponse>();
  fake.on("thread/resume", () => heldResume.promise);
  await threadsStore.getState().ensureThread(ref);
  await flushIndexedDBUntil(() => false);
  const drive = threadsStore.getState().resumeSession(ref);
  // The attempt's resume RPC is on the wire, so the attempt (and the durable
  // epoch it must capture) has fully begun.
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/resume")).toHaveLength(1));
  // Another tab force-stops the session: the cancellation write bumps the
  // durable stop epoch; this page's Stop generations are unmoved.
  await foreignStop(ref);
  // The Stop killed the daemon the resume reached: the attempt fails as a
  // plain transport failure, and the failure arms the paced retry.
  heldResume.reject(new Error("connection reset by peer"));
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
  const ref = "local:fire-read-racing-stop";
  const { fake, scheduledResumeRetries } = await stageArmedResumeRetry({
    ref,
    onTestFinished,
    configure: (stageFake) => {
      stageFake.on("evener/thread/forceStop", () => ({}));
    },
  });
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
  const ref = "local:offline-retry-keeps-fence";
  const { fake: first, scheduledResumeRetries } = await stageArmedResumeRetry({ ref, onTestFinished });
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
  await foreignStop(ref);
  // The hub is back; the next retry fires and the inherited fence must find
  // the bumped epoch and retire without re-driving the stopped session.
  const second = connectMutationClient();
  second.on("thread/read", () => resumeRequiredResponse(ref));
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
  const ref = "local:offline-first-arm-keeps-fence";
  // The hub is unreachable before the first drive ever begins: the drive
  // fails the readiness check without issuing anything, and its failure arms
  // the retry owner.
  const { scheduledResumeRetries } = await stageArmedResumeRetry({
    ref,
    onTestFinished,
    beforePress: (stageFake) => {
      stageFake.close();
    },
  });
  // Another tab force-stops the session while this page is still offline.
  await foreignStop(ref);
  // Connectivity returns and the retry fires: the arm's fence must find the
  // bumped epoch and retire without re-driving the stopped session.
  const back = connectMutationClient();
  back.on("thread/read", () => resumeRequiredResponse(ref));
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
  const ref = "local:post-stop-press-restarts";
  let resumeAttempts = 0;
  const heldResume = deferred<ThreadReadResponse>();
  const { scheduledResumeRetries } = await stageArmedResumeRetry({
    ref,
    onTestFinished,
    configure: (stageFake) => {
      stageFake.on("thread/resume", () => {
        resumeAttempts += 1;
        if (resumeAttempts === 1) throw new Error("rendezvous timed out");
        return heldResume.promise;
      });
      stageFake.on("thread/shutdown", () => ({}));
    },
  });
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
    heldResume.resolve(readResponse(ref, { status: { type: "idle" } }));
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
  const ref = "local:pre-stop-press-stays-canceled";
  let resumeAttempts = 0;
  const heldResume = deferred<ThreadReadResponse>();
  const { scheduledResumeRetries } = await stageArmedResumeRetry({
    ref,
    onTestFinished,
    configure: (stageFake) => {
      stageFake.on("thread/resume", () => {
        resumeAttempts += 1;
        if (resumeAttempts === 1) throw new Error("rendezvous timed out");
        return heldResume.promise;
      });
      stageFake.on("thread/shutdown", () => ({}));
    },
  });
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
    heldResume.resolve(readResponse(ref, { status: { type: "idle" } }));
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
  const ref = "local:post-stop-press-aborted-drive";
  let resumeAttempts = 0;
  // The epoch reads this scenario rides on, in order: the first press's
  // pre-capture read, the fire's re-check, the fired drive's pre-capture,
  // and the fired drive's reconnect-hook revalidation - the fourth is held so
  // the Stop and the press can land while the drive is mid-hook, before its
  // request and before any resume answer could name an identity.
  let epochReads = 0;
  const heldEpochRead = deferred<void>();
  const { scheduledResumeRetries } = await stageArmedResumeRetry({
    ref,
    onTestFinished,
    configure: (stageFake, stageStorage) => {
      const realReadStopEpoch = stageStorage.readStopEpoch.bind(stageStorage);
      stageStorage.readStopEpoch = async (targetRef: string) => {
        epochReads += 1;
        const value = await realReadStopEpoch(targetRef);
        if (epochReads === 4) await heldEpochRead.promise;
        return value;
      };
      stageFake.on("thread/resume", () => {
        resumeAttempts += 1;
        throw new Error("rendezvous timed out");
      });
      stageFake.on("thread/shutdown", () => ({}));
    },
  });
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
    heldEpochRead.resolve();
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
  const ref = "local:pre-foreign-stop-press-stays-canceled";
  let resumeAttempts = 0;
  let epochReads = 0;
  const heldPreCapture = deferred<void>();
  const { scheduledResumeRetries } = await stageArmedResumeRetry({
    ref,
    onTestFinished,
    configure: (stageFake, stageStorage) => {
      const realReadStopEpoch = stageStorage.readStopEpoch.bind(stageStorage);
      stageStorage.readStopEpoch = async (targetRef: string) => {
        epochReads += 1;
        const value = await realReadStopEpoch(targetRef);
        if (epochReads === 3) await heldPreCapture.promise;
        return value;
      };
      stageFake.on("thread/resume", () => {
        resumeAttempts += 1;
        throw new Error("rendezvous timed out");
      });
      stageFake.on("thread/shutdown", () => ({}));
    },
  });
  // The fired drive parks on its pre-capture epoch read; a press joins the
  // in-flight drive while it holds.
  act(() => {
    scheduledResumeRetries[0]?.fire();
  });
  await waitFor(() => expect(epochReads).toBe(3));
  const joined = threadsStore.getState().resumeSession(ref);
  // Another tab force-stops: the durable epoch moves, this page's own Stop
  // generations do not.
  await foreignStop(ref);
  // The drive wakes, meets the foreign Stop at its hook's durable
  // revalidation, and aborts without ever issuing its request.
  await act(async () => {
    heldPreCapture.resolve();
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
  const ref = "local:pre-inherited-stop-press-stays-canceled";
  const resumedRef = "local:pre-inherited-stop-press-stays-canceled-2";
  const { storage, fake, owner, scheduledResumeRetries } = await stageResumedIdentityRetry({
    ref,
    resumedRef,
    onTestFinished,
    configure: (stageFake) => {
      stageFake.on("thread/shutdown", () => ({}));
    },
  });
  // The fired drive parks on its pre-request read of the INHERITED identity's
  // epoch (the fire's own re-check reads both refs first); the press joins it
  // there, before it could adopt the inherited identity.
  const heldResumedRead = deferred<void>();
  let epochReads = 0;
  const realReadStopEpoch = storage.readStopEpoch.bind(storage);
  storage.readStopEpoch = async (targetRef: string) => {
    epochReads += 1;
    const value = await realReadStopEpoch(targetRef);
    if (epochReads === 4) await heldResumedRead.promise;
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
    heldResumedRead.resolve();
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
  const ref = "local:join-epoch-window-stop";
  let epochReads = 0;
  const preCapture = deferred<number>();
  const revalidate = deferred<number>();
  const catchRead = deferred<number>();
  let realReadStopEpoch!: (targetRef: string) => Promise<number>;
  const { fake, scheduledResumeRetries } = await stageArmedResumeRetry({
    ref,
    onTestFinished,
    configure: (stageFake, stageStorage) => {
      stageFake.on("thread/shutdown", () => ({}));
      realReadStopEpoch = stageStorage.readStopEpoch.bind(stageStorage);
      stageStorage.readStopEpoch = async (targetRef: string) => {
        epochReads += 1;
        if (epochReads === 3) {
          // The fired attempt's pre-capture, parked while another tab
          // force-stops: it resolves with its pre-Stop snapshot.
          return preCapture.promise;
        }
        if (epochReads === 4) {
          // The attempt's beforeRequest revalidation read, parked: the press
          // joins the drive while it is in flight.
          return revalidate.promise;
        }
        if (epochReads === 6) {
          // The restart decision's own read, parked: the user force-stops this
          // page's session while it is in flight.
          return catchRead.promise;
        }
        return realReadStopEpoch(targetRef);
      };
    },
  });
  act(() => {
    scheduledResumeRetries[0]?.fire();
  });
  await waitFor(() => expect(epochReads).toBe(3));
  await foreignStop(ref);
  // The pre-capture resolves with its pre-Stop snapshot, so the fired
  // attempt's own revalidation is the check that finds the other tab's Stop.
  act(() => {
    preCapture.resolve(0);
  });
  await waitFor(() => expect(epochReads).toBe(4));
  // The Send pressed before the restart decision joins the doomed drive; its
  // snapshot reads the durable epoch the other tab's Stop already wrote.
  const joined = threadsStore.getState().resumeSession(ref);
  await act(async () => {
    revalidate.resolve(await realReadStopEpoch(ref));
  });
  await waitFor(() => expect(epochReads).toBe(6));
  // The user force-stops the same session from this page while the restart
  // decision's epoch reads are in flight: the generations move now, the
  // durable write lands later.
  const preStopEpoch = await realReadStopEpoch(ref);
  await threadsStore.getState().shutdown(ref);
  act(() => {
    catchRead.resolve(preStopEpoch);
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
  const ref = "local:two-read-window-stop";
  // Hold the FIRED retry's own epoch read - the second read the store makes
  // (the first is the failing attempt's capture): another tab force-stops
  // while it is in flight, so its snapshot predates the bump and the
  // fire-time comparison passes against the armed epoch.
  let epochReads = 0;
  const fireRead = deferred<number>();
  const { fake, scheduledResumeRetries } = await stageArmedResumeRetry({
    ref,
    onTestFinished,
    configure: (_stageFake, stageStorage) => {
      const realReadStopEpoch = stageStorage.readStopEpoch.bind(stageStorage);
      stageStorage.readStopEpoch = async (targetRef: string) => {
        epochReads += 1;
        if (epochReads !== 2) return realReadStopEpoch(targetRef);
        return fireRead.promise;
      };
    },
  });
  act(() => {
    scheduledResumeRetries[0]?.fire();
  });
  await waitFor(() => expect(epochReads).toBe(2));
  // The other tab force-stops while the fire's read is still in flight.
  await foreignStop(ref);
  // The fire's read resolves with the pre-Stop snapshot, so the comparison
  // passes and the attempt begins - and its OWN read must find the bump and
  // abort instead of adopting it.
  fireRead.resolve(0);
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
  const ref = "local:reconnect-window-stop";
  // The other tab force-stops INSIDE the second resumeThread call - the
  // automatic attempt's, after its own epoch read, while the replacement
  // connection that call forces is being admitted, before its request. The
  // first call is the press that armed the retry and must not see any bump.
  const { fake, scheduledResumeRetries } = await stageArmedResumeRetry({
    ref,
    onTestFinished,
    configure: (stageFake) => {
      const realResume = stageFake.resumeThread.bind(stageFake);
      let resumeCalls = 0;
      stageFake.resumeThread = async (targetRef: string, options?: { beforeRequest?: () => void | Promise<void> }) => {
        resumeCalls += 1;
        if (resumeCalls === 2) {
          await foreignStop(targetRef);
        }
        return realResume(targetRef, options);
      };
    },
  });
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
  const ref = "local:unread-attempt-keeps-retry";
  const { storage, fake, scheduledResumeRetries } = await stageArmedResumeRetry({ ref, onTestFinished });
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
  const heldRead = deferred<ThreadReadResponse>();
  fake.on("thread/read", (params) => {
    if (params.ref === resumedRef) {
      // The resumed identity's first read is its own ensure; the second is the
      // resume drive's hydration, held on the wire so the failure lands after
      // the drive has adopted the identity.
      resumedReads += 1;
      if (resumedReads === 1) return readResponse(resumedRef, { status: { type: "idle" } });
      return heldRead.promise;
    }
    return resumeRequiredResponse(ref);
  });
  fake.on("thread/resume", () => readResponse(resumedRef, { status: { type: "idle" } }));
  return { rejectHydration: (error: Error) => heldRead.reject(error) };
}

async function stageResumedIdentityRetry(options: {
  ref: string;
  resumedRef: string;
  onTestFinished: (teardown: () => void) => void;
  configure?: (fake: FakeClient, storage: MutationOutboxIndexedDB) => void;
}): Promise<{
  storage: MutationOutboxIndexedDB;
  fake: FakeClient;
  owner: ReturnType<typeof acquireBackgroundThread>;
  scheduledResumeRetries: ReturnType<typeof trackScheduledResumeRetries>;
}> {
  const { ref, resumedRef, onTestFinished, configure } = options;
  const scheduledResumeRetries = trackScheduledResumeRetries(onTestFinished);
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  const { rejectHydration } = stageResumedIdentityFailure(fake, ref, resumedRef);
  configure?.(fake, storage);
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
  return { storage, fake, owner, scheduledResumeRetries };
}

test("a shutdown of the resumed identity after the arm retires the armed retry", async ({ onTestFinished }) => {
  const ref = "local:resumed-shutdown-retires-retry";
  const resumedRef = "local:resumed-shutdown-retires-retry-2";
  // The resumed identity is already tracked and owned, so the drive's
  // hydration of it genuinely runs - and is the read the failure lands on.
  const { fake, owner, scheduledResumeRetries } = await stageResumedIdentityRetry({
    ref,
    resumedRef,
    onTestFinished,
    configure: (stageFake) => {
      stageFake.on("thread/shutdown", () => ({}));
    },
  });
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
  const ref = "local:resumed-foreign-stop-retires-retry";
  const resumedRef = "local:resumed-foreign-stop-retires-retry-2";
  const { fake, owner, scheduledResumeRetries } = await stageResumedIdentityRetry({ ref, resumedRef, onTestFinished });
  // Another tab force-stops the RESUMED identity: its cancellation write bumps
  // the resumed ref's durable stop epoch, invisible to this page entirely.
  await foreignStop(resumedRef);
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
  const ref = "local:resumed-two-read-window-stop";
  const resumedRef = "local:resumed-two-read-window-stop-2";
  const { storage, fake, owner, scheduledResumeRetries } = await stageResumedIdentityRetry({
    ref,
    resumedRef,
    onTestFinished,
  });
  // Hold the fire's read of the RESUMED identity's epoch while another tab
  // force-stops the resumed identity.
  const realReadStopEpoch = storage.readStopEpoch.bind(storage);
  let resumedEpochReads = 0;
  const fireRead = deferred<number>();
  storage.readStopEpoch = async (targetRef: string) => {
    if (targetRef !== resumedRef) return realReadStopEpoch(targetRef);
    resumedEpochReads += 1;
    // The wrapper installs after the failing attempt's own adoption capture,
    // so the FIRST read it sees is the fire's own check - the one to hold
    // while the other tab force-stops - and the attempt's pre-request check
    // reads after the bump.
    if (resumedEpochReads !== 1) return realReadStopEpoch(targetRef);
    return fireRead.promise;
  };
  act(() => {
    scheduledResumeRetries[0]?.fire();
  });
  await waitFor(() => expect(resumedEpochReads).toBe(1));
  await foreignStop(resumedRef);
  // The fire's read resolves with the pre-Stop snapshot, so its comparison
  // passes and the attempt begins - and its OWN adoption read must find the
  // bump and abort instead of adopting it.
  fireRead.resolve(0);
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
  const ref = "local:offline-rearm-keeps-resumed-fence";
  const resumedRef = "local:offline-rearm-keeps-resumed-fence-2";
  const { fake, owner, scheduledResumeRetries } = await stageResumedIdentityRetry({ ref, resumedRef, onTestFinished });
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
  await foreignStop(resumedRef);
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
  const ref = "local:shutdown-during-revalidation";
  // Hold the HOOK's own read of the ref's epoch - the fourth read the store
  // makes (the press's capture, the fire's check, the attempt's capture,
  // then this one) - while the page's own shutdown commits.
  let epochReads = 0;
  const hookRead = deferred<number>();
  const { fake, scheduledResumeRetries } = await stageArmedResumeRetry({
    ref,
    onTestFinished,
    configure: (stageFake, stageStorage) => {
      stageFake.on("thread/shutdown", () => ({}));
      const realReadStopEpoch = stageStorage.readStopEpoch.bind(stageStorage);
      stageStorage.readStopEpoch = async (targetRef: string) => {
        epochReads += 1;
        if (epochReads !== 4) return realReadStopEpoch(targetRef);
        return hookRead.promise;
      };
    },
  });
  act(() => {
    scheduledResumeRetries[0]?.fire();
  });
  await waitFor(() => expect(epochReads).toBe(4));
  // The user shuts the session down from this page while the hook's read is
  // still in flight; the read resolves with its pre-Stop snapshot, so the
  // epoch comparison alone cannot see the Stop.
  await threadsStore.getState().shutdown(ref);
  hookRead.resolve(0);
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
  const ref = "local:unread-adoption-keeps-epoch";
  const resumedRef = "local:unread-adoption-keeps-epoch-2";
  const { storage, fake, owner, scheduledResumeRetries } = await stageResumedIdentityRetry({
    ref,
    resumedRef,
    onTestFinished,
  });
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
  await foreignStop(resumedRef);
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
  const ref = "local:press-supersedes-stale-arm";
  const { fake, scheduledResumeRetries } = await stageArmedResumeRetry({ ref, onTestFinished });
  // Another tab force-stops while the first backoff stands.
  await foreignStop(ref);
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

// A failed Send-resumes resume is not a one-shot dead end: while the ref's
// restart obligation stands, the store keeps a retry owner that re-drives the
// resume with capped backoff and no attempt limit, retiring the moment one
// lands (and with it the fence, the parked send's dispatch and the failure
// record). Native's settle path already retries refused resumes for its parked
// rows; this pins the browser's owner for the same recovery.
test("a failed send-resumes resume is re-driven with capped backoff until one lands", async ({ onTestFinished }) => {
  const scheduledResumeRetries = trackScheduledResumeRetries(onTestFinished);
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  const ref = "local:resume-retry-owner";
  let resumeFails = true;
  let resumeAttempts = 0;
  const failureTokens: string[] = [];
  fake.on("thread/read", () => {
    const response = sessionReadResponse(ref, {
      status: { type: resumeFails ? "notLoaded" : "idle" },
    });
    response.thread.evener.resumeRequired = resumeFails;
    return response;
  });
  fake.on("thread/resume", () => {
    resumeAttempts += 1;
    if (resumeFails) {
      // A generated opaque sentinel: the assertions check the record carries
      // THIS attempt's failure, never any particular phrasing.
      const token = `probe-failure-${crypto.randomUUID()}`;
      failureTokens.push(token);
      throw new Error(token);
    }
    return sessionReadResponse(ref, { status: { type: "idle" } });
  });
  fake.on("turn/start", (params) => ({
    receipt: mutationReceipt(params.clientMutationId),
    turn: { id: "turn_2", status: "inProgress", itemsView: "" },
  }));
  await threadsStore.getState().ensureThread(ref);
  await flushIndexedDBUntil(() => false);
  await waitFor(() => expect(threadsStore.getState().restartBlockingObligations.has(ref)).toBe(true));
  expect(sendResumesModel(ref)).toBe(true);
  await act(async () => {
    await threadsStore.getState().send(ref, "the pressed text");
  });
  // The press drove resume #1, which the hub refused; the failure is published
  // for the press surface and one paced retry is armed.
  const firstFailure = await waitFor(() => {
    const record = threadsStore.getState().resumeFailures.get(ref);
    expect(record).toBeDefined();
    return record;
  });
  expect(firstFailure?.message).toBe(failureTokens[0]);
  const pressFailureSeq = firstFailure?.seq ?? 0;
  expect(resumeAttempts).toBe(1);
  // The attempt captured the durable stop epoch before it began, so the arm
  // lands with the published failure itself.
  await waitFor(() => expect(scheduledResumeRetries).toHaveLength(1));
  expect(scheduledResumeRetries[0]?.attempt).toBe(1);
  // The scheduled retry fires with no press: resume #2 also fails, and the
  // backoff doubles for the one after it. The automatic failure updates the
  // record in place - the press surface's toast identity (seq) must not bump
  // once for every background attempt.
  act(() => {
    scheduledResumeRetries[0]?.fire();
  });
  await waitFor(() => expect(resumeAttempts).toBe(2));
  expect(threadsStore.getState().resumeFailures.get(ref)?.message).toBe(failureTokens[1]);
  expect(threadsStore.getState().resumeFailures.get(ref)?.seq).toBe(pressFailureSeq);
  await waitFor(() => expect(scheduledResumeRetries).toHaveLength(2));
  expect(scheduledResumeRetries[1]?.attempt).toBe(2);
  // The third attempt lands: the fence clears, the failure record drops, the
  // parked send drains, and the retry owner retires with nothing more armed.
  resumeFails = false;
  await act(async () => {
    scheduledResumeRetries[1]?.fire();
  });
  await waitFor(() => expect(threadsStore.getState().restartBlockingObligations.has(ref)).toBe(false));
  await waitFor(() => expect(threadsStore.getState().resumeFailures.has(ref)).toBe(false));
  await waitFor(() =>
    expect(
      fake.calls.some(
        (call) =>
          call.method === "turn/start" &&
          (call.params as { input?: { text?: string }[] }).input?.[0]?.text === "the pressed text",
      ),
    ).toBe(true),
  );
  expect(resumeAttempts).toBe(3);
  expect(scheduledResumeRetries).toHaveLength(2);
});

// The retry owner serves the user's Send intent; a Stop that reverses that
// intent is the user's own answer, and re-driving the resume would fight the
// acknowledged Stop. A stop-canceled drive publishes its failure (the existing
// contract) but arms no automatic retry.
test("a Stop that cancels the resume drive arms no automatic retry", async ({ onTestFinished }) => {
  const scheduledResumeRetries = trackScheduledResumeRetries(onTestFinished);
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  const ref = "local:resume-retry-stopped";
  let resolveResume!: (response: ThreadReadResponse) => void;
  const resumeHeld = new Promise<ThreadReadResponse>((resolve) => {
    resolveResume = resolve;
  });
  fake.on("thread/read", (params) => {
    if (!params.ref) throw new Error("thread/read test request requires ref");
    const response = sessionReadResponse(params.ref, { status: { type: "notLoaded" } });
    response.thread.evener.resumeRequired = params.ref === ref;
    return response;
  });
  fake.on("thread/resume", () => resumeHeld);
  fake.on("thread/shutdown", () => ({}));
  await threadsStore.getState().ensureThread(ref);
  await flushIndexedDBUntil(() => false);
  await waitFor(() => expect(threadsStore.getState().restartBlockingObligations.has(ref)).toBe(true));
  expect(sendResumesModel(ref)).toBe(true);
  await act(async () => {
    await threadsStore.getState().send(ref, "the pressed text");
  });
  // The drive reads the durable stop epoch before its request goes out, so
  // wait for the RPC itself: the Stop must land while it is genuinely on the
  // wire, not while the drive is still reading.
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/resume")).toHaveLength(1));
  // The Stop lands on the drive's own ref while the resume RPC is still on the
  // wire: the drive's stop baseline records it, so resolving the resume can
  // only fail the identity fence.
  await act(async () => {
    await threadsStore.getState().shutdown(ref);
    resolveResume(sessionReadResponse(ref, { status: { type: "idle" } }));
  });
  await waitFor(() => expect(threadsStore.getState().resumeFailures.get(ref)?.stopCanceled).toBe(true));
  expect(scheduledResumeRetries).toHaveLength(0);
});

// The armed retry must die at the user's own hand: a Stop during the backoff
// window is the user reversing the Send intent the retry serves, and a drive
// fired after it would take a fresh stop baseline - blind to that Stop - and
// restart the daemon the user just stopped. forceStop is the sharp case: it
// re-arms the recovery obligation itself, so the fire-time fence alone would
// let the armed drive through.
test("a Stop during the armed backoff retires the pending resume retry", async ({ onTestFinished }) => {
  const scheduledResumeRetries = trackScheduledResumeRetries(onTestFinished);
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  const ref = "local:resume-retry-stopped-mid-backoff";
  fake.on("thread/read", () => {
    const response = sessionReadResponse(ref, { status: { type: "notLoaded" } });
    response.thread.evener.resumeRequired = true;
    return response;
  });
  fake.on("thread/resume", () => {
    throw new Error("rendezvous timed out");
  });
  fake.on("evener/thread/forceStop", () => ({}));
  await threadsStore.getState().ensureThread(ref);
  await flushIndexedDBUntil(() => false);
  await waitFor(() => expect(threadsStore.getState().restartBlockingObligations.has(ref)).toBe(true));
  await act(async () => {
    await threadsStore.getState().send(ref, "the pressed text");
  });
  await waitFor(() => expect(scheduledResumeRetries).toHaveLength(1));
  await act(async () => {
    await threadsStore.getState().forceStop(ref);
  });
  expect(scheduledResumeRetries[0]?.cancelled).toBe(true);
});

// A Stop that lands on the drive's own ref while the resume RPC is on the
// wire can surface in the catch as a plain transport failure - the Stop is
// killing the very daemon the resume reaches - so the error's type cannot be
// the only Stop signal: the drive re-checks its own stop baseline on failure,
// arms no automatic retry.
test("a Stop followed by a rejected resume RPC arms no automatic retry", async ({ onTestFinished }) => {
  const scheduledResumeRetries = trackScheduledResumeRetries(onTestFinished);
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectReadyFakeClient();
  const ref = "local:resume-retry-rejected-after-stop";
  const standingRow = await storage.enqueueIntent({
    targetRef: ref,
    threadId: `thr_${ref}`,
    method: "turn/queue",
    payload: { ref, input: [{ type: "text", text: "standing uncertain row" }] },
    attachments: [],
    optimisticDisplay: { text: "standing uncertain row" },
  });
  await storage.markAttempted(standingRow.clientMutationId);
  await storage.markUnknown(standingRow.clientMutationId, "blockedUnknown");
  let rejectResume!: (error: Error) => void;
  const resumeHeld = new Promise<ThreadReadResponse>((_, reject) => {
    rejectResume = reject;
  });
  fake.on("thread/read", (params) => {
    if (!params.ref) throw new Error("thread/read test request requires ref");
    const response = sessionReadResponse(params.ref, { status: { type: "notLoaded" } });
    response.thread.evener.resumeRequired = params.ref === ref;
    return response;
  });
  fake.on("thread/resume", () => resumeHeld);
  fake.on("thread/shutdown", () => ({}));
  await threadsStore.getState().ensureThread(ref);
  await flushIndexedDBUntil(() => false);
  await waitFor(() => expect(threadsStore.getState().restartBlockingObligations.has(ref)).toBe(true));
  await act(async () => {
    await threadsStore.getState().send(ref, "the pressed text");
  });
  // The drive reads the durable stop epoch before its request goes out, so
  // wait for the RPC itself: the rejection must answer a request that is
  // genuinely on the wire when the Stop lands, or the held promise rejects
  // before the drive ever adopts it.
  await waitFor(() => expect(fake.calls.filter((call) => call.method === "thread/resume")).toHaveLength(1));
  await act(async () => {
    await threadsStore.getState().shutdown(ref);
    rejectResume(new Error("connection reset by peer"));
  });
  await waitFor(() => expect(threadsStore.getState().resumeFailures.get(ref)?.stopCanceled).toBe(true));
  expect(scheduledResumeRetries).toHaveLength(0);
});

// A Send press that joins an in-flight drive still owns a toast for that
// drive's failure: the joined press marks the drive, and its failure mints a
// fresh seq - a fresh toast identity - instead of the quiet in-place update
// the retry owner's own failures keep.
test("a Send press that joins an in-flight automatic drive still hears that drive's failure", async ({
  onTestFinished,
}) => {
  const scheduledResumeRetries = trackScheduledResumeRetries(onTestFinished);
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  const ref = "local:resume-press-joins-drive";
  let resumeAttempts = 0;
  let rejectHeldResume!: (error: Error) => void;
  const heldResume = new Promise<ThreadReadResponse>((_, reject) => {
    rejectHeldResume = reject;
  });
  fake.on("thread/read", () => {
    const response = sessionReadResponse(ref, { status: { type: "notLoaded" } });
    response.thread.evener.resumeRequired = true;
    return response;
  });
  fake.on("thread/resume", () => {
    resumeAttempts += 1;
    if (resumeAttempts === 1) throw new Error("rendezvous timed out (attempt 1)");
    return heldResume;
  });
  await threadsStore.getState().ensureThread(ref);
  await flushIndexedDBUntil(() => false);
  await waitFor(() => expect(threadsStore.getState().restartBlockingObligations.has(ref)).toBe(true));
  await act(async () => {
    await threadsStore.getState().send(ref, "the pressed text");
  });
  const firstFailure = await waitFor(() => {
    const record = threadsStore.getState().resumeFailures.get(ref);
    expect(record).toBeDefined();
    return record;
  });
  const firstFailureSeq = firstFailure?.seq ?? 0;
  // The paced retry's drive is in flight - its resume RPC is held - when a
  // second Send press joins it.
  act(() => {
    scheduledResumeRetries[0]?.fire();
  });
  await waitFor(() => expect(resumeAttempts).toBe(2));
  await act(async () => {
    await threadsStore.getState().send(ref, "a second pressed text");
  });
  // The joined press surfaces the failure it joined as its own: the record
  // carries the held resume's rejection (a generated opaque sentinel), and
  // its toast identity is a fresh seq.
  const joinedFailureToken = `probe-joined-${crypto.randomUUID()}`;
  await act(async () => {
    rejectHeldResume(new Error(joinedFailureToken));
  });
  await waitFor(() => expect(threadsStore.getState().resumeFailures.get(ref)?.message).toBe(joinedFailureToken));
  expect(threadsStore.getState().resumeFailures.get(ref)?.seq).not.toBe(firstFailureSeq);
  // The joined press's failure re-arms the retry owner. Await that arm so this
  // test ends with the drive's whole catch tail settled rather than leaving
  // the next test to observe it: an arm that escapes this test arms through
  // whichever scheduler the NEXT test has installed.
  await waitFor(() => expect(scheduledResumeRetries).toHaveLength(2));
});

// An identity-changing resume moves the user's work under the resumed ref, and
// a Stop can land on THAT ref while the drive is still running: the post-resume
// read then rejects before the drive's identity fence ever runs, surfacing in
// the catch as a plain transport failure. The Stop generation check must fence
// both identities, or the failure of a drive the user already stopped re-arms
// the retry and restarts the session they shut down.
test("a Stop on the resumed identity mid-drive arms no automatic retry", async ({ onTestFinished }) => {
  const scheduledResumeRetries = trackScheduledResumeRetries(onTestFinished);
  const storage = new MutationOutboxIndexedDB();
  setMutationStorageForTests(storage);
  const fake = connectMutationClient();
  const ref = "local:resume-stop-resumed";
  const resumedRef = "local:resume-stop-resumed-2";
  let resumeReadIssued!: () => void;
  const resumeReadOnWire = new Promise<void>((resolve) => {
    resumeReadIssued = resolve;
  });
  let holdResumedRead = true;
  let rejectHeldRead!: (error: Error) => void;
  const heldRead = new Promise<ThreadReadResponse>((_, reject) => {
    rejectHeldRead = reject;
  });
  fake.on("thread/read", (params) => {
    if (params.ref === resumedRef) {
      if (holdResumedRead) {
        holdResumedRead = false;
        resumeReadIssued();
        return heldRead;
      }
      return sessionReadResponse(resumedRef, { status: { type: "idle" } });
    }
    const response = sessionReadResponse(ref, { status: { type: "notLoaded" } });
    response.thread.evener.resumeRequired = true;
    response.thread.evener.mutationStateAuthoritative = false;
    return response;
  });
  fake.on("thread/resume", () => sessionReadResponse(resumedRef, { status: { type: "idle" } }));
  fake.on("thread/shutdown", () => ({}));
  await threadsStore.getState().ensureThread(ref);
  await flushIndexedDBUntil(() => false);
  await waitFor(() => expect(threadsStore.getState().restartBlockingObligations.has(ref)).toBe(true));
  await act(async () => {
    await threadsStore.getState().send(ref, "the pressed text");
  });
  // The resume returned the resumed identity and its post-resume read is on
  // the wire when the user Stops the resumed session; that Stop refuses the
  // read, which rejects as a plain transport failure before any fence runs.
  await act(async () => {
    await resumeReadOnWire;
  });
  await act(async () => {
    await threadsStore.getState().shutdown(resumedRef);
    rejectHeldRead(new Error("connection reset by peer"));
  });
  await waitFor(() => expect(threadsStore.getState().resumeFailures.get(ref)?.stopCanceled).toBe(true));
  expect(scheduledResumeRetries).toHaveLength(0);
});

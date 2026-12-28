// @vitest-environment node
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { WireError } from "./errors";
import { projectSessionActivity } from "./sessionActivityPresentation";
import { SessionActivityStore } from "./sessionActivityStore";
import {
  activityChanged,
  activityClient,
  activityContext,
  activityRef,
  activityState,
  createOwnedStore,
  delegateFixture,
  disposeOwnedStores,
  jobFixture,
  jobsFixture,
  summaryFixture,
  threadFixture,
  trackOwnedStore,
} from "./sessionActivityTestUtils";
import { deferred } from "./testing/deferred";
import { callsTo } from "./testing/fakeClient";
import { acquireThreadSubscription } from "./threadSubscription";
import type {
  SessionActivitySummary,
  SessionDelegate,
  SessionDelegatesResponse,
  SessionJobsResponse,
  SessionWatch,
  ThreadReadResponse,
} from "./types.gen";

beforeEach(() => vi.useFakeTimers());

afterEach(() => {
  disposeOwnedStores();
  vi.useRealTimers();
});

function runtimeClient() {
  const client = activityClient();
  client.on("thread/read", () => ({
    thread: { ...threadFixture().thread, id: "wire-root", sessionId: "root-session" },
  }));
  client.on("evener/thread/activity/read", () => ({
    ...summaryFixture(),
    context: { ...activityContext(), sessionId: "root-session", ref: "remote:canonical-root" },
  }));
  return client;
}

test("summary-only runtime is qualified by resolved session without adding any wire reads", async () => {
  const client = runtimeClient(),
    store = createOwnedStore(client);
  expect(store.getSnapshot().runtime).toBeNull();
  store.start();
  await activityState(store, () => store.getSnapshot().summary !== null);
  expect(store.getSnapshot().runtime).toEqual({
    threadId: "wire-root",
    sessionId: "root-session",
    status: { type: "idle" },
    askPending: false,
    awaitingAnswer: false,
  });
  expect(client.calls.map(({ method }) => method)).toEqual(["thread/read", "evener/thread/activity/read"]);
  expect(client.calls[0]?.params).toEqual({
    ref: activityRef,
    includeTurns: false,
    subscribe: true,
    replaceSubscription: false,
  });
});

test("escalation frames clear one approval at a time from the activity runtime", async () => {
  const client = activityClient();
  const escalation = (escalationId: string) => ({
    threadId: "wire-root",
    ref: activityRef,
    escalationId,
    mode: "read-only",
    tool: "read_file",
    kind: "file",
    deniedPath: "/outside",
  });
  client.on("thread/read", () => ({
    thread: {
      ...threadFixture().thread,
      id: "wire-root",
      sessionId: "root-session",
      evener: {
        ...threadFixture().thread.evener,
        pendingEscalations: [escalation("esc_1"), escalation("esc_2")],
      },
    },
  }));
  client.on("evener/thread/activity/read", () => ({
    ...summaryFixture(),
    context: { ...activityContext(), sessionId: "root-session", ref: "remote:canonical-root" },
  }));
  const store = createOwnedStore(client);
  store.start();
  await activityState(store, () => store.getSnapshot().summary !== null);
  expect(store.getSnapshot().runtime).toMatchObject({
    approvalPending: true,
    pendingEscalationIds: ["esc_1", "esc_2"],
  });

  client.emitNotification({
    method: "evener/sandbox/escalation/resolved",
    params: { threadId: "wire-root", ref: activityRef, escalationId: "esc_1" },
  });
  expect(store.getSnapshot().runtime).toMatchObject({
    approvalPending: true,
    pendingEscalationIds: ["esc_2"],
  });

  client.emitNotification({
    method: "evener/sandbox/escalation/resolved",
    params: { threadId: "wire-root", ref: activityRef, escalationId: "esc_2" },
  });
  expect(store.getSnapshot().runtime).toMatchObject({
    approvalPending: false,
    pendingEscalationIds: [],
  });
});

test("a status frame before the initial read keeps askPending in the activity runtime", async () => {
  const client = activityClient(),
    late = deferred<ThreadReadResponse>(),
    entered = deferred<void>();
  client.on("thread/read", () => {
    entered.resolve();
    return late.promise;
  });
  client.on("evener/thread/activity/read", () => ({
    ...summaryFixture(),
    context: { ...activityContext(), sessionId: "root-session", ref: "remote:canonical-root" },
  }));
  const store = createOwnedStore(client);
  store.start();
  await entered.promise;
  client.emitNotification({
    method: "thread/status/changed",
    params: { ref: activityRef, threadId: "wire-root", status: { type: "awaiting" }, askPending: true },
  });
  late.resolve({
    thread: {
      ...threadFixture().thread,
      id: "wire-root",
      sessionId: "root-session",
      evener: { ...threadFixture().thread.evener, askPending: false },
    },
  });
  await activityState(store, () => store.getSnapshot().runtime?.askPending === true);
  expect(store.getSnapshot().runtime?.askPending).toBe(true);
  expect(store.getSnapshot().runtime?.status.type).toBe("awaiting");
});

test("a status frame askPending updates runtime before the registry listener", async () => {
  const client = runtimeClient();
  const store = createOwnedStore(client);
  store.start();
  await activityState(store, () => store.getSnapshot().runtime?.askPending === false);
  client.emitNotification({
    method: "thread/status/changed",
    params: { ref: activityRef, threadId: "wire-root", status: { type: "awaiting" }, askPending: true },
  });
  expect(store.getSnapshot().runtime?.askPending).toBe(true);
});

// Every holder of the shared snapshot re-renders with it, so a status frame
// that carries no change must not mint one: the runtime object and the
// snapshot both keep their identity, and no subscriber wakes.
test("a status frame with unchanged content keeps the runtime identity and wakes no subscriber", async () => {
  const client = runtimeClient();
  const store = createOwnedStore(client);
  store.start();
  await activityState(store, () => store.getSnapshot().runtime?.askPending === false);
  const before = store.getSnapshot();
  const runtime = before.runtime;
  let wakes = 0;
  const unsubscribe = store.subscribe(() => {
    wakes += 1;
  });
  try {
    client.emitNotification({
      method: "thread/status/changed",
      params: { ref: activityRef, threadId: "wire-root", status: { type: "idle" } },
    });
    expect(store.getSnapshot().runtime).toBe(runtime);
    expect(store.getSnapshot()).toBe(before);
    expect(wakes).toBe(0);

    // A frame that does change the status still republishes.
    client.emitNotification({
      method: "thread/status/changed",
      params: { ref: activityRef, threadId: "wire-root", status: { type: "active" } },
    });
    expect(store.getSnapshot()).not.toBe(before);
    expect(store.getSnapshot().runtime?.status).toEqual({ type: "active" });
    expect(wakes).toBe(1);
  } finally {
    unsubscribe();
  }
});

test("a status frame awaitingAnswer updates runtime before the registry listener and survives activity refreshes", async () => {
  const client = runtimeClient();
  const store = createOwnedStore(client);
  store.start();
  await activityState(store, () => store.getSnapshot().runtime?.askPending === false);
  client.emitNotification({
    method: "thread/status/changed",
    params: { ref: activityRef, threadId: "wire-root", status: { type: "awaiting" }, awaitingAnswer: true },
  });
  expect(store.getSnapshot().runtime?.awaitingAnswer).toBe(true);
  // An activity refresh rebuilds runtime via runtimeFor(); it must keep the
  // awaited-answer flag received on the live status frame.
  await store.refresh("summary");
  expect(store.getSnapshot().runtime?.awaitingAnswer).toBe(true);
  // Explicit clears must also stick across refreshes.
  client.emitNotification({
    method: "thread/status/changed",
    params: { ref: activityRef, threadId: "wire-root", status: { type: "idle" }, awaitingAnswer: false },
  });
  expect(store.getSnapshot().runtime?.awaitingAnswer).toBe(false);
  await store.refresh("summary");
  expect(store.getSnapshot().runtime?.awaitingAnswer).toBe(false);
});

test("a resolved frame before the initial response keeps the other approval in the activity runtime", async () => {
  const client = activityClient(),
    late = deferred<ThreadReadResponse>(),
    entered = deferred<void>();
  const escalation = (escalationId: string) => ({
    threadId: "wire-root",
    ref: activityRef,
    escalationId,
    mode: "read-only",
    tool: "read_file",
    kind: "file",
    deniedPath: "/outside",
  });
  client.on("thread/read", () => {
    entered.resolve();
    return late.promise;
  });
  client.on("evener/thread/activity/read", () => ({
    ...summaryFixture(),
    context: { ...activityContext(), sessionId: "root-session", ref: "remote:canonical-root" },
  }));
  const store = createOwnedStore(client);
  store.start();
  await entered.promise;
  client.emitNotification({
    method: "evener/sandbox/escalation/resolved",
    params: { threadId: "wire-root", ref: activityRef, escalationId: "esc_1" },
  });
  late.resolve({
    thread: {
      ...threadFixture().thread,
      id: "wire-root",
      sessionId: "root-session",
      evener: {
        ...threadFixture().thread.evener,
        pendingEscalations: [escalation("esc_1"), escalation("esc_2")],
      },
    },
  });
  await activityState(store, () => store.getSnapshot().runtime?.approvalPending === true);
  expect(store.getSnapshot().runtime).toMatchObject({
    approvalPending: true,
    pendingEscalationIds: ["esc_2"],
  });
});

test("a resync keeps an approval that remains pending in the activity runtime", async () => {
  const client = activityClient();
  const escalation = {
    threadId: "wire-root",
    ref: activityRef,
    escalationId: "esc_1",
    mode: "read-only",
    tool: "read_file",
    kind: "file",
    deniedPath: "/outside",
  };
  client.on("thread/read", () => ({
    thread: {
      ...threadFixture().thread,
      id: "wire-root",
      sessionId: "root-session",
      evener: { ...threadFixture().thread.evener, pendingEscalations: [escalation] },
    },
  }));
  client.on("evener/thread/activity/read", () => ({
    ...summaryFixture(),
    context: { ...activityContext(), sessionId: "root-session", ref: "remote:canonical-root" },
  }));
  const store = createOwnedStore(client);
  store.start();
  await activityState(store, () => store.getSnapshot().runtime?.approvalPending === true);
  client.emitNotification({
    method: "evener/thread/resync",
    params: { ref: activityRef, threadId: "wire-root" },
  });
  expect(store.getSnapshot().runtime?.approvalPending).toBe(true);
  expect(store.getSnapshot().runtime?.pendingEscalationIds).toEqual(["esc_1"]);
});

test("a resync with no pending approvals clears the activity runtime approval", async () => {
  const client = activityClient();
  const escalation = {
    threadId: "wire-root",
    ref: activityRef,
    escalationId: "esc_1",
    mode: "read-only",
    tool: "read_file",
    kind: "file",
    deniedPath: "/outside",
  };
  let pending = true;
  client.on("thread/read", () => ({
    thread: {
      ...threadFixture().thread,
      id: "wire-root",
      sessionId: "root-session",
      evener: {
        ...threadFixture().thread.evener,
        ...(pending ? { pendingEscalations: [escalation] } : {}),
      },
    },
  }));
  client.on("evener/thread/activity/read", () => ({
    ...summaryFixture(),
    context: { ...activityContext(), sessionId: "root-session", ref: "remote:canonical-root" },
  }));
  const store = createOwnedStore(client);
  store.start();
  await activityState(store, () => store.getSnapshot().runtime?.approvalPending === true);
  pending = false;
  client.emitNotification({
    method: "evener/thread/resync",
    params: { ref: activityRef, threadId: "wire-root" },
  });
  await activityState(store, () => store.getSnapshot().runtime?.approvalPending === false);
  expect(store.getSnapshot().runtime?.pendingEscalationIds).toEqual([]);
});

test("a collection runtime seeds pending approvals before the summary recovers", async () => {
  const client = activityClient();
  const escalation = (escalationId: string) => ({
    threadId: "wire-root",
    ref: activityRef,
    escalationId,
    mode: "read-only",
    tool: "read_file",
    kind: "file",
    deniedPath: "/outside",
  });
  client.on("thread/read", () => ({
    thread: {
      ...threadFixture().thread,
      id: "wire-root",
      sessionId: "root-session",
      evener: {
        ...threadFixture().thread.evener,
        pendingEscalations: [escalation("esc_1"), escalation("esc_2")],
      },
    },
  }));
  client.on("evener/thread/activity/read", () => {
    throw new WireError("summary failed", -32014, { retryDisposition: "automatic" });
  });
  client.on("evener/thread/jobs/list", () => ({
    context: { ...activityContext(), sessionId: "root-session", ref: "remote:canonical-root" },
    scope: "session",
    jobs: [jobFixture()],
    page: { complete: true, issues: [] },
  }));
  const store = createOwnedStore(client);
  store.start();
  store.observe("jobs");
  await activityState(store, () => store.getSnapshot().runtime?.approvalPending === true);
  expect(store.getSnapshot().runtime?.pendingEscalationIds).toEqual(["esc_1", "esc_2"]);
  client.emitNotification({
    method: "evener/sandbox/escalation/resolved",
    params: { threadId: "wire-root", ref: activityRef, escalationId: "esc_1" },
  });
  expect(store.getSnapshot().runtime?.approvalPending).toBe(true);
  expect(store.getSnapshot().runtime?.pendingEscalationIds).toEqual(["esc_2"]);
});

test("a same-thread resync lets the recovery read replace a cached idle status", async () => {
  const client = runtimeClient();
  const store = createOwnedStore(client);
  store.start();
  await activityState(store, () => store.getSnapshot().runtime?.status.type === "idle");
  client.emitNotification({
    method: "thread/status/changed",
    params: { ref: activityRef, threadId: "wire-root", status: { type: "idle" } },
  });
  client.on("thread/read", () => ({
    thread: {
      ...threadFixture().thread,
      id: "wire-root",
      sessionId: "root-session",
      status: { type: "awaiting" },
      evener: { ...threadFixture().thread.evener, askPending: true },
    },
  }));
  client.emitNotification({
    method: "evener/thread/resync",
    params: { ref: activityRef, threadId: "wire-root" },
  });
  await activityState(store, () => store.getSnapshot().runtime?.askPending === true);
  expect(store.getSnapshot().runtime?.status.type).toBe("awaiting");
  await store.refresh("summary");
  expect(store.getSnapshot().runtime?.status.type).toBe("awaiting");
});

test("a resync refreshes thread metadata even when the summary read had failed", async () => {
  const client = activityClient();
  const store = createOwnedStore(client);
  store.start();
  await activityState(store, () => store.getSnapshot().summary !== null);
  const before = callsTo(client, "thread/read");
  client.on("evener/thread/activity/read", () => {
    throw new WireError("old source failed", -32014, {
      evenerErrorInfo: "actionUnavailable",
      retryDisposition: "automatic",
    });
  });
  await store.refresh("summary");
  expect(store.getSnapshot().summaryState.error).not.toBeNull();
  client.on("thread/read", () => ({
    thread: {
      ...threadFixture().thread,
      status: { type: "awaiting" },
      evener: { ...threadFixture().thread.evener, askPending: true },
    },
  }));
  client.emitNotification({
    method: "evener/thread/resync",
    params: { ref: activityRef, threadId: "session" },
  });
  await vi.waitFor(() => expect(store.getSnapshot().runtime?.askPending).toBe(true));
  expect(store.getSnapshot().runtime?.status.type).toBe("awaiting");
  expect(callsTo(client, "thread/read")).toBe(before + 1);
});

test.each(["resync", "reconnect"])("session and subtree share one refresh and fence it across %s", async (boundary) => {
  const client = activityClient();
  const stores = [createOwnedStore(client), createOwnedStore(client, "subtree")];
  for (const store of stores) store.start();
  await Promise.all(stores.map((store) => activityState(store, () => store.getSnapshot().runtime !== null)));
  expect(callsTo(client, "thread/read")).toBe(1);

  const resync = () =>
    client.emitNotification({ method: "evener/thread/resync", params: { ref: activityRef, threadId: "session" } });
  const pending = deferred<ThreadReadResponse>();
  client.on("thread/read", () => pending.promise);
  resync();
  await vi.advanceTimersByTimeAsync(0);
  const refresh = { ref: activityRef, includeTurns: false, subscribe: false, replaceSubscription: false };
  expect(
    client.calls
      .filter(({ method }) => method === "thread/read")
      .slice(1)
      .map(({ params }) => params),
  ).toEqual([refresh]);

  const fresh = threadFixture();
  client.on("thread/read", () => ({
    thread: { ...fresh.thread, evener: { ...fresh.thread.evener, askPending: true } },
  }));
  if (boundary === "resync") resync();
  else {
    client.emitStateChange("reconnecting");
    client.emitReady();
  }
  await Promise.all(
    stores.map((store) => activityState(store, () => store.getSnapshot().runtime?.askPending === true)),
  );
  pending.resolve(threadFixture());
  await vi.advanceTimersByTimeAsync(0);
  expect(callsTo(client, "thread/read")).toBe(3);
  for (const store of stores) expect(store.getSnapshot().runtime?.askPending).toBe(true);

  client.on("thread/read", () => threadFixture());
  resync();
  await Promise.all(
    stores.map((store) => activityState(store, () => store.getSnapshot().runtime?.askPending === false)),
  );
  expect(callsTo(client, "thread/read")).toBe(4);
  expect(stores.map((store) => store.getSnapshot().summary?.scope)).toEqual(["session", "subtree"]);
});

test.each([false, true])(
  "the surviving scope recovers after the first resync reader leaves (retry: %s)",
  async (retry) => {
    const client = activityClient();
    const session = createOwnedStore(client),
      subtree = createOwnedStore(client, "subtree");
    session.start();
    subtree.start();
    await activityState(subtree, () => subtree.getSnapshot().runtime !== null);
    let pending = deferred<ThreadReadResponse>();
    client.on("thread/read", ({ includeTurns, requestGeneration }) =>
      includeTurns || requestGeneration ? threadFixture() : pending.promise,
    );
    client.emitNotification({ method: "evener/thread/resync", params: { ref: activityRef, threadId: "session" } });
    await vi.advanceTimersByTimeAsync(0);
    session.dispose();
    expect(callsTo(client, "thread/read")).toBe(2);
    const reader = acquireThreadSubscription(client, activityRef);
    await Promise.all([
      reader.read({ includeTurns: true }),
      reader.read({ includeTurns: false, requestGeneration: 3 }),
    ]);
    reader.release();
    if (retry) {
      pending.reject(new WireError("temporary failure", -32000, { retryDisposition: "automatic" }));
      await vi.advanceTimersByTimeAsync(999);
      expect(callsTo(client, "thread/read")).toBe(4);
      pending = deferred<ThreadReadResponse>();
      await vi.advanceTimersByTimeAsync(1);
      expect(callsTo(client, "thread/read")).toBe(5);
    }
    client.emitNotification({
      method: "thread/status/changed",
      params: { ref: activityRef, threadId: "session", status: { type: "awaiting" }, askPending: true },
    });
    const { thread } = threadFixture();
    pending.resolve({
      thread: { ...thread, evener: { ...thread.evener, awaitingAnswer: true } },
      bootGeneration: "boot-b",
    });
    await vi.advanceTimersByTimeAsync(0);
    expect(subtree.bootGeneration).toBe("boot-b");
    expect(subtree.getSnapshot().runtime).toMatchObject({
      askPending: true,
      awaitingAnswer: true,
      status: { type: "awaiting" },
    });
    expect(session.getSnapshot().runtime).toBeNull();
  },
);

test("a resync retries recovery metadata after a transient read failure", async () => {
  const client = runtimeClient();
  const store = createOwnedStore(client);
  store.start();
  await activityState(store, () => store.getSnapshot().runtime?.status.type === "idle");
  let reads = 0;
  client.on("thread/read", () => {
    reads += 1;
    if (reads === 1) throw new WireError("temporary failure", -32000, { retryDisposition: "automatic" });
    return {
      thread: {
        ...threadFixture().thread,
        id: "wire-root",
        sessionId: "root-session",
        status: { type: "awaiting" },
        evener: { ...threadFixture().thread.evener, askPending: true },
      },
    };
  });
  client.emitNotification({
    method: "evener/thread/resync",
    params: { ref: activityRef, threadId: "wire-root" },
  });
  await vi.advanceTimersByTimeAsync(1000);
  await activityState(store, () => store.getSnapshot().runtime?.askPending === true);
  expect(reads).toBe(2);
});

test("a resync during the initial metadata read still recovers runtime", async () => {
  const seedClient = activityClient();
  const seed = createOwnedStore(seedClient);
  seed.start();
  await activityState(seed, () => seed.getSnapshot().summary !== null);
  const retained = seed.getSnapshot();
  seed.dispose();
  const client = activityClient();
  const initial = deferred<ThreadReadResponse>(),
    entered = deferred<void>();
  const question: ThreadReadResponse = {
    thread: {
      ...threadFixture().thread,
      id: "wire-root",
      sessionId: "session",
      status: { type: "awaiting" },
      evener: { ...threadFixture().thread.evener, askPending: true },
    },
  };
  let reads = 0;
  client.on("thread/read", () => {
    reads += 1;
    if (reads === 1) {
      entered.resolve();
      return initial.promise;
    }
    return question;
  });
  const store = createOwnedStore(client, "session", retained);
  store.start();
  await entered.promise;
  client.emitNotification({
    method: "evener/thread/resync",
    params: { ref: activityRef, threadId: "wire-root" },
  });
  initial.resolve({
    thread: { ...threadFixture().thread, id: "wire-root", sessionId: "session" },
  });
  await activityState(store, () => store.getSnapshot().runtime?.askPending === true);
  expect(reads).toBe(2);
});

test("a replacement resync fences a recovery read already in flight", async () => {
  const client = runtimeClient();
  const store = createOwnedStore(client);
  store.start();
  await activityState(store, () => store.getSnapshot().runtime?.status.type === "idle");
  const recovery = deferred<ThreadReadResponse>(),
    entered = deferred<void>(),
    settled = deferred<void>();
  client.on("thread/read", () => {
    entered.resolve();
    return recovery.promise.finally(() => settled.resolve());
  });
  client.emitNotification({
    method: "evener/thread/resync",
    params: { ref: activityRef, threadId: "wire-root" },
  });
  await entered.promise;
  client.emitNotification({
    method: "evener/thread/resync",
    params: { ref: activityRef, threadId: "wire-replacement" },
  });
  expect(store.getSnapshot().runtime).toBeNull();
  recovery.resolve({
    thread: { ...threadFixture().thread, id: "wire-root", sessionId: "root-session" },
  });
  await settled.promise;
  await vi.advanceTimersByTimeAsync(0);
  expect(store.getSnapshot().runtime).toBeNull();
});

test("a replacement summary does not discard recovery metadata", async () => {
  const seedClient = activityClient();
  const seed = createOwnedStore(seedClient);
  seed.start();
  await activityState(seed, () => seed.getSnapshot().summary !== null);
  const retained = seed.getSnapshot();
  seed.dispose();
  const client = activityClient();
  const first = deferred<ThreadReadResponse>(),
    second = deferred<ThreadReadResponse>(),
    entered = deferred<void>(),
    recoveryEntered = deferred<void>();
  const old: ThreadReadResponse = {
    thread: {
      ...threadFixture().thread,
      id: "wire-old",
      sessionId: "root-session",
      evener: { ...threadFixture().thread.evener, askPending: false },
    },
  };
  const fresh: ThreadReadResponse = {
    thread: {
      ...threadFixture().thread,
      id: "wire-new",
      sessionId: "replacement-session",
      status: { type: "awaiting" },
      evener: { ...threadFixture().thread.evener, askPending: true },
    },
  };
  let reads = 0;
  client.on("thread/read", () => {
    reads += 1;
    if (reads === 1) {
      entered.resolve();
      return first.promise;
    }
    if (reads === 2) {
      recoveryEntered.resolve();
      return second.promise;
    }
    return fresh;
  });
  client.on("evener/thread/activity/read", () => ({
    ...summaryFixture(),
    context: { ...activityContext(), sessionId: "replacement-session", ref: "remote:replacement" },
  }));
  const store = createOwnedStore(client, "session", retained);
  store.start();
  await entered.promise;
  client.emitNotification({
    method: "evener/thread/resync",
    params: { ref: activityRef, threadId: "wire-new" },
  });
  first.resolve(old);
  await recoveryEntered.promise;
  await activityState(store, () => store.getSnapshot().context?.sessionId === "replacement-session");
  second.resolve(fresh);
  await activityState(store, () => store.getSnapshot().runtime?.askPending === true);
  expect(store.getSnapshot().runtime?.status.type).toBe("awaiting");
});

test("a replacement summary keeps recovery after a transient metadata failure", async () => {
  const seedClient = activityClient();
  const seed = createOwnedStore(seedClient);
  seed.start();
  await activityState(seed, () => seed.getSnapshot().summary !== null);
  const retained = seed.getSnapshot();
  seed.dispose();
  const client = activityClient();
  const first = deferred<ThreadReadResponse>(),
    failed = deferred<void>(),
    entered = deferred<void>();
  const old: ThreadReadResponse = {
    thread: {
      ...threadFixture().thread,
      id: "wire-old",
      sessionId: "root-session",
      evener: { ...threadFixture().thread.evener, askPending: false },
    },
  };
  const fresh: ThreadReadResponse = {
    thread: {
      ...threadFixture().thread,
      id: "wire-new",
      sessionId: "replacement-session",
      status: { type: "awaiting" },
      evener: { ...threadFixture().thread.evener, askPending: true },
    },
  };
  let reads = 0;
  client.on("thread/read", () => {
    reads += 1;
    if (reads === 1) {
      entered.resolve();
      return first.promise;
    }
    if (reads === 2) {
      failed.resolve();
      throw new WireError("temporary failure", -32000, { retryDisposition: "automatic" });
    }
    return fresh;
  });
  const replacement = deferred<SessionActivitySummary>();
  client.on("evener/thread/activity/read", () => replacement.promise);
  const store = createOwnedStore(client, "session", retained);
  store.start();
  await entered.promise;
  client.emitNotification({
    method: "evener/thread/resync",
    params: { ref: activityRef, threadId: "wire-new" },
  });
  first.resolve(old);
  await failed.promise;
  replacement.resolve({
    ...summaryFixture(),
    context: { ...activityContext(), sessionId: "replacement-session", ref: "remote:replacement" },
  });
  await activityState(store, () => store.getSnapshot().context?.sessionId === "replacement-session");
  await vi.advanceTimersByTimeAsync(1000);
  await activityState(store, () => store.getSnapshot().runtime?.askPending === true);
  expect(store.getSnapshot().runtime?.status.type).toBe("awaiting");
});

test("replacement activity identity retires the previous runtime atomically", async () => {
  const client = runtimeClient(),
    store = createOwnedStore(client);
  store.start();
  await activityState(store, () => store.getSnapshot().summary !== null);
  expect(store.getSnapshot().runtime?.sessionId).toBe("root-session");
  const published: (string | null | undefined)[] = [];
  store.subscribe(() => {
    if (store.getSnapshot().context?.sessionId === "replacement-session")
      published.push(store.getSnapshot().runtime?.sessionId);
  });
  client.on("evener/thread/activity/read", () => ({
    ...summaryFixture(),
    context: { ...activityContext(), sessionId: "replacement-session", ref: "remote:replacement" },
  }));
  await store.refresh("summary");
  expect(store.getSnapshot().context?.sessionId).toBe("replacement-session");
  expect(store.getSnapshot().runtime).toBeNull();
  expect(published).not.toContain("root-session");
  client.emitNotification({
    method: "thread/status/changed",
    params: { ref: activityRef, threadId: "wire-root", status: { type: "active" } },
  });
  expect(store.getSnapshot().runtime).toBeNull();
  expect(callsTo(client, "thread/read")).toBe(1);
});

test.each([activityRef, "remote:canonical-root"])(
  "qualified status on %s changes runtime without collection demand",
  async (ref) => {
    const client = runtimeClient(),
      store = createOwnedStore(client);
    store.start();
    await activityState(store, () => store.getSnapshot().summary !== null);
    const calls = client.calls.length;
    client.emitNotification({
      method: "thread/status/changed",
      params: { ref, threadId: "wire-root", status: { type: "active", activeFlags: ["waitingOnTool"] } },
    });
    expect(store.getSnapshot().runtime).toEqual({
      threadId: "wire-root",
      sessionId: "root-session",
      status: { type: "active", activeFlags: ["waitingOnTool"] },
      askPending: false,
      awaitingAnswer: false,
    });
    await store.refresh("summary");
    expect(store.getSnapshot().runtime?.status.type).toBe("active");
    expect(client.calls.length).toBe(calls + 1);
    expect(callsTo(client, "thread/read")).toBe(1);
    expect(callsTo(client, "evener/thread/delegates/list")).toBe(0);
    expect(callsTo(client, "evener/thread/jobs/list")).toBe(0);
    expect(callsTo(client, "evener/thread/watches/list")).toBe(0);
  },
);

test.each([
  { ref: activityRef, threadId: "wire-former" },
  { ref: "remote:former-alias", threadId: "wire-root" },
])("mismatched status identity %o cannot replace the qualified runtime", async ({ ref, threadId }) => {
  const client = runtimeClient(),
    store = createOwnedStore(client);
  store.start();
  await activityState(store, () => store.getSnapshot().summary !== null);
  const before = store.getSnapshot().runtime;
  expect(before?.sessionId).toBe("root-session");
  client.emitNotification({ method: "thread/status/changed", params: { ref, threadId, status: { type: "active" } } });
  expect(store.getSnapshot().runtime).toBe(before);
  expect(client.calls).toHaveLength(2);
});

test("a reopened activity store reads a released status from the reused subscription, not stale metadata", async () => {
  const client = runtimeClient();
  client.on("thread/read", () => ({
    thread: { ...threadFixture().thread, id: "wire-root", sessionId: "root-session", status: { type: "active" } },
  }));
  // A transcript owner holds the same ref across the inspector's lifetime, so
  // the subscription survives close and re-open and no fresh read confirms it.
  const transcript = acquireThreadSubscription(client, activityRef);
  await transcript.ensure();
  const closed = createOwnedStore(client);
  closed.start();
  await activityState(closed, () => closed.getSnapshot().summary !== null);
  expect(closed.getSnapshot().runtime?.status).toEqual({ type: "active" });
  client.emitNotification({
    method: "thread/status/changed",
    params: { ref: activityRef, threadId: "wire-root", status: { type: "idle" } },
  });
  expect(closed.getSnapshot().runtime?.status).toEqual({ type: "idle" });

  closed.dispose();
  const reopened = createOwnedStore(client);
  reopened.start();
  await activityState(reopened, () => reopened.getSnapshot().summary !== null);
  expect(reopened.getSnapshot().runtime?.status).toEqual({ type: "idle" });
  expect(callsTo(client, "thread/read")).toBe(1);
  transcript.release();
});

test("disconnect publishes unknown runtime and refuses status from the disconnected generation", async () => {
  const client = runtimeClient(),
    store = createOwnedStore(client);
  store.start();
  await activityState(store, () => store.getSnapshot().summary !== null);
  expect(store.getSnapshot().runtime?.sessionId).toBe("root-session");
  client.emitStateChange("reconnecting");
  expect(store.getSnapshot().runtime).toBeNull();
  client.emitNotification({
    method: "thread/status/changed",
    params: { ref: activityRef, threadId: "wire-root", status: { type: "active" } },
  });
  expect(store.getSnapshot().runtime).toBeNull();
  expect(client.calls).toHaveLength(2);
});

test("a reconnect snapshot begun before a matching status cannot overwrite the newer status", async () => {
  const client = runtimeClient(),
    store = createOwnedStore(client);
  store.start();
  await activityState(store, () => store.getSnapshot().summary !== null);
  const older = deferred<ThreadReadResponse>(),
    entered = deferred<void>();
  client.emitStateChange("reconnecting");
  client.on("thread/read", () => {
    entered.resolve();
    return older.promise;
  });
  client.emitReady();
  await entered.promise;
  client.emitNotification({
    method: "thread/status/changed",
    params: { ref: activityRef, threadId: "wire-root", status: { type: "active" } },
  });
  older.resolve({
    thread: { ...threadFixture().thread, id: "wire-root", sessionId: "root-session", status: { type: "idle" } },
  });
  await activityState(
    store,
    () => callsTo(client, "evener/thread/activity/read") === 2 && !store.getSnapshot().summaryState.loading,
  );
  expect(store.getSnapshot().runtime).toEqual({
    threadId: "wire-root",
    sessionId: "root-session",
    status: { type: "active" },
    askPending: false,
    awaitingAnswer: false,
  });
  expect(callsTo(client, "thread/read")).toBe(2);
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(0);
});

test("a status before the first lean reply waits for both wire and activity identity", async () => {
  const client = runtimeClient(),
    store = createOwnedStore(client),
    read = deferred<ThreadReadResponse>(),
    entered = deferred<void>();
  client.on("thread/read", () => {
    entered.resolve();
    return read.promise;
  });
  store.start();
  await entered.promise;
  client.emitNotification({
    method: "thread/status/changed",
    params: { ref: activityRef, threadId: "wire-root", status: { type: "active" } },
  });
  expect(store.getSnapshot().runtime).toBeNull();
  read.resolve({
    thread: { ...threadFixture().thread, id: "wire-root", sessionId: "root-session", status: { type: "idle" } },
  });
  await activityState(store, () => store.getSnapshot().summary !== null);
  expect(store.getSnapshot().runtime).toEqual({
    threadId: "wire-root",
    sessionId: "root-session",
    status: { type: "active" },
    askPending: false,
    awaitingAnswer: false,
  });
  expect(callsTo(client, "thread/read")).toBe(1);
});

test("alias resync retires runtime before replacement evidence and refuses the old status", async () => {
  const client = runtimeClient(),
    store = createOwnedStore(client);
  store.start();
  await activityState(store, () => store.getSnapshot().summary !== null);
  const replacement = deferred<SessionActivitySummary>(),
    entered = deferred<void>();
  client.on("evener/thread/activity/read", () => {
    entered.resolve();
    return replacement.promise;
  });
  client.emitNotification({
    method: "evener/thread/resync",
    params: { ref: activityRef, threadId: "wire-replacement" },
  });
  expect(store.getSnapshot().runtime).toBeNull();
  client.emitNotification({
    method: "thread/status/changed",
    params: { ref: activityRef, threadId: "wire-root", status: { type: "active" } },
  });
  expect(store.getSnapshot().runtime).toBeNull();
  await entered.promise;
  replacement.resolve({
    ...summaryFixture(),
    context: { ...activityContext(), sessionId: "replacement-session", ref: "remote:replacement" },
  });
  await activityState(
    store,
    () => store.getSnapshot().context?.sessionId === "replacement-session" && !store.getSnapshot().summaryState.loading,
  );
  expect(store.getSnapshot().runtime).toBeNull();
  expect(callsTo(client, "thread/read")).toBe(1);
});

test("replacement status waits for its context and survives retirement of the former identity", async () => {
  const client = runtimeClient(),
    store = createOwnedStore(client);
  store.start();
  await activityState(store, () => store.getSnapshot().summary !== null);
  const transcript = acquireThreadSubscription(client, activityRef);
  try {
    await transcript.ensure();
    const replacement = deferred<SessionActivitySummary>(),
      entered = deferred<void>();
    client.on("evener/thread/activity/read", () => {
      entered.resolve();
      return replacement.promise;
    });
    client.emitNotification({
      method: "evener/thread/resync",
      params: { ref: activityRef, threadId: "wire-replacement" },
    });
    await entered.promise;
    client.on("thread/read", () => ({
      thread: {
        ...threadFixture().thread,
        id: "wire-replacement",
        sessionId: "replacement-session",
        status: { type: "idle" },
        turns: [],
      },
    }));
    await transcript.read({ includeTurns: true });
    client.emitNotification({
      method: "thread/status/changed",
      params: { ref: activityRef, threadId: "wire-replacement", status: { type: "active" } },
    });
    expect(store.getSnapshot().runtime).toBeNull();
    replacement.resolve({
      ...summaryFixture(),
      context: { ...activityContext(), sessionId: "replacement-session", ref: "remote:replacement" },
    });
    await activityState(
      store,
      () =>
        store.getSnapshot().context?.sessionId === "replacement-session" && !store.getSnapshot().summaryState.loading,
    );
    expect(store.getSnapshot().runtime).toEqual({
      threadId: "wire-replacement",
      sessionId: "replacement-session",
      status: { type: "active" },
      askPending: false,
      awaitingAnswer: false,
    });
    expect(callsTo(client, "thread/read")).toBe(2);
    expect(callsTo(client, "evener/thread/jobs/list")).toBe(0);
  } finally {
    transcript.release();
  }
});

test("same-session opaque summary epoch changes retain qualified live status", async () => {
  const client = runtimeClient(),
    store = createOwnedStore(client);
  store.start();
  await activityState(store, () => store.getSnapshot().summary !== null);
  client.emitNotification({
    method: "thread/status/changed",
    params: { ref: activityRef, threadId: "wire-root", status: { type: "active" } },
  });
  client.on("evener/thread/activity/read", () => ({
    ...summaryFixture(),
    context: { ...activityContext("opaque-new"), sessionId: "root-session", ref: "remote:canonical-root" },
  }));
  await store.refresh("summary");
  expect(store.getSnapshot().context?.epoch).toBe("opaque-new");
  expect(store.getSnapshot().runtime).toEqual({
    threadId: "wire-root",
    sessionId: "root-session",
    status: { type: "active" },
    askPending: false,
    awaitingAnswer: false,
  });
  expect(callsTo(client, "thread/read")).toBe(1);
});

test("a subscriber reacquiring on final runtime release keeps its new notification owner", async () => {
  const client = activityClient(),
    store = createOwnedStore(client);
  let sawRuntime = false,
    reacquired = false;
  store.subscribe(() => {
    const runtime = store.getSnapshot().runtime;
    if (runtime) sawRuntime = true;
    else if (sawRuntime && !reacquired) {
      reacquired = true;
      store.start();
    }
  });
  await store.refresh("summary");
  await activityState(
    store,
    () => callsTo(client, "evener/thread/activity/read") === 2 && !store.getSnapshot().summaryState.loading,
  );
  expect(reacquired).toBe(true);
  client.emitNotification({
    method: "thread/status/changed",
    params: { ref: activityRef, threadId: "session", status: { type: "active" } },
  });
  expect(store.getSnapshot().runtime?.status.type).toBe("active");
});

test("pre-ready mount starts summary only and acquires a lean additive subscription", async () => {
  const client = activityClient("connecting"),
    store = createOwnedStore(client);
  store.start();
  expect(client.calls).toHaveLength(0);
  client.emitReady();
  await activityState(store, () => store.getSnapshot().summary !== null);
  expect(client.calls.map(({ method }) => method)).toEqual(["thread/read", "evener/thread/activity/read"]);
  expect(client.calls[0]?.params).toEqual({
    ref: activityRef,
    includeTurns: false,
    subscribe: true,
    replaceSubscription: false,
  });
  expect(store.getSnapshot().summary?.delegates.known).toBe(false);
  expect(store.getSnapshot().summary?.jobs.total).toBe(201);
  expect(store.getSnapshot().jobs.rows).toEqual([]);
});

test("opening one collection coalesces duplicate demand and releases retry interest", async () => {
  const client = activityClient(),
    store = createOwnedStore(client);
  store.start();
  await activityState(store, () => store.getSnapshot().summary !== null);
  const leave = store.observe("jobs"),
    leaveAgain = store.observe("jobs");
  await activityState(store, () => store.getSnapshot().jobs.complete);
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(1);
  expect(callsTo(client, "evener/thread/delegates/list")).toBe(0);
  expect(callsTo(client, "evener/thread/watches/list")).toBe(0);
  leave();
  leave();
  activityChanged(client, ["jobs"]);
  await activityState(
    store,
    () => callsTo(client, "evener/thread/jobs/list") === 2 && !store.getSnapshot().jobs.loading,
  );
  leaveAgain();
  activityChanged(client, ["jobs"]);
  await store.refresh("summary");
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(2);
});

test("coalesces invalidations behind one request and refreshes only observed resources", async () => {
  const client = activityClient(),
    first = deferred<SessionJobsResponse>(),
    entered = deferred<void>();
  client.on("evener/thread/jobs/list", () => {
    entered.resolve();
    return callsTo(client, "evener/thread/jobs/list") === 1 ? first.promise : jobsFixture([jobFixture("shell-2")]);
  });
  const store = createOwnedStore(client);
  store.start();
  await activityState(store, () => store.getSnapshot().summary !== null);
  store.observe("jobs");
  await entered.promise;
  activityChanged(client, ["jobs", "delegates", "watches"]);
  activityChanged(client, ["jobs"]);
  first.resolve(jobsFixture());
  await activityState(
    store,
    () => store.getSnapshot().jobs.rows[0]?.jobId === "shell-2" && !store.getSnapshot().jobs.loading,
  );
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(2);
  expect(callsTo(client, "evener/thread/delegates/list")).toBe(0);
  await store.refresh("summary");
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(2);
});

test("merges keyset pages by identity while counts stay independent of loaded rows", async () => {
  const client = activityClient();
  client.on("evener/thread/jobs/list", ({ cursor }) =>
    cursor
      ? jobsFixture([jobFixture("shell-1", "completed"), jobFixture("shell-2")])
      : jobsFixture([jobFixture()], "page-2"),
  );
  const store = createOwnedStore(client);
  store.start();
  await activityState(store, () => store.getSnapshot().summary !== null);
  store.observe("jobs");
  await activityState(store, () => store.getSnapshot().jobs.hasMore);
  expect(store.getSnapshot().summary?.jobs.total).toBe(201);
  expect(store.getSnapshot().jobs).toMatchObject({ complete: false, hasMore: true });
  await store.loadMore("jobs");
  expect(store.getSnapshot().jobs.rows.map(({ jobId, status }) => [jobId, status])).toEqual([
    ["shell-1", "completed"],
    ["shell-2", "running"],
  ]);
  expect(store.getSnapshot().jobs).toMatchObject({ complete: true, hasMore: false });
  expect(client.calls.filter(({ method }) => method === "evener/thread/jobs/list").map(({ params }) => params)).toEqual(
    [
      { ref: activityRef, scope: "session" },
      { ref: activityRef, scope: "session", cursor: "page-2" },
    ],
  );
});

test("advances empty incomplete scan pages automatically without authoritative emptiness", async () => {
  const client = activityClient();
  client.on("evener/thread/jobs/list", ({ cursor }) =>
    cursor === "scan-2" ? jobsFixture() : jobsFixture([], "scan-2"),
  );
  const store = createOwnedStore(client);
  store.observe("jobs");
  await activityState(store, () => store.getSnapshot().jobs.complete);
  expect(store.getSnapshot().jobs.rows).toHaveLength(1);
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(2);
});

test("observed failure retains useful rows and retries through the 30 second cap", async () => {
  const client = activityClient(),
    store = createOwnedStore(client);
  const leave = store.observe("jobs");
  await activityState(store, () => store.getSnapshot().jobs.complete);
  client.on("evener/thread/jobs/list", () => {
    throw new Error("temporary network failure");
  });
  await store.refresh("jobs");
  expect(store.getSnapshot().jobs.rows[0]?.jobId).toBe("shell-1");
  for (const delay of [1000, 2000, 4000, 8000, 16000, 30000, 30000, 30000]) {
    const before = callsTo(client, "evener/thread/jobs/list");
    await vi.advanceTimersByTimeAsync(delay - 1);
    expect(callsTo(client, "evener/thread/jobs/list")).toBe(before);
    await vi.advanceTimersByTimeAsync(1);
    expect(callsTo(client, "evener/thread/jobs/list")).toBe(before + 1);
  }
  client.on("evener/thread/jobs/list", () => jobsFixture([jobFixture("recovered")]));
  await vi.advanceTimersByTimeAsync(30000);
  expect(store.getSnapshot().jobs).toMatchObject({ error: null, unavailable: false, complete: true });
  expect(store.getSnapshot().jobs.rows[0]?.jobId).toBe("recovered");
  leave();
});

test("one-shot loads do not acquire retry or invalidation demand", async () => {
  const client = activityClient(),
    store = createOwnedStore(client);
  await store.load("jobs");
  client.on("evener/thread/jobs/list", () => {
    throw new Error("temporary");
  });
  await store.load("jobs");
  activityChanged(client, ["jobs"]);
  await vi.advanceTimersByTimeAsync(120000);
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(2);
  expect(store.getSnapshot().jobs.rows).toHaveLength(1);
  expect(store.getSnapshot().jobs.error).toBeInstanceOf(Error);
});

test("a quiet-time sample cannot delay or undo a job settlement", async () => {
  const client = activityClient(),
    store = createOwnedStore(client),
    held = deferred<SessionJobsResponse>();
  store.observe("jobs");
  await store.settleForTests("jobs");
  const job = jobFixture();
  client.on("evener/thread/jobs/list", () => held.promise);
  const sample = store.sampleJobs(new Set([job.jobId]));
  await vi.advanceTimersByTimeAsync(0);
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(2);
  client.on("evener/thread/jobs/list", () => jobsFixture([jobFixture(job.jobId, "completed")]));
  activityChanged(client, ["jobs"]);
  await vi.advanceTimersByTimeAsync(0);
  expect(store.getSnapshot().jobs.rows[0]?.terminal).toBe(true);
  held.resolve(jobsFixture([job]));
  await sample;
  expect(store.getSnapshot().jobs.rows[0]?.terminal).toBe(true);
});

test("a stale sample cursor recovers through a fresh membership read", async () => {
  const client = activityClient(),
    store = createOwnedStore(client);
  client.on("evener/thread/jobs/list", ({ cursor }) =>
    cursor ? jobsFixture([jobFixture("live")]) : jobsFixture([jobFixture("first", "completed")], "older"),
  );
  store.observe("jobs");
  await store.settleForTests("jobs");
  await store.loadMore("jobs");
  const cursors: Array<string | undefined> = [];
  client.on("evener/thread/jobs/list", ({ cursor }) => {
    cursors.push(cursor);
    if (cursor) throw new WireError("stale", -32602, { evenerErrorInfo: "sessionActivityCursorStale" });
    return jobsFixture([jobFixture("replacement")], undefined, "epoch-2");
  });
  await store.sampleJobs(new Set(["live"]));
  await store.settleForTests("jobs");
  expect(cursors).toEqual(["older", undefined]);
  expect(store.getSnapshot().jobs.rows.map((job) => job.jobId)).toEqual(["replacement"]);
});

test("stale cursor restarts only that collection and keeps useful rows until root refresh", async () => {
  const client = activityClient(),
    refreshed = deferred<SessionJobsResponse>(),
    refreshing = deferred<void>();
  let roots = 0;
  client.on("evener/thread/jobs/list", ({ cursor }) => {
    if (cursor) throw new WireError("stale", -32602, { evenerErrorInfo: "sessionActivityCursorStale" });
    if (++roots === 1) return jobsFixture([jobFixture()], "old-page");
    refreshing.resolve();
    return refreshed.promise;
  });
  const store = createOwnedStore(client);
  store.start();
  await activityState(store, () => store.getSnapshot().summary !== null);
  store.observe("jobs");
  await activityState(store, () => store.getSnapshot().jobs.hasMore);
  const more = store.loadMore("jobs");
  await refreshing.promise;
  expect(store.getSnapshot().jobs.rows[0]?.jobId).toBe("shell-1");
  refreshed.resolve(jobsFixture([jobFixture("new-root")], undefined, "epoch-2"));
  await more;
  expect(store.getSnapshot().jobs.rows.map((row) => row.jobId)).toEqual(["new-root"]);
  expect(callsTo(client, "evener/thread/activity/read")).toBe(1);
});

test("partial issues preserve successful rows and retry while observed", async () => {
  const client = activityClient();
  client.on("evener/thread/jobs/list", () => ({
    ...jobsFixture(),
    page: { complete: false, issues: [{ ref: "remote:child", code: "unavailable" }] },
  }));
  const store = createOwnedStore(client);
  store.observe("jobs");
  await activityState(store, () => !store.getSnapshot().jobs.loading && store.getSnapshot().jobs.issues.length > 0);
  expect(store.getSnapshot().jobs).toMatchObject({ complete: false, hasMore: false, unavailable: false });
  expect(store.getSnapshot().jobs.rows).toHaveLength(1);
  client.on("evener/thread/jobs/list", () => jobsFixture([jobFixture("recovered")]));
  await vi.advanceTimersByTimeAsync(1000);
  expect(store.getSnapshot().jobs).toMatchObject({ complete: true, issues: [] });
  expect(store.getSnapshot().jobs.rows[0]?.jobId).toBe("recovered");
});

test.each([
  new WireError("bad cursor", -32602, { evenerErrorInfo: "invalidParams" }),
  new WireError("unsupported", -32601, { evenerErrorInfo: "methodNotFound" }),
  new WireError("deleted", -32602, { evenerErrorInfo: "resourceNotFound" }),
  new WireError("deleted target", -32000, { evenerErrorInfo: "sessionUnavailable", mutationOutcome: "targetDeleted" }),
])("permanent errors never spin on reconnect", async (error) => {
  const client = activityClient();
  client.on("evener/thread/jobs/list", () => {
    throw error;
  });
  const store = createOwnedStore(client);
  store.observe("jobs");
  await activityState(store, () => store.getSnapshot().jobs.permanent);
  await vi.advanceTimersByTimeAsync(120000);
  client.emitStateChange("reconnecting");
  client.emitReady();
  await store.refresh("summary");
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(1);
  expect(store.getSnapshot().jobs.error).toBe(error);
});

test("reconnect and explicit refresh wake pending retries", async () => {
  const client = activityClient();
  client.on("evener/thread/jobs/list", () => {
    throw new Error("offline");
  });
  const store = createOwnedStore(client);
  store.observe("jobs");
  await activityState(store, () => store.getSnapshot().jobs.error !== null);
  client.on("evener/thread/jobs/list", () => jobsFixture([jobFixture("reconnected")]));
  client.emitStateChange("reconnecting");
  client.emitReady();
  await activityState(store, () => store.getSnapshot().jobs.rows[0]?.jobId === "reconnected");
  expect(callsTo(client, "thread/read")).toBe(2);
  client.on("evener/thread/jobs/list", () => {
    throw new Error("again");
  });
  await store.refresh("jobs");
  client.on("evener/thread/jobs/list", () => jobsFixture([jobFixture("explicit")]));
  await store.refresh("jobs");
  expect(store.getSnapshot().jobs.rows[0]?.jobId).toBe("explicit");
  await vi.advanceTimersByTimeAsync(120000);
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(4);
});

test("session invalidation checks affected owner while subtree accepts routed descendants", async () => {
  const client = activityClient();
  client.on("evener/thread/delegates/list", ({ scope }) => ({
    context: activityContext(),
    scope: scope ?? "session",
    page: { complete: true, issues: [] },
    delegates: [delegateFixture()],
  }));
  const own = createOwnedStore(client),
    subtree = createOwnedStore(client, "subtree");
  own.start();
  subtree.start();
  own.observe("delegates");
  subtree.observe("delegates");
  await activityState(own, () => own.getSnapshot().delegates.complete && own.getSnapshot().summary !== null);
  await activityState(
    subtree,
    () => subtree.getSnapshot().delegates.complete && subtree.getSnapshot().summary !== null,
  );
  const before = callsTo(client, "evener/thread/delegates/list");
  activityChanged(client, ["delegates"], "descendant");
  await activityState(
    subtree,
    () => callsTo(client, "evener/thread/delegates/list") === before + 1 && !subtree.getSnapshot().delegates.loading,
  );
  expect(callsTo(client, "evener/thread/delegates/list")).toBe(before + 1);
  activityChanged(client, ["delegates"], "session", "remote:unrelated");
  await own.refresh("summary");
  expect(callsTo(client, "evener/thread/delegates/list")).toBe(before + 1);
});

test("disposal ignores late old-client results when scope changes", async () => {
  const oldClient = activityClient(),
    late = deferred<SessionJobsResponse>(),
    entered = deferred<void>();
  oldClient.on("evener/thread/jobs/list", () => {
    entered.resolve();
    return late.promise;
  });
  const oldStore = createOwnedStore(oldClient);
  oldStore.observe("jobs");
  await entered.promise;
  oldStore.dispose();
  const oldSnapshot = oldStore.getSnapshot();
  const freshClient = activityClient();
  freshClient.on("evener/thread/jobs/list", () => ({ ...jobsFixture([jobFixture("new-scope")]), scope: "subtree" }));
  const fresh = createOwnedStore(freshClient, "subtree");
  await fresh.load("jobs");
  late.resolve(jobsFixture([jobFixture("obsolete")]));
  await late.promise;
  await vi.advanceTimersByTimeAsync(120000);
  expect(oldStore.getSnapshot()).toBe(oldSnapshot);
  expect(fresh.getSnapshot().jobs.rows[0]?.jobId).toBe("new-scope");
  expect(callsTo(oldClient, "evener/thread/jobs/list")).toBe(1);
});

test("a page from a different epoch is never grafted into retained rows", async () => {
  const client = activityClient();
  let roots = 0;
  client.on("evener/thread/jobs/list", ({ cursor }) =>
    cursor
      ? jobsFixture([jobFixture("wrong-page")], undefined, "epoch-2")
      : ++roots === 1
        ? jobsFixture([jobFixture()], "page-2")
        : jobsFixture([jobFixture("fresh-root")], undefined, "epoch-2"),
  );
  const store = createOwnedStore(client);
  store.observe("jobs");
  await activityState(store, () => store.getSnapshot().jobs.hasMore);
  await store.loadMore("jobs");
  expect(store.getSnapshot().jobs.rows.map(({ jobId }) => jobId)).toEqual(["fresh-root"]);
});

test("pending ancestry uses bounded paced progress without error backoff", async () => {
  const client = activityClient();
  client.on("evener/thread/activity/read", () => ({
    ...summaryFixture(),
    context: { ...activityContext(), ancestryKnown: callsTo(client, "evener/thread/activity/read") >= 4 },
  }));
  const store = createOwnedStore(client);
  store.start();
  await activityState(store, () => store.getSnapshot().summary !== null);
  expect(store.getSnapshot().context?.ancestryKnown).toBe(false);
  expect(store.getSnapshot().summaryState.error).toBeNull();
  await vi.advanceTimersByTimeAsync(300);
  expect(store.getSnapshot().context?.ancestryKnown).toBe(true);
  expect(callsTo(client, "evener/thread/activity/read")).toBe(4);
  await vi.advanceTimersByTimeAsync(30000);
  expect(callsTo(client, "evener/thread/activity/read")).toBe(4);
});

test("releasing pre-ready collection demand prevents a late read", async () => {
  const client = activityClient("connecting"),
    store = createOwnedStore(client);
  const release = store.observe("jobs");
  expect(store.getSnapshot().jobs.pending).toBe(true);
  release();
  client.emitReady();
  await store.refresh("summary");
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(0);
});

test("transient page failure retries its cursor and preserves loaded membership", async () => {
  const client = activityClient();
  let pageAttempts = 0;
  client.on("evener/thread/jobs/list", ({ cursor }) => {
    if (!cursor) return jobsFixture([jobFixture("page-1")], "page-2");
    if (++pageAttempts === 1) throw new Error("page connection lost");
    return jobsFixture([jobFixture("page-2")]);
  });
  const store = createOwnedStore(client);
  store.observe("jobs");
  await activityState(store, () => store.getSnapshot().jobs.hasMore);
  await store.loadMore("jobs");
  expect(store.getSnapshot().jobs.rows.map((row) => row.jobId)).toEqual(["page-1"]);
  await vi.advanceTimersByTimeAsync(1000);
  expect(store.getSnapshot().jobs.rows.map((row) => row.jobId)).toEqual(["page-1", "page-2"]);
  expect(client.calls.filter((call) => call.method === "evener/thread/jobs/list").map((call) => call.params)).toEqual([
    { ref: activityRef, scope: "session" },
    { ref: activityRef, scope: "session", cursor: "page-2" },
    { ref: activityRef, scope: "session", cursor: "page-2" },
  ]);
});

test("existing missing-thread subscription refusal is permanent", async () => {
  const client = activityClient();
  client.on("thread/read", () => {
    throw new WireError("thread not found: session", -32012, { evenerErrorInfo: "sessionUnavailable" });
  });
  const store = createOwnedStore(client);
  store.observe("jobs");
  await activityState(store, () => store.getSnapshot().jobs.error !== null);
  expect(store.getSnapshot().jobs).toMatchObject({ permanent: true, unavailable: true });
  await vi.advanceTimersByTimeAsync(120000);
  expect(callsTo(client, "thread/read")).toBe(1);
});

test("observed unknown counts refresh after bounded collection progress without starting scans", async () => {
  const client = activityClient();
  let reconstructed = false;
  client.on("evener/thread/activity/read", () => ({
    ...summaryFixture(),
    jobs: { known: reconstructed, total: reconstructed ? 321 : 0, active: 0, failed: 0, completed: 0 },
  }));
  client.on("evener/thread/jobs/list", ({ cursor }) => {
    if (!cursor) return jobsFixture([jobFixture("first")], "next");
    reconstructed = true;
    return jobsFixture([jobFixture("last")]);
  });
  const store = createOwnedStore(client);
  store.start();
  await activityState(store, () => store.getSnapshot().summary !== null);
  expect(store.getSnapshot().context?.ancestryKnown).toBe(true);
  await vi.advanceTimersByTimeAsync(30000);
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(0);
  expect(callsTo(client, "evener/thread/activity/read")).toBe(1);
  store.observe("jobs");
  await activityState(store, () => store.getSnapshot().jobs.hasMore && !store.getSnapshot().jobs.loading);
  await vi.advanceTimersByTimeAsync(100);
  expect(callsTo(client, "evener/thread/activity/read")).toBe(2);
  expect(store.getSnapshot().summary?.jobs.known).toBe(false);
  expect(store.getSnapshot().jobs.complete).toBe(false);
  await vi.advanceTimersByTimeAsync(30000);
  expect(callsTo(client, "evener/thread/activity/read")).toBe(2);
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(1);
  await store.loadMore("jobs");
  await vi.advanceTimersByTimeAsync(100);
  expect(store.getSnapshot().summary?.jobs).toMatchObject({ known: true, total: 321 });
  expect(store.getSnapshot().jobs.rows).toHaveLength(2);
  expect(callsTo(client, "evener/thread/activity/read")).toBe(3);
  await vi.advanceTimersByTimeAsync(30000);
  expect(callsTo(client, "evener/thread/activity/read")).toBe(3);

  const unobserved = createOwnedStore(client);
  await unobserved.load("jobs");
  await unobserved.loadMore("jobs");
  await vi.advanceTimersByTimeAsync(30000);
  expect(callsTo(client, "evener/thread/activity/read")).toBe(3);
});

// The saved session that answers after a daemon died has no count of its own
// until a list read builds it, and the list it serves is as complete as the one
// already shown.
test("a list read again from a replaced source refreshes the count it warmed", async () => {
  const client = activityClient();
  const store = createOwnedStore(client);
  let epoch = "live";
  let warmed = true;
  client.on("evener/thread/activity/read", () => ({
    ...summaryFixture(),
    context: activityContext(epoch),
    delegates: { known: warmed, total: 0, active: 0, failed: 0, completed: 0 },
  }));
  client.on("evener/thread/delegates/list", () => {
    warmed = true;
    return {
      context: activityContext(epoch),
      scope: "session",
      delegates: [],
      page: { complete: true, issues: [] },
    };
  });
  store.start();
  store.observe("delegates");
  await vi.advanceTimersByTimeAsync(1000);
  expect(store.getSnapshot().summary?.delegates.known).toBe(true);
  expect(store.getSnapshot().delegates.complete).toBe(true);

  epoch = "retained";
  warmed = false;
  client.emitNotification({ method: "evener/thread/resync", params: { threadId: "session", ref: activityRef } });
  await vi.advanceTimersByTimeAsync(1000);
  expect(store.getSnapshot().summary?.context.epoch).toBe("retained");
  expect(store.getSnapshot().summary?.delegates.known).toBe(true);
  const reads = callsTo(client, "evener/thread/activity/read");
  await vi.advanceTimersByTimeAsync(30000);
  expect(callsTo(client, "evener/thread/activity/read")).toBe(reads);
});

test("a count answered before a list warmed it is read again when the answer arrives after the list", async () => {
  const client = activityClient();
  const early = deferred<SessionActivitySummary>();
  const known = (value: boolean): SessionActivitySummary => ({
    ...summaryFixture(),
    delegates: { known: value, total: value ? 1 : 0, active: 0, failed: 0, completed: value ? 1 : 0 },
  });
  client.on("evener/thread/activity/read", () => early.promise);
  const store = createOwnedStore(client);
  store.start();
  store.observe("delegates");
  await activityState(store, () => store.getSnapshot().delegates.complete);
  client.on("evener/thread/activity/read", () => known(true));
  early.resolve(known(false));
  await vi.advanceTimersByTimeAsync(1000);
  expect(store.getSnapshot().summary?.delegates).toMatchObject({ known: true, total: 1 });
  expect(callsTo(client, "evener/thread/activity/read")).toBe(2);
});

/** A session without subagents or jobs whose daemon can exit: the live source
 * counts its subagents, and the saved one that replaces it counts a collection
 * only once a list read has built it. */
function exitingSession() {
  const client = activityClient();
  const listed = new Set<"delegates" | "jobs">();
  const source = {
    epoch: "live",
    known: (name: "delegates" | "jobs") => source.epoch === "live" || listed.has(name),
    exit: () => {
      source.epoch = "retained";
      listed.clear();
    },
    summary: (): SessionActivitySummary => ({
      ...summaryFixture("subtree"),
      context: activityContext(source.epoch),
      delegates: { known: source.known("delegates"), total: 0, active: 0, failed: 0, completed: 0 },
      jobs: { known: source.known("jobs"), total: 0, active: 0, failed: 0, completed: 0 },
    }),
  };
  client.on("evener/thread/activity/read", () => source.summary());
  client.on("evener/thread/delegates/list", () => {
    listed.add("delegates");
    return {
      context: activityContext(source.epoch),
      scope: "subtree",
      delegates: [],
      page: { complete: true, issues: [] },
    };
  });
  client.on("evener/thread/jobs/list", () => {
    listed.add("jobs");
    return { ...jobsFixture([], undefined, source.epoch), scope: "subtree" };
  });
  return { client, source };
}
const missingThread = () =>
  new WireError("thread not found: session", -32012, { evenerErrorInfo: "sessionUnavailable" });

test("lists served after a refused summary read the counts again", async () => {
  const { client, source } = exitingSession();
  const store = createOwnedStore(client, "subtree");
  store.start();
  await activityState(store, () => store.getSnapshot().summary !== null);

  client.emitStateChange("reconnecting");
  source.exit();
  client.on("evener/thread/activity/read", () => {
    throw missingThread();
  });
  client.emitReady();
  await vi.advanceTimersByTimeAsync(30000);
  expect(store.getSnapshot()).toMatchObject({ summary: null, summaryState: { permanent: true } });

  client.on("evener/thread/activity/read", () => source.summary());
  store.observe("delegates");
  store.observe("jobs");
  await vi.advanceTimersByTimeAsync(1000);
  expect(store.getSnapshot()).toMatchObject({
    delegates: { complete: true },
    jobs: { complete: true },
    summary: { context: { epoch: "retained" }, delegates: { known: true, total: 0 }, jobs: { known: true, total: 0 } },
    summaryState: { permanent: false, error: null },
  });
  const reads = callsTo(client, "evener/thread/activity/read");
  await vi.advanceTimersByTimeAsync(30000);
  expect(callsTo(client, "evener/thread/activity/read")).toBe(reads);
});

test("a summary refused after a list was served is asked for once more", async () => {
  const { client, source } = exitingSession();
  const early = deferred<SessionActivitySummary>();
  client.on("evener/thread/activity/read", () => early.promise);
  const store = createOwnedStore(client, "subtree");
  store.start();
  store.observe("jobs");
  await activityState(store, () => store.getSnapshot().jobs.complete);
  client.on("evener/thread/activity/read", () => source.summary());
  early.reject(missingThread());
  await vi.advanceTimersByTimeAsync(1000);
  expect(store.getSnapshot().summary?.jobs.known).toBe(true);
  expect(callsTo(client, "evener/thread/activity/read")).toBe(2);
});

test.each([
  ["refused", missingThread(), 2],
  ["unsupported", new WireError("method not found", -32601, { evenerErrorInfo: "methodNotFound" }), 1],
])("a summary that stays %s is not read endlessly beside a served list", async (_name, error, reads) => {
  const { client } = exitingSession();
  client.on("evener/thread/activity/read", () => {
    throw error;
  });
  const store = createOwnedStore(client, "subtree");
  store.start();
  store.observe("delegates");
  await activityState(store, () => store.getSnapshot().summaryState.permanent);
  store.observe("jobs");
  await vi.advanceTimersByTimeAsync(120000);
  expect(callsTo(client, "evener/thread/activity/read")).toBe(reads);
  // The agents are read when they are observed and after the first refusal.
  expect(callsTo(client, "evener/thread/delegates/list")).toBe(2);
  expect(store.getSnapshot()).toMatchObject({
    delegates: { complete: true },
    jobs: { complete: true },
    summaryState: { permanent: true },
  });
});

test("agents whose change was left to a summary that stays refused are read again", async () => {
  const { client } = exitingSession();
  const context = { ...activityContext("live"), reportPreview: true };
  client.on("evener/thread/activity/read", () => {
    throw missingThread();
  });
  client.on("evener/thread/delegates/list", () => ({
    context,
    scope: "subtree",
    delegates: [],
    page: { complete: true, issues: [] },
  }));
  client.on("evener/thread/jobs/list", () => ({ ...jobsFixture([]), context, scope: "subtree" }));
  const store = createOwnedStore(client, "subtree");
  store.start();
  store.observe("delegates");
  await vi.advanceTimersByTimeAsync(1000);
  expect(store.getSnapshot().summaryState.permanent).toBe(true);
  const agentReads = callsTo(client, "evener/thread/delegates/list");

  const again = deferred<SessionActivitySummary>();
  client.on("evener/thread/activity/read", () => again.promise);
  store.observe("jobs");
  await vi.advanceTimersByTimeAsync(100);
  expect(store.getSnapshot().summaryState.loading).toBe(true);
  activityChanged(client, ["summary", "delegates"]);
  await vi.advanceTimersByTimeAsync(0);
  expect(callsTo(client, "evener/thread/delegates/list")).toBe(agentReads);
  client.on("evener/thread/activity/read", () => {
    throw missingThread();
  });
  again.reject(missingThread());
  await vi.advanceTimersByTimeAsync(120000);
  expect(callsTo(client, "evener/thread/delegates/list")).toBe(agentReads + 1);
  expect(store.getSnapshot().summaryState.permanent).toBe(true);
});

/** What the hub answers a subscribing read while it cannot reach the daemon. */
const unverifiedOwner = () =>
  new WireError("daemon ownership unverified", -32014, { evenerErrorInfo: "actionUnavailable" });

/** A store whose loaded lists and summary were all refused on reconnect,
 * because the read that subscribes to the session was. */
async function refusedSubscription() {
  const { client } = exitingSession();
  client.on("evener/thread/jobs/list", () => ({ ...jobsFixture([jobFixture()], undefined, "live"), scope: "subtree" }));
  const store = createOwnedStore(client, "subtree");
  const transcript = acquireThreadSubscription(client, activityRef);
  store.start();
  const releaseJobs = store.observe("jobs");
  store.observe("delegates");
  await activityState(store, () => store.getSnapshot().jobs.complete && store.getSnapshot().delegates.complete);
  await vi.advanceTimersByTimeAsync(1000);
  client.emitStateChange("reconnecting");
  client.on("thread/read", () => {
    throw unverifiedOwner();
  });
  client.emitReady();
  await vi.advanceTimersByTimeAsync(30000);
  expect(store.getSnapshot()).toMatchObject({
    summaryState: { permanent: true },
    delegates: { permanent: true },
    jobs: { permanent: true, rows: [{ jobId: "shell-1" }] },
  });
  client.calls.length = 0;
  const subscribe = () => {
    client.on("thread/read", () => threadFixture());
    return transcript.read({ includeTurns: false });
  };
  return { client, store, releaseJobs, subscribe };
}

test("another reader's subscription asks once for everything the refused one parked", async () => {
  const { client, store, subscribe } = await refusedSubscription();
  await subscribe();
  await vi.advanceTimersByTimeAsync(1000);
  expect(store.getSnapshot()).toMatchObject({
    summary: { jobs: { known: true } },
    summaryState: { permanent: false, error: null },
    delegates: { complete: true, permanent: false, unavailable: false, error: null },
    jobs: { complete: true, permanent: false, unavailable: false, error: null, rows: [{ jobId: "shell-1" }] },
  });
  await vi.advanceTimersByTimeAsync(120000);
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(1);
  expect(callsTo(client, "evener/thread/delegates/list")).toBe(1);
  expect(callsTo(client, "evener/thread/activity/read")).toBe(1);
});

test("a refused subscription is not sent again by the lists served before it", async () => {
  const { client } = await refusedSubscription();
  await vi.advanceTimersByTimeAsync(30000);
  expect(callsTo(client, "thread/read")).toBe(0);
});

test("a list closed before the subscription recovered is read when it opens again", async () => {
  const { client, store, releaseJobs, subscribe } = await refusedSubscription();
  releaseJobs();
  await subscribe();
  await vi.advanceTimersByTimeAsync(1000);
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(0);
  store.observe("jobs");
  await vi.advanceTimersByTimeAsync(1000);
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(1);
  expect(store.getSnapshot().jobs).toMatchObject({ complete: true, permanent: false });
});

test.each([
  ["unsupported", new WireError("method not found", -32601, { evenerErrorInfo: "methodNotFound" })],
  ["without a source", missingThread()],
])("a list that is itself %s is not asked for again by later subscriptions", async (_name, error) => {
  const { client, store, subscribe } = await refusedSubscription();
  client.on("evener/thread/jobs/list", () => {
    throw error;
  });
  await subscribe();
  await vi.advanceTimersByTimeAsync(120000);
  expect(store.getSnapshot().jobs).toMatchObject({ permanent: true, error });
  client.emitStateChange("reconnecting");
  client.emitReady();
  await subscribe();
  await vi.advanceTimersByTimeAsync(120000);
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(1);
  expect(store.getSnapshot().delegates).toMatchObject({ complete: true, permanent: false });
});

test("a refusal that lands after a newer read subscribed parks nothing", async () => {
  const client = activityClient(),
    superseded = deferred<ThreadReadResponse>();
  client.on("thread/read", () => superseded.promise);
  const transcript = acquireThreadSubscription(client, activityRef),
    store = createOwnedStore(client);
  store.start();
  store.observe("jobs");
  await vi.advanceTimersByTimeAsync(0);
  transcript.retirePendingAcquisition();
  client.on("thread/read", () => threadFixture());
  await transcript.read({ includeTurns: false });
  superseded.reject(unverifiedOwner());
  await vi.advanceTimersByTimeAsync(1000);
  expect(store.getSnapshot().jobs).toMatchObject({ complete: true, permanent: false });
  expect(store.getSnapshot().summary).not.toBeNull();
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(1);
});

test("a list from a replacement source retires counts the replaced one knew", async () => {
  const { client, source } = exitingSession();
  const store = createOwnedStore(client, "subtree");
  store.start();
  await activityState(store, () => store.getSnapshot().summary !== null);
  expect(store.getSnapshot().summary?.jobs.known).toBe(true);
  source.exit();
  store.observe("jobs");
  await vi.advanceTimersByTimeAsync(1000);
  expect(store.getSnapshot().summary).toMatchObject({ context: { epoch: "retained" }, jobs: { known: true } });
  const reads = callsTo(client, "evener/thread/activity/read");
  await vi.advanceTimersByTimeAsync(30000);
  expect(callsTo(client, "evener/thread/activity/read")).toBe(reads);
});

test("a replaced source's summary answered after the replacement's list is read again", async () => {
  const { client, source } = exitingSession();
  const early = deferred<SessionActivitySummary>();
  const replaced = source.summary();
  client.on("evener/thread/activity/read", () => early.promise);
  const store = createOwnedStore(client, "subtree");
  store.start();
  await vi.advanceTimersByTimeAsync(0);
  source.exit();
  store.observe("jobs");
  await activityState(store, () => store.getSnapshot().jobs.complete);
  client.on("evener/thread/activity/read", () => source.summary());
  early.resolve(replaced);
  await vi.advanceTimersByTimeAsync(1000);
  expect(store.getSnapshot().summary?.context.epoch).toBe("retained");
  expect(callsTo(client, "evener/thread/activity/read")).toBe(2);
});

test("rapid delegate pages keep the first warm count deadline", async () => {
  const client = activityClient();
  const store = createOwnedStore(client);
  store.start();
  await activityState(store, () => store.getSnapshot().summary !== null);
  client.on("evener/thread/activity/read", () => ({
    ...summaryFixture(),
    delegates: { known: true, total: 3, active: 0, failed: 0, completed: 3 },
    activeDelegatePrefix: 0,
  }));
  client.on("evener/thread/delegates/list", ({ cursor }) => ({
    context: activityContext(),
    scope: "session",
    delegates: [delegateFixture(cursor ?? "first")],
    page: { complete: false, nextCursor: cursor ? "third" : "second", issues: [] },
  }));
  await store.load("delegates");
  await vi.advanceTimersByTimeAsync(20);
  await store.loadMore("delegates");
  expect(store.getSnapshot().delegates.rows).toHaveLength(2);
  await vi.advanceTimersByTimeAsync(80);
  expect(store.getSnapshot().summary?.activeDelegatePrefix).toBe(0);
  await vi.advanceTimersByTimeAsync(100);
  expect(callsTo(client, "evener/thread/activity/read")).toBe(2);
});

test("summary-only warm recovery polls typed demand without collection scans and stops on release", async () => {
  const client = activityClient();
  let recovering = true;
  client.on("evener/thread/activity/read", () => ({
    ...summaryFixture(),
    refreshPending: recovering,
    jobs: { known: !recovering, total: recovering ? 0 : 6, active: recovering ? 0 : 2, failed: 1, completed: 3 },
  }));
  const store = createOwnedStore(client);
  store.start();
  await activityState(store, () => store.getSnapshot().summary !== null);
  expect(store.getSnapshot().summaryState.pending).toBe(true);
  await vi.advanceTimersByTimeAsync(100);
  expect(callsTo(client, "evener/thread/activity/read")).toBe(2);
  recovering = false;
  await vi.advanceTimersByTimeAsync(100);
  expect(store.getSnapshot().summary?.jobs).toMatchObject({ known: true, active: 2, total: 6 });
  expect(store.getSnapshot().summaryState.pending).toBe(false);
  await vi.advanceTimersByTimeAsync(1000);
  expect(callsTo(client, "evener/thread/activity/read")).toBe(3);
  recovering = true;
  await store.refresh("summary");
  store.dispose();
  await vi.advanceTimersByTimeAsync(1000);
  expect(callsTo(client, "evener/thread/activity/read")).toBe(4);
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(0);
  expect(callsTo(client, "evener/thread/watches/list")).toBe(0);
});

test("automatic warm summary failure revokes count trust but preserves context and collection rows", async () => {
  const client = activityClient();
  const store = createOwnedStore(client);
  store.start();
  await activityState(store, () => store.getSnapshot().summary !== null);
  await store.load("jobs");
  const rows = store.getSnapshot().jobs.rows;
  const context = store.getSnapshot().context;
  client.on("evener/thread/activity/read", () => {
    throw new WireError("source unavailable", -32003, {
      evenerErrorInfo: "actionUnavailable",
      retryDisposition: "automatic",
    });
  });
  await store.refresh("summary");
  expect(store.getSnapshot().summary).toBeNull();
  expect(store.getSnapshot().context).toEqual(context);
  expect(store.getSnapshot().jobs.rows).toBe(rows);
  expect(store.getSnapshot().summaryState.permanent).toBe(false);
  client.on("evener/thread/activity/read", () => summaryFixture());
  await vi.advanceTimersByTimeAsync(1000);
  expect(store.getSnapshot().summary?.jobs.known).toBe(true);
});

test("warm summary polling pauses offline and resumes through the existing ready owner", async () => {
  const client = activityClient();
  client.on("evener/thread/activity/read", () => ({ ...summaryFixture(), refreshPending: true }));
  const store = createOwnedStore(client);
  store.start();
  await activityState(store, () => store.getSnapshot().summary !== null);
  client.emitStateChange("reconnecting");
  await vi.advanceTimersByTimeAsync(1000);
  expect(callsTo(client, "evener/thread/activity/read")).toBe(1);
  client.on("evener/thread/activity/read", () => summaryFixture());
  client.emitReady();
  await activityState(
    store,
    () => callsTo(client, "evener/thread/activity/read") === 2 && !store.getSnapshot().summaryState.pending,
  );
  await vi.advanceTimersByTimeAsync(1000);
  expect(callsTo(client, "evener/thread/activity/read")).toBe(2);
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(0);
  expect(callsTo(client, "evener/thread/watches/list")).toBe(0);
});

test("summary failure publication is atomic and cannot publish or retry across subscriber resync", async () => {
  const client = activityClient();
  const store = createOwnedStore(client);
  store.start();
  await activityState(store, () => store.getSnapshot().summary !== null);
  await store.load("jobs");
  const rows = store.getSnapshot().jobs.rows;
  const context = store.getSnapshot().context;
  const error = new WireError("old source failed", -32014, {
    evenerErrorInfo: "actionUnavailable",
    retryDisposition: "automatic",
  });
  const entered = deferred<void>();
  const next = deferred<SessionActivitySummary>();
  let reads = 0;
  client.on("evener/thread/activity/read", () => {
    if (++reads === 1) throw error;
    entered.resolve();
    return next.promise;
  });
  let resynced = false;
  const clearedErrors: unknown[] = [],
    postFenceErrors: unknown[] = [];
  store.subscribe(() => {
    const state = store.getSnapshot();
    if (!resynced && state.summary === null) {
      clearedErrors.push(state.summaryState.error);
      resynced = true;
      client.emitNotification({ method: "evener/thread/resync", params: { ref: activityRef, threadId: "session" } });
    } else if (resynced) postFenceErrors.push(state.summaryState.error);
  });
  const refresh = store.refresh("summary");
  await entered.promise;
  next.resolve(summaryFixture());
  await refresh;
  expect(clearedErrors).toEqual([error]);
  expect(postFenceErrors).not.toContain(error);
  expect(store.getSnapshot().context).toEqual(context);
  expect(store.getSnapshot().jobs.rows).toBe(rows);
  await vi.advanceTimersByTimeAsync(1000);
  expect(reads).toBe(2);
});

test("warm summary publication cannot install an old poll across subscriber resync", async () => {
  const client = activityClient();
  const store = createOwnedStore(client);
  store.start();
  await activityState(store, () => store.getSnapshot().summary !== null);
  let reads = 0;
  client.on("evener/thread/activity/read", () => ({ ...summaryFixture(), refreshPending: ++reads === 1 }));
  let resynced = false;
  store.subscribe(() => {
    if (!resynced && store.getSnapshot().summary?.refreshPending) {
      resynced = true;
      client.emitNotification({ method: "evener/thread/resync", params: { ref: activityRef, threadId: "session" } });
    }
  });
  await store.refresh("summary");
  expect(resynced).toBe(true);
  expect(store.getSnapshot().summaryState.pending).toBe(false);
  expect(reads).toBe(2);
  await vi.advanceTimersByTimeAsync(100);
  expect(reads).toBe(2);
});

test.each(["failure", "warm success"])(
  "subscriber disposal during summary %s preserves its atomic publication and stops recovery",
  async (result) => {
    const client = activityClient();
    const store = createOwnedStore(client);
    store.start();
    await activityState(store, () => store.getSnapshot().summary !== null);
    await store.load("jobs");
    const rows = store.getSnapshot().jobs.rows;
    const context = store.getSnapshot().context;
    const error = new WireError("source failed", -32014, {
      evenerErrorInfo: "actionUnavailable",
      retryDisposition: "automatic",
    });
    client.on("evener/thread/activity/read", () => {
      if (result === "failure") throw error;
      return { ...summaryFixture(), refreshPending: true };
    });
    let disposed = false;
    store.subscribe(() => {
      const state = store.getSnapshot();
      if (state.summary === null || state.summary.refreshPending) {
        disposed = true;
        store.dispose();
      }
    });
    await store.refresh("summary");
    expect(disposed).toBe(true);
    expect(store.getSnapshot().summaryState.error).toBe(result === "failure" ? error : null);
    expect(store.getSnapshot().context).toEqual(context);
    expect(store.getSnapshot().jobs.rows).toBe(rows);
    await vi.advanceTimersByTimeAsync(1000);
    expect(callsTo(client, "evener/thread/activity/read")).toBe(2);
  },
);

test("alias resync fences delayed pre-clear summary and collection replies", async () => {
  const client = activityClient();
  const oldSummary = deferred<SessionActivitySummary>(),
    newSummary = deferred<SessionActivitySummary>();
  const oldDelegates = deferred<SessionDelegatesResponse>(),
    newDelegates = deferred<SessionDelegatesResponse>();
  const entered = deferred<void>(),
    summaryEntered = deferred<void>(),
    delegatesEntered = deferred<void>();
  let summaryReads = 0,
    delegateReads = 0;
  client.on("evener/thread/activity/read", () => {
    if (++summaryReads === 1) return oldSummary.promise;
    summaryEntered.resolve();
    return newSummary.promise;
  });
  client.on("evener/thread/delegates/list", () => {
    delegateReads += 1;
    entered.resolve();
    if (delegateReads === 1) return oldDelegates.promise;
    delegatesEntered.resolve();
    return newDelegates.promise;
  });
  const ref = "remote:workspace";
  const store = new SessionActivityStore(client, ref);
  trackOwnedStore(store);
  store.start();
  store.observe("delegates");
  await entered.promise;
  client.emitNotification({ method: "evener/thread/resync", params: { ref, threadId: "new-session" } });
  oldSummary.resolve(summaryFixture());
  oldDelegates.resolve({
    context: activityContext(),
    scope: "session",
    delegates: [{ ...delegateFixture(), type: "delegate" }],
    page: { complete: true, issues: [] },
  });
  await Promise.all([summaryEntered.promise, delegatesEntered.promise]);
  expect(summaryReads).toBe(2);
  expect(delegateReads).toBe(2);
  expect(store.getSnapshot().summary).toBeNull();
  expect(store.getSnapshot().delegates.rows).toHaveLength(0);
  expect(store.getSnapshot().summaryState.loading).toBe(true);
  const context = { ...activityContext(), sessionId: "new-session", ref: "remote:new", epoch: "new-epoch" };
  newSummary.resolve({ ...summaryFixture(), context });
  newDelegates.resolve({ context, scope: "session", delegates: [], page: { complete: true, issues: [] } });
  await activityState(
    store,
    () =>
      store.getSnapshot().context?.sessionId === "new-session" &&
      !store.getSnapshot().summaryState.loading &&
      !store.getSnapshot().delegates.loading,
  );
  expect(store.getSnapshot().ref).toBe(ref);
  expect(callsTo(client, "thread/read")).toBe(1);
  expect(callsTo(client, "thread/unsubscribe")).toBe(0);
});

test.each(["replacement-job", "shell-1"])(
  "replacement identity retires prior rows, cursors and counts before %s arrives",
  async (replacementJobID) => {
    const client = activityClient(),
      store = createOwnedStore(client);
    client.on("evener/thread/delegates/list", () => ({
      context: activityContext(),
      scope: "session",
      delegates: [{ ...delegateFixture(), type: "delegate" }],
      page: { complete: true, issues: [] },
    }));
    client.on("evener/thread/jobs/list", () => ({
      ...jobsFixture([jobFixture()], "old-cursor"),
      page: { complete: false, nextCursor: "old-cursor", issues: [{ ref: activityRef, code: "sourceUnavailable" }] },
    }));
    store.start();
    store.observe("delegates");
    store.observe("jobs");
    await activityState(
      store,
      () =>
        store.getSnapshot().delegates.complete &&
        store.getSnapshot().jobs.hasMore &&
        store.getSnapshot().summary !== null,
    );
    const context = { ...activityContext(), sessionId: "replacement", ref: "remote:new", epoch: "opaque-new" };
    const pending = deferred<SessionDelegatesResponse>(),
      jobs = deferred<SessionJobsResponse>();
    client.on("evener/thread/activity/read", () => ({ ...summaryFixture(), context }));
    client.on("evener/thread/delegates/list", () => pending.promise);
    client.on("evener/thread/jobs/list", () => jobs.promise);
    client.emitNotification({ method: "evener/thread/resync", params: { ref: activityRef, threadId: "replacement" } });
    await activityState(store, () => store.getSnapshot().context?.sessionId === "replacement");
    expect(store.getSnapshot().delegates).toMatchObject({
      rows: [],
      context: null,
      complete: false,
      hasMore: false,
      issues: [],
    });
    expect(store.getSnapshot().jobs).toMatchObject({
      rows: [],
      context: null,
      complete: false,
      hasMore: false,
      issues: [],
    });
    expect(projectSessionActivity(store.getSnapshot()).tree?.root.entries).toHaveLength(0);
    const readsBeforeMore = callsTo(client, "evener/thread/jobs/list");
    await store.loadMore("jobs");
    expect(callsTo(client, "evener/thread/jobs/list")).toBe(readsBeforeMore);
    pending.resolve({
      context,
      scope: "session",
      delegates: [{ ...delegateFixture("replacement-delegate"), ownerRef: context.ref, type: "delegate" }],
      page: { complete: true, issues: [] },
    });
    jobs.resolve({
      ...jobsFixture(),
      context,
      jobs: [{ ...jobFixture(replacementJobID), ownerSessionId: context.sessionId, ownerRef: context.ref }],
    });
    await activityState(
      store,
      () =>
        store.getSnapshot().delegates.complete &&
        store.getSnapshot().jobs.complete &&
        !store.getSnapshot().jobs.loading,
    );
    expect(store.getSnapshot().jobs.rows).toEqual([
      { ...jobFixture(replacementJobID), ownerSessionId: context.sessionId, ownerRef: context.ref },
    ]);
    expect(callsTo(client, "evener/thread/watches/list")).toBe(0);
  },
);

test("a replacement collection retires the former summary before its replacement arrives", async () => {
  const client = activityClient(),
    store = createOwnedStore(client);
  store.start();
  store.observe("jobs");
  await activityState(store, () => store.getSnapshot().jobs.complete && store.getSnapshot().summary !== null);
  const replacement = { ...activityContext(), sessionId: "replacement", ref: "remote:new" };
  const pending = deferred<SessionActivitySummary>();
  client.on("evener/thread/activity/read", () => pending.promise);
  client.on("evener/thread/jobs/list", () => ({
    ...jobsFixture([{ ...jobFixture("new-job"), ownerSessionId: replacement.sessionId, ownerRef: replacement.ref }]),
    context: replacement,
  }));
  client.emitNotification({
    method: "evener/thread/resync",
    params: { ref: activityRef, threadId: replacement.sessionId },
  });
  await activityState(store, () => store.getSnapshot().jobs.rows[0]?.jobId === "new-job");
  expect(store.getSnapshot().summary).toBeNull();
  expect(store.getSnapshot().summaryState.loading).toBe(true);
  pending.resolve({ ...summaryFixture(), context: replacement });
  await activityState(store, () => store.getSnapshot().summary !== null && !store.getSnapshot().summaryState.loading);
  expect(store.getSnapshot().context?.sessionId).toBe(replacement.sessionId);
});

test("same-session opaque epoch recovery retains other useful rows and its retry owner", async () => {
  const client = activityClient(),
    store = createOwnedStore(client);
  store.start();
  store.observe("jobs");
  store.observe("delegates");
  await activityState(
    store,
    () =>
      store.getSnapshot().jobs.complete &&
      store.getSnapshot().delegates.complete &&
      store.getSnapshot().summary !== null,
  );
  const before = store.getSnapshot();
  client.on("evener/thread/activity/read", () => ({
    ...summaryFixture(),
    context: activityContext("opaque-cache-reset"),
    jobs: { known: false, total: 0, active: 0, failed: 0, completed: 0 },
  }));
  client.on("evener/thread/jobs/list", () => {
    throw new Error("source temporarily unavailable");
  });
  client.emitNotification({ method: "evener/thread/resync", params: { ref: activityRef, threadId: "session" } });
  await activityState(
    store,
    () => store.getSnapshot().context?.epoch === "opaque-cache-reset" && store.getSnapshot().jobs.error !== null,
  );
  expect(store.getSnapshot().jobs.rows).toEqual(before.jobs.rows);
  expect(store.getSnapshot().delegates.rows).toEqual(before.delegates.rows);
  expect(store.getSnapshot().summary?.jobs.known).toBe(false);
  const reads = callsTo(client, "evener/thread/jobs/list");
  await vi.advanceTimersByTimeAsync(999);
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(reads);
  client.on("evener/thread/jobs/list", () => jobsFixture([jobFixture("recovered")], undefined, "opaque-cache-reset"));
  await vi.advanceTimersByTimeAsync(1);
  expect(store.getSnapshot().jobs.rows[0]?.jobId).toBe("recovered");
  expect(store.getSnapshot().jobs.error).toBeNull();
  expect(callsTo(client, "evener/thread/watches/list")).toBe(0);
});

test("resync during replacement context publication cannot bless the fenced completion", async () => {
  const client = activityClient(),
    store = createOwnedStore(client);
  store.start();
  await activityState(store, () => store.getSnapshot().summary !== null);
  const context = { ...activityContext(), sessionId: "replacement" };
  let reads = 0;
  client.on("evener/thread/activity/read", () => ({
    ...summaryFixture(),
    context,
    jobs: { known: true, total: ++reads, active: 0, failed: 0, completed: 0 },
  }));
  const published: number[] = [];
  let resynced = false;
  store.subscribe(() => {
    const state = store.getSnapshot();
    if (state.summary?.context.sessionId === context.sessionId) published.push(state.summary.jobs.total);
    if (state.context?.sessionId === context.sessionId && !state.summary && !resynced) {
      resynced = true;
      client.emitNotification({
        method: "evener/thread/resync",
        params: { ref: activityRef, threadId: context.sessionId },
      });
    }
  });
  await store.refresh("summary");
  expect(store.getSnapshot().summary?.jobs.total).toBe(2);
  expect(published).not.toContain(1);
});

test("alias resync rearms demanded reads after the former target became unavailable", async () => {
  const client = activityClient(),
    store = createOwnedStore(client);
  store.start();
  await activityState(store, () => store.getSnapshot().summary !== null);
  client.on("evener/thread/activity/read", () => {
    throw new WireError("former target is gone", -32601, { evenerErrorInfo: "methodNotFound" });
  });
  await store.refresh("summary");
  expect(store.getSnapshot().summaryState.permanent).toBe(true);
  const context = { ...activityContext(), sessionId: "replacement" };
  client.on("evener/thread/activity/read", () => ({ ...summaryFixture(), context }));
  client.emitNotification({
    method: "evener/thread/resync",
    params: { ref: activityRef, threadId: context.sessionId },
  });
  await activityState(store, () => store.getSnapshot().summary?.context.sessionId === context.sessionId);
  expect(store.getSnapshot().summaryState).toMatchObject({ error: null, permanent: false, unavailable: false });
  expect(callsTo(client, "evener/thread/delegates/list")).toBe(0);
});

test("automatic source failures revoke summary trust and retain rows with paced retry", async () => {
  const client = activityClient(),
    store = createOwnedStore(client);
  store.start();
  const leave = store.observe("jobs");
  await activityState(store, () => store.getSnapshot().summary !== null && store.getSnapshot().jobs.complete);
  const error = new WireError("session activity metadata unavailable", -32014, {
    evenerErrorInfo: "actionUnavailable",
    retryDisposition: "automatic",
  });
  client.on("evener/thread/activity/read", () => {
    throw error;
  });
  client.on("evener/thread/jobs/list", () => {
    throw error;
  });
  await Promise.all([store.refresh("summary"), store.refresh("jobs")]);
  expect(store.getSnapshot().summaryState).toMatchObject({ permanent: false, unavailable: false, error });
  expect(store.getSnapshot().jobs).toMatchObject({ permanent: false, unavailable: false, error });
  expect(store.getSnapshot().summary).toBeNull();
  expect(store.getSnapshot().jobs.rows[0]?.jobId).toBe("shell-1");
  await vi.advanceTimersByTimeAsync(999);
  expect(callsTo(client, "evener/thread/activity/read")).toBe(2);
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(2);
  client.on("evener/thread/activity/read", () => ({
    ...summaryFixture(),
    jobs: { known: true, total: 7, active: 1, failed: 0, completed: 6 },
  }));
  client.on("evener/thread/jobs/list", () => jobsFixture([jobFixture("healed")]));
  await vi.advanceTimersByTimeAsync(1);
  expect(store.getSnapshot().summary?.jobs.total).toBe(7);
  expect(store.getSnapshot().summaryState).toMatchObject({ error: null, permanent: false, unavailable: false });
  expect(store.getSnapshot().jobs.rows[0]?.jobId).toBe("healed");
  expect(store.getSnapshot().jobs).toMatchObject({ error: null, complete: true });
  await vi.advanceTimersByTimeAsync(120000);
  expect(callsTo(client, "evener/thread/activity/read")).toBe(3);
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(3);
  leave();
});

test("typed activity invalidation heals automatic source failure before its retry deadline", async () => {
  const client = activityClient(),
    store = createOwnedStore(client);
  store.observe("jobs");
  await activityState(store, () => store.getSnapshot().jobs.complete);
  client.on("evener/thread/jobs/list", () => {
    throw new WireError("source unavailable", -32014, {
      evenerErrorInfo: "actionUnavailable",
      retryDisposition: "automatic",
    });
  });
  await store.refresh("jobs");
  client.on("evener/thread/jobs/list", () => jobsFixture([jobFixture("healed-invalidation")]));
  activityChanged(client, ["jobs"]);
  await activityState(store, () => store.getSnapshot().jobs.rows[0]?.jobId === "healed-invalidation");
  expect(store.getSnapshot().jobs.error).toBeNull();
  await vi.advanceTimersByTimeAsync(120000);
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(3);
});

test("automatic source failure loses retry and invalidation demand when released", async () => {
  const client = activityClient(),
    store = createOwnedStore(client);
  const error = new WireError("source unavailable", -32014, {
    evenerErrorInfo: "actionUnavailable",
    retryDisposition: "automatic",
  });
  client.on("evener/thread/jobs/list", () => {
    throw error;
  });
  const leave = store.observe("jobs");
  await activityState(store, () => store.getSnapshot().jobs.error !== null && !store.getSnapshot().jobs.loading);
  leave();
  client.on("evener/thread/jobs/list", () => jobsFixture());
  activityChanged(client, ["jobs"]);
  await vi.advanceTimersByTimeAsync(120000);
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(1);
  expect(store.getSnapshot().jobs.rows).toHaveLength(0);
});

test.each([
  { evenerErrorInfo: "actionUnavailable" },
  { evenerErrorInfo: "actionUnavailable", retryDisposition: "blocked" },
  { evenerErrorInfo: "actionUnavailable", retryDisposition: "none" },
  { evenerErrorInfo: "resourceNotFound", retryDisposition: "automatic" },
  { evenerErrorInfo: "methodNotFound", retryDisposition: "automatic" },
  { evenerErrorInfo: "actionUnavailable", mutationOutcome: "targetDeleted", retryDisposition: "automatic" },
])("definitive unavailable activity remains parked with %o", async (data) => {
  const client = activityClient(),
    store = createOwnedStore(client);
  const error = new WireError("unavailable", -32014, data);
  client.on("evener/thread/jobs/list", () => {
    throw error;
  });
  store.observe("jobs");
  await activityState(store, () => store.getSnapshot().jobs.permanent);
  client.on("evener/thread/jobs/list", () => jobsFixture());
  activityChanged(client, ["jobs"]);
  client.emitStateChange("reconnecting");
  client.emitReady();
  await vi.advanceTimersByTimeAsync(120000);
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(1);
  expect(store.getSnapshot().jobs).toMatchObject({ permanent: true, unavailable: true, error });
});

const retainedWatch = (id: string, state: "armed" | "ended" = "armed"): SessionWatch => ({
  ownerRef: activityRef,
  sourceRef: activityRef,
  receiverRef: activityRef,
  state,
  watch: { id, source: "job", createdAt: "2026-09-30T12:00:00Z", active: state === "armed", deliveries: 0 },
});

test("background history retains a visible third-page boundary across refresh and reconnect", async () => {
  const client = activityClient();
  let version = "before";
  client.on("evener/thread/jobs/list", ({ cursor }) => {
    const id = cursor === "third" ? "third" : cursor === "second" ? "second" : "first";
    const next = id === "first" ? "second" : id === "second" ? "third" : undefined;
    const status = id === "third" && version === "before" ? "running" : "command_exited_nonzero";
    return jobsFixture(
      [
        {
          ...jobFixture(id, status),
          outcome: status === "running" ? undefined : "failure",
          description: `${id} ${version}`,
        },
      ],
      next,
    );
  });
  const store = createOwnedStore(client);
  store.observe("jobs");
  await activityState(store, () => store.getSnapshot().jobs.hasMore && !store.getSnapshot().jobs.loading);
  await store.loadMore("jobs");
  await store.loadMore("jobs");
  expect(store.getSnapshot().jobs.rows.map((row) => row.jobId)).toEqual(["first", "second", "third"]);
  expect(store.getSnapshot().jobs.rows[2]).toMatchObject({ background: true, terminal: false, status: "running" });
  version = "refreshed";
  const refresh = store.refresh("jobs");
  await activityState(store, () => store.getSnapshot().jobs.rows[0]?.description === "first refreshed");
  expect(store.getSnapshot().jobs.rows[2]?.description).toBe("third before");
  await vi.advanceTimersByTimeAsync(200);
  await refresh;
  expect(store.getSnapshot().jobs.rows[2]).toMatchObject({
    jobId: "third",
    description: "third refreshed",
    background: true,
    terminal: true,
    status: "command_exited_nonzero",
    outcome: "failure",
  });
  client.emitStateChange("reconnecting");
  expect(store.getSnapshot().jobs.rows.map((row) => row.jobId)).toEqual(["first", "second", "third"]);
  version = "reconnected";
  client.emitReady();
  await activityState(store, () => store.getSnapshot().jobs.rows[0]?.description === "first reconnected");
  expect(store.getSnapshot().jobs.rows[2]?.description).toBe("third refreshed");
  await vi.advanceTimersByTimeAsync(200);
  await activityState(
    store,
    () => store.getSnapshot().jobs.rows[2]?.description === "third reconnected" && !store.getSnapshot().jobs.loading,
  );
  expect(store.getSnapshot().jobs.rows.filter((row) => row.jobId === "third")).toHaveLength(1);
  expect(
    client.calls
      .filter((call) => call.method === "evener/thread/jobs/list")
      .map((call) => (call.params as { cursor?: string }).cursor),
  ).toEqual([undefined, "second", "third", undefined, "second", "third", undefined, "second", "third"]);
});

test("reconnect rejects an old third-page reply before replaying terminal history", async () => {
  const client = activityClient(),
    late = deferred<SessionJobsResponse>(),
    entered = deferred<void>();
  let version = "initial";
  client.on("evener/thread/jobs/list", ({ cursor }) => {
    if (cursor === "third" && version === "old") {
      entered.resolve();
      return late.promise;
    }
    const id = cursor === "third" ? "third" : cursor === "second" ? "second" : "first";
    const next = id === "first" ? "second" : id === "second" ? "third" : undefined;
    return jobsFixture([{ ...jobFixture(id, version === "new" ? "stopped" : "running"), description: version }], next);
  });
  const store = createOwnedStore(client);
  store.observe("jobs");
  await activityState(store, () => store.getSnapshot().jobs.hasMore && !store.getSnapshot().jobs.loading);
  await store.loadMore("jobs");
  await store.loadMore("jobs");
  version = "old";
  const oldRefresh = store.refresh("jobs");
  await vi.advanceTimersByTimeAsync(200);
  await entered.promise;
  const visibleDescriptions: string[] = [];
  const stopObserving = store.subscribe(() => {
    visibleDescriptions.push(...store.getSnapshot().jobs.rows.map((row) => row.description ?? ""));
  });
  client.emitStateChange("reconnecting");
  version = "new";
  client.emitReady();
  late.resolve(jobsFixture([{ ...jobFixture("third"), description: "obsolete" }]));
  await activityState(store, () => store.getSnapshot().jobs.rows[0]?.description === "new");
  await vi.advanceTimersByTimeAsync(200);
  await activityState(
    store,
    () => store.getSnapshot().jobs.rows[2]?.description === "new" && !store.getSnapshot().jobs.loading,
  );
  await oldRefresh;
  stopObserving();
  expect(visibleDescriptions).not.toContain("obsolete");
  expect(store.getSnapshot().jobs.rows.map((row) => [row.jobId, row.description, row.status])).toEqual([
    ["first", "new", "stopped"],
    ["second", "new", "stopped"],
    ["third", "new", "stopped"],
  ]);
});

test("partial subtree background history recovers its owner without inferring known counts from rows", async () => {
  const client = activityClient();
  let recovered = false,
    countsKnown = false;
  const healthy = jobFixture("same", "completed");
  const child = {
    ...jobFixture("same", "command_exited_nonzero"),
    ownerRef: "remote:child",
    ownerSessionId: "child",
    outcome: "failure",
  };
  client.on("evener/thread/activity/read", () => ({
    ...summaryFixture("subtree"),
    jobs: {
      known: countsKnown,
      total: countsKnown ? 2 : 0,
      active: 0,
      failed: countsKnown ? 1 : 0,
      completed: countsKnown ? 1 : 0,
    },
  }));
  client.on("evener/thread/jobs/list", () => ({
    ...jobsFixture(recovered ? [healthy, child] : [healthy]),
    scope: "subtree",
    page: { complete: recovered, issues: recovered ? [] : [{ ref: child.ownerRef, code: "unavailable" }] },
  }));
  const store = createOwnedStore(client, "subtree");
  store.start();
  store.observe("jobs");
  await activityState(
    store,
    () =>
      store.getSnapshot().summary !== null &&
      store.getSnapshot().jobs.issues.length > 0 &&
      !store.getSnapshot().jobs.loading,
  );
  expect(store.getSnapshot().jobs.rows).toEqual([healthy]);
  expect(store.getSnapshot().summary?.jobs.known).toBe(false);
  recovered = true;
  await store.refresh("jobs");
  expect(store.getSnapshot().jobs.rows.map((row) => [row.ownerRef, row.jobId])).toEqual([
    [activityRef, "same"],
    [child.ownerRef, "same"],
  ]);
  expect(store.getSnapshot().jobs).toMatchObject({ complete: true, issues: [] });
  expect(store.getSnapshot().summary?.jobs.known).toBe(false);
  countsKnown = true;
  await store.refresh("summary");
  expect(store.getSnapshot().summary?.jobs).toEqual({ known: true, total: 2, active: 0, failed: 1, completed: 1 });
});

// One wire boundary drives the three typed collections through the same owner.
function retentionPage(ids: number[], cursor?: string, updated = false, epoch = "epoch-1") {
  return {
    context: activityContext(epoch),
    scope: "session" as const,
    page: { complete: !cursor, issues: [], ...(cursor ? { nextCursor: cursor } : {}) },
    delegates: ids.map((id) => ({
      ...delegateFixture(`item-${id}`),
      terminal: updated,
      status: updated ? "completed" : "running",
      lifecycle: updated ? "idle" : "running",
      phase: updated ? "done" : "running",
    })),
    jobs: ids.map((id) => jobFixture(`item-${id}`, updated ? "completed" : "running")),
    watches: ids.map((id) => retainedWatch(`item-${id}`, updated ? "ended" : "armed")),
  };
}

test.each(["delegates", "jobs", "watches"] as const)(
  "%s replacement owner restores retained page-three membership using fresh cursors",
  async (resource) => {
    const previousClient = activityClient();
    const previousPage = ({ cursor }: { cursor?: string }) =>
      retentionPage(
        cursor === "old-third" ? [3] : cursor ? [2] : [1],
        cursor === "old-third" ? undefined : cursor ? "old-third" : "old-second",
      );
    previousClient.on("evener/thread/delegates/list", previousPage);
    previousClient.on("evener/thread/jobs/list", previousPage);
    previousClient.on("evener/thread/watches/list", previousPage);
    const previous = createOwnedStore(previousClient);
    previous.start();
    previous.observe(resource);
    await activityState(
      previous,
      () => !previous.getSnapshot()[resource].loading && previous.getSnapshot()[resource].rows.length === 1,
    );
    await previous.loadMore(resource);
    await previous.loadMore(resource);
    expect(previous.getSnapshot()[resource].rows).toHaveLength(3);
    expect(previous.getSnapshot().runtime?.threadId).toBe("session");
    const late = deferred<ReturnType<typeof retentionPage>>(),
      entered = deferred<void>();
    const oldPage = () => {
      entered.resolve();
      return late.promise;
    };
    previousClient.on("evener/thread/delegates/list", oldPage);
    previousClient.on("evener/thread/jobs/list", oldPage);
    previousClient.on("evener/thread/watches/list", oldPage);
    const oldRefresh = previous.refresh(resource);
    await entered.promise;
    const retained = previous.getSnapshot();
    expect(retained[resource].loading).toBe(true);
    previous.dispose();

    const client = activityClient(),
      cursors: (string | undefined)[] = [];
    const freshPage = ({ cursor }: { cursor?: string }) => {
      cursors.push(cursor);
      return retentionPage(
        cursor === "fresh-third" ? [3] : cursor ? [2] : [1],
        cursor === "fresh-third" ? undefined : cursor ? "fresh-third" : "fresh-second",
        true,
        "epoch-2",
      );
    };
    client.on("evener/thread/delegates/list", freshPage);
    client.on("evener/thread/jobs/list", freshPage);
    client.on("evener/thread/watches/list", freshPage);
    const store = createOwnedStore(client, "session", retained);
    expect(store.getSnapshot().runtime).toBeNull();
    expect(store.getSnapshot()[resource]).toMatchObject({
      rows: retained[resource].rows,
      complete: false,
      hasMore: false,
      loading: false,
      pending: true,
    });
    expect(store.getSnapshot().summaryState).toMatchObject({ loading: false, pending: true });
    const counts: number[] = [];
    store.subscribe(() => counts.push(store.getSnapshot()[resource].rows.length));
    store.observe(resource);
    await activityState(store, () => store.getSnapshot()[resource].context?.epoch === "epoch-2");
    expect(store.getSnapshot()[resource].rows).toHaveLength(3);
    await vi.advanceTimersByTimeAsync(200);
    await activityState(store, () => !store.getSnapshot()[resource].loading && store.getSnapshot()[resource].complete);
    late.resolve(retentionPage([99]));
    await oldRefresh;
    expect(cursors).toEqual([undefined, "fresh-second", "fresh-third"]);
    expect(counts.every((count) => count === 3)).toBe(true);
    const state = store.getSnapshot();
    if (resource === "delegates")
      expect(state.delegates.rows.map((row) => [row.delegateId, row.status])).toEqual([
        ["item-1", "completed"],
        ["item-2", "completed"],
        ["item-3", "completed"],
      ]);
    if (resource === "jobs")
      expect(state.jobs.rows.map((row) => [row.ownerRef, row.jobId, row.status])).toEqual([
        [activityRef, "item-1", "completed"],
        [activityRef, "item-2", "completed"],
        [activityRef, "item-3", "completed"],
      ]);
    if (resource === "watches")
      expect(state.watches.rows.map((row) => [row.watch.id, row.state])).toEqual([
        ["item-1", "ended"],
        ["item-2", "ended"],
        ["item-3", "ended"],
      ]);
  },
);

test.each([
  { ref: "remote:other", scope: "session" as const },
  { ref: activityRef, scope: "subtree" as const },
])("replacement owner ignores retained evidence for $ref/$scope", async ({ ref, scope }) => {
  const previous = createOwnedStore();
  previous.start();
  await previous.load("jobs");
  const retained = previous.getSnapshot();
  expect(retained.jobs.rows).toHaveLength(1);
  expect(retained.summary).not.toBeNull();
  const store = new SessionActivityStore(activityClient(), ref, { scope, retained });
  trackOwnedStore(store);
  expect(store.getSnapshot()).toMatchObject({
    ref,
    scope,
    context: null,
    runtime: null,
    summary: null,
    delegates: { rows: [] },
    jobs: { rows: [] },
    watches: { rows: [] },
  });
});

test("replacement owner retains healthy partial rows without inheriting a read refusal", async () => {
  const previousClient = activityClient(),
    previous = createOwnedStore(previousClient);
  previous.start();
  previousClient.on("evener/thread/jobs/list", () => ({
    ...jobsFixture([jobFixture("healthy")]),
    page: { complete: false, issues: [{ ref: "remote:child", code: "unavailable" }] },
  }));
  await previous.load("jobs");
  previousClient.on("evener/thread/jobs/list", () => {
    throw new WireError("unsupported", -32601, { evenerErrorInfo: "methodNotFound" });
  });
  await previous.load("jobs");
  const retained = previous.getSnapshot();
  expect(retained.jobs).toMatchObject({ permanent: true, unavailable: true });
  expect(retained.summary?.jobs.known).toBe(true);
  previous.dispose();
  const client = activityClient(),
    store = createOwnedStore(client, "session", retained);
  expect(store.getSnapshot().jobs).toMatchObject({
    rows: [{ jobId: "healthy" }],
    issues: [{ ref: "remote:child", code: "unavailable" }],
    error: null,
    loading: false,
    pending: true,
    permanent: false,
    unavailable: false,
  });
  expect(store.getSnapshot().summary?.jobs.known).toBe(true);
  store.observe("jobs");
  await activityState(store, () => !store.getSnapshot().jobs.loading && store.getSnapshot().jobs.complete);
  expect(store.getSnapshot().jobs.rows.map((row) => row.jobId)).toEqual(["shell-1"]);
  expect(store.getSnapshot().jobs.issues).toEqual([]);
});

test("replacement resolved session retires retained membership before publishing new evidence", async () => {
  const previous = createOwnedStore();
  previous.start();
  await previous.load("jobs");
  const retained = previous.getSnapshot();
  previous.dispose();
  const client = activityClient(),
    context = { ...activityContext("epoch-2"), sessionId: "replacement", ref: "remote:replacement" };
  client.on("thread/read", () => ({
    thread: { ...threadFixture().thread, id: "replacement-thread", sessionId: "replacement" },
  }));
  client.on("evener/thread/activity/read", () => ({ ...summaryFixture(), context }));
  client.on("evener/thread/jobs/list", () => ({
    ...jobsFixture([{ ...jobFixture("new"), ownerRef: "remote:replacement", ownerSessionId: "replacement" }]),
    context,
  }));
  const store = createOwnedStore(client, "session", retained),
    replacementRows: string[][] = [];
  expect(store.getSnapshot().jobs.rows.map((row) => row.jobId)).toEqual(["shell-1"]);
  store.subscribe(() => {
    if (store.getSnapshot().context?.sessionId === "replacement")
      replacementRows.push(store.getSnapshot().jobs.rows.map((row) => row.jobId));
  });
  store.start();
  await store.refresh("summary");
  expect(store.getSnapshot().jobs.rows).toEqual([]);
  await store.load("jobs");
  expect(store.getSnapshot().jobs.rows.map((row) => [row.ownerRef, row.jobId])).toEqual([
    ["remote:replacement", "new"],
  ]);
  expect(replacementRows.flat()).not.toContain("shell-1");
  expect(store.getSnapshot().runtime?.threadId).toBe("replacement-thread");
});

test.each(["delegates", "jobs", "watches"] as const)(
  "%s invalidation preserves loaded later-page work throughout a bounded fresh walk",
  async (resource) => {
    const client = activityClient(),
      store = createOwnedStore(client);
    const initialFirst = Array.from({ length: 50 }, (_, index) => index + 1);
    const initialSecond = Array.from({ length: 10 }, (_, index) => index + 51);
    const next = deferred<ReturnType<typeof retentionPage>>(),
      entered = deferred<void>();
    let refreshing = false;
    const cursors: (string | undefined)[] = [];
    const read = ({ cursor }: { cursor?: string }) => {
      cursors.push(cursor);
      if (!refreshing) return retentionPage(cursor ? initialSecond : initialFirst, cursor ? "old-third" : "old-second");
      if (!cursor) return retentionPage(initialFirst, "fresh-second", true, "epoch-2");
      entered.resolve();
      return next.promise;
    };
    client.on("evener/thread/delegates/list", read);
    client.on("evener/thread/jobs/list", read);
    client.on("evener/thread/watches/list", read);
    store.observe(resource);
    await activityState(
      store,
      () => !store.getSnapshot()[resource].loading && store.getSnapshot()[resource].rows.length === 50,
    );
    await store.loadMore(resource);
    expect(store.getSnapshot()[resource].rows).toHaveLength(60);
    const published: number[] = [];
    store.subscribe(() => published.push(store.getSnapshot()[resource].rows.length));
    refreshing = true;
    activityChanged(client, [resource]);
    // Await the actual root completion publication; the former bug stops here.
    await activityState(store, () => store.getSnapshot()[resource].context?.epoch === "epoch-2");
    expect(store.getSnapshot()[resource].rows).toHaveLength(60);
    expect(published.every((count) => count >= 60)).toBe(true);
    await vi.advanceTimersByTimeAsync(100);
    await entered.promise;
    expect(store.getSnapshot()[resource].loading).toBe(true);
    next.resolve(
      retentionPage(
        initialSecond.filter((id) => id !== 58),
        "fresh-third",
        true,
        "epoch-2",
      ),
    );
    // The response that revealed the replacement epoch queued one reconciliation
    // read for delegates, and no other collection crosses here. That read
    // re-walks the collection on the paced timer.
    await vi.advanceTimersByTimeAsync(100);
    await activityState(store, () => !store.getSnapshot()[resource].loading);
    expect(store.getSnapshot()[resource].rows).toHaveLength(59);
    expect(store.getSnapshot()[resource].rows).toEqual(
      retentionPage([...initialFirst, ...initialSecond.filter((id) => id !== 58)], undefined, true, "epoch-2")[
        resource
      ],
    );
    expect(store.getSnapshot()[resource].hasMore).toBe(true);
    expect(cursors).toEqual(
      resource === "delegates"
        ? [undefined, "old-second", undefined, "fresh-second", undefined, "fresh-second"]
        : [undefined, "old-second", undefined, "fresh-second"],
    );
  },
);

test("failed refresh continuation retains later rows and retries only its fresh cursor", async () => {
  const client = activityClient(),
    store = createOwnedStore(client);
  let refreshing = false,
    attempts = 0;
  client.on("evener/thread/jobs/list", ({ cursor }) => {
    if (!refreshing) return jobsFixture([jobFixture(cursor ? "older" : "newer")], cursor ? "old-rest" : "old-second");
    if (!cursor) return jobsFixture([jobFixture("newer", "completed")], "fresh-second", "epoch-2");
    if (++attempts === 1) throw new Error("refresh continuation lost");
    return jobsFixture([jobFixture("older", "completed")], "fresh-rest", "epoch-2");
  });
  store.observe("jobs");
  await activityState(store, () => store.getSnapshot().jobs.hasMore && !store.getSnapshot().jobs.loading);
  await store.loadMore("jobs");
  refreshing = true;
  const refresh = store.refresh("jobs");
  await vi.advanceTimersByTimeAsync(100);
  await refresh;
  expect(store.getSnapshot().jobs.rows.map((row) => [row.jobId, row.status])).toEqual([
    ["newer", "completed"],
    ["older", "running"],
  ]);
  expect(store.getSnapshot().jobs.error).toBeInstanceOf(Error);
  await vi.advanceTimersByTimeAsync(1000);
  expect(store.getSnapshot().jobs.rows.map((row) => [row.jobId, row.status])).toEqual([
    ["newer", "completed"],
    ["older", "completed"],
  ]);
  expect(store.getSnapshot().jobs.error).toBeNull();
  expect(client.calls.filter((call) => call.method === "evener/thread/jobs/list").map((call) => call.params)).toEqual([
    { ref: activityRef, scope: "session" },
    { ref: activityRef, scope: "session", cursor: "old-second" },
    { ref: activityRef, scope: "session" },
    { ref: activityRef, scope: "session", cursor: "fresh-second", limit: 1 },
    { ref: activityRef, scope: "session", cursor: "fresh-second", limit: 1 },
  ]);
});

test("same-session epoch reset with partial issues cannot prove old membership absent", async () => {
  const client = activityClient(),
    store = createOwnedStore(client);
  client.on("evener/thread/jobs/list", ({ cursor }) =>
    jobsFixture([jobFixture(cursor ? "older" : "newer")], cursor ? undefined : "old-second"),
  );
  store.observe("jobs");
  await activityState(store, () => store.getSnapshot().jobs.hasMore && !store.getSnapshot().jobs.loading);
  await store.loadMore("jobs");
  client.on("evener/thread/jobs/list", () => ({
    ...jobsFixture([jobFixture("newer", "completed")], undefined, "epoch-2"),
    page: { complete: true, issues: [{ ref: "remote:child", code: "sourceUnavailable" }] },
  }));
  await store.refresh("jobs");
  expect(store.getSnapshot().jobs.rows.map((row) => row.jobId)).toEqual(["newer", "older"]);
  expect(store.getSnapshot().jobs.complete).toBe(false);
  client.on("evener/thread/jobs/list", () => jobsFixture([jobFixture("newer", "completed")], undefined, "epoch-2"));
  await vi.advanceTimersByTimeAsync(1000);
  expect(store.getSnapshot().jobs.rows.map((row) => row.jobId)).toEqual(["newer"]);
  expect(store.getSnapshot().jobs.complete).toBe(true);
});

function pagedJobs() {
  const client = activityClient(),
    store = createOwnedStore(client);
  const jobs = Array.from({ length: 300 }, (_, index) => jobFixture(`job-${index}`));
  const sizes: number[] = [];
  client.on("evener/thread/jobs/list", ({ cursor, limit = 50 }) => {
    const start = cursor ? jobs.findIndex((job) => job.jobId === cursor) + 1 : 0;
    const page = jobs.slice(start, start + limit).map((job) => ({ ...job }));
    sizes.push(page.length);
    return jobsFixture(page, start + page.length < jobs.length ? page.at(-1)?.jobId : undefined);
  });
  return { client, store, jobs, sizes };
}

test("job starts and finishes refresh the displayed jobs without paging into older history", async () => {
  const { client, store, jobs, sizes } = pagedJobs();
  store.observe("jobs");
  await store.settleForTests("jobs");
  const depths: number[] = [];
  const invalidate = async () => {
    activityChanged(client, ["jobs"]);
    await vi.runAllTimersAsync();
    await store.settleForTests("jobs");
    depths.push(store.getSnapshot().jobs.rows.length);
  };
  for (let n = 1; n <= 6; n++) {
    const id = `new-${n}`;
    jobs.unshift(jobFixture(id));
    await invalidate();
    expect(store.getSnapshot().jobs.rows[0]).toMatchObject({ jobId: id, terminal: false });
    jobs[0] = jobFixture(id, "completed");
    await invalidate();
    expect(store.getSnapshot().jobs.rows[0]).toMatchObject({ jobId: id, terminal: true });
  }
  expect({ depths, reads: sizes.length, rows: sizes.reduce((a, b) => a + b, 0) }).toEqual({
    depths: [51, 51, 52, 52, 53, 53, 54, 54, 55, 55, 56, 56],
    reads: 25,
    rows: 692,
  });
  expect(store.getSnapshot().jobs.rows).toEqual(jobs.slice(0, 56));
  await store.loadMore("jobs");
  expect(store.getSnapshot().jobs.rows).toEqual(jobs.slice(0, 106));
});

test("a deep job refresh and live samples read only the displayed tail", async () => {
  const { client, store, jobs, sizes } = pagedJobs();
  store.observe("jobs");
  await store.settleForTests("jobs");
  for (let i = 0; i < 3; i++) await store.loadMore("jobs");
  jobs[199] = jobFixture("job-199", "completed");
  jobs.unshift(jobFixture("a"), jobFixture("b"), jobFixture("c"));
  activityChanged(client, ["jobs"]);
  await vi.runAllTimersAsync();
  await store.settleForTests("jobs");
  expect(sizes.slice(4)).toEqual([50, 50, 50, 50, 3]);
  expect(store.getSnapshot().jobs.rows).toEqual(jobs.slice(0, 203));

  jobs[200] = { ...jobFixture("job-197"), outputBytes: 17 };
  await store.sampleJobs(new Set(["job-197"]));
  expect(store.getSnapshot().jobs.rows[200]?.outputBytes).toBe(17);
  jobs[201] = { ...jobFixture("job-198"), outputBytes: 23 };
  await store.sampleJobs(new Set(["job-197", "job-198"]));
  expect(sizes.slice(9)).toEqual([3, 3]);
  expect(store.getSnapshot().jobs.rows).toEqual(jobs.slice(0, 203));
  await store.loadMore("jobs");
  expect(store.getSnapshot().jobs.rows).toEqual(jobs.slice(0, 253));
});

test("a missing last job resumes full pages after the short refresh misses it", async () => {
  const { store, jobs, sizes } = pagedJobs();
  await store.load("jobs");
  jobs.splice(49, 1);
  jobs.unshift(jobFixture("new"));
  const refresh = store.refresh("jobs");
  await vi.runAllTimersAsync();
  await refresh;
  expect(sizes.slice(1)).toEqual([50, 1, 50, 50, 50, 50, 49]);
  expect(store.getSnapshot().jobs.rows).toEqual(jobs);
  expect(store.getSnapshot().jobs.complete).toBe(true);
});

test("refresh follows the former last identity past inserted rows instead of stopping at the old count", async () => {
  const client = activityClient(),
    store = createOwnedStore(client);
  client.on("evener/thread/jobs/list", ({ cursor }) =>
    jobsFixture([jobFixture(cursor ? "older" : "newer")], cursor ? "old-rest" : "old-second"),
  );
  await store.load("jobs");
  await store.loadMore("jobs");
  client.on("evener/thread/jobs/list", ({ cursor }) =>
    !cursor
      ? jobsFixture([jobFixture("inserted"), jobFixture("newer", "completed")], "fresh-second")
      : jobsFixture([jobFixture("older", "completed")], "fresh-rest"),
  );
  const refresh = store.refresh("jobs");
  await vi.advanceTimersByTimeAsync(100);
  await refresh;
  expect(store.getSnapshot().jobs.rows.map((row) => [row.jobId, row.status])).toEqual([
    ["inserted", "running"],
    ["newer", "completed"],
    ["older", "completed"],
  ]);
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(4);
  expect(client.listenerCount).toBe(0);
});

test("a removed boundary remains useful until paced fresh completion proves it absent", async () => {
  const client = activityClient(),
    store = createOwnedStore(client);
  client.on("evener/thread/jobs/list", ({ cursor }) =>
    jobsFixture([jobFixture(cursor ? "removed-boundary" : "newer")], cursor ? "old-rest" : "old-second"),
  );
  await store.load("jobs");
  await store.loadMore("jobs");
  const last = deferred<SessionJobsResponse>(),
    entered = deferred<void>();
  client.on("evener/thread/jobs/list", ({ cursor }) => {
    if (!cursor) return jobsFixture([jobFixture("newer", "completed")], "fresh-second");
    if (cursor === "fresh-second") return jobsFixture([jobFixture("formerly-unseen")], "fresh-third");
    entered.resolve();
    return last.promise;
  });
  const refresh = store.refresh("jobs");
  await vi.advanceTimersByTimeAsync(200);
  await entered.promise;
  expect(store.getSnapshot().jobs.rows.map((row) => row.jobId)).toEqual([
    "newer",
    "removed-boundary",
    "formerly-unseen",
  ]);
  last.resolve(jobsFixture([jobFixture("last")]));
  await refresh;
  expect(store.getSnapshot().jobs.rows.map((row) => row.jobId)).toEqual(["newer", "formerly-unseen", "last"]);
  expect(store.getSnapshot().jobs.complete).toBe(true);
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(5);
});

test("invalidations coalesce behind the admitted refresh so later rows are not starved", async () => {
  const client = activityClient(),
    store = createOwnedStore(client);
  client.on("evener/thread/jobs/list", ({ cursor }) =>
    jobsFixture([jobFixture(cursor ? "older" : "newer")], cursor ? "old-rest" : "old-second"),
  );
  const leave = store.observe("jobs");
  await activityState(store, () => store.getSnapshot().jobs.hasMore && !store.getSnapshot().jobs.loading);
  await store.loadMore("jobs");
  const page = deferred<SessionJobsResponse>(),
    entered = deferred<void>();
  let rootReads = 0;
  client.on("evener/thread/jobs/list", ({ cursor }) => {
    if (!cursor) {
      rootReads++;
      return jobsFixture([jobFixture("newer", "completed")], "fresh-second");
    }
    if (rootReads === 1) {
      entered.resolve();
      return page.promise;
    }
    return jobsFixture([jobFixture("older", "completed")], "fresh-rest");
  });
  activityChanged(client, ["jobs"]);
  await vi.advanceTimersByTimeAsync(100);
  await entered.promise;
  activityChanged(client, ["jobs"]);
  activityChanged(client, ["jobs"]);
  expect(rootReads).toBe(1);
  page.resolve(jobsFixture([jobFixture("older", "completed")], "fresh-rest"));
  await vi.advanceTimersByTimeAsync(100);
  await activityState(store, () => !store.getSnapshot().jobs.loading);
  expect(rootReads).toBe(2);
  expect(store.getSnapshot().jobs.rows.map((row) => row.status)).toEqual(["completed", "completed"]);
  leave();
});

test.each(["release", "dispose", "offline"] as const)(
  "%s stops automatic refresh continuation while retaining visible rows",
  async (action) => {
    const client = activityClient(),
      store = createOwnedStore(client);
    client.on("evener/thread/jobs/list", ({ cursor }) =>
      jobsFixture([jobFixture(cursor ? "older" : "newer")], cursor ? "old-rest" : "old-second"),
    );
    const leave = store.observe("jobs");
    await activityState(store, () => store.getSnapshot().jobs.hasMore && !store.getSnapshot().jobs.loading);
    await store.loadMore("jobs");
    client.on("evener/thread/jobs/list", () =>
      jobsFixture([jobFixture("newer", "completed")], "fresh-second", "epoch-2"),
    );
    activityChanged(client, ["jobs"]);
    await activityState(store, () => store.getSnapshot().jobs.context?.epoch === "epoch-2");
    if (action === "release") leave();
    else if (action === "dispose") store.dispose();
    else client.emitStateChange("reconnecting");
    await vi.advanceTimersByTimeAsync(1000);
    expect(callsTo(client, "evener/thread/jobs/list")).toBe(3);
    expect(store.getSnapshot().jobs.rows.map((row) => row.jobId)).toEqual(["newer", "older"]);
  },
);

test("loadMore admitted during refresh advances from its fresh remainder without mixing walks", async () => {
  const client = activityClient(),
    store = createOwnedStore(client);
  client.on("evener/thread/jobs/list", ({ cursor }) =>
    jobsFixture([jobFixture(cursor ? "older" : "newer")], cursor ? "old-rest" : "old-second"),
  );
  await store.load("jobs");
  await store.loadMore("jobs");
  const root = deferred<SessionJobsResponse>(),
    entered = deferred<void>();
  client.on("evener/thread/jobs/list", ({ cursor }) => {
    if (!cursor) {
      entered.resolve();
      return root.promise;
    }
    return cursor === "fresh-second"
      ? jobsFixture([jobFixture("older", "completed")], "fresh-rest")
      : jobsFixture([jobFixture("unseen")]);
  });
  const refresh = store.refresh("jobs");
  await entered.promise;
  const more = store.loadMore("jobs");
  root.resolve(jobsFixture([jobFixture("newer", "completed")], "fresh-second"));
  await vi.advanceTimersByTimeAsync(100);
  await Promise.all([refresh, more]);
  expect(store.getSnapshot().jobs.rows.map((row) => row.jobId)).toEqual(["newer", "older", "unseen"]);
  expect(client.calls.filter((call) => call.method === "evener/thread/jobs/list").map((call) => call.params)).toEqual([
    { ref: activityRef, scope: "session" },
    { ref: activityRef, scope: "session", cursor: "old-second" },
    { ref: activityRef, scope: "session" },
    { ref: activityRef, scope: "session", cursor: "fresh-second", limit: 1 },
    { ref: activityRef, scope: "session", cursor: "fresh-rest" },
  ]);
});

test("empty refresh scan pages advance at the paced boundary without dropping displayed rows", async () => {
  const client = activityClient(),
    store = createOwnedStore(client);
  client.on("evener/thread/jobs/list", ({ cursor }) =>
    jobsFixture([jobFixture(cursor ? "older" : "newer")], cursor ? "old-rest" : "old-second"),
  );
  await store.load("jobs");
  await store.loadMore("jobs");
  client.on("evener/thread/jobs/list", ({ cursor }) =>
    !cursor
      ? jobsFixture([], "scan")
      : cursor === "scan"
        ? jobsFixture([jobFixture("newer", "completed")], "older")
        : jobsFixture([jobFixture("older", "completed")], "rest"),
  );
  const refresh = store.refresh("jobs");
  await vi.advanceTimersByTimeAsync(99);
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(3);
  expect(store.getSnapshot().jobs.rows.map((row) => row.jobId)).toEqual(["newer", "older"]);
  await vi.advanceTimersByTimeAsync(101);
  await refresh;
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(5);
  expect(store.getSnapshot().jobs.rows.map((row) => row.status)).toEqual(["completed", "completed"]);
});

test("a stale cursor during refresh starts a new walk and never reuses its provisional membership", async () => {
  const client = activityClient(),
    store = createOwnedStore(client);
  client.on("evener/thread/jobs/list", ({ cursor }) =>
    jobsFixture([jobFixture(cursor ? "older" : "newer")], cursor ? "old-rest" : "old-second"),
  );
  await store.load("jobs");
  await store.loadMore("jobs");
  let roots = 0;
  client.on("evener/thread/jobs/list", ({ cursor }) => {
    if (!cursor)
      return ++roots === 1
        ? jobsFixture([jobFixture("provisional"), jobFixture("newer")], "stale", "epoch-2")
        : jobsFixture([jobFixture("newer", "completed")], "fresh", "epoch-3");
    if (cursor === "stale") throw new WireError("stale", -32602, { evenerErrorInfo: "sessionActivityCursorStale" });
    return jobsFixture([jobFixture("older", "completed")], "rest", "epoch-3");
  });
  const refresh = store.refresh("jobs");
  await vi.advanceTimersByTimeAsync(200);
  expect(store.getSnapshot().jobs.rows.map((row) => row.jobId)).toEqual(["newer", "older"]);
  await refresh;
  expect(store.getSnapshot().jobs.context?.epoch).toBe("epoch-3");
  expect(roots).toBe(2);
});

test("reconnect fences an interrupted refresh and rebuilds its displayed extent with a new epoch", async () => {
  const client = activityClient(),
    store = createOwnedStore(client);
  client.on("evener/thread/jobs/list", ({ cursor }) =>
    jobsFixture([jobFixture(cursor ? "older" : "newer")], cursor ? "old-rest" : "old-second"),
  );
  store.observe("jobs");
  await activityState(store, () => store.getSnapshot().jobs.hasMore && !store.getSnapshot().jobs.loading);
  await store.loadMore("jobs");
  const late = deferred<SessionJobsResponse>(),
    entered = deferred<void>();
  client.on("evener/thread/jobs/list", ({ cursor }) => {
    if (!cursor) return jobsFixture([jobFixture("newer")], "interrupted", "epoch-2");
    entered.resolve();
    return late.promise;
  });
  activityChanged(client, ["jobs"]);
  await vi.advanceTimersByTimeAsync(100);
  await entered.promise;
  client.emitStateChange("reconnecting");
  client.on("evener/thread/jobs/list", ({ cursor }) =>
    jobsFixture(
      [jobFixture(cursor ? "older" : "newer", "completed")],
      cursor ? "fresh-rest" : "fresh-second",
      "epoch-3",
    ),
  );
  client.emitReady();
  late.resolve(jobsFixture([jobFixture("wrong-walk")], undefined, "epoch-2"));
  await vi.advanceTimersByTimeAsync(100);
  await activityState(store, () => !store.getSnapshot().jobs.loading);
  expect(store.getSnapshot().jobs.rows.map((row) => [row.jobId, row.status])).toEqual([
    ["newer", "completed"],
    ["older", "completed"],
  ]);
  expect(store.getSnapshot().jobs.context?.epoch).toBe("epoch-3");
});

test("explicit paging retains unresolved root issues and rearms authoritative reconciliation", async () => {
  const client = activityClient(),
    store = createOwnedStore(client);
  client.on("evener/thread/jobs/list", () => jobsFixture([jobFixture("deleted"), jobFixture("boundary")], "old-rest"));
  store.observe("jobs");
  await activityState(store, () => !store.getSnapshot().jobs.loading && store.getSnapshot().jobs.hasMore);
  const issue = { ref: "remote:child", code: "sourceUnavailable" };
  client.on("evener/thread/jobs/list", ({ cursor }) =>
    cursor
      ? jobsFixture([jobFixture("later")])
      : {
          ...jobsFixture([jobFixture("boundary")], "fresh-rest"),
          page: { complete: false, nextCursor: "fresh-rest", issues: [issue] },
        },
  );
  await store.refresh("jobs");
  expect(store.getSnapshot().jobs).toMatchObject({ complete: false, pending: true, issues: [issue] });
  await store.loadMore("jobs");
  expect(store.getSnapshot().jobs.rows.map((row) => row.jobId)).toEqual(["deleted", "boundary", "later"]);
  expect(store.getSnapshot().jobs).toMatchObject({ complete: false, pending: true, issues: [issue] });
  const before = callsTo(client, "evener/thread/jobs/list");
  client.on("evener/thread/jobs/list", () =>
    jobsFixture([jobFixture("boundary", "completed"), jobFixture("later", "completed")]),
  );
  await vi.advanceTimersByTimeAsync(999);
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(before);
  await vi.advanceTimersByTimeAsync(1);
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(before + 1);
  expect(store.getSnapshot().jobs.rows.map((row) => row.jobId)).toEqual(["boundary", "later"]);
  expect(store.getSnapshot().jobs).toMatchObject({ complete: true, pending: false, issues: [] });
});

test("fresh accumulator replaces duplicate rows in their original order without clearing unresolved issues early", async () => {
  const client = activityClient(),
    store = createOwnedStore(client);
  client.on("evener/thread/jobs/list", () =>
    jobsFixture([jobFixture("deleted"), jobFixture("newer"), jobFixture("boundary")], "old-rest"),
  );
  store.observe("jobs");
  await activityState(store, () => !store.getSnapshot().jobs.loading && store.getSnapshot().jobs.hasMore);
  const issue = { ref: "remote:child", code: "sourceUnavailable" };
  client.on("evener/thread/jobs/list", () => ({
    ...jobsFixture([jobFixture("boundary")], "fresh-rest"),
    page: { complete: false, nextCursor: "fresh-rest", issues: [issue] },
  }));
  await store.refresh("jobs");
  const next = deferred<SessionJobsResponse>(),
    entered = deferred<void>();
  client.on("evener/thread/jobs/list", ({ cursor }) => {
    if (!cursor) return jobsFixture([jobFixture("newer")], "fresh-second");
    entered.resolve();
    return next.promise;
  });
  const refresh = store.refresh("jobs");
  await vi.advanceTimersByTimeAsync(100);
  await entered.promise;
  expect(store.getSnapshot().jobs.issues).toEqual([issue]);
  expect(store.getSnapshot().jobs.rows.map((row) => row.jobId)).toEqual(["deleted", "newer", "boundary"]);
  next.resolve(jobsFixture([jobFixture("newer", "completed"), jobFixture("boundary", "completed")], "fresh-rest"));
  await refresh;
  expect(store.getSnapshot().jobs.rows.map((row) => [row.jobId, row.status])).toEqual([
    ["newer", "completed"],
    ["boundary", "completed"],
  ]);
  expect(store.getSnapshot().jobs.issues).toEqual([]);
});

test("an authoritative refresh keeps two served rows that share a delegate id", async () => {
  const client = activityClient();
  // The real hub serves a delegate id once per child, so an authoritative page
  // can carry two rows under one delegate id. The fresh walk must keep both as
  // the read returned them, not collapse them to the identity key.
  const twins = (): SessionDelegate[] => [
    delegateFixture("shared-id"),
    { ...delegateFixture("shared-id"), childRef: "remote:shared-id-other" },
  ];
  client.on("evener/thread/delegates/list", ({ scope }) => ({
    context: activityContext(),
    scope: scope ?? "session",
    page: { complete: true, issues: [] },
    delegates: twins(),
  }));
  const store = createOwnedStore(client);
  store.observe("delegates");
  await activityState(store, () => store.getSnapshot().delegates.complete);
  expect(store.getSnapshot().delegates.rows.map((row) => row.childRef)).toEqual([
    "remote:shared-id",
    "remote:shared-id-other",
  ]);
  await store.refresh("delegates");
  expect(store.getSnapshot().delegates.rows.map((row) => row.childRef)).toEqual([
    "remote:shared-id",
    "remote:shared-id-other",
  ]);
});

test.each([false, true])(
  "explicit later-page coverage survives root recovery (queued during refresh: %s)",
  async (queued) => {
    const client = activityClient(),
      store = createOwnedStore(client);
    client.on("evener/thread/jobs/list", () =>
      jobsFixture([jobFixture("deleted"), jobFixture("boundary")], "old-rest"),
    );
    store.observe("jobs");
    await activityState(store, () => !store.getSnapshot().jobs.loading && store.getSnapshot().jobs.hasMore);
    const partial = deferred<SessionJobsResponse>(),
      entered = deferred<void>();
    client.on("evener/thread/jobs/list", ({ cursor }) => {
      if (cursor) return jobsFixture([jobFixture("later")]);
      entered.resolve();
      return partial.promise;
    });
    const refresh = store.refresh("jobs");
    await entered.promise;
    const more = queued ? store.loadMore("jobs") : null;
    partial.resolve({
      ...jobsFixture([jobFixture("boundary")], "fresh-rest"),
      page: { complete: false, nextCursor: "fresh-rest", issues: [{ ref: "remote:child", code: "sourceUnavailable" }] },
    });
    await refresh;
    if (more) await more;
    else await store.loadMore("jobs");
    expect(store.getSnapshot().jobs.rows.map((row) => row.jobId)).toEqual(["deleted", "boundary", "later"]);
    const published: string[][] = [];
    store.subscribe(() => published.push(store.getSnapshot().jobs.rows.map((row) => row.jobId)));
    client.on("evener/thread/jobs/list", ({ cursor }) =>
      jobsFixture([jobFixture(cursor ? "later" : "boundary", "completed")], cursor ? undefined : "clean-rest"),
    );
    const recovery = store.refresh("jobs");
    await vi.advanceTimersByTimeAsync(100);
    expect(store.getSnapshot().jobs.rows.map((row) => row.jobId)).toEqual(["boundary", "later"]);
    await recovery;
    expect(published.every((ids) => ids.includes("later"))).toBe(true);
    expect(store.getSnapshot().jobs).toMatchObject({ complete: true, pending: false, issues: [] });
    expect(
      client.calls
        .filter((call) => call.method === "evener/thread/jobs/list")
        .slice(-2)
        .map((call) => call.params),
    ).toEqual([
      { ref: activityRef, scope: "session" },
      { ref: activityRef, scope: "session", cursor: "clean-rest", limit: 2 },
    ]);
  },
);

test("partial summary issues retain healthy counts and back off until source restoration", async () => {
  const client = activityClient();
  let unavailable = true;
  client.on("evener/thread/activity/read", () => ({
    ...summaryFixture(),
    refreshPending: unavailable,
    issues: unavailable ? [{ ref: "local:child", code: "unavailable" }] : [],
    watches: { known: !unavailable, total: 0, active: 0, failed: 0, completed: 0 },
  }));
  const store = createOwnedStore(client);
  store.start();
  await activityState(store, () => store.getSnapshot().summary !== null);
  expect(store.getSnapshot().summary?.jobs.known).toBe(true);
  expect(store.getSnapshot().summary?.watches.known).toBe(false);
  expect(store.getSnapshot().summaryState.pending).toBe(true);
  await vi.advanceTimersByTimeAsync(1000);
  expect(callsTo(client, "evener/thread/activity/read")).toBe(2);
  await vi.advanceTimersByTimeAsync(1000);
  expect(callsTo(client, "evener/thread/activity/read")).toBe(2);
  unavailable = false;
  await vi.advanceTimersByTimeAsync(1000);
  expect(store.getSnapshot().summary?.watches.known).toBe(true);
  expect(store.getSnapshot().summaryState.pending).toBe(false);
  unavailable = true;
  await store.refresh("summary");
  store.dispose();
  await vi.advanceTimersByTimeAsync(30000);
  expect(callsTo(client, "evener/thread/activity/read")).toBe(4);
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(0);
  expect(callsTo(client, "evener/thread/watches/list")).toBe(0);
});

for (const transition of ["dispose", "resync"] as const) {
  test(`partial summary publication fences recovery after listener ${transition}`, async () => {
    const client = activityClient();
    const store = createOwnedStore(client);
    store.start();
    await activityState(store, () => store.getSnapshot().summary !== null);
    let reads = 0;
    client.on("evener/thread/activity/read", () =>
      ++reads === 1 ? { ...summaryFixture(), issues: [{ ref: "local:child", code: "unavailable" }] } : summaryFixture(),
    );
    let changed = false;
    store.subscribe(() => {
      if (!changed && store.getSnapshot().summary?.issues?.length) {
        changed = true;
        if (transition === "dispose") store.dispose();
        else
          client.emitNotification({
            method: "evener/thread/resync",
            params: { ref: activityRef, threadId: "session" },
          });
      }
    });
    await store.refresh("summary");
    expect(changed).toBe(true);
    await vi.advanceTimersByTimeAsync(30000);
    expect(reads).toBe(transition === "dispose" ? 1 : 2);
  });
}

test("partial summary unavailable recovery pauses offline without collection demand", async () => {
  const client = activityClient();
  client.on("evener/thread/activity/read", () => ({
    ...summaryFixture(),
    issues: [{ ref: "local:child", code: "unavailable" }],
  }));
  const store = createOwnedStore(client);
  store.start();
  await activityState(store, () => store.getSnapshot().summary !== null);
  client.emitStateChange("reconnecting");
  await vi.advanceTimersByTimeAsync(30000);
  expect(callsTo(client, "evener/thread/activity/read")).toBe(1);
  client.on("evener/thread/activity/read", () => summaryFixture());
  client.emitReady();
  await activityState(store, () => !store.getSnapshot().summaryState.pending);
  expect(callsTo(client, "evener/thread/activity/read")).toBe(2);
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(0);
  expect(callsTo(client, "evener/thread/watches/list")).toBe(0);
});

test("legacy activity events do not duplicate scoped reads or refresh unrelated collections", async () => {
  const client = activityClient(),
    store = createOwnedStore(client);
  client.on("evener/thread/activity/read", () => ({
    ...summaryFixture(),
    delegates: { known: true, total: 1, active: 0, failed: 0, completed: 1 },
  }));
  store.start();
  store.observe("jobs");
  store.observe("delegates");
  store.observe("watches");
  await activityState(
    store,
    () =>
      store.getSnapshot().summary !== null &&
      store.getSnapshot().jobs.complete &&
      store.getSnapshot().delegates.complete &&
      store.getSnapshot().watches.complete &&
      !store.getSnapshot().summaryState.loading,
  );
  const job = { jobId: "shell-1", jobType: "shell", status: "running", outputBytes: 0 };
  client.emitNotification({ method: "evener/job/started", params: { threadId: "session", ref: activityRef, job } });
  client.emitNotification({
    method: "evener/job/finished",
    params: {
      threadId: "session",
      ref: activityRef,
      job: { ...job, status: "completed" },
    },
  });
  client.emitNotification({
    method: "evener/jobs/treeUpdated",
    params: { threadId: "session", ref: activityRef, revision: 2 },
  });
  client.emitNotification({
    method: "evener/delegate/updated",
    params: {
      threadId: "session",
      ref: activityRef,
      delegate: {
        runGeneration: 1,
        delegateId: "delegate-1",
        ownerSessionId: "session",
        rootSessionId: "session",
        childSessionId: "child",
        transcriptRef: "remote:child",
        type: "delegate",
        lifecycle: "idle",
        phase: "done",
        status: "completed",
        terminal: true,
        resumable: true,
        needsAttention: false,
        projectionRevision: 2,
      },
    },
  });
  // Await a real read so any legacy-triggered collection work has dispatched.
  await store.refresh("summary");
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(1);
  expect(callsTo(client, "evener/thread/delegates/list")).toBe(1);
  expect(callsTo(client, "evener/thread/watches/list")).toBe(1);

  client.on("evener/thread/jobs/list", () => jobsFixture([jobFixture("shell-1", "completed")]));
  activityChanged(client, ["summary", "jobs"]);
  await activityState(
    store,
    () =>
      store.getSnapshot().jobs.rows[0]?.status === "completed" &&
      !store.getSnapshot().jobs.loading &&
      !store.getSnapshot().summaryState.loading,
  );
  expect(callsTo(client, "evener/thread/jobs/list")).toBe(2);
  expect(callsTo(client, "evener/thread/delegates/list")).toBe(1);
  expect(callsTo(client, "evener/thread/watches/list")).toBe(1);
});

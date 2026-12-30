import type { HistoryUpdatedParams, ThreadQueueChangedParams } from "@evener/appwire-client";
import { flushUntil } from "@evener/appwire-client/testing/macrotask";
import { capability } from "@evener/appwire-client/testing/navigation";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { railLiveBands } from "../../shell/rail/liveBands";
import { railResources } from "../../shell/rail/railResources";
import { connectionStore, resetConnectionStoreForTests } from "../../stores/connection";
import { initNavigation, navigationStore, resetNavigationStoreForTests } from "../../stores/navigation/store";
import type { ProjectSessionOrderPref } from "../../stores/prefs";
import { resetThreadsStoreForTests, threadsStore } from "../../stores/threads";
import { CACHING, createDemoClient, WAITING } from "./world";

beforeEach(() => {
  vi.useFakeTimers();
});
afterEach(() => {
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  resetNavigationStoreForTests();
  vi.useRealTimers();
});

async function loadDemoNavigation(client: ReturnType<typeof createDemoClient>) {
  const release = initNavigation(client, capability());
  await navigationStore.getState().loadManifest();
  await navigationStore.getState().loadSection("live");
  await navigationStore.getState().loadSection("needs_you");
  await navigationStore.getState().loadCatalog("projects");
  await navigationStore.getState().loadProject("tidewatch");
  return release;
}

async function answer(client: ReturnType<typeof createDemoClient>, option: number) {
  const thread = await read(client);
  const asked = thread.turns?.[0]?.items?.find((item) => item.toolName === "ask_user");
  const { questions } = JSON.parse(asked?.argumentsJson ?? "{}");
  await client.request("turn/start", {
    ref: WAITING,
    threadId: thread.id,
    clientMutationId: `answer-${option}`,
    expectedInstanceId: thread.evener.instanceId ?? "",
    input: [{ type: "text", text: questions[0].options[option].label }],
  });
}

const read = async (client: ReturnType<typeof createDemoClient>, ref = WAITING) =>
  (await client.request("thread/read", { includeTurns: true, ref })).thread;

async function stop(client: ReturnType<typeof createDemoClient>, ref: string) {
  const { id, evener } = await read(client, ref);
  await client.request("turn/interrupt", {
    ref,
    threadId: id,
    clientMutationId: "stop",
    expectedInstanceId: evener.instanceId ?? "",
  } as Parameters<typeof client.request<"turn/interrupt">>[1]);
}

test.each([0, 1])("answering with option %i clears the question and plays the work to its end", async (option) => {
  const client = createDemoClient();
  expect((await read(client)).evener.askPending).toBe(true);
  await answer(client, option);
  expect(await read(client)).toMatchObject({ status: { type: "active" }, evener: { askPending: false } });

  await vi.runAllTimersAsync();
  const thread = await read(client);
  expect(thread.status.type).toBe("idle");
  const [asked, worked] = thread.turns ?? [];
  expect(worked).toMatchObject({ status: "completed" });
  expect(worked?.version).toBeGreaterThan(asked?.version ?? 0);
  expect(worked?.items?.every((item) => item.status !== "inProgress")).toBe(true);
  expect(worked?.items?.at(-1)?.type).toBe("agentMessage");
  expect(client.rejectedRequests).toEqual([]);
});

// 4s lands between steps; 5s lands while a tool call is running.
test.each([4_000, 5_000])("Stop after %i ms ends the work where it stands", async (ms) => {
  const client = createDemoClient();
  await answer(client, 0);
  await vi.advanceTimersByTimeAsync(ms);
  await stop(client, WAITING);
  const stopped = await read(client);
  expect(stopped.status.type).toBe("idle");
  expect(stopped.turns?.at(-1)?.status).toBe("interrupted");
  expect(stopped.turns?.at(-1)?.items?.some((item) => item.status === "inProgress")).toBe(false);

  await vi.runAllTimersAsync();
  expect(await read(client)).toEqual(stopped);
});

test("Stop settles the session that was already working", async () => {
  const client = createDemoClient();
  await stop(client, CACHING);
  const thread = await read(client, CACHING);
  expect(thread.status.type).toBe("idle");
  expect(thread.turns).toHaveLength(1);
  expect(thread.turns?.[0]?.status).toBe("interrupted");
  expect(thread.turns?.[0]?.items?.some((item) => item.status === "inProgress")).toBe(false);
});

test("Steer joins the running turn, and the work still finishes", async () => {
  const client = createDemoClient();
  await answer(client, 0);
  await vi.advanceTimersByTimeAsync(5_000);
  const { id, evener } = await read(client);
  await client.request("turn/steer", {
    ref: WAITING,
    threadId: id,
    clientMutationId: "steer",
    expectedInstanceId: evener.instanceId ?? "",
    input: [{ type: "text", text: "Leave the tide code alone." }],
  });
  const steered = await read(client);
  expect(steered.status.type).toBe("active");
  expect(steered.turns).toHaveLength(2);
  expect(steered.turns?.at(-1)?.items?.some((item) => item.clientMutationId === "steer")).toBe(true);

  await vi.runAllTimersAsync();
  const done = await read(client);
  expect(done.status.type).toBe("idle");
  expect(done.turns?.at(-1)?.status).toBe("completed");
  expect(done.turns?.at(-1)?.items?.some((item) => item.status === "inProgress")).toBe(false);
  expect(done.turns?.at(-1)?.items?.some((item) => item.clientMutationId === "steer")).toBe(true);
});

test("queue advertises support, holds mid-turn input, and drains it when the turn completes", async () => {
  const client = createDemoClient();
  const queueEvents: ThreadQueueChangedParams[] = [];
  client.onNotification((notification) => {
    if (notification.method === "thread/queueChanged") {
      queueEvents.push(notification.params);
    }
  });
  const initial = await read(client);
  expect(initial.evener.capabilities.queue).toBe(true);

  await answer(client, 0);
  await vi.advanceTimersByTimeAsync(2_000);
  const active = await read(client);
  const queueResp = await client.request("turn/queue", {
    ref: WAITING,
    clientMutationId: "queued-1",
    expectedInstanceId: active.evener.instanceId ?? "",
    input: [{ type: "text", text: "queued-sentinel-1" }],
  });
  expect(queueResp.receipt.disposition).toBe("applied");
  expect(queueResp.receipt.queueEntryIds).toHaveLength(1);

  const replay = await client.request("turn/queue", {
    ref: WAITING,
    clientMutationId: "queued-1",
    expectedInstanceId: active.evener.instanceId ?? "",
    input: [{ type: "text", text: "queued-sentinel-1" }],
  });
  expect(replay.receipt.disposition).toBe("replayed");

  const queued = await read(client);
  expect(queued.evener.queue).toMatchObject({
    depth: 1,
    revision: 1,
    ids: queueResp.receipt.queueEntryIds,
    clientMutationIds: ["queued-1"],
  });
  expect(queueEvents).toHaveLength(1);
  expect(queueEvents[0]).toMatchObject({
    ref: WAITING,
    queue: { depth: 1, revision: 1, ids: queueResp.receipt.queueEntryIds, clientMutationIds: ["queued-1"] },
  });
  expect(queued.turns).toHaveLength(2);

  await vi.runAllTimersAsync();
  const done = await read(client);
  expect(done.status.type).toBe("idle");
  expect(done.evener.queue).toMatchObject({ depth: 0, revision: 2 });
  expect(queueEvents).toHaveLength(2);
  expect(queueEvents[1]).toMatchObject({
    ref: WAITING,
    queue: { depth: 0, revision: 2 },
    consumedClientMutationIds: ["queued-1"],
  });
  expect(done.turns).toHaveLength(3);
  expect(done.turns?.at(-1)?.status).toBe("completed");
  expect(done.turns?.at(-1)?.items?.some((item) => item.clientMutationId === "queued-1")).toBe(true);
  expect(client.rejectedRequests).toEqual([]);
});

test("queueing behind the preloaded working session schedules completion and drains", async () => {
  const client = createDemoClient();
  const queueEvents: ThreadQueueChangedParams[] = [];
  client.onNotification((notification) => {
    if (notification.method === "thread/queueChanged") {
      queueEvents.push(notification.params);
    }
  });
  const active = await read(client, CACHING);
  const queued = await client.request("turn/queue", {
    ref: CACHING,
    clientMutationId: "caching-q1",
    expectedInstanceId: active.evener.instanceId ?? "",
    input: [{ type: "text", text: "caching-sentinel" }],
  });
  expect(queued.receipt.disposition).toBe("applied");

  await vi.runAllTimersAsync();
  const done = await read(client, CACHING);
  expect(done.status.type).toBe("idle");
  expect(done.evener.queue).toMatchObject({ depth: 0, revision: 2 });
  expect(queueEvents.map((event) => event.queue.revision)).toEqual([1, 2]);
  expect(queueEvents[1]?.consumedClientMutationIds).toEqual(["caching-q1"]);
  expect(done.turns?.at(-1)?.items?.some((item) => item.clientMutationId === "caching-q1")).toBe(true);
});

test("queued input supports cancel replay, promote, drainAsSteer, refuses non-text, and survives Stop", async () => {
  const client = createDemoClient();
  await answer(client, 0);
  await vi.advanceTimersByTimeAsync(1_000);
  const active = await read(client);
  const expectedInstanceId = active.evener.instanceId ?? "";

  await expect(
    client.request("turn/queue", {
      ref: WAITING,
      clientMutationId: "q-image",
      expectedInstanceId,
      input: [{ type: "localImage", path: "/tmp/example.png" }],
    }),
  ).rejects.toBeInstanceOf(Error);
  expect((await read(client)).evener.queue?.depth).toBe(0);

  const first = await client.request("turn/queue", {
    ref: WAITING,
    clientMutationId: "q-cancel",
    expectedInstanceId,
    input: [{ type: "text", text: "sentinel-cancel" }],
  });
  const second = await client.request("turn/queue", {
    ref: WAITING,
    clientMutationId: "q-promote",
    expectedInstanceId,
    input: [{ type: "text", text: "sentinel-promote" }],
  });
  const third = await client.request("turn/queue", {
    ref: WAITING,
    clientMutationId: "q-drain",
    expectedInstanceId,
    input: [{ type: "text", text: "sentinel-drain" }],
  });

  const cancelled = await client.request("turn/cancelQueued", {
    ref: WAITING,
    index: 0,
    clientMutationId: "cancel-op",
    expectedInstanceId,
    expectedEntryId: first.receipt.queueEntryIds?.[0] ?? "",
  });
  expect(cancelled.removedText).toBe("sentinel-cancel");
  expect(cancelled.receipt.disposition).toBe("applied");

  const cancelReplay = await client.request("turn/cancelQueued", {
    ref: WAITING,
    index: 0,
    clientMutationId: "cancel-op",
    expectedInstanceId,
    expectedEntryId: first.receipt.queueEntryIds?.[0] ?? "",
  });
  expect(cancelReplay.removedText).toBe("sentinel-cancel");
  expect(cancelReplay.receipt.disposition).toBe("replayed");
  expect((await read(client)).evener.queue?.depth).toBe(2);

  const promoted = await client.request("turn/promoteQueuedAsSteer", {
    ref: WAITING,
    index: 0,
    clientMutationId: "promote-op",
    expectedInstanceId,
    expectedEntryId: second.receipt.queueEntryIds?.[0] ?? "",
  });
  expect(promoted.receipt.consumedClientMutationIds).toEqual(["q-promote"]);

  const beforeDrain = await read(client);
  expect(beforeDrain.evener.queue?.ids).toEqual(third.receipt.queueEntryIds);
  const drained = await client.request("turn/drainAsSteer", {
    ref: WAITING,
    clientMutationId: "drain-op",
    expectedInstanceId,
    expectedQueueRevision: beforeDrain.evener.queue?.revision ?? 0,
    input: [{ type: "text", text: "sentinel-extra" }],
  });
  expect(drained.receipt.consumedClientMutationIds).toEqual(["q-drain"]);
  const afterDrain = await read(client);
  expect(afterDrain.evener.queue?.depth).toBe(0);
  const activeItems = afterDrain.turns?.at(-1)?.items ?? [];
  expect(activeItems.some((item) => item.clientMutationId === "q-promote")).toBe(true);
  expect(activeItems.some((item) => item.clientMutationId === "q-drain")).toBe(true);
  expect(activeItems.some((item) => item.clientMutationId === "drain-op")).toBe(true);

  await client.request("turn/queue", {
    ref: WAITING,
    clientMutationId: "q-stop",
    expectedInstanceId,
    input: [{ type: "text", text: "sentinel-stop" }],
  });
  await stop(client, WAITING);
  const stopped = await read(client);
  expect(stopped.turns?.at(-1)?.status).toBe("interrupted");
  expect(stopped.evener.queue).toMatchObject({ depth: 1, clientMutationIds: ["q-stop"] });
});

test("a surface outside the demo refuses without naming the missing method", async () => {
  const client = createDemoClient();
  const method = "evener/jobs/output";
  const refusal = await client.request(method, { ref: WAITING, jobId: "job" }).then(
    () => undefined,
    (error: Error) => error,
  );
  expect(refusal).toBeInstanceOf(Error);
  expect(refusal?.message).not.toContain(method);
});

test("the demo's Live and Projects orders both respond to the session order preference", async () => {
  const client = createDemoClient();
  const release = await loadDemoNavigation(client);
  try {
    const state = navigationStore.getState();
    const liveIdleOrder = (order: ProjectSessionOrderPref) => {
      const resources = railResources(state, { order });
      return railLiveBands(resources.live, resources.needsYou, () => true, order).idle.map(
        ({ session }) => session.ref,
      );
    };
    const projectOrder = (order: ProjectSessionOrderPref) => {
      const project = railResources(state, { order }).projects.find((candidate) => candidate.key === "tidewatch");
      return (project?.sessions ?? []).map((session) => session.ref);
    };

    const createdIdle = liveIdleOrder("createdAt");
    const activityIdle = liveIdleOrder("lastActivity");
    expect(createdIdle).toHaveLength(2);
    expect(new Set(createdIdle)).toEqual(new Set(activityIdle));
    expect(createdIdle).not.toEqual(activityIdle);

    const createdProject = projectOrder("createdAt");
    const activityProject = projectOrder("lastActivity");
    expect(createdProject).toHaveLength(4);
    expect(new Set(createdProject)).toEqual(new Set(activityProject));
    expect(createdProject).not.toEqual(activityProject);
  } finally {
    release();
  }
});

test("the demo's session summaries and threads share creation and activity times", async () => {
  const client = createDemoClient();
  const release = await loadDemoNavigation(client);
  try {
    const state = navigationStore.getState();
    const sessions = railResources(state).live;
    expect(sessions).toHaveLength(4);
    for (const summary of sessions) {
      const created = Date.parse(summary.created_at ?? "");
      const updated = Date.parse(summary.updated_at ?? "");
      expect(Number.isFinite(created)).toBe(true);
      expect(Number.isFinite(updated)).toBe(true);
      expect(updated).toBeGreaterThan(created);
      const thread = (await client.request("thread/read", { includeTurns: true, ref: summary.ref })).thread;
      expect(thread.createdAt).toBe(created / 1000);
      expect(thread.updatedAt).toBe(updated / 1000);
    }

    const waiting = await read(client);
    const answeredAt = Date.now();
    await answer(client, 0);
    expect((await read(client)).updatedAt).toBe(answeredAt / 1000);
    await vi.runAllTimersAsync();
    const done = await read(client);
    const completedAt = done.turns?.at(-1)?.completedAt ?? 0;
    expect(completedAt).toBeGreaterThan(answeredAt);
    expect(done.createdAt).toBe(waiting.createdAt);
    expect(done.updatedAt).toBe(completedAt / 1000);
    const refreshed = railResources(navigationStore.getState());
    for (const rows of [refreshed.live, refreshed.projects[0]?.sessions ?? []]) {
      for (const original of sessions) {
        expect(rows.find((row) => row.ref === original.ref)).toMatchObject({
          created_at: original.created_at,
          updated_at: original.ref === WAITING ? new Date(completedAt).toISOString() : original.updated_at,
        });
      }
    }
  } finally {
    release();
  }
});

test("demo playback updates an open thread without rereading history for each step", async () => {
  const client = createDemoClient();
  connectionStore.getState().connect(client);
  await threadsStore.getState().ensureThread(WAITING);
  const model = threadsStore.getState().threads.get(WAITING);
  const asked = model?.turns[0]?.items.find((item) => item.toolName === "ask_user");
  const { questions } = JSON.parse(asked?.argumentsJSON ?? "{}");
  const updates: HistoryUpdatedParams[] = [];
  client.onNotification((notification) => {
    if (notification.method === "history/updated") updates.push(notification.params);
  });

  await client.request("turn/start", {
    ref: WAITING,
    threadId: model?.threadId ?? "",
    clientMutationId: "answer-0",
    expectedInstanceId: model?.instanceId ?? "",
    input: [{ type: "text", text: questions[0].options[0].label }],
  });
  await vi.runAllTimersAsync();

  const reads = client.calls.filter((call) => call.method === "thread/read");
  expect(reads).toHaveLength(1);
  expect(updates.length).toBeGreaterThan(1);
  expect(updates.every((update) => (update.items ?? []).length <= 1)).toBe(true);
  const played = threadsStore.getState().threads.get(WAITING);
  expect(played?.status.type).toBe("idle");
  expect(played?.turns.at(-1)?.status).toBe("completed");
  const recorded = (await read(client)).turns?.at(-1)?.items;
  expect(played?.turns.at(-1)?.items.map(({ id, status }) => ({ id, status }))).toEqual(
    recorded?.map(({ id, status }) => ({ id, status })),
  );
});

test("a real history identity change still rereads and recovers the open demo thread", async () => {
  const client = createDemoClient();
  connectionStore.getState().connect(client);
  await threadsStore.getState().ensureThread(WAITING);
  const opened = threadsStore.getState().threads.get(WAITING);
  const readsAfterOpen = client.calls.filter((call) => call.method === "thread/read").length;

  client.emitNotification({
    method: "history/updated",
    params: {
      threadId: opened?.threadId ?? "",
      ref: WAITING,
      bootGeneration: "1",
      epoch: 1,
      snapshot: { incarnation: "inc-2", length: 1 },
      items: [],
    },
  });
  await flushUntil(() => client.calls.filter((call) => call.method === "thread/read").length > readsAfterOpen);
  await flushUntil(() => threadsStore.getState().threads.get(WAITING)?.history?.invalidatedAtGeneration === undefined);

  expect(client.calls.filter((call) => call.method === "thread/read")).toHaveLength(readsAfterOpen + 1);
  expect(threadsStore.getState().threads.get(WAITING)?.history?.turns.length).toBeGreaterThan(0);
});

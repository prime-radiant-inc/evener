// @vitest-environment node
import { expect, test } from "vitest";
import { WireError } from "./errors";
import { SessionActivityStore } from "./sessionActivityStore";
import { activityClient, activityRef, activityState, threadFixture } from "./sessionActivityTestUtils";
import { deferred } from "./testing/deferred";
import { callsTo } from "./testing/fakeClient";
import { acquireThreadSubscription, retireThreadSubscriptions, wireThreadSubscriptions } from "./threadSubscription";
import type { ThreadReadResponse } from "./types.gen";

test("wireThreadSubscriptions wires one registry and retirement releases it", () => {
  const client = activityClient();
  wireThreadSubscriptions(client);
  expect(client.listenerCount).toBe(2); // connection state + status notifications
  wireThreadSubscriptions(client);
  expect(client.listenerCount).toBe(2); // idempotent for one client
  retireThreadSubscriptions(client);
  expect(client.listenerCount).toBe(0);
});

test("a status frame keeps shared metadata current across a closed and re-opened viewer", async () => {
  const client = activityClient();
  const response: ThreadReadResponse = {
    thread: { ...threadFixture().thread, id: "wire-root", sessionId: "root-session", status: { type: "active" } },
  };
  client.on("thread/read", () => response);
  // The transcript owner keeps the wire subscription alive across the
  // inspector's lifetime, so re-opening must reuse it rather than re-read.
  const transcript = acquireThreadSubscription(client, activityRef);
  await transcript.ensure();
  const inspector = acquireThreadSubscription(client, activityRef);
  await inspector.ensure();
  expect(inspector.metadata?.()?.status).toEqual({ type: "active" });

  client.emitNotification({
    method: "thread/status/changed",
    params: { ref: activityRef, threadId: "wire-root", status: { type: "idle" } },
  });
  expect(transcript.metadata?.()?.status).toEqual({ type: "idle" });

  inspector.release();
  const reopened = acquireThreadSubscription(client, activityRef);
  await reopened.ensure();
  expect(callsTo(client, "thread/read")).toBe(1);
  expect(reopened.metadata?.()).toEqual({
    threadId: "wire-root",
    sessionId: "root-session",
    status: { type: "idle" },
    askPending: false,
    awaitingAnswer: false,
  });
  reopened.release();
  transcript.release();
});

// Holders of the shared metadata compare it by identity to tell a real update
// from a frame that repeats what they already have. A frame carrying the same
// status and flags must leave the object (and its status arrays) alone.
test("an unchanged status frame keeps the shared metadata identity", async () => {
  const client = activityClient();
  client.on("thread/read", () => ({
    thread: { ...threadFixture().thread, id: "wire-root", sessionId: "root-session", status: { type: "idle" } },
  }));
  const lease = acquireThreadSubscription(client, activityRef);
  await lease.ensure();
  const first = lease.metadata();
  expect(first).not.toBeNull();

  client.emitNotification({
    method: "thread/status/changed",
    params: { ref: activityRef, threadId: "wire-root", status: { type: "idle" } },
  });
  expect(lease.metadata()).toBe(first);

  client.emitNotification({
    method: "thread/status/changed",
    params: { ref: activityRef, threadId: "wire-root", status: { type: "active", activeFlags: ["streaming"] } },
  });
  const changed = lease.metadata();
  expect(changed).not.toBe(first);
  expect(changed?.status).toEqual({ type: "active", activeFlags: ["streaming"] });

  client.emitNotification({
    method: "thread/status/changed",
    params: { ref: activityRef, threadId: "wire-root", status: { type: "active", activeFlags: ["streaming"] } },
  });
  expect(lease.metadata()).toBe(changed);
  lease.release();
});

test("a read issued before a newer status frame cannot revert the shared status", async () => {
  const client = activityClient(),
    late = deferred<ThreadReadResponse>(),
    entered = deferred<void>();
  const active: ThreadReadResponse = {
    thread: { ...threadFixture().thread, id: "wire-root", sessionId: "root-session", status: { type: "active" } },
  };
  let reads = 0;
  client.on("thread/read", () => {
    reads += 1;
    if (reads === 1) return active;
    entered.resolve();
    return late.promise;
  });
  const transcript = acquireThreadSubscription(client, activityRef);
  await transcript.ensure();
  expect(transcript.metadata?.()?.status).toEqual({ type: "active" });

  // This read is issued while the thread is active; the frame that lands
  // while it is on the wire is newer than the snapshot it will carry.
  const inspector = acquireThreadSubscription(client, activityRef);
  const pending = inspector.read({ includeTurns: true });
  await entered.promise;
  client.emitNotification({
    method: "thread/status/changed",
    params: { ref: activityRef, threadId: "wire-root", status: { type: "idle" } },
  });
  expect(transcript.metadata?.()?.status).toEqual({ type: "idle" });

  late.resolve(active);
  expect(await pending).toBe(active);
  expect(transcript.metadata?.()?.status).toEqual({ type: "idle" });
  inspector.release();
  const reopened = acquireThreadSubscription(client, activityRef);
  await reopened.ensure();
  expect(reopened.metadata?.()?.status).toEqual({ type: "idle" });
  expect(callsTo(client, "thread/read")).toBe(2);
  reopened.release();
  transcript.release();
});

test("a delayed read cannot revert askPending set by a newer status frame", async () => {
  const client = activityClient(),
    late = deferred<ThreadReadResponse>(),
    entered = deferred<void>();
  const question: ThreadReadResponse = {
    thread: {
      ...threadFixture().thread,
      id: "wire-root",
      sessionId: "root-session",
      status: { type: "awaiting" },
      evener: { ...threadFixture().thread.evener, askPending: true },
    },
  };
  let reads = 0;
  client.on("thread/read", () => {
    reads += 1;
    if (reads === 1) return question;
    entered.resolve();
    return late.promise;
  });
  const transcript = acquireThreadSubscription(client, activityRef);
  await transcript.ensure();
  expect(transcript.metadata?.()?.askPending).toBe(true);

  const inspector = acquireThreadSubscription(client, activityRef);
  const pending = inspector.read({ includeTurns: true });
  await entered.promise;
  client.emitNotification({
    method: "thread/status/changed",
    params: { ref: activityRef, threadId: "wire-root", status: { type: "awaiting" }, askPending: false },
  });
  expect(transcript.metadata?.()?.askPending).toBe(false);

  late.resolve(question);
  expect(await pending).toBe(question);
  expect(transcript.metadata?.()?.askPending).toBe(false);
  inspector.release();
  transcript.release();
});

test("a status frame before the initial read applies its askPending once the read lands", async () => {
  const client = activityClient(),
    late = deferred<ThreadReadResponse>(),
    entered = deferred<void>();
  const read: ThreadReadResponse = {
    thread: {
      ...threadFixture().thread,
      id: "wire-root",
      sessionId: "root-session",
      evener: { ...threadFixture().thread.evener, askPending: false },
    },
  };
  client.on("thread/read", () => {
    entered.resolve();
    return late.promise;
  });
  const lease = acquireThreadSubscription(client, activityRef);
  const ensuring = lease.ensure();
  await entered.promise;
  expect(lease.metadata?.()).toBeNull();
  client.emitNotification({
    method: "thread/status/changed",
    params: { ref: activityRef, threadId: "wire-root", status: { type: "awaiting" }, askPending: true },
  });
  expect(lease.metadata?.()).toBeNull();
  late.resolve(read);
  await ensuring;
  expect(lease.metadata?.()?.askPending).toBe(true);
  lease.release();
});

test("escalation frames keep shared approval metadata current across multiple approvals", async () => {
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
  const response: ThreadReadResponse = {
    thread: {
      ...threadFixture().thread,
      id: "wire-root",
      sessionId: "root-session",
      evener: {
        ...threadFixture().thread.evener,
        pendingEscalations: [escalation("esc_1"), escalation("esc_2")],
      },
    },
  };
  client.on("thread/read", () => response);
  const lease = acquireThreadSubscription(client, activityRef);
  await lease.ensure();
  expect(lease.metadata?.()).toMatchObject({
    approvalPending: true,
    pendingEscalationIds: ["esc_1", "esc_2"],
  });

  client.emitNotification({
    method: "evener/sandbox/escalation/resolved",
    params: { threadId: "wire-root", ref: activityRef, escalationId: "esc_1" },
  });
  expect(lease.metadata?.()).toMatchObject({
    approvalPending: true,
    pendingEscalationIds: ["esc_2"],
  });

  client.emitNotification({
    method: "evener/sandbox/escalation/resolved",
    params: { threadId: "wire-root", ref: activityRef, escalationId: "esc_2" },
  });
  expect(lease.metadata?.()?.approvalPending).toBe(false);
  expect(lease.metadata?.()?.pendingEscalationIds ?? []).toEqual([]);

  client.emitNotification({
    method: "evener/sandbox/escalation/requested",
    params: escalation("esc_3"),
  });
  expect(lease.metadata?.()).toMatchObject({
    approvalPending: true,
    pendingEscalationIds: ["esc_3"],
  });
  lease.release();
});

test("a resolved frame before the initial response keeps the other pending approval", async () => {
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
  const read: ThreadReadResponse = {
    thread: {
      ...threadFixture().thread,
      id: "wire-root",
      sessionId: "root-session",
      evener: {
        ...threadFixture().thread.evener,
        pendingEscalations: [escalation("esc_1"), escalation("esc_2")],
      },
    },
  };
  client.on("thread/read", () => {
    entered.resolve();
    return late.promise;
  });
  const lease = acquireThreadSubscription(client, activityRef);
  const ensuring = lease.ensure();
  await entered.promise;
  client.emitNotification({
    method: "evener/sandbox/escalation/resolved",
    params: { threadId: "wire-root", ref: activityRef, escalationId: "esc_1" },
  });
  late.resolve(read);
  await ensuring;
  expect(lease.metadata?.()).toMatchObject({
    approvalPending: true,
    pendingEscalationIds: ["esc_2"],
  });
  lease.release();
});

test("a read started after an askPending=false frame cannot restore the older question snapshot", async () => {
  const client = activityClient();
  const question = {
    ...threadFixture().thread,
    id: "wire-root",
    sessionId: "root-session",
    status: { type: "awaiting" as const },
    evener: { ...threadFixture().thread.evener, askPending: true },
  };
  client.on("thread/read", () => {
    return { thread: question };
  });
  const lease = acquireThreadSubscription(client, activityRef);
  await lease.ensure();
  expect(lease.metadata?.()?.askPending).toBe(true);
  client.emitNotification({
    method: "thread/status/changed",
    params: { ref: activityRef, threadId: "wire-root", status: { type: "idle" }, askPending: false },
  });
  expect(lease.metadata?.()?.askPending).toBe(false);
  await lease.read({ includeTurns: true });
  expect(lease.metadata?.()?.askPending).toBe(false);
  lease.release();
});

test("a resync clears requested approvals that the recovery snapshot resolves", async () => {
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
  const pending: ThreadReadResponse = {
    thread: {
      ...threadFixture().thread,
      id: "wire-root",
      sessionId: "root-session",
      evener: { ...threadFixture().thread.evener, pendingEscalations: [escalation("esc_1")] },
    },
  };
  const recovered: ThreadReadResponse = {
    thread: { ...pending.thread, evener: { ...threadFixture().thread.evener } },
  };
  let reads = 0;
  client.on("thread/read", () => {
    reads += 1;
    return reads === 1 ? pending : recovered;
  });
  const lease = acquireThreadSubscription(client, activityRef);
  await lease.ensure();
  expect(lease.metadata?.()?.pendingEscalationIds).toEqual(["esc_1"]);
  client.emitNotification({
    method: "evener/thread/resync",
    params: { ref: activityRef, threadId: "wire-root" },
  });
  await lease.read({ includeTurns: true });
  expect(lease.metadata?.()?.approvalPending).toBe(false);
  expect(lease.metadata?.()?.pendingEscalationIds).toEqual([]);
  client.emitNotification({
    method: "evener/sandbox/escalation/requested",
    params: escalation("esc_2"),
  });
  expect(lease.metadata?.()?.pendingEscalationIds).toEqual(["esc_2"]);
  client.emitNotification({
    method: "evener/sandbox/escalation/resolved",
    params: { threadId: "wire-root", ref: activityRef, escalationId: "esc_2" },
  });
  expect(lease.metadata?.()?.approvalPending).toBe(false);
  expect(lease.metadata?.()?.pendingEscalationIds).toEqual([]);
  lease.release();
});

test("a resync lets the recovery snapshot restore an ask hidden by the cached answer", async () => {
  const client = activityClient();
  const idle: ThreadReadResponse = {
    thread: {
      ...threadFixture().thread,
      id: "wire-root",
      sessionId: "root-session",
      evener: { ...threadFixture().thread.evener, askPending: false },
    },
  };
  const question: ThreadReadResponse = {
    thread: {
      ...idle.thread,
      status: { type: "awaiting" },
      evener: { ...idle.thread.evener, askPending: true },
    },
  };
  let reads = 0;
  client.on("thread/read", () => {
    reads += 1;
    return reads === 1 ? idle : question;
  });
  const lease = acquireThreadSubscription(client, activityRef);
  await lease.ensure();
  expect(lease.metadata?.()?.askPending).toBe(false);
  client.emitNotification({
    method: "evener/thread/resync",
    params: { ref: activityRef, threadId: "wire-root" },
  });
  await lease.read({ includeTurns: true });
  expect(lease.metadata?.()?.askPending).toBe(true);
  lease.release();
});

test("successive snapshots can change askPending until a status frame makes it authoritative", async () => {
  const client = activityClient();
  let askPending = true;
  let awaiting = true;
  client.on("thread/read", () => ({
    thread: {
      ...threadFixture().thread,
      id: "wire-root",
      sessionId: "root-session",
      status: awaiting ? { type: "awaiting" } : { type: "idle" },
      evener: { ...threadFixture().thread.evener, askPending },
    },
  }));
  const lease = acquireThreadSubscription(client, activityRef);
  await lease.ensure();
  expect(lease.metadata?.()?.askPending).toBe(true);
  askPending = false;
  awaiting = false;
  await lease.read({ includeTurns: true });
  expect(lease.metadata?.()?.askPending).toBe(false);
  askPending = true;
  awaiting = true;
  await lease.read({ includeTurns: true });
  expect(lease.metadata?.()?.askPending).toBe(true);
  client.emitNotification({
    method: "thread/status/changed",
    params: { ref: activityRef, threadId: "wire-root", status: { type: "awaiting" }, askPending: false },
  });
  await lease.read({ includeTurns: true });
  expect(lease.metadata?.()?.askPending).toBe(false);
  lease.release();
});

test("a status frame's status survives the initial snapshot", async () => {
  const client = activityClient();
  const initial = deferred<ThreadReadResponse>(),
    entered = deferred<void>();
  const idle: ThreadReadResponse = {
    thread: {
      ...threadFixture().thread,
      id: "wire-root",
      sessionId: "root-session",
      status: { type: "idle" },
      evener: { ...threadFixture().thread.evener, askPending: false },
    },
  };
  client.on("thread/read", () => {
    entered.resolve();
    return initial.promise;
  });
  const lease = acquireThreadSubscription(client, activityRef);
  const ensuring = lease.ensure();
  await entered.promise;
  client.emitNotification({
    method: "thread/status/changed",
    params: { ref: activityRef, threadId: "wire-root", status: { type: "awaiting" }, askPending: true },
  });
  initial.resolve(idle);
  await ensuring;
  expect(lease.metadata?.()?.status.type).toBe("awaiting");
  expect(lease.metadata?.()?.askPending).toBe(true);
  lease.release();
});

test("escalation frames update every membership for the thread", async () => {
  const client = activityClient();
  client.on("thread/read", () => ({
    thread: {
      ...threadFixture().thread,
      id: "wire-root",
      sessionId: "root-session",
      evener: { ...threadFixture().thread.evener, askPending: false },
    },
  }));
  const first = acquireThreadSubscription(client, activityRef),
    second = acquireThreadSubscription(client, "remote:canonical-root");
  await Promise.all([first.ensure(), second.ensure()]);
  const escalation = {
    threadId: "wire-root",
    ref: activityRef,
    escalationId: "esc_1",
    mode: "read-only",
    tool: "read_file",
    kind: "file",
    deniedPath: "/outside",
  };
  client.emitNotification({ method: "evener/sandbox/escalation/requested", params: escalation });
  for (const lease of [first, second]) {
    expect(lease.metadata?.()?.approvalPending).toBe(true);
    expect(lease.metadata?.()?.pendingEscalationIds).toEqual(["esc_1"]);
  }
  client.emitNotification({
    method: "evener/sandbox/escalation/resolved",
    params: { threadId: "wire-root", ref: activityRef, escalationId: "esc_1" },
  });
  for (const lease of [first, second]) {
    expect(lease.metadata?.()?.approvalPending).toBe(false);
    expect(lease.metadata?.()?.pendingEscalationIds).toEqual([]);
  }
  first.release();
  second.release();
});

test("a resync clears ask authority on every membership for the thread", async () => {
  const client = activityClient();
  let askPending = true;
  client.on("thread/read", () => ({
    thread: {
      ...threadFixture().thread,
      id: "wire-root",
      sessionId: "root-session",
      status: { type: "awaiting" },
      evener: { ...threadFixture().thread.evener, askPending },
    },
  }));
  const first = acquireThreadSubscription(client, activityRef),
    second = acquireThreadSubscription(client, "remote:canonical-root");
  await Promise.all([first.ensure(), second.ensure()]);
  expect(first.metadata?.()?.askPending).toBe(true);
  expect(second.metadata?.()?.askPending).toBe(true);
  client.emitNotification({
    method: "thread/status/changed",
    params: { ref: activityRef, threadId: "wire-root", status: { type: "awaiting" }, askPending: false },
  });
  expect(first.metadata?.()?.askPending).toBe(false);
  expect(second.metadata?.()?.askPending).toBe(false);
  client.emitNotification({
    method: "evener/thread/resync",
    params: { ref: activityRef, threadId: "wire-root" },
  });
  askPending = true;
  await Promise.all([first.read({ includeTurns: true }), second.read({ includeTurns: true })]);
  expect(first.metadata?.()?.askPending).toBe(true);
  expect(second.metadata?.()?.askPending).toBe(true);
  first.release();
  second.release();
});

test("a resync discards an askPending frame received before the recovery snapshot", async () => {
  const client = activityClient();
  const initial = deferred<ThreadReadResponse>(),
    entered = deferred<void>();
  const idle: ThreadReadResponse = {
    thread: {
      ...threadFixture().thread,
      id: "wire-root",
      sessionId: "root-session",
      status: { type: "idle" },
      evener: { ...threadFixture().thread.evener, askPending: false },
    },
  };
  let reads = 0;
  client.on("thread/read", () => {
    reads += 1;
    if (reads === 1) {
      entered.resolve();
      return initial.promise;
    }
    return idle;
  });
  const lease = acquireThreadSubscription(client, activityRef);
  const ensuring = lease.ensure();
  await entered.promise;
  client.emitNotification({
    method: "thread/status/changed",
    params: { ref: activityRef, threadId: "wire-root", status: { type: "awaiting" }, askPending: true },
  });
  client.emitNotification({
    method: "evener/thread/resync",
    params: { ref: activityRef, threadId: "wire-root" },
  });
  initial.resolve(idle);
  await ensuring;
  await lease.read({ includeTurns: true });
  expect(lease.metadata?.()?.askPending).toBe(false);
  lease.release();
});

test("a live ask frame survives the replacement thread's delayed snapshot", async () => {
  const client = activityClient();
  const replacement = deferred<ThreadReadResponse>(),
    entered = deferred<void>();
  const old: ThreadReadResponse = {
    thread: {
      ...threadFixture().thread,
      id: "wire-old",
      sessionId: "root-session",
      status: { type: "idle" },
      evener: { ...threadFixture().thread.evener, askPending: false },
    },
  };
  const fresh: ThreadReadResponse = {
    thread: {
      ...threadFixture().thread,
      id: "wire-new",
      sessionId: "root-session",
      status: { type: "idle" },
      evener: { ...threadFixture().thread.evener, askPending: false },
    },
  };
  let reads = 0;
  client.on("thread/read", () => {
    reads += 1;
    if (reads === 1) return old;
    entered.resolve();
    return replacement.promise;
  });
  const lease = acquireThreadSubscription(client, activityRef);
  await lease.ensure();
  client.emitNotification({
    method: "evener/thread/resync",
    params: { ref: activityRef, threadId: "wire-new" },
  });
  const reading = lease.read({ includeTurns: true });
  await entered.promise;
  client.emitNotification({
    method: "thread/status/changed",
    params: { ref: activityRef, threadId: "wire-new", status: { type: "awaiting" }, askPending: true },
  });
  replacement.resolve(fresh);
  await reading;
  expect(lease.metadata?.()?.askPending).toBe(true);
  lease.release();
});

test("a read in flight across a resync cannot reseed stale ask metadata", async () => {
  const client = activityClient(),
    old = deferred<ThreadReadResponse>(),
    entered = deferred<void>();
  const idle: ThreadReadResponse = {
    thread: {
      ...threadFixture().thread,
      id: "wire-root",
      sessionId: "root-session",
      evener: { ...threadFixture().thread.evener, askPending: false },
    },
  };
  const question: ThreadReadResponse = {
    thread: {
      ...idle.thread,
      status: { type: "awaiting" },
      evener: { ...idle.thread.evener, askPending: true },
    },
  };
  let reads = 0;
  client.on("thread/read", () => {
    reads += 1;
    if (reads === 1) return idle;
    if (reads === 2) {
      entered.resolve();
      return old.promise;
    }
    return question;
  });
  const lease = acquireThreadSubscription(client, activityRef);
  await lease.ensure();
  const beforeResync = lease.read({ includeTurns: true });
  await entered.promise;
  client.emitNotification({
    method: "evener/thread/resync",
    params: { ref: activityRef, threadId: "wire-root" },
  });
  old.resolve(idle);
  await beforeResync;
  await lease.read({ includeTurns: true });
  expect(lease.metadata?.()?.askPending).toBe(true);
  lease.release();
});

test("awaitingAnswer hydrates from thread snapshots, tracks live status frames, and resets on resync", async () => {
  const client = activityClient();
  const awaitingSnap: ThreadReadResponse = {
    thread: {
      ...threadFixture().thread,
      id: "wire-root",
      sessionId: "root-session",
      status: { type: "awaiting" },
      evener: { ...threadFixture().thread.evener, awaitingAnswer: true },
    },
  };
  const idleSnap: ThreadReadResponse = {
    thread: {
      ...awaitingSnap.thread,
      status: { type: "idle" },
      evener: { ...threadFixture().thread.evener, awaitingAnswer: false },
    },
  };
  let response = awaitingSnap;
  client.on("thread/read", () => response);
  const lease = acquireThreadSubscription(client, activityRef);
  await lease.ensure();
  expect(lease.metadata?.()?.awaitingAnswer).toBe(true);

  // Explicit false clear on a live status frame sticks across a stale snapshot.
  client.emitNotification({
    method: "thread/status/changed",
    params: { ref: activityRef, threadId: "wire-root", status: { type: "idle" }, awaitingAnswer: false },
  });
  expect(lease.metadata?.()?.awaitingAnswer).toBe(false);
  await lease.read({ includeTurns: true });
  expect(lease.metadata?.()?.awaitingAnswer).toBe(false);

  // Live true sticks across a stale false snapshot.
  response = idleSnap;
  client.emitNotification({
    method: "thread/status/changed",
    params: { ref: activityRef, threadId: "wire-root", status: { type: "awaiting" }, awaitingAnswer: true },
  });
  expect(lease.metadata?.()?.awaitingAnswer).toBe(true);
  await lease.read({ includeTurns: true });
  expect(lease.metadata?.()?.awaitingAnswer).toBe(true);

  // Resync retires the live flag so the recovery read seeds fresh state.
  client.emitNotification({
    method: "evener/thread/resync",
    params: { ref: activityRef, threadId: "wire-root" },
  });
  await lease.read({ includeTurns: true });
  expect(lease.metadata?.()?.awaitingAnswer).toBe(false);
  lease.release();
});

test("shared leases expose only admitted runtime metadata, including after a rich read", async () => {
  const client = activityClient(),
    removed = deferred<void>();
  const response: ThreadReadResponse = {
    thread: {
      ...threadFixture().thread,
      id: "wire-root",
      sessionId: "root-session",
      status: { type: "active", activeFlags: ["waitingOnTool"] },
      turns: [{ id: "rich-turn", status: "completed", items: [], itemsView: "full" }],
    },
  };
  client.on("thread/read", () => response);
  client.on("thread/unsubscribe", () => {
    removed.resolve();
    return {};
  });
  const first = acquireThreadSubscription(client, activityRef),
    second = acquireThreadSubscription(client, activityRef);
  expect(first.metadata?.()).toBeNull();
  await Promise.all([first.ensure(), second.ensure()]);
  expect(callsTo(client, "thread/read")).toBe(1);
  expect(first.metadata?.()).toEqual({
    threadId: "wire-root",
    sessionId: "root-session",
    status: { type: "active", activeFlags: ["waitingOnTool"] },
    askPending: false,
    awaitingAnswer: false,
  });
  expect(second.metadata?.()).toEqual(first.metadata?.());
  const rich: ThreadReadResponse = { thread: { ...response.thread, status: { type: "idle" } } };
  client.on("thread/read", () => rich);
  expect(await second.read({ includeTurns: true })).toBe(rich);
  expect(second.metadata?.()).toEqual({
    threadId: "wire-root",
    sessionId: "root-session",
    status: { type: "idle" },
    askPending: false,
    awaitingAnswer: false,
  });
  expect(client.calls.filter((call) => call.method === "thread/read").map((call) => call.params)).toEqual([
    { ref: activityRef, includeTurns: false, subscribe: true, replaceSubscription: false },
    { ref: activityRef, includeTurns: true, subscribe: false, replaceSubscription: false },
  ]);
  first.release();
  expect(first.metadata?.()).toBeNull();
  expect(second.metadata?.()?.sessionId).toBe("root-session");
  expect(callsTo(client, "thread/unsubscribe")).toBe(0);
  second.release();
  expect(second.metadata?.()).toBeNull();
  await removed.promise;
  expect(callsTo(client, "thread/unsubscribe")).toBe(1);
});

test("metadata uses the thread identity when the resolved session id is absent", async () => {
  const client = activityClient();
  const response = { thread: { ...threadFixture().thread, id: "wire-only" } };
  Reflect.deleteProperty(response.thread, "sessionId");
  client.on("thread/read", () => response);
  const lease = acquireThreadSubscription(client, activityRef);
  await lease.ensure();
  expect(lease.metadata?.()).toEqual({
    threadId: "wire-only",
    sessionId: "wire-only",
    status: { type: "idle" },
    askPending: false,
    awaitingAnswer: false,
  });
  lease.release();
});

test("disconnect clears metadata and fences a late rich read from the former generation", async () => {
  const client = activityClient(),
    late = deferred<ThreadReadResponse>(),
    entered = deferred<void>();
  const lease = acquireThreadSubscription(client, activityRef);
  await lease.ensure();
  expect(lease.metadata?.()?.sessionId).toBe("session");
  client.on("thread/read", ({ includeTurns }) => {
    if (includeTurns) {
      entered.resolve();
      return late.promise;
    }
    return { thread: { ...threadFixture().thread, id: "wire-new", sessionId: "replacement-session" } };
  });
  const prior = lease.read({ includeTurns: true });
  await entered.promise;
  client.emitStateChange("reconnecting");
  expect(lease.metadata?.()).toBeNull();
  client.emitReady();
  await lease.ensure();
  expect(lease.metadata?.()?.sessionId).toBe("replacement-session");
  late.resolve(threadFixture());
  await prior;
  expect(lease.metadata?.()).toEqual({
    threadId: "wire-new",
    sessionId: "replacement-session",
    status: { type: "idle" },
    askPending: false,
    awaitingAnswer: false,
  });
  expect(callsTo(client, "thread/read")).toBe(3);
  lease.release();
});

test("a late old subscribe cannot publish metadata after reconnect", async () => {
  const client = activityClient(),
    late = deferred<ThreadReadResponse>(),
    entered = deferred<void>();
  client.on("thread/read", () => {
    if (callsTo(client, "thread/read") === 1) {
      entered.resolve();
      return late.promise;
    }
    return { thread: { ...threadFixture().thread, id: "wire-new", sessionId: "replacement-session" } };
  });
  const lease = acquireThreadSubscription(client, activityRef),
    prior = lease.ensure();
  await entered.promise;
  client.emitStateChange("reconnecting");
  expect(lease.metadata?.()).toBeNull();
  client.emitReady();
  await lease.ensure();
  late.resolve(threadFixture());
  await prior;
  expect(lease.metadata?.()?.sessionId).toBe("replacement-session");
  expect(callsTo(client, "thread/read")).toBe(2);
  lease.release();
});

test.each([
  { order: "transcript-first", releaseOrder: "transcript-first" },
  { order: "transcript-first", releaseOrder: "activity-first" },
  { order: "activity-first", releaseOrder: "transcript-first" },
  { order: "activity-first", releaseOrder: "activity-first" },
])(
  "transcript lease and activity share membership: acquire $order, release $releaseOrder",
  async ({ order, releaseOrder }) => {
    const client = activityClient(),
      removed = deferred<void>();
    client.on("thread/unsubscribe", () => {
      removed.resolve();
      return {};
    });
    const activity = new SessionActivityStore(client, activityRef),
      transcript = acquireThreadSubscription(client, activityRef);
    const params = { includeTurns: true, itemsView: "fragment", itemLimit: 25, requestGeneration: 7 };
    if (order === "transcript-first") await transcript.read(params);
    activity.start();
    await activityState(activity, () => activity.getSnapshot().summary !== null);
    if (order === "activity-first") await transcript.read(params);
    expect(
      client.calls.filter((call) => call.method === "thread/read" && (call.params as { subscribe: boolean }).subscribe),
    ).toHaveLength(1);
    expect(
      client.calls.find(
        (call) => call.method === "thread/read" && (call.params as { includeTurns: boolean }).includeTurns,
      )?.params,
    ).toEqual({ ...params, ref: activityRef, subscribe: order === "transcript-first", replaceSubscription: false });
    if (releaseOrder === "transcript-first") {
      transcript.release();
      expect(callsTo(client, "thread/unsubscribe")).toBe(0);
      activity.dispose();
    } else {
      activity.dispose();
      expect(callsTo(client, "thread/unsubscribe")).toBe(0);
      transcript.release();
    }
    await removed.promise;
    expect(callsTo(client, "thread/unsubscribe")).toBe(1);
    transcript.release();
    activity.dispose();
    expect(callsTo(client, "thread/unsubscribe")).toBe(1);
  },
);
// A departed holder's still-pending acquisition must not block a fresh
// lease: the last holder released while the subscribing request hung, so the
// reopened reader supersedes the dead acquisition with its own subscribe
// instead of queueing behind a request whose owner departed. A held
// transition (holders > 0) still joins — the concurrent-mount dedup.
test("a reopened lease's read does not queue behind a departed holder's pending acquisition", async () => {
  const client = activityClient(),
    hung = deferred<ThreadReadResponse>(),
    entered = deferred<void>();
  client.on("thread/read", () => {
    entered.resolve();
    return hung.promise;
  });
  client.on("thread/unsubscribe", () => ({}));
  const departed = acquireThreadSubscription(client, activityRef);
  const departedRead = departed.read({ includeTurns: false }).catch(() => undefined);
  await entered.promise;
  departed.release();

  // The fresh lease's read must answer from its OWN subscribe request,
  // while the departed one is still unresolved on the wire.
  const fresh = acquireThreadSubscription(client, activityRef);
  client.on("thread/read", () => ({ thread: { ...threadFixture().thread, id: "wire-fresh" } }));
  const response = await fresh.read({ includeTurns: false });
  expect(response.thread.id).toBe("wire-fresh");

  // The departed request settles whenever it settles; nothing waited on it,
  // and its late response never rewrites the fresh acquisition's state.
  hung.resolve(threadFixture());
  await departedRead;
  expect(fresh.metadata()?.threadId).toBe("wire-fresh");
  fresh.release();
});

// A reader that knows its own acquisition is abandoned retires it explicitly.
// Other holders keep the membership alive, so the last-holder release rule
// cannot retire it, and the next read would otherwise join an answer meant for
// the departed reader.
test("a retired pending acquisition is superseded while another holder remains", async () => {
  const client = activityClient(),
    hung = deferred<ThreadReadResponse>(),
    entered = deferred<void>();
  client.on("thread/read", () => {
    entered.resolve();
    return hung.promise;
  });
  client.on("thread/unsubscribe", () => ({}));
  const remaining = acquireThreadSubscription(client, activityRef);
  const departed = acquireThreadSubscription(client, activityRef);
  const departedRead = departed.read({ includeTurns: false }).catch(() => undefined);
  await entered.promise;
  departed.retirePendingAcquisition();
  departed.release();

  client.on("thread/read", () => ({ thread: { ...threadFixture().thread, id: "wire-fresh" } }));
  const fresh = acquireThreadSubscription(client, activityRef);
  const response = await fresh.read({ includeTurns: false });
  expect(response.thread.id).toBe("wire-fresh");
  expect(client.calls.filter((call) => call.method === "thread/read")).toHaveLength(2);

  hung.resolve(threadFixture());
  await departedRead;
  remaining.release();
  fresh.release();
});

// Reacquiring after the last holder departed while a subscribe is pending
// supersedes the dead acquisition (round-21 medium 1): the fresh lease's
// ensure issues its own request instead of joining — and inheriting the
// failure of — a request whose owner is gone.
test("reacquiring after a departed holder's pending subscribe supersedes it", async () => {
  const client = activityClient(),
    old = deferred<ThreadReadResponse>(),
    firstEntered = deferred<void>(),
    freshEntered = deferred<void>();
  let reads = 0;
  client.on("thread/read", () => {
    reads += 1;
    if (reads === 1) {
      firstEntered.resolve();
      return old.promise;
    }
    freshEntered.resolve();
    return { thread: { ...threadFixture().thread, id: "wire-fresh" } };
  });
  const first = acquireThreadSubscription(client, activityRef),
    one = first.ensure().then(
      () => "settled",
      () => "rejected",
    );
  await firstEntered.promise;
  first.release();

  // The reacquired lease's ensure must neither wait on the departed
  // request nor inherit its failure: the departed request failing lands on
  // the departed holder's caller alone.
  const second = acquireThreadSubscription(client, activityRef),
    two = second.ensure();
  old.reject(new Error("the departed acquisition failed"));
  await two;
  expect(reads).toBe(2);
  await freshEntered.promise;
  expect(await one).toBe("rejected");
  second.release();
});
test("last release cleans a subscription that completes late", async () => {
  const client = activityClient(),
    pending = deferred<ThreadReadResponse>(),
    entered = deferred<void>(),
    removed = deferred<void>();
  client.on("thread/read", () => {
    entered.resolve();
    return pending.promise;
  });
  client.on("thread/unsubscribe", () => {
    removed.resolve();
    return {};
  });
  const lease = acquireThreadSubscription(client, activityRef),
    ensure = lease.ensure();
  await entered.promise;
  lease.release();
  pending.resolve(threadFixture());
  await ensure;
  await removed.promise;
  expect(callsTo(client, "thread/unsubscribe")).toBe(1);
});

// A superseded acquisition still owns its teardown: when its replacement
// fails and that holder departs, the membership must survive the original
// request's outstanding flight — its late success is then the only thing
// holding the wire subscription, and the settle must unsubscribe it
// (round-20 medium 2's superseded sibling of the test above).
test("a superseded acquisition's late success tears down the subscription nobody owns", async () => {
  const client = activityClient(),
    original = deferred<ThreadReadResponse>(),
    entered = deferred<void>(),
    removed = deferred<void>();
  let reads = 0;
  client.on("thread/read", () => {
    reads += 1;
    if (reads === 1) {
      entered.resolve();
      return original.promise;
    }
    return Promise.reject(new Error("the replacement acquisition failed"));
  });
  client.on("thread/unsubscribe", () => {
    removed.resolve();
    return {};
  });
  const first = acquireThreadSubscription(client, activityRef),
    firstRead = first.read({ includeTurns: false }).catch(() => undefined);
  await entered.promise;
  first.release();

  // The fresh lease's read supersedes the original; its request fails, and
  // its holder departs: nothing may delete the membership while the
  // original acquisition is still outstanding on the wire.
  const second = acquireThreadSubscription(client, activityRef);
  await second.read({ includeTurns: false }).catch(() => undefined);
  second.release();

  // The original request succeeds late: it is the only thing holding the
  // wire subscription — its settle must unsubscribe it.
  original.resolve(threadFixture());
  await firstRead;
  await removed.promise;
  expect(callsTo(client, "thread/unsubscribe")).toBe(1);
});

// The outstanding gate prevents a two-member split: without it, the failed
// replacement's last release deletes the membership while the original
// request is still on the wire, a fresh lease builds a second member, and
// the original's late settle would unsubscribe the new member's live
// subscription.
test("a late superseded success does not tear down a reopened membership's subscription", async () => {
  const client = activityClient(),
    original = deferred<ThreadReadResponse>(),
    entered = deferred<void>(),
    removed = deferred<void>();
  let reads = 0;
  client.on("thread/read", () => {
    reads += 1;
    if (reads === 1) {
      entered.resolve();
      return original.promise;
    }
    if (reads === 2) {
      return Promise.reject(new Error("the replacement acquisition failed"));
    }
    return { thread: { ...threadFixture().thread, id: "wire-third" } };
  });
  client.on("thread/unsubscribe", () => {
    removed.resolve();
    return {};
  });
  const first = acquireThreadSubscription(client, activityRef),
    firstRead = first.read({ includeTurns: false }).catch(() => undefined);
  await entered.promise;
  first.release();
  const second = acquireThreadSubscription(client, activityRef);
  await second.read({ includeTurns: false }).catch(() => undefined);
  second.release();

  // A third lease reopens and its acquisition subscribes while the original
  // is still outstanding on the wire.
  const third = acquireThreadSubscription(client, activityRef);
  await third.read({ includeTurns: false });

  // The original's late success is superseded by the third's live
  // subscription: no orphan, no teardown of the reopened membership's
  // subscription.
  original.resolve(threadFixture());
  await firstRead;
  expect(callsTo(client, "thread/unsubscribe")).toBe(0);

  // The third's own release tears down its subscription.
  third.release();
  await removed.promise;
  expect(callsTo(client, "thread/unsubscribe")).toBe(1);
});
test("reacquiring during pending unsubscribe waits then resubscribes", async () => {
  const client = activityClient(),
    pending = deferred<Record<string, never>>(),
    removing = deferred<void>();
  client.on("thread/unsubscribe", () => {
    removing.resolve();
    return pending.promise;
  });
  const first = acquireThreadSubscription(client, activityRef);
  await first.ensure();
  first.release();
  await removing.promise;
  const second = acquireThreadSubscription(client, activityRef),
    ensure = second.ensure();
  expect(callsTo(client, "thread/read")).toBe(1);
  pending.resolve({});
  await ensure;
  expect(callsTo(client, "thread/read")).toBe(2);
  second.release();
});
test("failed subscribe retries on the owner's attempt and rich reads are independent", async () => {
  const client = activityClient(),
    rich = deferred<ThreadReadResponse>(),
    entered = deferred<void>();
  let fail = true;
  client.on("thread/read", ({ includeTurns }) => {
    if (fail) throw new Error("temporary");
    if (includeTurns) {
      entered.resolve();
      return rich.promise;
    }
    return threadFixture();
  });
  const lease = acquireThreadSubscription(client, activityRef);
  await expect(lease.ensure()).rejects.toThrow("temporary");
  fail = false;
  await lease.ensure();
  const read = lease.read({ includeTurns: true });
  await entered.promise;
  await lease.read({ includeTurns: false, requestGeneration: 3 });
  expect(callsTo(client, "thread/read")).toBe(4);
  rich.resolve(threadFixture());
  await read;
  lease.release();
});
const invalidParams = -32602;
for (const { evenerErrorInfo, asked } of [
  { evenerErrorInfo: "outlineUnsupported", asked: { includeTurns: true, itemsView: "outline" } },
  {
    evenerErrorInfo: "transcriptItemCursorStale",
    asked: { includeTurns: true, heldSnapshot: { incarnation: "held", length: 1 } },
  },
]) {
  test(`${evenerErrorInfo} refuses only the read that asked for that transcript`, async () => {
    const client = activityClient(),
      refusal = deferred<ThreadReadResponse>(),
      entered = deferred<void>();
    client.on("thread/read", ({ itemsView, heldSnapshot }) => {
      if (!itemsView && !heldSnapshot) return threadFixture();
      entered.resolve();
      return refusal.promise;
    });
    const transcript = acquireThreadSubscription(client, activityRef),
      activity = acquireThreadSubscription(client, activityRef);
    const refused = expect(transcript.read(asked)).rejects.toMatchObject({ evenerErrorInfo });
    await entered.promise;
    const joined = Promise.all([activity.ensure(), activity.refreshMetadata()]);
    refusal.reject(new WireError("refused", invalidParams, { evenerErrorInfo }));
    await refused;
    await joined;
    expect(activity.metadata()).not.toBeNull();
    const subscribing = client.calls.filter(
      ({ method, params }) => method === "thread/read" && (params as { subscribe?: boolean }).subscribe,
    );
    expect(subscribing).toHaveLength(2);
    activity.release();
    transcript.release();
  });
}
for (const evenerErrorInfo of ["outlineUnsupported", undefined]) {
  test(`a membership read refused as ${evenerErrorInfo ?? "invalid"} is final`, async () => {
    const client = activityClient();
    client.on("thread/read", () => {
      throw new WireError("refused", invalidParams, { evenerErrorInfo });
    });
    const transcript = acquireThreadSubscription(client, activityRef),
      activity = acquireThreadSubscription(client, activityRef);
    const refused = expect(transcript.read({ includeTurns: true, itemsView: "outline" })).rejects.toBeInstanceOf(
      WireError,
    );
    await expect(activity.ensure()).rejects.toBeInstanceOf(WireError);
    await refused;
    // A refusal that names no transcript view answers the joined reader too.
    expect(callsTo(client, "thread/read")).toBe(evenerErrorInfo ? 2 : 1);
    activity.release();
    transcript.release();
  });
}
test("reconnect fences an old subscribe result", async () => {
  const client = activityClient(),
    old = deferred<ThreadReadResponse>(),
    entered = deferred<void>();
  client.on("thread/read", () => {
    if (callsTo(client, "thread/read") === 1) {
      entered.resolve();
      return old.promise;
    }
    return threadFixture();
  });
  const lease = acquireThreadSubscription(client, activityRef),
    prior = lease.ensure();
  await entered.promise;
  client.emitStateChange("reconnecting");
  client.emitReady();
  await lease.ensure();
  old.resolve(threadFixture());
  await prior;
  await lease.ensure();
  expect(callsTo(client, "thread/read")).toBe(2);
  lease.release();
});

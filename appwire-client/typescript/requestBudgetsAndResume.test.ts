// @vitest-environment node

import { afterEach, beforeEach, expect, test, vi } from "vitest";
import {
  AppwireClient,
  ATTACHMENT_UPLOAD_THRESHOLD_BYTES,
  ATTACHMENT_UPLOAD_TIMEOUT_MS,
  HEARTBEAT_INTERVAL_MS,
  HEARTBEAT_TIMEOUT_MS,
  RECONNECT_BASE_MS,
  RESUME_REQUEST_TIMEOUT_MS,
  START_REQUEST_TIMEOUT_MS,
} from "./client";
import { RequestTimeoutError, WireError } from "./errors";
import { connectReady, dialer, FakeSocket, sentFrames, socketAt } from "./testing/fakeSocket";
import { flushUntil } from "./testing/macrotask";
import { wireThread } from "./testing/notifications";

function lastSentFrame(fake: FakeSocket): Record<string, unknown> {
  const frames = sentFrames(fake);
  const last = frames[frames.length - 1];
  if (!last) throw new Error("expected at least one sent frame");
  return last;
}

beforeEach(() => {
  vi.useFakeTimers();
});

afterEach(() => {
  vi.useRealTimers();
});

test("explicit Resume replaces the primary transport and never replays old requests", async () => {
  const { factory, sockets } = dialer();
  const client = new AppwireClient({ url: "ws://hub/rpc", socketFactory: factory });
  const connected = client.connect();
  const primary = socketAt(sockets, 0);
  primary.open();
  await connected;
  const oldMutation = client.request("thread/reasoning-effort/set", { ref: "local:owner", reasoningEffort: "high" });
  const oldRejected = expect(oldMutation).rejects.toThrow();
  const resumed = client.resumeThread("local:owner");
  const replacement = socketAt(sockets, 1);
  await oldRejected;
  expect(primary.closeRequests).toHaveLength(1);
  await expect(client.resumeThread("local:owner")).rejects.toThrow();
  replacement.open();
  await flushUntil(() => sentFrames(replacement).some((frame) => frame.method === "thread/resume"));
  expect(sentFrames(replacement).some((frame) => frame.method === "thread/reasoning-effort/set")).toBe(false);
  const request = lastSentFrame(replacement);
  expect(request.method).toBe("thread/resume");
  replacement.receive({ id: request.id, result: {} });
  await resumed;
  expect(client.state).toBe("ready");
  client.close();
  expect(vi.getTimerCount()).toBe(0);
});

test.each(["closed", "rejected"])("explicit Resume releases its waiters when %s", async (outcome) => {
  const { factory, sockets } = dialer();
  const client = new AppwireClient({ url: "ws://hub/rpc", socketFactory: factory });
  const connected = client.connect();
  const primary = socketAt(sockets, 0);
  primary.open();
  await connected;
  const resumed = client.resumeThread("local:owner");
  const rejected = expect(resumed).rejects.toThrow();
  const replacement = socketAt(sockets, 1);
  if (outcome === "closed") client.close();
  else {
    replacement.open();
    await flushUntil(() => sentFrames(replacement).some((frame) => frame.method === "thread/resume"));
    replacement.receive({ id: lastSentFrame(replacement).id, error: { code: -32000, message: "resume refused" } });
  }
  await rejected;
  client.close();
  expect(vi.getTimerCount()).toBe(0);
});

// The hook may be async: the Stop fence that re-reads durable state after the
// reconnect settles must gate the RPC exactly as a synchronous throw does.
// An unawaited hook would send the resume while its revalidation is still in
// flight, and its rejection would surface nowhere.
test.each([
  {
    name: "a throwing beforeRequest sends no resume RPC, releases the resume, and keeps the primary ready",
    asyncThrow: false,
  },
  {
    name: "an async beforeRequest is awaited: its rejection sends no resume RPC, releases the resume, and keeps the primary ready",
    asyncThrow: true,
  },
])("$name", async ({ asyncThrow }) => {
  const { factory, sockets } = dialer();
  const client = new AppwireClient({ url: "ws://hub/rpc", socketFactory: factory });
  const connected = client.connect();
  const primary = socketAt(sockets, 0);
  primary.open();
  await connected;
  // The fence a Stop armed while the resume's reconnect was in flight.
  const fence = new Error("Stop canceled this pending action");
  const resumed = client.resumeThread("local:owner", {
    beforeRequest: asyncThrow
      ? async () => {
          await Promise.resolve();
          throw fence;
        }
      : () => {
          throw fence;
        },
  });
  const rejected = expect(resumed).rejects.toBe(fence);
  const replacement = socketAt(sockets, 1);
  replacement.open();
  if (asyncThrow) {
    // No resume frame reaches either transport while the hook settles: the
    // awaited hook is the gate, not a suggestion.
    for (let i = 0; i < 20; i += 1) await Promise.resolve();
  } else {
    await rejected;
  }
  // The throw ran after the reconnect settled and before the RPC: no resume
  // frame ever went out, on either transport.
  expect(sentFrames(replacement).some((frame) => frame.method === "thread/resume")).toBe(false);
  expect(sentFrames(primary).some((frame) => frame.method === "thread/resume")).toBe(false);
  if (asyncThrow) await rejected;
  // The reconnected primary is the healthy one the finally kept.
  expect(client.state).toBe("ready");
  // resumePending cleared: a subsequent resume starts instead of failing with
  // "A session resume is already pending".
  const retried = client.resumeThread("local:owner");
  const secondReplacement = socketAt(sockets, 2);
  secondReplacement.open();
  await flushUntil(() => sentFrames(secondReplacement).some((frame) => frame.method === "thread/resume"));
  secondReplacement.receive({ id: lastSentFrame(secondReplacement).id, result: {} });
  await retried;
  expect(client.state).toBe("ready");
  client.close();
  expect(vi.getTimerCount()).toBe(0);
});

function createResumeClient() {
  let resumeSent!: (frame: { id: number }) => void;
  const requestSent = new Promise<{ id: number }>((resolve) => {
    resumeSent = resolve;
  });
  class ResumeSocket extends FakeSocket {
    override send(data: string): void {
      super.send(data);
      const frame = JSON.parse(data) as { id: number; method: string };
      if (frame.method === "thread/resume") resumeSent(frame);
    }
  }
  const sockets: ResumeSocket[] = [];
  const client = new AppwireClient({
    url: "ws://hub/rpc",
    socketFactory: () => {
      const socket = new ResumeSocket({ autoInitialize: true });
      sockets.push(socket);
      return socket;
    },
  });
  return { requestSent, sockets, client };
}

test.each(["success", "failure"])("long-running Resume preserves its late %s and transport health", async (outcome) => {
  const { requestSent, sockets, client } = createResumeClient();
  try {
    const connecting = client.connect();
    const primary = socketAt(sockets, 0);
    primary.open();
    await connecting;
    const resumed = client.resumeThread("local:owner");
    const settled = trackSettled(resumed);
    const observed = resumed.catch((error: unknown) => error);
    const replacement = socketAt(sockets, 1);
    replacement.open();
    const request = await requestSent;
    // The transport heartbeat plus the finishable Resume cap own one timer each.
    expect(vi.getTimerCount()).toBe(2);
    const ordinary = client.request("thread/list", {});
    const ordinaryRejected = expect(ordinary).rejects.toBeInstanceOf(RequestTimeoutError);

    // Advance the existing ordinary RPC deadline, not a guessed restore budget.
    await vi.advanceTimersByTimeAsync(30_000);
    await ordinaryRejected;
    expect(settled()).toBe(false);
    expect(client.state).toBe("ready");
    await vi.advanceTimersByTimeAsync(HEARTBEAT_INTERVAL_MS);
    expect(settled()).toBe(false);
    expect(sentFrames(replacement).some((frame) => frame.method === "ping")).toBe(true);
    await expect(client.resumeThread("local:owner")).rejects.toThrow();
    expect(sentFrames(replacement).filter((frame) => frame.method === "thread/resume")).toHaveLength(1);

    if (outcome === "success") {
      replacement.receive({ id: request.id, result: {} });
      expect(await observed).toEqual({});
    } else {
      const failure = { code: -32000, message: "fixture restore failure", data: { phase: "fixture" } };
      replacement.receive({ id: request.id, error: failure });
      const error = await observed;
      expect(error).toBeInstanceOf(WireError);
      expect(error).toMatchObject(failure);
    }
    expect(settled()).toBe(true);
    expect(sockets).toHaveLength(2);
  } finally {
    client.close();
  }
  expect(vi.getTimerCount()).toBe(0);
});

test("a Resume the hub never answers is bounded by a large finite cap and can be retried", async () => {
  const { requestSent, sockets, client } = createResumeClient();
  try {
    const connecting = client.connect();
    const primary = socketAt(sockets, 0);
    primary.open();
    await connecting;
    const resumed = client.resumeThread("local:owner");
    const rejected = expect(resumed).rejects.toBeInstanceOf(RequestTimeoutError);
    const replacement = socketAt(sockets, 1);
    replacement.open();
    await requestSent;
    // The ordinary 30s transport budget must not fail a legitimate restore.
    await vi.advanceTimersByTimeAsync(30_000);
    // The bounded cap still settles the promise instead of hanging forever.
    await vi.advanceTimersByTimeAsync(RESUME_REQUEST_TIMEOUT_MS - 30_000);
    await rejected;
    // The cap retired the abandoned request's transport, so the hub observed
    // the abandonment and could unwind the resume's ownership.
    expect(replacement.closeRequests.length).toBeGreaterThan(0);
    // The client rebuilds its transport, so the user can retry without a
    // reload; resumePending was already cleared by the settle.
    await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS);
    const rebuilt = socketAt(sockets, 2);
    rebuilt.open();
    await vi.advanceTimersByTimeAsync(1);
    const retried = client.resumeThread("local:owner");
    const retriedSettled = retried.then(
      () => undefined,
      () => undefined,
    );
    expect(sockets).toHaveLength(4);
    // Retire the retry's replacement transport and let its promise settle.
    client.close();
    await retriedSettled;
  } finally {
    client.close();
  }
  expect(vi.getTimerCount()).toBe(0);
});

test("thread/start outlives the ordinary 30s RPC deadline and resolves when the hub replies", async () => {
  const socket = new FakeSocket({ autoInitialize: true });
  const client = new AppwireClient({ url: "ws://hub/rpc", socketFactory: () => socket });
  try {
    await connectReady(socket, client);
    const started = client.request("thread/start", { cwd: "/tmp/slow-start" });
    const settled = trackSettled(started);
    const observed = started.catch((error: unknown) => error);
    const startFrame = sentFrames(socket).find((frame) => frame.method === "thread/start");
    expect(startFrame?.id).toBeTypeOf("number");
    const ordinary = client.request("thread/list", {});
    const ordinaryRejected = expect(ordinary).rejects.toBeInstanceOf(RequestTimeoutError);

    // An ordinary request times out at 30s, while thread/start stays pending
    // across heartbeats so a slow spawn finishes cleanly.
    await vi.advanceTimersByTimeAsync(30_000);
    await ordinaryRejected;
    expect(settled()).toBe(false);
    expect(client.state).toBe("ready");

    await vi.advanceTimersByTimeAsync(HEARTBEAT_INTERVAL_MS);
    expect(settled()).toBe(false);
    expect(sentFrames(socket).some((frame) => frame.method === "ping")).toBe(true);

    const payload = { thread: wireThread("local:slow-ok"), turn: { id: "turn_1", status: "inProgress" } };
    socket.receive({ id: startFrame?.id as number, result: payload });
    expect(await observed).toEqual(payload);
    expect(client.state).toBe("ready");
  } finally {
    client.close();
  }
  expect(vi.getTimerCount()).toBe(0);
});

function trackSettled(promise: Promise<unknown>): () => boolean {
  let settled = false;
  void promise.then(
    () => {
      settled = true;
    },
    () => {
      settled = true;
    },
  );
  return () => settled;
}

test("heartbeat ping behind an in-flight attachment upload waits up to the upload deadline", async () => {
  const socket = new FakeSocket({ autoInitialize: true });
  const client = new AppwireClient({ url: "ws://hub/rpc", socketFactory: () => socket });
  try {
    await connectReady(socket, client);
    // Stop auto-replying to ping so the ping stays queued behind the buffered
    // file upload, matching a slow WebSocket where the hub cannot read the
    // ping until the large upload message finishes arriving.
    socket.autoInitialize = false;

    const started = client.request("turn/start", {
      clientMutationId: "mutation-slow-upload",
      expectedInstanceId: "instance-slow-upload",
      input: [{ type: "file", mediaType: "application/zip", name: "archive.zip", data: "AAAA" }],
    });
    const settled = trackSettled(started);

    // At HEARTBEAT_INTERVAL_MS (20s) the heartbeat sends its ping. Advancing
    // well past HEARTBEAT_TIMEOUT_MS (30s total) while the upload is still in
    // flight (45s total, inside the 60s upload budget) must NOT retire the socket.
    await vi.advanceTimersByTimeAsync(HEARTBEAT_INTERVAL_MS + HEARTBEAT_TIMEOUT_MS + 15_000);
    expect(client.state).toBe("ready");
    expect(socket.closeRequests).toEqual([]);
    expect(settled()).toBe(false);

    // When the hub finishes reading the upload at 45s and answers both the
    // queued ping and the upload, the turn succeeds on the original socket.
    const frames = sentFrames(socket);
    const pingFrame = frames.find((frame) => frame.method === "ping");
    const uploadFrame = frames.find((frame) => frame.method === "turn/start");
    expect(pingFrame?.id).toBeTypeOf("number");
    expect(uploadFrame?.id).toBeTypeOf("number");
    socket.receive({ id: pingFrame?.id, result: {} });
    const turnResult = { turn: { id: "turn_upload", status: "inProgress" } };
    socket.receive({ id: uploadFrame?.id, result: turnResult });
    await expect(started).resolves.toEqual(turnResult);
    expect(client.state).toBe("ready");

    // Once no upload is pending, a subsequent unanswered ping still retires the
    // socket after the normal HEARTBEAT_INTERVAL_MS + HEARTBEAT_TIMEOUT_MS.
    await vi.advanceTimersByTimeAsync(HEARTBEAT_INTERVAL_MS + HEARTBEAT_TIMEOUT_MS - 1);
    expect(client.state).toBe("ready");
    await vi.advanceTimersByTimeAsync(1);
    expect(client.state).toBe("reconnecting");
    expect(socket.closeRequests).toHaveLength(1);
  } finally {
    client.close();
  }
  expect(vi.getTimerCount()).toBe(0);
});

test("heartbeat retires a genuinely dead socket when an upload deadline expires unanswered", async () => {
  const socket = new FakeSocket({ autoInitialize: true });
  const client = new AppwireClient({ url: "ws://hub/rpc", socketFactory: () => socket });
  try {
    await connectReady(socket, client);
    socket.autoInitialize = false;

    const started = client.request("turn/start", {
      clientMutationId: "mutation-dead-upload",
      expectedInstanceId: "instance-dead-upload",
      input: [{ type: "file", mediaType: "application/zip", name: "archive.zip", data: "AAAA" }],
    });
    const rejected = expect(started).rejects.toBeInstanceOf(RequestTimeoutError);

    await vi.advanceTimersByTimeAsync(ATTACHMENT_UPLOAD_TIMEOUT_MS - 1);
    expect(client.state).toBe("ready");
    expect(socket.closeRequests).toEqual([]);

    await vi.advanceTimersByTimeAsync(1);
    await rejected;
    expect(client.state).toBe("reconnecting");
    expect(socket.closeRequests).toHaveLength(1);
  } finally {
    client.close();
  }
  expect(vi.getTimerCount()).toBe(0);
});

test("thread/start keeps its extended start budget when it carries an attachment", async () => {
  const socket = new FakeSocket({ autoInitialize: true });
  const client = new AppwireClient({ url: "ws://hub/rpc", socketFactory: () => socket });
  try {
    await connectReady(socket, client);
    // Stop auto-replying to ping so the heartbeat ping waits behind the
    // buffered thread/start upload past the 60s attachment budget up to the
    // 180s launch deadline.
    socket.autoInitialize = false;
    const started = client.request("thread/start", {
      cwd: "/tmp/upload-start",
      input: [{ type: "file", mediaType: "text/csv", name: "a.csv", data: "AAAA" }],
    });
    const rejected = expect(started).rejects.toBeInstanceOf(RequestTimeoutError);
    const settled = trackSettled(started);

    // The upload budget is shorter than the start policy, so Math.max keeps
    // the 180 s start deadline and the heartbeat ping waits behind the upload
    // past 60 s instead of retiring the socket early.
    await vi.advanceTimersByTimeAsync(ATTACHMENT_UPLOAD_TIMEOUT_MS + 15_000);
    expect(settled()).toBe(false);
    expect(client.state).toBe("ready");
    expect(socket.closeRequests).toEqual([]);
    await vi.advanceTimersByTimeAsync(START_REQUEST_TIMEOUT_MS - ATTACHMENT_UPLOAD_TIMEOUT_MS - 15_000 - 1);
    expect(settled()).toBe(false);
    expect(client.state).toBe("ready");
    expect(socket.closeRequests).toEqual([]);

    await vi.advanceTimersByTimeAsync(1);
    await rejected;
    expect(client.state).toBe("reconnecting");
    expect(socket.closeRequests).toHaveLength(1);
  } finally {
    client.close();
  }
  expect(vi.getTimerCount()).toBe(0);
});

test.each([
  {
    name: "an explicit numeric thread/resume deadline remains authoritative",
    start: (client: AppwireClient) => client.request("thread/resume", { ref: "local:owner" }, { timeoutMs: 37 }),
    advanceMs: 37,
    expectPendingBeforeTimeout: false,
    expectSettledAfterTimeout: false,
    expectCloseRequestsEmpty: false,
    expectSentMethod: "thread/resume",
    followUpThreadList: false,
  },
  {
    name: "an explicit numeric thread/start deadline remains authoritative",
    start: (client: AppwireClient) => client.request("thread/start", { cwd: "/tmp/short-start" }, { timeoutMs: 37 }),
    advanceMs: 37,
    expectPendingBeforeTimeout: false,
    expectSettledAfterTimeout: false,
    expectCloseRequestsEmpty: false,
    expectSentMethod: "thread/start",
    followUpThreadList: false,
  },
  {
    name: "thread/start eventually times out after its extended budget without retiring the socket",
    start: (client: AppwireClient) => client.request("thread/start", { cwd: "/tmp/wedged-start" }),
    advanceMs: START_REQUEST_TIMEOUT_MS,
    expectPendingBeforeTimeout: true,
    expectSettledAfterTimeout: false,
    expectCloseRequestsEmpty: true,
    expectSentMethod: null,
    followUpThreadList: true,
  },
  {
    name: "evener/hub/schedule/run_now reuses START_REQUEST_TIMEOUT_MS and leaves the socket intact on expiry",
    start: (client: AppwireClient) => client.request("evener/hub/schedule/run_now", { id: "slow-fresh-job" }),
    advanceMs: START_REQUEST_TIMEOUT_MS,
    expectPendingBeforeTimeout: true,
    expectSettledAfterTimeout: false,
    expectCloseRequestsEmpty: true,
    expectSentMethod: null,
    followUpThreadList: false,
  },
  // The ordinary 30s transport budget must not fail an upload in flight.
  {
    name: "a request carrying a file uses the attachment upload budget",
    start: (client: AppwireClient) =>
      client.request("turn/start", {
        clientMutationId: "mutation-upload",
        expectedInstanceId: "instance-upload",
        input: [{ type: "file", mediaType: "text/csv", name: "a.csv", data: "AAAA" }],
      }),
    advanceMs: ATTACHMENT_UPLOAD_TIMEOUT_MS,
    expectPendingBeforeTimeout: true,
    expectSettledAfterTimeout: false,
    expectCloseRequestsEmpty: true,
    expectSentMethod: null,
    followUpThreadList: false,
  },
  {
    name: "a request carrying more than the upload threshold uses the attachment upload budget",
    start: (client: AppwireClient) =>
      client.request("turn/start", {
        clientMutationId: "mutation-large",
        expectedInstanceId: "instance-large",
        input: [
          {
            type: "image",
            mediaType: "image/png",
            data: "AAAA",
            metadata: { size: String(ATTACHMENT_UPLOAD_THRESHOLD_BYTES + 1) },
          },
        ],
      }),
    advanceMs: ATTACHMENT_UPLOAD_TIMEOUT_MS,
    expectPendingBeforeTimeout: true,
    expectSettledAfterTimeout: false,
    expectCloseRequestsEmpty: false,
    expectSentMethod: null,
    followUpThreadList: false,
  },
  {
    name: "an explicit deadline still wins over the attachment upload budget",
    start: (client: AppwireClient) =>
      client.request(
        "turn/start",
        {
          clientMutationId: "mutation-deadline",
          expectedInstanceId: "instance-deadline",
          input: [{ type: "file", mediaType: "text/csv", name: "a.csv", data: "AAAA" }],
        },
        { timeoutMs: 37 },
      ),
    advanceMs: 37,
    expectPendingBeforeTimeout: false,
    expectSettledAfterTimeout: false,
    expectCloseRequestsEmpty: false,
    expectSentMethod: null,
    followUpThreadList: false,
  },
  {
    name: "a small image-only request keeps the ordinary deadline",
    start: (client: AppwireClient) =>
      client.request("turn/start", {
        clientMutationId: "mutation-small",
        expectedInstanceId: "instance-small",
        input: [{ type: "image", mediaType: "image/png", data: "AAAA", name: "a.png" }],
      }),
    advanceMs: 30_000,
    expectPendingBeforeTimeout: false,
    expectSettledAfterTimeout: true,
    expectCloseRequestsEmpty: false,
    expectSentMethod: null,
    followUpThreadList: false,
  },
])("$name", async (row) => {
  vi.useFakeTimers();
  const socket = new FakeSocket({ autoInitialize: true });
  const client = new AppwireClient({ url: "ws://hub/rpc", socketFactory: () => socket });
  try {
    await connectReady(socket, client);
    const started = row.start(client);
    const rejected = expect(started).rejects.toBeInstanceOf(RequestTimeoutError);
    const settled = trackSettled(started);

    // Still pending right up to the extended start cap.
    await vi.advanceTimersByTimeAsync(row.advanceMs - 1);
    if (row.expectPendingBeforeTimeout) {
      expect(settled()).toBe(false);
      expect(client.state).toBe("ready");
    }

    // Settles at the cap without closing the primary WebSocket.
    await vi.advanceTimersByTimeAsync(1);
    await rejected;
    if (row.expectSettledAfterTimeout) expect(settled()).toBe(true);
    expect(client.state).toBe("ready");
    if (row.expectCloseRequestsEmpty) expect(socket.closeRequests).toEqual([]);
    if (row.expectSentMethod !== null) {
      expect(sentFrames(socket).filter((frame) => frame.method === row.expectSentMethod)).toHaveLength(1);
    }

    // The socket stays healthy for subsequent RPCs.
    if (row.followUpThreadList) {
      const followUp = client.request("thread/list", {});
      const listFrame = sentFrames(socket).find((frame) => frame.method === "thread/list");
      socket.receive({ id: listFrame?.id as number, result: { data: [] } });
      expect(await followUp).toEqual({ data: [] });
    }
  } finally {
    client.close();
  }
  expect(vi.getTimerCount()).toBe(0);
});

test.each(["close", "disconnect", "heartbeat loss"])(
  "long-running Resume ends on %s without replay",
  async (outcome) => {
    const { requestSent, sockets, client } = createResumeClient();
    try {
      const connecting = client.connect();
      const primary = socketAt(sockets, 0);
      primary.open();
      await connecting;
      const resumed = client.resumeThread("local:owner");
      const settled = trackSettled(resumed);
      const observed = resumed.catch((error: unknown) => error);
      const replacement = socketAt(sockets, 1);
      replacement.open();
      const request = await requestSent;
      await vi.advanceTimersByTimeAsync(30_000);
      expect(settled()).toBe(false);
      if (outcome === "close") client.close();
      else if (outcome === "disconnect") replacement.closeFromServer(1006);
      else {
        replacement.autoInitialize = false;
        await vi.advanceTimersByTimeAsync(HEARTBEAT_INTERVAL_MS);
        await vi.advanceTimersByTimeAsync(HEARTBEAT_TIMEOUT_MS);
      }
      expect(await observed).toBeInstanceOf(Error);
      replacement.receive({ id: request.id, result: {} });
      if (outcome !== "close") {
        const ready = new Promise<void>((resolve) => {
          const unsubscribe = client.onReady(() => {
            unsubscribe();
            resolve();
          });
        });
        await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS);
        const reconnected = socketAt(sockets, 2);
        reconnected.open();
        await ready;
        expect(sentFrames(reconnected).some((frame) => frame.method === "thread/resume")).toBe(false);
      }
    } finally {
      client.close();
    }
    expect(vi.getTimerCount()).toBe(0);
  },
);

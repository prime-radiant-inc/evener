// Heartbeat, reconnect-with-backoff, and onReady-refire behavior added on top
// of the Task 4 state machine (see client.ts / client.test.ts). Split into
// its own file per the task manifest; client.test.ts keeps the general
// connect/request/notification/close coverage and owns the one test that
// Task 5 supersedes (the server-close state assertion).
import { afterEach, beforeEach, describe, expect, test, vi } from "vitest";
import {
  AppwireClient,
  type ConnectionState,
  HEARTBEAT_INTERVAL_MS,
  HEARTBEAT_TIMEOUT_MS,
  RECONNECT_BACKGROUND_MAX_MS,
  RECONNECT_BASE_MS,
  RECONNECT_MAX_MS,
} from "./client";
import { ConnectionClosedError, RequestTimeoutError } from "./errors";
import { FAKE_INITIALIZE_RESULT, FakeSocket } from "./testing/fakeSocket";
import type { InitializeResponse } from "./types.gen";

function sentFrames(fake: FakeSocket): Array<Record<string, unknown>> {
  return fake.sent.map((raw) => JSON.parse(raw) as Record<string, unknown>);
}

// flushUntil drains microtask turns until `done()` reports true (or a
// bounded number of turns elapse, so a genuine hang fails fast instead of
// silently). Same contract as client.test.ts's helper of the same name;
// duplicated here because the two test files share no test-utils module.
async function flushUntil(done: () => boolean, maxTurns = 20): Promise<void> {
  for (let i = 0; i < maxTurns && !done(); i += 1) await Promise.resolve();
}

// dialer hands out a socketFactory that mints a fresh FakeSocket on every
// call, the way a real reconnect dials a new transport each attempt, plus
// the list of every socket it has minted so far, in dial order.
function dialer(options: { autoInitialize?: boolean; emitCloseEventOnClientClose?: boolean } = {}): {
  factory: (url: string) => FakeSocket;
  sockets: FakeSocket[];
} {
  const sockets: FakeSocket[] = [];
  const factory = () => {
    const fake = new FakeSocket({
      autoInitialize: options.autoInitialize ?? true,
      emitCloseEventOnClientClose: options.emitCloseEventOnClientClose,
    });
    sockets.push(fake);
    return fake;
  };
  return { factory, sockets };
}

function socketAt(sockets: FakeSocket[], index: number): FakeSocket {
  const s = sockets[index];
  if (!s) throw new Error(`expected a dialed socket at index ${index}`);
  return s;
}

function latestSocket(sockets: FakeSocket[]): FakeSocket {
  return socketAt(sockets, sockets.length - 1);
}

// driveFailedAttempts advances through each jittered delay in order and fails
// the dialed socket before it opens, so the next backoff timer arms. It leaves
// the client "reconnecting" with the next timer armed, the state the cap
// assertions below start from.
async function driveFailedAttempts(sockets: FakeSocket[], delays: number[]): Promise<void> {
  for (const delay of delays) {
    const before = sockets.length;
    await vi.advanceTimersByTimeAsync(delay);
    expect(sockets.length).toBe(before + 1); // exactly one new dial, at this delay
    latestSocket(sockets).closeFromServer(1006);
    await flushUntil(() => vi.getTimerCount() > 0); // let the next backoff timer arm
  }
}

interface NavigationHandshake {
  version: number;
  generationId: string;
  sequence: number;
  readVersions: number[];
}

function reconnectHarness(): {
  client: AppwireClient;
  connect: (handshake: NavigationHandshake) => Promise<InitializeResponse>;
  reconnect: (handshake: NavigationHandshake) => Promise<void>;
} {
  const sockets: FakeSocket[] = [];
  let nextHandshake: NavigationHandshake | null = null;
  const factory = () => {
    if (!nextHandshake) throw new Error("expected a scripted initialize result");
    const handshake = nextHandshake;
    nextHandshake = null;
    const result: InitializeResponse = {
      ...FAKE_INITIALIZE_RESULT,
      navigation: {
        version: handshake.version,
        generationId: handshake.generationId,
        sequence: handshake.sequence,
        readVersions: handshake.readVersions,
      },
    };
    const socket = new FakeSocket({ autoInitialize: true, initializeResult: result });
    sockets.push(socket);
    return socket;
  };
  const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory, random: () => 1 });

  return {
    client,
    async connect(handshake) {
      nextHandshake = handshake;
      const connecting = client.connect();
      latestSocket(sockets).open();
      return connecting;
    },
    async reconnect(handshake) {
      nextHandshake = handshake;
      latestSocket(sockets).closeFromServer(1006);
      await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS);
      latestSocket(sockets).open();
      await flushUntil(() => client.state === "ready");
    },
  };
}

// connectReady drives the first-dialed socket through open() and returns the
// pending connect() promise so callers can await the full initialize
// handshake. Mirrors client.test.ts's helper of the same name.
function connectReady(sockets: FakeSocket[], client: AppwireClient) {
  const connecting = client.connect();
  socketAt(sockets, 0).open();
  return connecting;
}

beforeEach(() => {
  vi.useFakeTimers();
});

afterEach(() => {
  vi.useRealTimers();
});

describe("AppwireClient heartbeat", () => {
  test("pings a quiet connection while an ordinary request is pending, and the pong leaves the request running", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });
    await connectReady(sockets, client);
    const socket = socketAt(sockets, 0);

    const pending = client.request("thread/list", { limit: 1 });
    const request = sentFrames(socket).find((frame) => frame.method === "thread/list");
    if (typeof request?.id !== "number") throw new Error("missing thread/list request id");

    // The hub answers ping outside its request queue, so a slow request never
    // holds the pong back.
    await vi.advanceTimersByTimeAsync(HEARTBEAT_INTERVAL_MS + HEARTBEAT_TIMEOUT_MS - 1);

    expect(sentFrames(socket).filter((frame) => frame.method === "ping")).toHaveLength(1);
    expect(client.state).toBe("ready");

    socket.receive({ id: request.id, result: { data: [], nextCursor: "" } });
    await expect(pending).resolves.toEqual({ data: [], nextCursor: "" });
    client.close();
  });

  test("each response restarts the quiet countdown, so the ping waits a full interval after the last one", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });
    await connectReady(sockets, client);
    const socket = socketAt(sockets, 0);

    const first = client.request("thread/list", { limit: 1 });
    const second = client.request("thread/list", { limit: 2 }, { timeoutMs: HEARTBEAT_INTERVAL_MS * 2 });
    const requests = sentFrames(socket).filter((frame) => frame.method === "thread/list");
    if (requests.length !== 2 || typeof requests[0]?.id !== "number" || typeof requests[1]?.id !== "number") {
      throw new Error("missing concurrent thread/list request ids");
    }

    await vi.advanceTimersByTimeAsync(HEARTBEAT_INTERVAL_MS - 1);
    socket.receive({ id: requests[0].id, result: { data: [], nextCursor: "" } });
    await first;
    await vi.advanceTimersByTimeAsync(HEARTBEAT_INTERVAL_MS - 1);
    socket.receive({ id: requests[1].id, result: { data: [], nextCursor: "" } });
    await second;

    await vi.advanceTimersByTimeAsync(HEARTBEAT_INTERVAL_MS - 1);
    expect(sentFrames(socket).filter((frame) => frame.method === "ping")).toHaveLength(0);
    await vi.advanceTimersByTimeAsync(1);
    expect(sentFrames(socket).filter((frame) => frame.method === "ping")).toHaveLength(1);
    client.close();
  });

  test("an error response restarts the quiet countdown like any other frame", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });
    await connectReady(sockets, client);
    const socket = socketAt(sockets, 0);

    const rejected = client.request("thread/list", { limit: 1 });
    const request = sentFrames(socket).find((frame) => frame.method === "thread/list");
    if (typeof request?.id !== "number") throw new Error("missing thread/list request id");

    await vi.advanceTimersByTimeAsync(HEARTBEAT_INTERVAL_MS - 1);
    socket.receive({ id: request.id, error: { code: 409, message: "request rejected" } });
    await expect(rejected).rejects.toThrow("request rejected");

    await vi.advanceTimersByTimeAsync(HEARTBEAT_INTERVAL_MS - 1);
    expect(sentFrames(socket).filter((frame) => frame.method === "ping")).toHaveLength(0);
    await vi.advanceTimersByTimeAsync(1);
    expect(sentFrames(socket).filter((frame) => frame.method === "ping")).toHaveLength(1);
    client.close();
  });

  test("a request timeout is not a frame, so it never postpones the ping", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });
    await connectReady(sockets, client);
    const socket = socketAt(sockets, 0);

    const abandoned = client.request("thread/list", { limit: 1 }, { timeoutMs: HEARTBEAT_INTERVAL_MS / 2 });
    const timedOut = expect(abandoned).rejects.toBeInstanceOf(RequestTimeoutError);
    await vi.advanceTimersByTimeAsync(HEARTBEAT_INTERVAL_MS - 1);
    await timedOut;
    expect(sentFrames(socket).filter((frame) => frame.method === "ping")).toHaveLength(0);

    // The handshake's reply was the last frame, so the ping is due a full
    // interval after it, however recently a request gave up.
    await vi.advanceTimersByTimeAsync(1);
    expect(sentFrames(socket).filter((frame) => frame.method === "ping")).toHaveLength(1);
    client.close();
  });

  test("a busy connection whose frames keep arriving is never pinged", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });
    await connectReady(sockets, client);
    const socket = socketAt(sockets, 0);

    // Each notification lands just before the quiet countdown would run out.
    for (let i = 0; i < 5; i += 1) {
      await vi.advanceTimersByTimeAsync(HEARTBEAT_INTERVAL_MS - 1);
      socket.receive({ method: "thread/started", params: {} });
    }
    expect(sentFrames(socket).filter((frame) => frame.method === "ping")).toHaveLength(0);

    // Once the hub goes quiet, the ping comes a full interval after its last frame.
    await vi.advanceTimersByTimeAsync(HEARTBEAT_INTERVAL_MS - 1);
    expect(sentFrames(socket).filter((frame) => frame.method === "ping")).toHaveLength(0);
    await vi.advanceTimersByTimeAsync(1);
    expect(sentFrames(socket).filter((frame) => frame.method === "ping")).toHaveLength(1);
    client.close();
  });

  test("sends a ping every 20s while ready, and again 20s later", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });
    await connectReady(sockets, client);

    await vi.advanceTimersByTimeAsync(HEARTBEAT_INTERVAL_MS);
    expect(sentFrames(socketAt(sockets, 0)).filter((f) => f.method === "ping")).toHaveLength(1);

    await vi.advanceTimersByTimeAsync(HEARTBEAT_INTERVAL_MS);
    expect(sentFrames(socketAt(sockets, 0)).filter((f) => f.method === "ping")).toHaveLength(2);

    expect(client.state).toBe("ready");
  });

  test("no pong within 10s force-closes the socket and enters reconnecting", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });
    await connectReady(sockets, client);

    const states: ConnectionState[] = [];
    client.onStateChange((s) => states.push(s));

    // Stop auto-replying so the next heartbeat ping goes unanswered, like a
    // silently dropped connection whose readyState never reports closed.
    socketAt(sockets, 0).autoInitialize = false;

    await vi.advanceTimersByTimeAsync(HEARTBEAT_INTERVAL_MS);
    expect(sentFrames(socketAt(sockets, 0)).some((f) => f.method === "ping")).toBe(true);
    expect(client.state).toBe("ready"); // still within the 10s grace window

    await vi.advanceTimersByTimeAsync(HEARTBEAT_TIMEOUT_MS);
    expect(client.state).toBe("reconnecting");
    expect(states).toContain("reconnecting");
  });

  test("a silent drop is declared lost while a steady poll keeps requests pending, and reconnects", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });
    await connectReady(sockets, client);
    const socket = socketAt(sockets, 0);
    // A silent drop, as on a mobile network change: sends still succeed, nothing
    // arrives, and the socket never reports closed.
    socket.autoInitialize = false;

    // A poll whose period is shorter than the 30s request deadline, like the
    // phone's 10s activity read, always has a request waiting.
    const pollIntervalMs = HEARTBEAT_INTERVAL_MS / 2;
    const earlierPoll = client.request("thread/list", { limit: 1 }).catch((error: unknown) => error);
    await vi.advanceTimersByTimeAsync(pollIntervalMs);
    const laterPoll = client.request("thread/list", { limit: 2 }).catch((error: unknown) => error);
    await vi.advanceTimersByTimeAsync(HEARTBEAT_INTERVAL_MS - pollIntervalMs);

    expect(sentFrames(socket).filter((frame) => frame.method === "ping")).toHaveLength(1);
    await vi.advanceTimersByTimeAsync(HEARTBEAT_TIMEOUT_MS - 1);
    expect(client.state).toBe("ready");
    await vi.advanceTimersByTimeAsync(1);
    expect(client.state).toBe("reconnecting");
    expect(await earlierPoll).toBeInstanceOf(Error);
    // The later poll was still inside its own deadline, so the loss is what ended it.
    const laterOutcome = await laterPoll;
    expect(laterOutcome).toBeInstanceOf(Error);
    expect(laterOutcome).not.toBeInstanceOf(RequestTimeoutError);

    await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS);
    socketAt(sockets, 1).open();
    await flushUntil(() => client.state === "ready");
    expect(client.state).toBe("ready");
    client.close();
  });

  test("a heartbeat timeout reconnects when client-side close emits no close event", async () => {
    const { factory, sockets } = dialer({ emitCloseEventOnClientClose: false });
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });
    await connectReady(sockets, client);

    socketAt(sockets, 0).autoInitialize = false;
    await vi.advanceTimersByTimeAsync(HEARTBEAT_INTERVAL_MS + HEARTBEAT_TIMEOUT_MS);

    expect(client.state).toBe("reconnecting");
    expect(socketAt(sockets, 0).closeRequests).toHaveLength(1);

    await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS);
    expect(sockets).toHaveLength(2);
    socketAt(sockets, 1).open();
    await flushUntil(() => client.state === "ready");

    expect(client.state).toBe("ready");
  });

  test("a delayed close event from the retired socket leaves its ready replacement connected", async () => {
    const { factory, sockets } = dialer({ emitCloseEventOnClientClose: false });
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });
    await connectReady(sockets, client);

    socketAt(sockets, 0).autoInitialize = false;
    await vi.advanceTimersByTimeAsync(HEARTBEAT_INTERVAL_MS + HEARTBEAT_TIMEOUT_MS + RECONNECT_BASE_MS);
    socketAt(sockets, 1).open();
    await flushUntil(() => client.state === "ready");

    socketAt(sockets, 0).finishClientClose();

    expect(client.state).toBe("ready");
    expect(sockets).toHaveLength(2);
  });

  test("a retired socket cannot deliver notifications after its replacement is ready", async () => {
    const { factory, sockets } = dialer({ emitCloseEventOnClientClose: false });
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });
    await connectReady(sockets, client);

    let notifications = 0;
    client.onNotification(() => {
      notifications += 1;
    });

    socketAt(sockets, 0).autoInitialize = false;
    await vi.advanceTimersByTimeAsync(HEARTBEAT_INTERVAL_MS + HEARTBEAT_TIMEOUT_MS + RECONNECT_BASE_MS);
    socketAt(sockets, 1).open();
    await flushUntil(() => client.state === "ready");

    socketAt(sockets, 0).receive({ method: "thread/started", params: {} });

    expect(notifications).toBe(0);
  });
});

describe("AppwireClient reconnect", () => {
  test("reconnect delivers generation B instead of cached generation A", async () => {
    const harness = reconnectHarness();
    const generations: string[] = [];
    harness.client.onReady((value) => generations.push(value.navigation?.generationId ?? "missing"));
    await harness.connect({ version: 1, generationId: "a", sequence: 0, readVersions: [1, 2] });
    await harness.reconnect({ version: 1, generationId: "b", sequence: 0, readVersions: [1, 2] });
    expect(generations).toEqual(["a", "b"]);
    const latest = (await harness.client.connect()).navigation;
    expect(latest?.generationId).toBe("b");
    expect(latest?.readVersions).toEqual([1, 2]);
  });

  test("backs off 250ms, 500ms, 1000ms, 2000ms, 4000ms, then caps at 5000ms, re-dialing every attempt", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory, random: () => 1 });
    await connectReady(sockets, client);

    socketAt(sockets, 0).closeFromServer(1006);
    expect(client.state).toBe("reconnecting");

    const expectedDelays = [250, 500, 1000, 2000, 4000, 5000, 5000];
    expect(expectedDelays[0]).toBe(RECONNECT_BASE_MS);
    expect(expectedDelays[expectedDelays.length - 1]).toBe(RECONNECT_MAX_MS);

    for (const delay of expectedDelays) {
      const before = sockets.length;
      await vi.advanceTimersByTimeAsync(delay);
      expect(sockets.length).toBe(before + 1); // exactly one new dial, exactly at this delay

      // Fail this attempt too, before it ever opens, so the sequence can
      // continue to the next backoff step.
      latestSocket(sockets).closeFromServer(1006);
      await flushUntil(() => vi.getTimerCount() > 0); // let the next backoff timer arm
      expect(client.state).toBe("reconnecting"); // never gives up on its own
    }
  });

  test("a successful attempt re-initializes, reaches ready, refires onReady, and resumes heartbeat", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });
    await connectReady(sockets, client);

    let readyCount = 0;
    client.onReady(() => {
      readyCount += 1;
    });
    const states: ConnectionState[] = [];
    client.onStateChange((s) => states.push(s));

    socketAt(sockets, 0).closeFromServer(1006);
    expect(client.state).toBe("reconnecting");

    await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS);
    expect(sockets).toHaveLength(2);
    socketAt(sockets, 1).open();
    await flushUntil(() => client.state === "ready");

    expect(client.state).toBe("ready");
    expect(readyCount).toBe(1); // subscribed after the first ready; this is the refire
    expect(states).toEqual(["reconnecting", "ready"]);

    expect(sentFrames(socketAt(sockets, 1)).map((f) => f.method)).toEqual(["initialize", "initialized"]);

    // Heartbeat resumed on the new socket: not double-armed, not dead.
    await vi.advanceTimersByTimeAsync(HEARTBEAT_INTERVAL_MS);
    expect(sentFrames(socketAt(sockets, 1)).filter((f) => f.method === "ping")).toHaveLength(1);
  });

  test("a socket whose initialize is rejected cannot notify after its replacement is ready", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });
    await connectReady(sockets, client);

    let notifications = 0;
    client.onNotification(() => {
      notifications += 1;
    });

    socketAt(sockets, 0).closeFromServer(1006);
    await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS);

    const rejectedSocket = socketAt(sockets, 1);
    rejectedSocket.autoInitialize = false;
    rejectedSocket.open();
    await flushUntil(() => sentFrames(rejectedSocket).some((frame) => frame.method === "initialize"));
    const initialize = sentFrames(rejectedSocket).find((frame) => frame.method === "initialize");
    if (!initialize) throw new Error("expected initialize request on rejected reconnect socket");
    rejectedSocket.receive({
      id: initialize.id,
      error: { code: 503, message: "initialization rejected" },
    });
    await flushUntil(() => rejectedSocket.closeRequests.length === 1);
    expect(rejectedSocket.closeRequests).toHaveLength(1);

    await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS * 2);
    const replacementSocket = socketAt(sockets, 2);
    replacementSocket.open();
    await flushUntil(() => client.state === "ready");
    expect(client.state).toBe("ready");

    rejectedSocket.receive({ method: "thread/started", params: {} });
    expect(notifications).toBe(0);

    replacementSocket.receive({ method: "thread/started", params: {} });
    expect(notifications).toBe(1);
  });

  test("multiple pending requests at disconnect are rejected once and heartbeat resumes after reconnect", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });
    await connectReady(sockets, client);

    const first = client.request("thread/list", { limit: 1 });
    const second = client.request("thread/list", { limit: 2 });
    expect(sentFrames(socketAt(sockets, 0)).filter((f) => f.method === "thread/list")).toHaveLength(2);

    socketAt(sockets, 0).closeFromServer(1006);

    await expect(first).rejects.toThrow();
    await expect(first).rejects.not.toBeInstanceOf(ConnectionClosedError);
    await expect(second).rejects.toThrow();
    await expect(second).rejects.not.toBeInstanceOf(ConnectionClosedError);

    await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS);
    socketAt(sockets, 1).open();
    await flushUntil(() => client.state === "ready");

    // Only the handshake rides the new socket: a queued turn/start retried
    // blind could double-fire, so the dropped request must never replay.
    expect(sentFrames(socketAt(sockets, 1)).map((f) => f.method)).toEqual(["initialize", "initialized"]);
    await vi.advanceTimersByTimeAsync(HEARTBEAT_INTERVAL_MS);
    expect(sentFrames(socketAt(sockets, 1)).filter((f) => f.method === "ping")).toHaveLength(1);
  });

  test("requests attempted while reconnecting are rejected synchronously, not queued for replay", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });
    await connectReady(sockets, client);

    socketAt(sockets, 0).closeFromServer(1006);
    expect(client.state).toBe("reconnecting");

    await expect(client.request("thread/list", { limit: 1 })).rejects.toThrow(/thread\/list/);

    await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS);
    socketAt(sockets, 1).open();
    await flushUntil(() => client.state === "ready");

    expect(sentFrames(socketAt(sockets, 1)).map((f) => f.method)).toEqual(["initialize", "initialized"]);
  });
});

// Bounded jitter spreads reconnects across clients dropped by the same
// outage. scheduleReconnect computes half + random() * half over the
// deterministic exponential value, so random: () => 0 selects the low bound
// and random: () => 1 the high one. These tests inject the source so the
// spread is deterministic under fake timers.
describe("AppwireClient reconnect jitter", () => {
  test("the injected random source places the first delay inside [base/2, base]", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory, random: () => 0 });
    await connectReady(sockets, client);

    socketAt(sockets, 0).closeFromServer(1006);
    expect(client.state).toBe("reconnecting");

    // random() === 0 selects the low bound: half the deterministic delay.
    await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS / 2 - 1);
    expect(sockets).toHaveLength(1); // not yet
    await vi.advanceTimersByTimeAsync(1);
    expect(sockets).toHaveLength(2); // dialed at exactly base/2
    client.close();
  });

  test("random() === 1 selects the deterministic upper bound, never exceeding the cap", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory, random: () => 1 });
    await connectReady(sockets, client);

    socketAt(sockets, 0).closeFromServer(1006);

    await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS - 1);
    expect(sockets).toHaveLength(1);
    await vi.advanceTimersByTimeAsync(1);
    expect(sockets).toHaveLength(2);
    client.close();
  });

  test("at the cap, random() === 1 holds the delay at exactly the cap", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory, random: () => 1 });
    await connectReady(sockets, client);

    socketAt(sockets, 0).closeFromServer(1006);
    // Fail the doubling attempts up to and including the first capped one, so
    // the next armed delay is the cap itself.
    await driveFailedAttempts(sockets, [
      RECONNECT_BASE_MS,
      RECONNECT_BASE_MS * 2,
      RECONNECT_BASE_MS * 4,
      RECONNECT_BASE_MS * 8,
      RECONNECT_BASE_MS * 16,
      RECONNECT_MAX_MS,
    ]);

    const before = sockets.length;
    await vi.advanceTimersByTimeAsync(RECONNECT_MAX_MS - 1);
    expect(sockets).toHaveLength(before); // not early: the cap is the upper bound
    await vi.advanceTimersByTimeAsync(1);
    expect(sockets).toHaveLength(before + 1); // dialed at exactly the cap
    client.close();
  });

  test("at the cap, random() === 0 halves the delay and never exceeds the cap", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory, random: () => 0 });
    await connectReady(sockets, client);

    socketAt(sockets, 0).closeFromServer(1006);
    // The low jitter bound halves every delay, so the first capped attempt
    // waits RECONNECT_MAX_MS / 2.
    await driveFailedAttempts(sockets, [
      RECONNECT_BASE_MS / 2,
      RECONNECT_BASE_MS,
      RECONNECT_BASE_MS * 2,
      RECONNECT_BASE_MS * 4,
      RECONNECT_BASE_MS * 8,
      RECONNECT_MAX_MS / 2,
    ]);

    const before = sockets.length;
    await vi.advanceTimersByTimeAsync(RECONNECT_MAX_MS / 2 - 1);
    expect(sockets).toHaveLength(before); // not before the low bound
    await vi.advanceTimersByTimeAsync(1);
    expect(sockets).toHaveLength(before + 1); // dialed at half the cap, still under it
    client.close();
  });

  test("two clients dropped together reconnect at different times", async () => {
    const low = dialer();
    const lowClient = new AppwireClient({
      url: "ws://x/rpc",
      socketFactory: low.factory,
      random: () => 0,
    });
    const high = dialer();
    const highClient = new AppwireClient({
      url: "ws://x/rpc",
      socketFactory: high.factory,
      random: () => 1,
    });
    await connectReady(low.sockets, lowClient);
    await connectReady(high.sockets, highClient);

    // The same outage drops both clients at the same instant.
    socketAt(low.sockets, 0).closeFromServer(1006);
    socketAt(high.sockets, 0).closeFromServer(1006);

    await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS / 2 - 1);
    expect(low.sockets).toHaveLength(1);
    expect(high.sockets).toHaveLength(1);

    await vi.advanceTimersByTimeAsync(1);
    expect(low.sockets).toHaveLength(2); // low jitter retried first
    expect(high.sockets).toHaveLength(1); // high jitter is still waiting

    await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS / 2);
    expect(high.sockets).toHaveLength(2); // high jitter retried later

    lowClient.close();
    highClient.close();
  });

  test("close() cancels a jittered backoff without dialing", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory, random: () => 0 });
    await connectReady(sockets, client);

    socketAt(sockets, 0).closeFromServer(1006);
    expect(client.state).toBe("reconnecting");

    client.close();
    expect(client.state).toBe("closed");
    expect(vi.getTimerCount()).toBe(0);

    await vi.advanceTimersByTimeAsync(RECONNECT_MAX_MS * 2);
    expect(sockets).toHaveLength(1);
    expect(client.state).toBe("closed");
  });
});

// retryNow is the manual counterpart to the automatic backoff above (wired
// to ConnectionBanner's "Retry now" affordance, shown only while
// "reconnecting" - the client is already retrying on its own, so this just
// lets an impatient user short-circuit the current wait rather than
// starting a second, independent reconnect mechanism).
describe("AppwireClient retryNow", () => {
  test("is a no-op while ready - there is no backoff to short-circuit", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });
    await connectReady(sockets, client);

    client.retryNow();

    expect(sockets).toHaveLength(1); // no new dial
    expect(client.state).toBe("ready");
  });

  test("is a no-op once closed", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });
    await connectReady(sockets, client);
    client.close();

    client.retryNow();

    expect(sockets).toHaveLength(1); // no new dial
    expect(client.state).toBe("closed");
    expect(vi.getTimerCount()).toBe(0);
  });

  test("dials immediately mid-backoff, without waiting out the remaining delay", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });
    await connectReady(sockets, client);

    socketAt(sockets, 0).closeFromServer(1006);
    expect(client.state).toBe("reconnecting");
    expect(vi.getTimerCount()).toBeGreaterThan(0); // backoff timer armed

    client.retryNow();

    // No time advanced at all: the dial (and the socketFactory call it
    // makes, before its own first await) runs synchronously inside
    // retryNow() itself, not on the next backoff tick.
    expect(sockets).toHaveLength(2);
    expect(vi.getTimerCount()).toBe(1); // only this dial's open deadline: the pending backoff timer was cleared

    socketAt(sockets, 1).open();
    await flushUntil(() => client.state === "ready");
    expect(client.state).toBe("ready");
    expect(sentFrames(socketAt(sockets, 1)).map((f) => f.method)).toEqual(["initialize", "initialized"]);
  });

  test("a successful retryNow reaches ready, refires onReady, and resumes heartbeat - same as an ordinary reconnect", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });
    await connectReady(sockets, client);

    let readyCount = 0;
    client.onReady(() => {
      readyCount += 1;
    });
    const states: ConnectionState[] = [];
    client.onStateChange((s) => states.push(s));
    socketAt(sockets, 0).closeFromServer(1006);

    client.retryNow();
    socketAt(sockets, 1).open();
    await flushUntil(() => client.state === "ready");

    expect(client.state).toBe("ready");
    expect(readyCount).toBe(1); // subscribed after the first ready; this is the refire
    expect(states).toEqual(["reconnecting", "ready"]);

    await vi.advanceTimersByTimeAsync(HEARTBEAT_INTERVAL_MS);
    expect(sentFrames(socketAt(sockets, 1)).filter((f) => f.method === "ping")).toHaveLength(1);
  });

  test("does not stack a second dial when called again while the first attempt is still in flight", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });
    await connectReady(sockets, client);

    socketAt(sockets, 0).closeFromServer(1006);
    expect(client.state).toBe("reconnecting");

    client.retryNow(); // dials socket #1, still waiting on its own open()
    expect(sockets).toHaveLength(2);

    client.retryNow(); // called again before socket #1 ever opens

    expect(sockets).toHaveLength(2); // still just the one attempt in flight, not a second

    // The one in-flight attempt is still live, not abandoned by the second
    // call - opening it completes a normal reconnect.
    socketAt(sockets, 1).open();
    await flushUntil(() => client.state === "ready");
    expect(client.state).toBe("ready");
  });

  test("does not start the scheduled attempt over a reentrant manual retry handshake", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });
    await connectReady(sockets, client);

    client.onStateChange((state) => {
      if (state === "reconnecting") client.retryNow();
    });

    socketAt(sockets, 0).closeFromServer(1006);
    expect(sockets).toHaveLength(2);

    await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS);

    expect(sockets).toHaveLength(2);

    socketAt(sockets, 1).open();
    await flushUntil(() => client.state === "ready");
    expect(client.state).toBe("ready");
  });

  test("a failed reentrant manual retry waits for doubled backoff and leaves close terminal", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory, random: () => 1 });
    await connectReady(sockets, client);

    client.onStateChange((state) => {
      if (state === "reconnecting") client.retryNow();
    });

    socketAt(sockets, 0).closeFromServer(1006);
    expect(sockets).toHaveLength(2);

    socketAt(sockets, 1).closeFromServer(1006);
    await flushUntil(() => socketAt(sockets, 1).closeRequests.length === 1);

    await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS);
    expect(sockets).toHaveLength(2);

    await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS);
    expect(sockets).toHaveLength(3);

    client.close();
    expect(client.state).toBe("closed");
    expect(vi.getTimerCount()).toBe(0);

    await vi.advanceTimersByTimeAsync(RECONNECT_MAX_MS * 2);
    expect(sockets).toHaveLength(3);
    expect(vi.getTimerCount()).toBe(0);
  });

  test("a failed retryNow attempt falls back to the ordinary backoff sequence, continuing from where it left off", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory, random: () => 1 });
    await connectReady(sockets, client);

    socketAt(sockets, 0).closeFromServer(1006);
    client.retryNow(); // attempt #1 (manual)
    expect(sockets).toHaveLength(2);
    socketAt(sockets, 1).closeFromServer(1006); // fails before ever opening

    await flushUntil(() => vi.getTimerCount() > 0); // the next backoff timer arms
    expect(client.state).toBe("reconnecting");

    // reconnectAttempts wasn't reset by the manual attempt failing (only a
    // SUCCESSFUL handshake resets it) - the next automatic delay is
    // RECONNECT_BASE_MS * 2 (attempt #1 already consumed the base delay's
    // own slot when scheduleReconnect first armed it after the initial
    // drop), not back to the base delay as if retryNow had never happened.
    await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS * 2 - 1);
    expect(sockets).toHaveLength(2); // not yet
    await vi.advanceTimersByTimeAsync(1);
    expect(sockets).toHaveLength(3); // now
  });
});

describe("AppwireClient close() during heartbeat/reconnect", () => {
  test("stops heartbeat and reconnection permanently, leaving no timers armed", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });
    await connectReady(sockets, client);

    expect(vi.getTimerCount()).toBeGreaterThan(0); // the heartbeat timer is armed
    const first = client.request("thread/list", { limit: 1 });
    const second = client.request("thread/list", { limit: 2 });

    client.close();

    await expect(first).rejects.toBeInstanceOf(ConnectionClosedError);
    await expect(second).rejects.toBeInstanceOf(ConnectionClosedError);

    expect(client.state).toBe("closed");
    expect(vi.getTimerCount()).toBe(0);

    // Real time marching on afterward must not resurrect any activity: no
    // ping, no reconnect dial, no state change.
    await vi.advanceTimersByTimeAsync(60_000);
    expect(client.state).toBe("closed");
    expect(sockets).toHaveLength(1);
    expect(vi.getTimerCount()).toBe(0);
  });

  test("from a notification subscriber leaves no heartbeat timer armed", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });
    await connectReady(sockets, client);
    client.onNotification(() => client.close());

    socketAt(sockets, 0).receive({ method: "thread/started", params: {} });

    expect(client.state).toBe("closed");
    expect(vi.getTimerCount()).toBe(0);
  });

  test("while a reconnect backoff timer is armed cancels the pending attempt", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });
    await connectReady(sockets, client);

    socketAt(sockets, 0).closeFromServer(1006);
    expect(client.state).toBe("reconnecting");
    expect(vi.getTimerCount()).toBeGreaterThan(0); // backoff timer armed

    client.close();

    expect(client.state).toBe("closed");
    expect(vi.getTimerCount()).toBe(0);

    await vi.advanceTimersByTimeAsync(RECONNECT_MAX_MS * 2);
    expect(sockets).toHaveLength(1); // the armed attempt never dialed
    expect(client.state).toBe("closed");
  });

  test("while a reconnect dial is in flight aborts it without scheduling another attempt", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });
    await connectReady(sockets, client);

    socketAt(sockets, 0).closeFromServer(1006);
    await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS);
    expect(sockets).toHaveLength(2); // the reconnect attempt dialed and is waiting on open()

    client.close();

    expect(client.state).toBe("closed");
    expect(vi.getTimerCount()).toBe(0);

    // A stale open() on the aborted attempt's socket — already superseded —
    // must not resurrect the client or start another reconnect attempt.
    socketAt(sockets, 1).open();
    await flushUntil(() => sockets.length > 2, 5);
    expect(client.state).toBe("closed");
    expect(sockets).toHaveLength(2);
  });

  // Distinct from the "dial is in flight" test above: here the attempt's
  // socket has already opened and is mid-RPC (waiting on the server's reply
  // to "initialize"), not waiting on open() at all. This exercises a
  // different internal path — failAllPending()'s ConnectionClosedError
  // rejecting the in-flight request, observed via attemptReconnect's catch —
  // that was reviewed by inspection but had no test locking it.
  test("while a reconnect attempt's initialize is in flight lands closed with no timers", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });
    await connectReady(sockets, client);

    socketAt(sockets, 0).closeFromServer(1006);
    await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS);
    expect(sockets).toHaveLength(2);

    // Suppress auto-reply so "initialize" stays in flight until close().
    socketAt(sockets, 1).autoInitialize = false;
    socketAt(sockets, 1).open();
    await flushUntil(() => sentFrames(socketAt(sockets, 1)).some((f) => f.method === "initialize"));
    expect(client.state).toBe("reconnecting"); // not ready yet: initialize hasn't resolved

    client.close();

    expect(client.state).toBe("closed");
    expect(vi.getTimerCount()).toBe(0);

    // The rejected in-flight request must not resurrect anything once its
    // rejection is observed on a later microtask turn.
    await flushUntil(() => false, 5);
    expect(client.state).toBe("closed");
    expect(sockets).toHaveLength(2);
  });
});

// Reentrancy: setState() dispatches to onStateChange/onReady subscribers
// *synchronously*, so a subscriber that calls close() from inside that
// dispatch runs it to completion before control returns to whichever method
// called setState(). Three call sites continue unconditionally right after a
// setState() call (dialAndHandshake at "ready", scheduleReconnect at
// "reconnecting", and — via dialAndHandshake — performHandshake at
// "connecting" on the very first connect); each is a distinct leak/orphan
// hazard if a reentrant close() isn't re-checked for.
describe("AppwireClient reentrant close() from inside setState dispatch", () => {
  test("closing at 'ready' leaves no heartbeat timer armed", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });
    client.onStateChange((s) => {
      if (s === "ready") client.close();
    });

    await connectReady(sockets, client);

    expect(client.state).toBe("closed");
    expect(vi.getTimerCount()).toBe(0);
  });

  test("closing at 'reconnecting' leaves no reconnect backoff timer armed", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });
    await connectReady(sockets, client);

    client.onStateChange((s) => {
      if (s === "reconnecting") client.close();
    });
    socketAt(sockets, 0).closeFromServer(1006);

    expect(client.state).toBe("closed");
    expect(vi.getTimerCount()).toBe(0);
  });

  test("closing at 'connecting' on the first connect dials no orphaned socket and rejects with ConnectionClosedError", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });
    client.onStateChange((s) => {
      if (s === "connecting") client.close();
    });

    await expect(client.connect()).rejects.toBeInstanceOf(ConnectionClosedError);

    expect(client.state).toBe("closed");
    expect(sockets).toHaveLength(0); // socketFactory was never called
    expect(vi.getTimerCount()).toBe(0);
  });
});

// A page can open while its hub is away. Its client then belongs to the same
// reconnect owner as one that lost its connection: one timer, one dial at a time.
describe("AppwireClient retryFirstConnection", () => {
  function retryingClient(factory: (url: string) => FakeSocket, inBackground?: () => boolean): AppwireClient {
    return new AppwireClient({
      url: "ws://x/rpc",
      socketFactory: factory,
      random: () => 1,
      retryFirstConnection: true,
      inBackground,
    });
  }

  // The first dial of a client whose hub is away.
  async function dialAway(
    sockets: FakeSocket[],
    client: AppwireClient,
  ): Promise<{ connected: Promise<InitializeResponse> }> {
    const connected = client.connect();
    connected.catch(() => {});
    latestSocket(sockets).closeFromServer(1006);
    await flushUntil(() => client.state === "reconnecting");
    return { connected };
  }

  test("dials with growing capped pauses until the hub answers, and connect() waits for that", async () => {
    const { factory, sockets } = dialer();
    const client = retryingClient(factory);
    const states: ConnectionState[] = [];
    client.onStateChange((state) => states.push(state));
    let ready = 0;
    client.onReady(() => {
      ready += 1;
    });

    const { connected } = await dialAway(sockets, client);
    await driveFailedAttempts(sockets, [250, 500, 1000, 2000, 4000, ...Array<number>(200).fill(RECONNECT_MAX_MS)]);
    expect(states).toEqual(["connecting", "reconnecting"]);

    await vi.advanceTimersByTimeAsync(RECONNECT_MAX_MS);
    latestSocket(sockets).open();
    await expect(connected).resolves.toEqual(FAKE_INITIALIZE_RESULT);
    expect(states).toEqual(["connecting", "reconnecting", "ready"]);
    expect(ready).toBe(1);
    const dialed = sockets.length;

    // From here on it is an ordinary connection: its next drop starts the pauses over.
    latestSocket(sockets).closeFromServer(1006);
    await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS);
    expect(sockets).toHaveLength(dialed + 1);
  });

  test("a socket that opens and drops before the handshake is answered is tried again", async () => {
    const { factory, sockets } = dialer({ autoInitialize: false });
    const client = retryingClient(factory);
    const connected = client.connect();
    connected.catch(() => {});
    socketAt(sockets, 0).open();
    await flushUntil(() => sentFrames(socketAt(sockets, 0)).length > 0);
    socketAt(sockets, 0).closeFromServer(1006);
    await flushUntil(() => client.state === "reconnecting");

    await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS);
    socketAt(sockets, 1).autoInitialize = true;
    socketAt(sockets, 1).open();
    await expect(connected).resolves.toEqual(FAKE_INITIALIZE_RESULT);
  });

  test("a hub that comes back with another protocol ends the attempts and says why", async () => {
    const { factory, sockets } = dialer({ autoInitialize: false });
    const client = retryingClient(factory);
    const { connected } = await dialAway(sockets, client);

    await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS);
    const socket = latestSocket(sockets);
    socket.open();
    await flushUntil(() => sentFrames(socket).length > 0);
    socket.receive({
      id: sentFrames(socket)[0]?.id,
      result: { ...FAKE_INITIALIZE_RESULT, protocolVersion: "evener-appwire-v0" },
    });

    await expect(connected).rejects.toThrow();
    expect(client.state).toBe("closed");
    expect(client.terminalReason).toBe("protocol");
    await vi.advanceTimersByTimeAsync(60 * 60_000);
    expect(sockets).toHaveLength(2);
  });

  test("close() ends the attempts and rejects connect()", async () => {
    const { factory, sockets } = dialer();
    const client = retryingClient(factory);
    const { connected } = await dialAway(sockets, client);
    client.close();
    await expect(connected).rejects.toBeInstanceOf(ConnectionClosedError);
    expect(vi.getTimerCount()).toBe(0);
    expect(sockets).toHaveLength(1);
  });

  test("retryNow() dials once however often it is asked", async () => {
    const { factory, sockets } = dialer();
    const client = retryingClient(factory);
    const { connected } = await dialAway(sockets, client);
    client.retryNow();
    client.retryNow();
    await vi.advanceTimersByTimeAsync(RECONNECT_MAX_MS);
    expect(sockets).toHaveLength(2);
    latestSocket(sockets).open();
    await expect(connected).resolves.toEqual(FAKE_INITIALIZE_RESULT);
    client.retryNow();
    await vi.advanceTimersByTimeAsync(RECONNECT_MAX_MS);
    expect(sockets).toHaveLength(2);
  });

  test("in the background the pauses go on growing, and shrink again in front", async () => {
    let background = true;
    const { factory, sockets } = dialer();
    const client = retryingClient(factory, () => background);
    await dialAway(sockets, client);
    await driveFailedAttempts(sockets, [250, 500, 1000, 2000, 4000, 8000, 16_000, 32_000]);
    await driveFailedAttempts(sockets, [RECONNECT_BACKGROUND_MAX_MS, RECONNECT_BACKGROUND_MAX_MS]);

    background = false;
    client.retryNow();
    latestSocket(sockets).closeFromServer(1006);
    await flushUntil(() => vi.getTimerCount() > 0);
    await driveFailedAttempts(sockets, [RECONNECT_MAX_MS, RECONNECT_MAX_MS]);
  });
});

// @vitest-environment node

import { afterEach, beforeEach, describe, expect, test, vi } from "vitest";
import {
  type AnyNotification,
  APPWIRE_PROTOCOL_VERSION,
  AppwireClient,
  type ConnectionState,
  HubBelowFloorError,
  RECONNECT_BASE_MS,
  type SubscriberErrorInfo,
  type SubscriberErrorPhase,
} from "./client";
import type { AppwireClientLike } from "./clientLike";
import { ConnectionClosedError, errorText, RequestTimeoutError, WireError } from "./errors";
import { connectReady, dialer, FAKE_INITIALIZE_RESULT, FakeSocket, sentFrames, socketAt } from "./testing/fakeSocket";
import { flushUntil } from "./testing/macrotask";
import { wireThread } from "./testing/notifications";
import { rpcURLFromLocation } from "./transport";
import type {
  AttentionChangedPayload,
  InitializeResponse,
  ThreadHistoryItemsFetchParams,
  ThreadHistoryItemsFetchResponse,
  ThreadHistoryReadResponse,
  ThreadReadParams,
} from "./types.gen";

const DEFAULT_CLIENT_INFO = { name: "evener-web", version: "0.1.0" };
const DEFAULT_CAPABILITIES = { experimentalApi: false };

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

describe("AppwireClientLike", () => {
  // clientLike.ts declares its methods and cached result by lookup on this class,
  // so a renamed method fails at that declaration. `state` and
  // `terminalReason` are spelled out there, and this assignment is what
  // catches a real client whose accessors have drifted away from the seam
  // every store and component is written against.
  test("the real client satisfies the seam applications program against", () => {
    const seam: AppwireClientLike = new AppwireClient({ url: "ws://127.0.0.1:1/rpc" });
    expect(seam.state).toBe("idle");
    expect(seam.terminalReason).toBeNull();
    expect(seam.initializeResult).toBeNull();
  });
});

describe("rpcURLFromLocation", () => {
  test("upgrades https to wss", () => {
    expect(rpcURLFromLocation({ protocol: "https:", host: "example.com" })).toBe("wss://example.com/rpc");
  });

  test("upgrades http to ws", () => {
    expect(rpcURLFromLocation({ protocol: "http:", host: "localhost:5173" })).toBe("ws://localhost:5173/rpc");
  });
});

describe("threadHistoryItemsFetch", () => {
  test("sends evener/thread/history/items/fetch and returns the typed response", async () => {
    const fake = new FakeSocket({ autoInitialize: true });
    const client = new AppwireClient({ url: "ws://fixture/rpc", socketFactory: () => fake });
    await connectReady(fake, client);
    try {
      const params: ThreadHistoryItemsFetchParams = {
        ref: "local:lane",
        incarnation: "inc-1",
        positions: [{ entry: 3, item: 0 }],
      };
      const response: ThreadHistoryItemsFetchResponse = {
        items: [{ type: "agentMessage", id: "item-3", position: { entry: 3, item: 0 }, text: "hydrated" }],
        missingPositions: [{ entry: 4, item: 0 }],
        bootGeneration: "1",
        epoch: 2,
      };
      const pending = client.threadHistoryItemsFetch(params);
      await flushUntil(() => sentFrames(fake).some((frame) => frame.method === "evener/thread/history/items/fetch"));
      const frame = lastSentFrame(fake);
      expect(frame.params).toEqual(params);
      fake.receive({ id: frame.id, result: response });
      await expect(pending).resolves.toEqual(response);
    } finally {
      client.close();
    }
  });
});

describe("AppwireClient", () => {
  test("connect performs initialize handshake then notifies ready", async () => {
    const fake = new FakeSocket({ autoInitialize: true });
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: () => fake });
    const states: ConnectionState[] = [];
    const cachedReadyResults: Array<InitializeResponse | null> = [];
    client.onStateChange((s) => {
      states.push(s);
      if (s === "ready") cachedReadyResults.push(client.initializeResult);
    });
    const readyResults: InitializeResponse[] = [];
    client.onReady((value) => readyResults.push(value));

    const result = await connectReady(fake, client);

    expect(client.state).toBe("ready");
    expect(states).toEqual(["connecting", "ready"]);
    expect(readyResults).toEqual([FAKE_INITIALIZE_RESULT]);
    expect(result).toEqual(FAKE_INITIALIZE_RESULT);
    expect(cachedReadyResults).toEqual([result]);
    expect(client.initializeResult).toEqual(result);

    const frames = sentFrames(fake);
    expect(frames[0]).toEqual({
      id: 1,
      method: "initialize",
      params: {
        protocolVersion: APPWIRE_PROTOCOL_VERSION,
        clientInfo: DEFAULT_CLIENT_INFO,
        capabilities: DEFAULT_CAPABILITIES,
      },
    });
    expect(frames[1]).toEqual({ method: "initialized", params: {} });
  });

  test.each(["evener-appwire-v6", "evener-appwire-v1"])(
    "connect advertises v7 and treats received protocol %s as a terminal mismatch",
    async (received) => {
      // Keep this assertion first so the pre-cutover client fails immediately,
      // rather than waiting on a handshake that it still considers compatible.
      expect(APPWIRE_PROTOCOL_VERSION).toBe("evener-appwire-v7");

      const fake = new FakeSocket();
      const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: () => fake });
      const connecting = connectReady(fake, client);
      await flushUntil(() => fake.sent.length > 0);
      const frame = lastSentFrame(fake);
      expect(frame.params).toMatchObject({ protocolVersion: "evener-appwire-v7" });
      fake.receive({
        id: frame.id,
        result: { ...FAKE_INITIALIZE_RESULT, protocolVersion: received },
      });

      await expect(connecting).rejects.toThrow(
        `AppwireClient: expected protocol evener-appwire-v7, received ${received}`,
      );
      expect(client.state).toBe("closed");
      // ConnectionBanner keys its "reload this page" copy off terminalReason;
      // a protocol close that fails to set it would show a Retry that can
      // never succeed instead.
      expect(client.terminalReason).toBe("protocol");
    },
  );

  // The shape above is the one a server never sends: a daemon that disagrees
  // about the protocol REJECTS initialize (appwire.InvalidRequest, from
  // internal/appserver/server.go) rather than answering with a different
  // version. Retrying that handshake can never succeed -- the frame is
  // byte-identical every time -- so it has to be terminal, or an operator who
  // upgrades the hub under an open browser gets "Reconnecting" forever instead
  // of something they can act on.
  //
  // A hub refuses a NEWER protocol than the one it serves without naming
  // upgradeRequired (internal/appserver/server.go only names it for versions
  // it knows are older than its own). This client's minimum is v7, so that
  // refusal means the hub itself is below the supported floor: the client must
  // report the hub needs upgrading on its host, not send the person back to
  // reload a page that cannot help. It also never announces v6 to find out.
  test("connect classifies a hub that refuses v7 as below the supported floor", async () => {
    const fake = new FakeSocket();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: () => fake });

    const connecting = connectReady(fake, client);
    await flushUntil(() => fake.sent.length > 0);
    const frame = lastSentFrame(fake);
    fake.receive({
      id: frame.id,
      error: {
        code: -32600,
        message: `protocol version "${APPWIRE_PROTOCOL_VERSION}" is incompatible; want "evener-appwire-v6"`,
      },
    });

    await expect(connecting).rejects.toBeInstanceOf(HubBelowFloorError);
    expect(client.state).toBe("closed");
    expect(client.terminalReason).toBe("hub-below-floor");
    // One announcement, at the floor: never a v6 probe, never a second dial.
    expect(sentFrames(fake).filter((sent) => sent.method === "initialize")).toHaveLength(1);
    expect(frame.params).toMatchObject({ protocolVersion: "evener-appwire-v7" });
  });

  // The other direction: the hub names upgradeRequired when the CLIENT is
  // behind it. Nothing about the hub needs fixing, so this stays the
  // client-side protocol verdict (reload fetches a bundle the hub accepts).
  test("connect keeps upgradeRequired as a client-side protocol verdict", async () => {
    const fake = new FakeSocket();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: () => fake });

    const connecting = connectReady(fake, client);
    await flushUntil(() => fake.sent.length > 0);
    const frame = lastSentFrame(fake);
    fake.receive({
      id: frame.id,
      error: {
        code: -32600,
        message: `protocol version "evener-appwire-v6" is older than this server's "${APPWIRE_PROTOCOL_VERSION}": upgrade required`,
        data: { evenerErrorInfo: "upgradeRequired" },
      },
    });

    const rejection = await connecting.catch((error: unknown) => error);
    expect(rejection).not.toBeInstanceOf(HubBelowFloorError);
    expect(client.state).toBe("closed");
    expect(client.terminalReason).toBe("protocol");
  });

  test("a malformed initial handshake is a terminal protocol failure", async () => {
    const fake = new FakeSocket();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: () => fake });
    const connecting = connectReady(fake, client);
    await flushUntil(() => fake.sent.length > 0);
    fake.receive({ id: lastSentFrame(fake).id, result: { ...FAKE_INITIALIZE_RESULT, features: null } });

    await expect(connecting).rejects.toThrow("invalid initialize response");
    expect(client.state).toBe("closed");
    expect(client.terminalReason).toBe("protocol");
  });

  test("connect is idempotent across concurrent callers", async () => {
    const fake = new FakeSocket({ autoInitialize: true });
    let socketsCreated = 0;
    const client = new AppwireClient({
      url: "ws://x/rpc",
      socketFactory: () => {
        socketsCreated += 1;
        return fake;
      },
    });

    const first = client.connect();
    const second = client.connect();
    fake.open();
    await first;

    expect(second).toBe(first);
    expect(socketsCreated).toBe(1);
    expect(sentFrames(fake).filter((f) => f.method === "initialize")).toHaveLength(1);
  });

  test("connect after a successful connection is closed rejects as closed without creating a socket", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });

    const connecting = client.connect();
    const socket = socketAt(sockets, 0);
    socket.open();
    await connecting;
    await expect(client.connect()).resolves.toEqual(FAKE_INITIALIZE_RESULT);

    client.close();
    const afterClose = client.connect();
    const rejection = expect(afterClose).rejects.toBeInstanceOf(ConnectionClosedError);

    await rejection;
    expect(sockets).toHaveLength(1);
  });

  test("connect after close rejects as closed without creating a socket", async () => {
    const { factory, sockets } = dialer({ autoInitialize: false });
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });

    client.close();
    const firstConnect = client.connect();
    const firstRejection = expect(firstConnect).rejects.toBeInstanceOf(ConnectionClosedError);
    const secondConnect = client.connect();
    const secondRejection = expect(secondConnect).rejects.toBeInstanceOf(ConnectionClosedError);
    const socketsCreated = sockets.length;

    // A second close makes a socket-producing mutation settle its connect
    // promise; socketsCreated preserves the dial count from before cleanup.
    client.close();

    await Promise.all([firstRejection, secondRejection]);
    expect(socketsCreated).toBe(0);
    expect(sockets).toHaveLength(0);
  });

  test("connect sends a caller-provided clientInfo instead of the default", async () => {
    const fake = new FakeSocket({ autoInitialize: true });
    const client = new AppwireClient({
      url: "ws://x/rpc",
      socketFactory: () => fake,
      clientInfo: { name: "custom-client", version: "9.9.9" },
    });

    await connectReady(fake, client);

    const initializeFrame = sentFrames(fake)[0];
    expect(initializeFrame?.params).toMatchObject({
      clientInfo: { name: "custom-client", version: "9.9.9" },
    });
  });

  test("connect after a terminal initialize failure rejects as closed without creating a socket", async () => {
    const fake = new FakeSocket({ autoInitialize: false });
    let socketsCreated = 0;
    const client = new AppwireClient({
      url: "ws://x/rpc",
      socketFactory: () => {
        socketsCreated += 1;
        return fake;
      },
    });

    const connecting = client.connect();
    const rejection = expect(connecting).rejects.toBeInstanceOf(WireError);
    fake.open();

    // Let performHandshake resume past waitForOpen and actually send
    // "initialize" before replying to it.
    await flushUntil(() => fake.sent.length > 0);
    const frame = lastSentFrame(fake);
    fake.receive({ id: frame.id, error: { code: 401, message: "unauthorized" } });

    await rejection;
    expect(client.state).toBe("closed");

    const afterFailure = client.connect();
    const terminalRejection = expect(afterFailure).rejects.toBeInstanceOf(ConnectionClosedError);

    await terminalRejection;
    expect(socketsCreated).toBe(1);
  });

  test("publishes each strictly decoded initial and reconnect handshake exactly once", async () => {
    const { factory, sockets } = dialer({ autoInitialize: false });
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });
    const versions: string[] = [];
    client.onHandshakeResult((result) => versions.push(result.serverInfo.version));

    const connecting = client.connect();
    const initialSocket = socketAt(sockets, 0);
    initialSocket.open();
    await flushUntil(() => initialSocket.sent.length > 0);
    const initial = lastSentFrame(initialSocket);
    initialSocket.receive({ id: initial.id, result: FAKE_INITIALIZE_RESULT });
    await connecting;
    expect(versions).toEqual(["0.0.0-test"]);

    initialSocket.closeFromServer(1006);
    await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS);
    const reconnectSocket = socketAt(sockets, 1);
    reconnectSocket.open();
    await flushUntil(() => reconnectSocket.sent.length > 0);
    const reconnect = lastSentFrame(reconnectSocket);
    reconnectSocket.receive({
      id: reconnect.id,
      result: { ...FAKE_INITIALIZE_RESULT, serverInfo: { name: "new-hub", version: "2.0.0" } },
    });
    await flushUntil(() => client.state === "ready");

    expect(versions).toEqual(["0.0.0-test", "2.0.0"]);
  });

  test("request resolves the matching id and types the result", async () => {
    const fake = new FakeSocket({ autoInitialize: true });
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: () => fake });
    await connectReady(fake, client);

    const reqPromise = client.request("thread/list", { limit: 10 });
    const frame = lastSentFrame(fake);
    expect(frame.method).toBe("thread/list");
    fake.receive({ id: frame.id, result: { data: [], nextCursor: "" } });

    await expect(reqPromise).resolves.toEqual({ data: [], nextCursor: "" });
  });

  test("question fields survive response and notification decoding with their page request", async () => {
    const fake = new FakeSocket({ autoInitialize: true });
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: () => fake });
    await connectReady(fake, client);
    const call = { turnId: "turn_token", callId: "call_token" };
    const calls = [call];
    const question = {
      question: "QUESTION_TOKEN",
      options: ["OPTION_A", "OPTION_B"],
      count: 1,
      turnId: call.turnId,
      callId: call.callId,
      complete: false,
      truncated: true,
    };
    const thread = wireThread("local:instance_token");
    thread.evener = {
      ...thread.evener,
      capabilities: { ...thread.evener.capabilities, askFence: true },
      attentionLevel: "needs_you",
      attentionAsOf: 17,
      pendingQuestion: question,
      pendingAsk: {
        version: 1,
        instanceId: "instance_token",
        revision: 0,
        bootGeneration: "4",
        calls,
        compositeTotal: 2,
        calllessCount: 1,
        callsTruncated: true,
      },
    };
    const params = {
      ref: thread.evener.ref,
      includeTurns: false,
      expectedAskRevision: 0,
      expectedAskBootGeneration: "4",
      offset: 0,
      limit: 0,
    } satisfies ThreadReadParams;
    const result = {
      thread,
      pendingAskPage: { composites: calls, total: 2, nextOffset: 1, calllessCount: 1 },
      servingFactsUnavailableReason: "source-unsupported",
    } satisfies ThreadHistoryReadResponse;
    const response = client.request("thread/read", params);
    const frame = lastSentFrame(fake);
    expect(frame.params).toEqual(params);
    fake.receive({ id: frame.id, result });
    await expect(response).resolves.toEqual(result);

    const attention = {
      changed: [
        {
          ref: thread.evener.ref,
          rosterInstanceId: "instance_token",
          threadId: thread.id,
          title: "TITLE_TOKEN",
          project: "PROJECT_TOKEN",
          level: "needs_you",
          prevLevel: "working",
          askPending: true,
          pendingQuestion: question,
          askBootGeneration: "4",
          askRevision: 0,
          compositeList: calls,
          compositeTotal: 2,
          calllessCount: 1,
          askPageable: true,
          publishedAt: 17,
        },
      ],
      summary: { needsYou: 1, error: 0, working: 0 },
    } satisfies AttentionChangedPayload;
    const received: AnyNotification[] = [];
    client.onNotification((notification) => received.push(notification));
    const notifications = [
      { method: "thread/started", params: { threadId: thread.id, ref: thread.evener.ref, thread } },
      {
        method: "thread/status/changed",
        params: {
          threadId: thread.id,
          ref: thread.evener.ref,
          status: thread.status,
          capabilities: thread.evener.capabilities,
        },
      },
      { method: "evener/attention/changed", params: attention },
    ] satisfies AnyNotification[];
    for (const notification of notifications) fake.receive(notification);
    expect(received).toEqual(notifications);
    client.close();
  });

  test("empty pending pages and false capability values survive decoding", async () => {
    const fake = new FakeSocket({ autoInitialize: true });
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: () => fake });
    await connectReady(fake, client);
    const thread = wireThread();
    thread.evener = {
      ...thread.evener,
      capabilities: { ...thread.evener.capabilities, askFence: false },
      attentionLevel: "idle",
      attentionAsOf: 0,
      pendingAsk: {
        version: 1,
        instanceId: "instance_token",
        revision: 0,
        bootGeneration: "4",
        calls: [],
        compositeTotal: 0,
        calllessCount: 0,
        callsTruncated: false,
      },
    };
    const result = {
      thread,
      pendingAskPage: { composites: [], total: 0, calllessCount: 0 },
      servingFactsUnavailableReason: "source-unsupported",
    } satisfies ThreadHistoryReadResponse;
    const response = client.request("thread/read", { ref: thread.evener.ref, includeTurns: false });
    fake.receive({ id: lastSentFrame(fake).id, result });
    await expect(response).resolves.toEqual(result);
    client.close();
  });

  test("request rejects with WireError on error response", async () => {
    const fake = new FakeSocket({ autoInitialize: true });
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: () => fake });
    await connectReady(fake, client);

    const reqPromise = client.request("thread/list", { limit: 10 });
    const frame = lastSentFrame(fake);
    fake.receive({
      id: frame.id,
      error: { code: 404, message: "thread not found", data: { evenerErrorInfo: "boom" } },
    });

    await expect(reqPromise).rejects.toBeInstanceOf(WireError);
    await expect(reqPromise).rejects.toMatchObject({
      code: 404,
      message: "thread not found",
      data: { evenerErrorInfo: "boom" },
      evenerErrorInfo: "boom",
    });
  });

  test("request rejects with RequestTimeoutError after timeoutMs", async () => {
    const fake = new FakeSocket({ autoInitialize: true });
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: () => fake });
    await connectReady(fake, client);

    const reqPromise = client.request("thread/list", { limit: 10 }, { timeoutMs: 5000 });
    // Attach the rejection expectation before advancing the fake clock: once
    // attached it installs a handler synchronously, so the promise is never
    // observably unhandled when the timer callback rejects it below.
    const rejection = expect(reqPromise).rejects.toBeInstanceOf(RequestTimeoutError);
    await vi.advanceTimersByTimeAsync(5000);

    await rejection;
  });

  test("notifications dispatch to subscribers with method+params", async () => {
    const fake = new FakeSocket({ autoInitialize: true });
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: () => fake });
    await connectReady(fake, client);

    const received: AnyNotification[] = [];
    client.onNotification((n) => received.push(n));

    fake.receive({ method: "thread/started", params: {} });

    expect(received).toEqual([{ method: "thread/started", params: {} }]);
  });

  test("notification unsubscribe is idempotent and stops delivery", async () => {
    const fake = new FakeSocket({ autoInitialize: true });
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: () => fake });
    await connectReady(fake, client);

    const received: AnyNotification[] = [];
    const unsubscribe = client.onNotification((n) => received.push(n));

    fake.receive({ method: "thread/started", params: {} });
    unsubscribe();
    unsubscribe(); // must not throw on a second call

    fake.receive({ method: "thread/started", params: {} });

    expect(received).toHaveLength(1);
  });

  // The socket hands handleMessage the raw data of every message event. The
  // transport boundary accepts only a JSON object as a WireMessage envelope: a
  // frame that parses to null, a scalar, or an array carries no id/method/error
  // to read, and reading one off JSON null throws a TypeError straight out of
  // the socket callback. Every such non-envelope is ignored like the non-string
  // and unparseable frames the boundary already drops, and the socket keeps
  // working afterward.
  test("ignores a frame that parses to null instead of throwing", async () => {
    const fake = new FakeSocket({ autoInitialize: true });
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: () => fake });
    await connectReady(fake, client);
    const received: AnyNotification[] = [];
    client.onNotification((n) => received.push(n));

    expect(() => fake.receive(null)).not.toThrow();
    expect(received).toHaveLength(0);
  });

  test("ignores a frame that parses to a scalar or an array", async () => {
    const fake = new FakeSocket({ autoInitialize: true });
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: () => fake });
    await connectReady(fake, client);
    const received: AnyNotification[] = [];
    client.onNotification((n) => received.push(n));

    expect(() => fake.receive(42)).not.toThrow();
    expect(() => fake.receive("thread/started")).not.toThrow();
    expect(() => fake.receive([1, 2])).not.toThrow();
    expect(received).toHaveLength(0);
  });

  test("a malformed error payload rejects the pending request without throwing", async () => {
    const fake = new FakeSocket({ autoInitialize: true });
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: () => fake });
    await connectReady(fake, client);

    const reqPromise = client.request("thread/list", { limit: 10 });
    const frame = lastSentFrame(fake);
    const rejection = expect(reqPromise).rejects.toBeInstanceOf(WireError);

    expect(() => fake.receive({ id: frame.id, error: "not-an-object" })).not.toThrow();

    await rejection;
  });

  test("requests before ready are rejected, including the heartbeat's ping", async () => {
    const fake = new FakeSocket({ autoInitialize: false });
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: () => fake });

    void client.connect();
    fake.open();
    expect(client.state).toBe("connecting");

    await expect(client.request("thread/list", { limit: 1 })).rejects.toThrow(/thread\/list/);
    await expect(client.request("ping", {})).rejects.toThrow(/ping/);
    expect(sentFrames(fake).some((f) => f.method === "ping")).toBe(false);
  });

  test("close() transitions to closed and rejects pending requests", async () => {
    const fake = new FakeSocket({ autoInitialize: true });
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: () => fake });
    await connectReady(fake, client);

    const reqPromise = client.request("thread/list", { limit: 1 });
    client.close();

    expect(client.state).toBe("closed");
    await expect(reqPromise).rejects.toBeInstanceOf(ConnectionClosedError);
    await expect(client.request("thread/list", { limit: 1 })).rejects.toThrow();
  });

  // Supersedes a pre-reconnect assertion: Task 4 had no reconnect, so an
  // unprompted server close could only ever land in "closed" — that was the
  // honest terminal state for the client that existed then. Task 5's spec
  // makes reconnect automatic and unconditional once a connection has been
  // ready, so the same drop must now surface as "reconnecting", not
  // "closed" ("closed" is reserved for a caller-initiated close()). This
  // test locks the new contract end to end: the drop rejects what was
  // in-flight (never a ConnectionClosedError — that type is reserved for
  // close()-induced rejections) without inventing a retry, and the very
  // next backoff attempt re-dials, re-handshakes, and reaches "ready" again
  // with onReady refiring.
  test("server-initiated close while ready enters reconnecting, rejects pending requests, and re-handshakes to ready", async () => {
    const { factory, sockets } = dialer();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });

    const states: ConnectionState[] = [];
    client.onStateChange((s) => states.push(s));
    let readyCount = 0;
    client.onReady(() => {
      readyCount += 1;
    });

    const connecting = client.connect();
    socketAt(sockets, 0).open();
    await connecting;
    expect(readyCount).toBe(1);

    const reqPromise = client.request("thread/list", { limit: 1 });

    socketAt(sockets, 0).closeFromServer(1006);

    expect(client.state).toBe("reconnecting");
    expect(states[states.length - 1]).toBe("reconnecting");
    await expect(reqPromise).rejects.toThrow();
    await expect(reqPromise).rejects.not.toBeInstanceOf(ConnectionClosedError);

    // The first backoff attempt re-dials a fresh socket.
    await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS);
    expect(sockets).toHaveLength(2);
    socketAt(sockets, 1).open();
    await flushUntil(() => client.state === "ready");

    expect(client.state).toBe("ready");
    expect(readyCount).toBe(2);
    expect(states[states.length - 1]).toBe("ready");
  });

  test.each([
    // A hub below the floor is not a transient outage: a ready client that
    // reconnects into that refusal must close terminally rather than back off
    // against a hub that cannot accept it until someone upgrades it.
    {
      name: "with a below-floor error closes as hub-below-floor without retrying",
      reply: {
        error: {
          code: -32600,
          message: `protocol version "${APPWIRE_PROTOCOL_VERSION}" is incompatible; want "evener-appwire-v6"`,
        },
      },
      terminalReason: "hub-below-floor",
    },
    {
      name: "with a malformed serverInfo result closes without retrying or publishing ready",
      reply: { result: { ...FAKE_INITIALIZE_RESULT, serverInfo: { name: "hub" } } },
      terminalReason: "protocol",
    },
    {
      name: "with a malformed protocol version result closes without retrying or publishing a handshake",
      reply: { result: { protocolVersion: APPWIRE_PROTOCOL_VERSION } },
      terminalReason: "protocol",
    },
    {
      name: "with a wrong protocol version result closes terminally without another dial",
      reply: { result: { ...FAKE_INITIALIZE_RESULT, protocolVersion: "evener-appwire-v1" } },
      terminalReason: "protocol",
    },
    // A daemon that disagrees about the protocol REJECTS initialize with InvalidRequest
    // (internal/appserver/server.go), and retrying that handshake can never succeed
    // because the frame is byte-identical every time. Upgrading the hub under an
    // open browser is the ordinary way to reach it -- without this the browser shows
    // "Reconnecting" forever instead of something actionable.
    {
      name: "with a rejected initialize error closes as hub-below-floor without retrying",
      reply: {
        error: {
          code: -32600,
          message: `protocol version "evener-appwire-v2" is incompatible; want "${APPWIRE_PROTOCOL_VERSION}"`,
        },
      },
      terminalReason: "hub-below-floor",
    },
  ])("reconnect handshake $name", async ({ reply, terminalReason }) => {
    const { factory, sockets } = dialer({ autoInitialize: (index) => index === 0 });
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });
    const ready = vi.fn();
    const handshakes = vi.fn();
    const versions: string[] = [];
    client.onReady(ready);
    client.onHandshakeResult(handshakes);
    client.onHandshakeResult((result) => versions.push(result.serverInfo.version));

    const connecting = client.connect();
    socketAt(sockets, 0).open();
    await connecting;
    socketAt(sockets, 0).closeFromServer(1006);
    await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS);
    const reconnectSocket = socketAt(sockets, 1);
    reconnectSocket.open();
    await flushUntil(() => reconnectSocket.sent.length > 0);
    const reconnect = lastSentFrame(reconnectSocket);
    if ("error" in reply) {
      reconnectSocket.receive({ id: reconnect.id, error: reply.error });
    } else {
      reconnectSocket.receive({ id: reconnect.id, result: reply.result });
    }
    await flushUntil(() => client.state === "closed");

    expect(client.state).toBe("closed");
    expect(reconnectSocket.closeRequests).toHaveLength(1);
    expect(client.terminalReason).toBe(terminalReason);
    await vi.runAllTimersAsync();
    expect(sockets).toHaveLength(2);
    expect(ready).toHaveBeenCalledTimes(1);
    expect(handshakes).toHaveBeenCalledTimes(1);
    expect(versions).toEqual(["0.0.0-test"]);
  });

  test("close() after socket open but before ready rejects the pending connect() promise", async () => {
    const fake = new FakeSocket({ autoInitialize: false });
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: () => fake });

    const connecting = client.connect();
    fake.open();
    // Let performHandshake resume past waitForOpen and register+send
    // "initialize" so close() rejects it via the pending-request path
    // (rather than the earlier waitForOpen-abort path exercised by the
    // "before the socket ever opens" test below).
    await flushUntil(() => fake.sent.length > 0);
    // Attach before close() so the rejection is never observably unhandled
    // (same reasoning as the timeout test above).
    const rejection = expect(connecting).rejects.toBeInstanceOf(ConnectionClosedError);

    client.close();

    await rejection;
    expect(client.state).toBe("closed");
  });

  // Regression test: close() used to null socket.onopen/onclose/onerror
  // before calling socket.close(), which wiped the exact handlers
  // waitForOpen()'s promise needed to ever settle — connect() would hang
  // forever (state flips to "closed" but nothing ever resolves/rejects the
  // caller's promise). A short per-test timeout makes a reintroduced hang
  // fail fast instead of burning the whole suite's default timeout.
  test("close() before the socket ever opens still rejects the pending connect() promise", async () => {
    const fake = new FakeSocket({ autoInitialize: false });
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: () => fake });

    const connecting = client.connect();
    // Deliberately never call fake.open().
    const rejection = expect(connecting).rejects.toBeInstanceOf(ConnectionClosedError);

    client.close();

    await rejection;
    expect(client.state).toBe("closed");
  }, 1000);
});

describe("subscriber error diagnostics", () => {
  test.each([
    // Regression test: every isolated subscriber catch discarded its exception
    // outright, so a consumer that threw missed an update while the client went
    // on reporting a healthy transport, with no diagnostic naming the failure.
    // The optional seam reports the phase and exception; fan-out isolation and
    // the successful handshake are preserved.
    {
      name: "with a reporter, reports each isolated subscriber failure with its phase, and later listeners still run",
      reporter: true,
    },
    // Regression test: setState()'s dispatch loops had no per-handler
    // try/catch (unlike notification dispatch), so a throwing subscriber on
    // setState("ready") — called from inside performHandshake's try — was
    // caught by the handshake's own catch and tore down an otherwise-successful
    // connection.
    {
      name: "throwing onStateChange/onReady subscribers do not abort a successful connect()",
      reporter: false,
    },
  ])("$name", async ({ reporter }) => {
    const fake = new FakeSocket({ autoInitialize: true });
    const diagnostics: SubscriberErrorInfo[] = [];
    const client = new AppwireClient({
      url: "ws://x/rpc",
      socketFactory: () => fake,
      ...(reporter ? { onSubscriberError: (info: SubscriberErrorInfo) => diagnostics.push(info) } : {}),
    });

    const states: ConnectionState[] = [];
    let readyCount = 0;
    let handshakeCount = 0;
    let notificationCount = 0;
    client.onStateChange(() => {
      throw new Error("state boom");
    });
    client.onStateChange((s) => states.push(s));
    client.onReady(() => {
      throw new Error("ready boom");
    });
    client.onReady(() => {
      readyCount += 1;
    });
    if (reporter) {
      client.onHandshakeResult(() => {
        throw new Error("handshake boom");
      });
      client.onHandshakeResult(() => {
        handshakeCount += 1;
      });
      client.onNotification(() => {
        throw new Error("notification boom");
      });
      client.onNotification(() => {
        notificationCount += 1;
      });
    }

    const result = await connectReady(fake, client);
    if (reporter) fake.receive({ method: "thread/started", params: { secret: "payload" } });

    // The failure is isolated: the connection still reaches ready, the
    // handshake result is unchanged, and every later listener still ran.
    expect(client.state).toBe("ready");
    expect(result).toEqual(FAKE_INITIALIZE_RESULT);
    expect(states).toEqual(["connecting", "ready"]);
    expect(readyCount).toBe(1);
    if (!reporter) return;
    expect(handshakeCount).toBe(1);
    expect(notificationCount).toBe(1);

    // ...and now it is visible: one diagnostic per subscriber throw, naming
    // the exception. State dispatches on both "connecting" and "ready", so two
    // state diagnostics are expected — asserting the multiset (not a Set, which
    // would collapse them) pins that a reporter missing a throw still fails.
    const phases: SubscriberErrorPhase[] = diagnostics.map((d) => d.phase);
    expect(phases).toHaveLength(5);
    expect([...phases].sort()).toEqual(["handshakeResult", "notification", "ready", "state", "state"]);
    const messages = diagnostics.map((d) => errorText(d.error));
    expect(messages).toContain("state boom");
    expect(messages).toContain("ready boom");
    expect(messages).toContain("handshake boom");
    expect(messages).toContain("notification boom");

    // Payload-redacted: the diagnostic carries the phase and exception only,
    // never the notification payload that happened to be in flight.
    for (const info of diagnostics) {
      expect(Object.keys(info).sort()).toEqual(["error", "phase"]);
    }
  });

  test("a throwing diagnostic handler cannot corrupt dispatch", async () => {
    const fake = new FakeSocket({ autoInitialize: true });
    const client = new AppwireClient({
      url: "ws://x/rpc",
      socketFactory: () => fake,
      onSubscriberError: () => {
        throw new Error("diagnostic handler boom");
      },
    });

    let notifications = 0;
    client.onNotification(() => {
      throw new Error("notification boom");
    });
    client.onNotification(() => {
      notifications += 1;
    });

    await connectReady(fake, client);
    fake.receive({ method: "thread/started", params: {} });

    expect(client.state).toBe("ready");
    expect(notifications).toBe(1);
  });
});

describe("independent force-stop connection", () => {
  test("slow recovery connection leaves the full request window for the hub response", async () => {
    const recovery = new FakeSocket({ autoInitialize: true });
    const client = new AppwireClient({ url: "ws://hub/rpc", socketFactory: () => recovery });
    const stopped = client.forceStop("local:owner");
    const outcome = stopped.then(
      () => null,
      (error: unknown) => error,
    );
    await vi.advanceTimersByTimeAsync(25_000);
    recovery.open();
    await flushUntil(() => sentFrames(recovery).some((frame) => frame.method === "evener/thread/forceStop"));
    await vi.advanceTimersByTimeAsync(10_000);
    recovery.receive({ id: lastSentFrame(recovery).id, error: { code: -32000, message: "exit unconfirmed" } });
    expect(await outcome).toMatchObject({ message: "exit unconfirmed" });
    expect(recovery.closeRequests).toHaveLength(1);
    expect(vi.getTimerCount()).toBe(0);
    client.close();
  });

  test("bypasses primary backlog, bounds overlap and closes after confirmed recovery", async () => {
    const { factory, sockets } = dialer({
      onDial: (url) => expect(url).toBe("wss://hub/rpc?auth=fixture"),
    });
    const client = new AppwireClient({ url: "wss://hub/rpc?auth=fixture", socketFactory: factory });
    const connected = client.connect();
    const primary = socketAt(sockets, 0);
    primary.open();
    await connected;
    const backlog = Array.from({ length: 66 }, () => client.request("thread/list", {}).catch(() => undefined));
    const stopped = client.forceStop("local:owner");
    const recovery = socketAt(sockets, 1);
    await expect(client.forceStop("local:other")).rejects.toThrow();
    recovery.open();
    await flushUntil(() => sentFrames(recovery).some((frame) => frame.method === "evener/thread/forceStop"));
    const request = lastSentFrame(recovery);
    expect(request.method).toBe("evener/thread/forceStop");
    expect(request.params).toEqual({ ref: "local:owner" });
    expect(sentFrames(primary).some((frame) => frame.method === "evener/thread/forceStop")).toBe(false);
    recovery.receive({ id: request.id, result: {} });
    await stopped;
    expect(recovery.closeRequests).toHaveLength(1);
    expect(client.state).toBe("ready");
    expect(primary.closeRequests).toHaveLength(0);
    client.close();
    await Promise.all(backlog);
    expect(vi.getTimerCount()).toBe(0);
  });

  test.each(["disconnect", "rejected", "handshake timeout", "owner close"])(
    "cleans up on %s without a recovery retry",
    async (failure) => {
      const { factory, sockets } = dialer();
      const client = new AppwireClient({ url: "ws://hub/rpc", socketFactory: factory });
      const stopped = client.forceStop("local:owner");
      const rejected = expect(stopped).rejects.toThrow();
      const recovery = socketAt(sockets, 0);
      if (failure === "disconnect" || failure === "rejected") {
        recovery.open();
        await flushUntil(() => sentFrames(recovery).some((frame) => frame.method === "evener/thread/forceStop"));
        if (failure === "disconnect") recovery.closeFromServer(1006);
        else recovery.receive({ id: lastSentFrame(recovery).id, error: { code: -32000, message: "exit unconfirmed" } });
      } else if (failure === "owner close") {
        client.close();
      } else {
        await vi.advanceTimersByTimeAsync(30_000);
      }
      await rejected;
      await vi.advanceTimersByTimeAsync(60_000);
      expect(sockets).toHaveLength(1);
      expect(vi.getTimerCount()).toBe(0);
      client.close();
    },
  );
});

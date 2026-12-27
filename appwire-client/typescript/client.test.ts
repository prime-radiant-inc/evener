// @vitest-environment node

import { afterEach, beforeEach, describe, expect, test, vi } from "vitest";
import {
  type AnyNotification,
  APPWIRE_PROTOCOL_VERSION,
  AppwireClient,
  ATTACHMENT_UPLOAD_THRESHOLD_BYTES,
  ATTACHMENT_UPLOAD_TIMEOUT_MS,
  type ConnectionState,
  decodeInitializeResponse,
  HEARTBEAT_INTERVAL_MS,
  HEARTBEAT_TIMEOUT_MS,
  HubBelowFloorError,
  RECONNECT_BASE_MS,
  RESUME_REQUEST_TIMEOUT_MS,
  START_REQUEST_TIMEOUT_MS,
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

describe("decodeInitializeResponse", () => {
  test("accepts and preserves the exact typed handshake identity", () => {
    expect(decodeInitializeResponse(FAKE_INITIALIZE_RESULT)).toEqual(FAKE_INITIALIZE_RESULT);
  });

  test("accepts and preserves known optional navigation and feature fields", () => {
    const response = {
      ...FAKE_INITIALIZE_RESULT,
      features: { ...FAKE_INITIALIZE_RESULT.features, transcriptDisplaySettings: true },
      navigation: { version: 1, generationId: "test-navigation-generation", sequence: 0 },
    };
    expect(decodeInitializeResponse(response)).toEqual(response);
  });

  test.each([
    "transcriptDisplaySettings",
    "keybindingsSettings",
    "threadStartIdempotency",
    "threadForkIdempotency",
    "fileInput",
    "mutationStatusV1",
    "historyOutlineV1",
  ] as const)("accepts the %s capability as a boolean or rejects a non-boolean", (key) => {
    for (const value of [true, false]) {
      const response = {
        ...FAKE_INITIALIZE_RESULT,
        features: { ...FAKE_INITIALIZE_RESULT.features, [key]: value },
      };
      expect(decodeInitializeResponse(response)).toEqual(response);
    }
    expect(() =>
      decodeInitializeResponse({
        ...FAKE_INITIALIZE_RESULT,
        features: { ...FAKE_INITIALIZE_RESULT.features, [key]: "yes" },
      }),
    ).toThrow("invalid initialize response");
  });

  test.each([true, false])("accepts the historyOutlineV1 capability %s", (historyOutlineV1) => {
    const response = {
      ...FAKE_INITIALIZE_RESULT,
      features: { ...FAKE_INITIALIZE_RESULT.features, historyOutlineV1 },
    };
    expect(decodeInitializeResponse(response)).toEqual(response);
  });

  test("leaves historyOutlineV1 undefined when an older handshake omits it", () => {
    const decoded = decodeInitializeResponse(FAKE_INITIALIZE_RESULT);
    expect(decoded.features.historyOutlineV1).toBeUndefined();
    expect(decoded.features.historyOutlineV1).not.toBe(false);
  });

  test("rejects a malformed historyOutlineV1 capability", () => {
    expect(() =>
      decodeInitializeResponse({
        ...FAKE_INITIALIZE_RESULT,
        features: { ...FAKE_INITIALIZE_RESULT.features, historyOutlineV1: "yes" },
      }),
    ).toThrow();
  });

  test.each([true, false])("accepts the v4 keybindings capability %s", (keybindingsSettings) => {
    const response = {
      ...FAKE_INITIALIZE_RESULT,
      features: { ...FAKE_INITIALIZE_RESULT.features, keybindingsSettings },
    };
    expect(decodeInitializeResponse(response)).toEqual(response);
  });

  test("rejects a malformed v4 keybindings capability", () => {
    expect(() =>
      decodeInitializeResponse({
        ...FAKE_INITIALIZE_RESULT,
        features: { ...FAKE_INITIALIZE_RESULT.features, keybindingsSettings: "yes" },
      }),
    ).toThrow("invalid initialize response");
  });

  test.each([true, false])("accepts the threadStartIdempotency capability %s", (threadStartIdempotency) => {
    const response = {
      ...FAKE_INITIALIZE_RESULT,
      features: { ...FAKE_INITIALIZE_RESULT.features, threadStartIdempotency },
    };
    expect(decodeInitializeResponse(response)).toEqual(response);
  });

  test("rejects a malformed threadStartIdempotency capability", () => {
    expect(() =>
      decodeInitializeResponse({
        ...FAKE_INITIALIZE_RESULT,
        features: { ...FAKE_INITIALIZE_RESULT.features, threadStartIdempotency: "yes" },
      }),
    ).toThrow("invalid initialize response");
  });

  test.each(["fileInput", "mutationStatusV1"] as const)("accepts the %s capability as a boolean", (key) => {
    for (const value of [true, false]) {
      const response = {
        ...FAKE_INITIALIZE_RESULT,
        features: { ...FAKE_INITIALIZE_RESULT.features, [key]: value },
      };
      expect(decodeInitializeResponse(response)).toEqual(response);
    }
  });

  test.each(["fileInput", "mutationStatusV1"] as const)("rejects a malformed %s capability", (key) => {
    expect(() =>
      decodeInitializeResponse({
        ...FAKE_INITIALIZE_RESULT,
        features: { ...FAKE_INITIALIZE_RESULT.features, [key]: "yes" },
      }),
    ).toThrow("invalid initialize response");
  });

  // Additive wire changes need no version bump: a hub that advertises a feature
  // this build has never heard of must not fail the handshake. The decoder
  // ignores unknown feature keys (and preserves them) while staying strict
  // about the keys it does know.
  test("accepts and preserves an additive feature flag the client has never seen", () => {
    const response = {
      ...FAKE_INITIALIZE_RESULT,
      features: { ...FAKE_INITIALIZE_RESULT.features, someFutureFeature: true },
    };
    expect(decodeInitializeResponse(response)).toEqual(response);
  });

  test("still requires the known feature keys to be present", () => {
    const { tasks: _omitted, ...withoutTasks } = FAKE_INITIALIZE_RESULT.features;
    expect(() => decodeInitializeResponse({ ...FAKE_INITIALIZE_RESULT, features: withoutTasks })).toThrow(
      "invalid initialize response",
    );
  });

  test.each([
    ["serverInfo", { ...FAKE_INITIALIZE_RESULT, serverInfo: { name: "hub" } }],
    ["protocolVersion", { ...FAKE_INITIALIZE_RESULT, protocolVersion: "" }],
    ["sourceId", { ...FAKE_INITIALIZE_RESULT, sourceId: "" }],
    ["features", { ...FAKE_INITIALIZE_RESULT, features: { ...FAKE_INITIALIZE_RESULT.features, tasks: "yes" } }],
    ["navigation", { ...FAKE_INITIALIZE_RESULT, navigation: null }],
    [
      "navigation.readVersions",
      {
        ...FAKE_INITIALIZE_RESULT,
        navigation: { version: 1, generationId: "generation", sequence: 0, readVersions: [0] },
      },
    ],
  ])("reports the malformed initialize field %s without payload values", (field, value) => {
    let error: unknown;
    try {
      decodeInitializeResponse(value);
    } catch (caught) {
      error = caught;
    }
    expect(error).toMatchObject({ field, name: "InitializeValidationError" });
    expect(error).toHaveProperty("message", `invalid initialize response at ${field}`);
  });

  // A newer hub may add fields to serverInfo or navigation: additive, so the
  // handshake goes on, and the fields the client knows stay strictly checked
  // (#3226). The top level stays exact (see "rejects extra top-level key").
  test("ignores a serverInfo or navigation field this client doesn't know", () => {
    const response = {
      ...FAKE_INITIALIZE_RESULT,
      serverInfo: { ...FAKE_INITIALIZE_RESULT.serverInfo, build: "2026.09.29" },
      navigation: { version: 1, generationId: "generation", sequence: 0, somethingLater: { shape: "any" } },
    };
    // Passed through untouched, as features' unknown flags are (#3218).
    expect(decodeInitializeResponse(response)).toEqual(response);
  });

  test.each([
    [
      "serverInfo.version missing",
      "serverInfo",
      { ...FAKE_INITIALIZE_RESULT, serverInfo: { name: "hub", build: "x" } },
    ],
    [
      "navigation.sequence missing",
      "navigation",
      { ...FAKE_INITIALIZE_RESULT, navigation: { version: 1, generationId: "generation", somethingLater: true } },
    ],
    [
      "navigation.readVersions malformed",
      "navigation.readVersions",
      {
        ...FAKE_INITIALIZE_RESULT,
        navigation: { version: 1, generationId: "generation", sequence: 0, readVersions: [0], somethingLater: true },
      },
    ],
  ])("still refuses %s beside an unknown field", (_case, field, value) => {
    expect(() => decodeInitializeResponse(value)).toThrow(`invalid initialize response at ${field}`);
  });

  test("accepts and preserves maximum safe navigation integers", () => {
    const response = {
      ...FAKE_INITIALIZE_RESULT,
      navigation: {
        version: Number.MAX_SAFE_INTEGER,
        generationId: "maximum-safe-navigation-generation",
        sequence: Number.MAX_SAFE_INTEGER,
      },
    };
    expect(decodeInitializeResponse(response)).toEqual(response);
  });

  test.each([
    ["missing server version", { ...FAKE_INITIALIZE_RESULT, serverInfo: { name: "hub" } }],
    ["empty protocol", { ...FAKE_INITIALIZE_RESULT, protocolVersion: "" }],
    [
      "malformed features",
      { ...FAKE_INITIALIZE_RESULT, features: { ...FAKE_INITIALIZE_RESULT.features, tasks: "yes" } },
    ],
    ["extra top-level key", { ...FAKE_INITIALIZE_RESULT, bearerToken: "never" }],
    ["null navigation", { ...FAKE_INITIALIZE_RESULT, navigation: null }],
    ["incomplete navigation", { ...FAKE_INITIALIZE_RESULT, navigation: { version: 1, generationId: "generation" } }],
    [
      "malformed navigation",
      { ...FAKE_INITIALIZE_RESULT, navigation: { version: "1", generationId: "generation", sequence: 0 } },
    ],
  ])("rejects %s", (_name, value) => {
    expect(() => decodeInitializeResponse(value)).toThrow("invalid initialize response");
  });

  test.each([
    ["serverInfo", "serverInfo", { ...FAKE_INITIALIZE_RESULT, serverInfo: { name: "hub" } }],
    ["protocolVersion", "protocolVersion", { ...FAKE_INITIALIZE_RESULT, protocolVersion: "" }],
    ["sourceId", "sourceId", { ...FAKE_INITIALIZE_RESULT, sourceId: "" }],
    [
      "features",
      "features",
      { ...FAKE_INITIALIZE_RESULT, features: { ...FAKE_INITIALIZE_RESULT.features, tasks: "yes" } },
    ],
    ["navigation", "navigation", { ...FAKE_INITIALIZE_RESULT, navigation: null }],
    [
      "navigation.readVersions",
      "navigation.readVersions",
      {
        ...FAKE_INITIALIZE_RESULT,
        navigation: { version: 1, generationId: "generation", sequence: 0, readVersions: [0] },
      },
    ],
    ["extra top-level key", "response", { ...FAKE_INITIALIZE_RESULT, bearerToken: "never" }],
    [
      "incomplete navigation",
      "navigation",
      { ...FAKE_INITIALIZE_RESULT, navigation: { version: 1, generationId: "generation" } },
    ],
    [
      "malformed navigation",
      "navigation",
      { ...FAKE_INITIALIZE_RESULT, navigation: { version: "1", generationId: "generation", sequence: 0 } },
    ],
  ])("reports malformed initialize reply %s without payload values", (_case, field, value) => {
    let error: unknown;
    try {
      decodeInitializeResponse(value);
    } catch (caught) {
      error = caught;
    }
    expect(error).toMatchObject({ field, name: "InitializeValidationError" });
    expect(error).toHaveProperty("message", `invalid initialize response at ${field}`);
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

  test("connect advertises v7 and rejects a v6 daemon", async () => {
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
      result: { ...FAKE_INITIALIZE_RESULT, protocolVersion: "evener-appwire-v6" },
    });

    await expect(connecting).rejects.toThrow(
      "AppwireClient: expected protocol evener-appwire-v7, received evener-appwire-v6",
    );
    expect(client.terminalReason).toBe("protocol");
  });

  test("connect rejects an initialize response for a different protocol version", async () => {
    const fake = new FakeSocket();
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: () => fake });

    const connecting = connectReady(fake, client);
    await flushUntil(() => fake.sent.length > 0);
    const frame = lastSentFrame(fake);
    fake.receive({
      id: frame.id,
      result: { ...FAKE_INITIALIZE_RESULT, protocolVersion: "evener-appwire-v1" },
    });

    await expect(connecting).rejects.toThrow(
      `AppwireClient: expected protocol ${APPWIRE_PROTOCOL_VERSION}, received evener-appwire-v1`,
    );
    expect(client.state).toBe("closed");
    // ConnectionBanner keys its "reload this page" copy off terminalReason;
    // a protocol close that fails to set it would show a Retry that can
    // never succeed instead.
    expect(client.terminalReason).toBe("protocol");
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

  // A hub below the floor is not a transient outage: a ready client that
  // reconnects into that refusal must close terminally rather than back off
  // against a hub that cannot accept it until someone upgrades it.
  test("a reconnect into an older hub closes without retrying", async () => {
    const { factory, sockets } = dialer({ autoInitialize: (index) => index === 0 });
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });

    const connecting = client.connect();
    socketAt(sockets, 0).open();
    await connecting;
    socketAt(sockets, 0).closeFromServer(1006);
    await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS);
    const reconnectSocket = socketAt(sockets, 1);
    reconnectSocket.open();
    await flushUntil(() => reconnectSocket.sent.length > 0);
    const reconnect = lastSentFrame(reconnectSocket);
    reconnectSocket.receive({
      id: reconnect.id,
      error: {
        code: -32600,
        message: `protocol version "${APPWIRE_PROTOCOL_VERSION}" is incompatible; want "evener-appwire-v6"`,
      },
    });
    await flushUntil(() => client.state === "closed");

    expect(client.state).toBe("closed");
    expect(client.terminalReason).toBe("hub-below-floor");
    await vi.runAllTimersAsync();
    expect(sockets).toHaveLength(2);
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

  test("a malformed reconnect handshake closes without retrying or publishing ready", async () => {
    const { factory, sockets } = dialer({ autoInitialize: (index) => index === 0 });
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });
    const ready = vi.fn();
    const handshakes = vi.fn();
    client.onReady(ready);
    client.onHandshakeResult(handshakes);
    const connecting = client.connect();
    const initial = socketAt(sockets, 0);
    initial.open();
    await connecting;
    initial.closeFromServer(1006);
    await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS);
    const reconnect = socketAt(sockets, 1);
    reconnect.open();
    await flushUntil(() => reconnect.sent.length > 0);
    reconnect.receive({
      id: lastSentFrame(reconnect).id,
      result: { ...FAKE_INITIALIZE_RESULT, serverInfo: { name: "hub" } },
    });
    await flushUntil(() => reconnect.closeRequests.length > 0);

    expect(client.state).toBe("closed");
    expect(client.terminalReason).toBe("protocol");
    await vi.runAllTimersAsync();
    expect(sockets).toHaveLength(2);
    expect(ready).toHaveBeenCalledTimes(1);
    expect(handshakes).toHaveBeenCalledTimes(1);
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

  test("does not publish a malformed reconnect handshake", async () => {
    const { factory, sockets } = dialer({ autoInitialize: (index) => index === 0 });
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });
    const versions: string[] = [];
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
    reconnectSocket.receive({ id: reconnect.id, result: { protocolVersion: APPWIRE_PROTOCOL_VERSION } });
    await flushUntil(() => client.state === "closed");

    expect(client.state).toBe("closed");
    expect(client.terminalReason).toBe("protocol");
    expect(versions).toEqual(["0.0.0-test"]);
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

  test("a valid response still resolves and a valid notification still dispatches", async () => {
    const fake = new FakeSocket({ autoInitialize: true });
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: () => fake });
    await connectReady(fake, client);

    const reqPromise = client.request("thread/list", { limit: 10 });
    const frame = lastSentFrame(fake);
    fake.receive({ id: frame.id, result: { data: [], nextCursor: "" } });
    await expect(reqPromise).resolves.toEqual({ data: [], nextCursor: "" });

    const received: AnyNotification[] = [];
    client.onNotification((n) => received.push(n));
    fake.receive({ method: "thread/started", params: {} });
    expect(received).toEqual([{ method: "thread/started", params: {} }]);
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

  test("a protocol mismatch during reconnect closes terminally without another dial", async () => {
    const { factory, sockets } = dialer({ autoInitialize: (index) => index === 0 });
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });

    const connecting = client.connect();
    socketAt(sockets, 0).open();
    await connecting;
    socketAt(sockets, 0).closeFromServer(1006);
    await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS);
    socketAt(sockets, 1).open();
    await flushUntil(() => Boolean(socketAt(sockets, 1).sent.length));
    const initialize = lastSentFrame(socketAt(sockets, 1));
    socketAt(sockets, 1).receive({
      id: initialize.id,
      result: { ...FAKE_INITIALIZE_RESULT, protocolVersion: "evener-appwire-v1" },
    });
    await flushUntil(() => client.state === "closed");

    expect(client.state).toBe("closed");
    await vi.runAllTimersAsync();
    expect(sockets).toHaveLength(2);
  });

  // The sibling above simulates a response shape no server produces. A daemon
  // that disagrees about the protocol REJECTS initialize with InvalidRequest
  // (internal/appserver/server.go), and retrying that handshake can never
  // succeed because the frame is byte-identical every time. Upgrading the hub
  // under an open browser is the ordinary way to reach it -- without this the
  // browser shows "Reconnecting" forever instead of something actionable.
  test("a rejected handshake during reconnect closes terminally without another dial", async () => {
    const { factory, sockets } = dialer({ autoInitialize: (index) => index === 0 });
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: factory });

    const connecting = client.connect();
    socketAt(sockets, 0).open();
    await connecting;
    socketAt(sockets, 0).closeFromServer(1006);
    await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS);
    socketAt(sockets, 1).open();
    await flushUntil(() => Boolean(socketAt(sockets, 1).sent.length));
    const initialize = lastSentFrame(socketAt(sockets, 1));
    socketAt(sockets, 1).receive({
      id: initialize.id,
      error: {
        code: -32600,
        message: `protocol version "evener-appwire-v2" is incompatible; want "${APPWIRE_PROTOCOL_VERSION}"`,
      },
    });
    await flushUntil(() => client.state === "closed");

    expect(client.state).toBe("closed");
    await vi.runAllTimersAsync();
    expect(sockets).toHaveLength(2);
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

  // Regression test: setState()'s dispatch loops had no per-handler
  // try/catch (unlike notification dispatch), so a throwing subscriber on
  // setState("ready") — called from inside performHandshake's try — was
  // caught by the handshake's own catch and tore down an otherwise-successful
  // connection.
  test("throwing onStateChange/onReady subscribers do not abort a successful connect()", async () => {
    const fake = new FakeSocket({ autoInitialize: true });
    const client = new AppwireClient({ url: "ws://x/rpc", socketFactory: () => fake });

    const states: ConnectionState[] = [];
    let readyCount = 0;
    client.onStateChange(() => {
      throw new Error("boom from a bad state subscriber");
    });
    client.onStateChange((s) => states.push(s));
    client.onReady(() => {
      throw new Error("boom from a bad ready subscriber");
    });
    client.onReady(() => {
      readyCount += 1;
    });

    const result = await connectReady(fake, client);

    expect(client.state).toBe("ready");
    expect(result).toEqual(FAKE_INITIALIZE_RESULT);
    expect(states).toEqual(["connecting", "ready"]);
    expect(readyCount).toBe(1);
  });
});

describe("subscriber error diagnostics", () => {
  // Regression test: every isolated subscriber catch discarded its exception
  // outright, so a consumer that threw missed an update while the client went
  // on reporting a healthy transport, with no diagnostic naming the failure.
  // The optional seam reports the phase and exception; fan-out isolation and
  // the successful handshake are preserved.
  test("reports each isolated subscriber failure with its phase, and later listeners still run", async () => {
    const fake = new FakeSocket({ autoInitialize: true });
    const diagnostics: SubscriberErrorInfo[] = [];
    const client = new AppwireClient({
      url: "ws://x/rpc",
      socketFactory: () => fake,
      onSubscriberError: (info) => diagnostics.push(info),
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

    const result = await connectReady(fake, client);
    fake.receive({ method: "thread/started", params: { secret: "payload" } });

    // The failure is isolated: the connection still reaches ready, the
    // handshake result is unchanged, and every later listener still ran.
    expect(client.state).toBe("ready");
    expect(result).toEqual(FAKE_INITIALIZE_RESULT);
    expect(states).toEqual(["connecting", "ready"]);
    expect(readyCount).toBe(1);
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

  // Regression test: setState()'s dispatch loops had no per-handler
  // try/catch (unlike notification dispatch), so a throwing subscriber on
  // setState("ready") — called from inside performHandshake's try — was
  // caught by the handshake's own catch and tore down an otherwise-successful
  // connection.
  //
  // With a reporter, every isolated subscriber catch also reports the phase
  // and exception instead of discarding it; fan-out isolation and the
  // successful handshake are preserved.
  test.each([
    {
      name: "with a reporter, reports each isolated subscriber failure with its phase, and later listeners still run",
      reporter: true,
    },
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

test("a throwing beforeRequest sends no resume RPC, releases the resume, and keeps the primary ready", async () => {
  const { factory, sockets } = dialer();
  const client = new AppwireClient({ url: "ws://hub/rpc", socketFactory: factory });
  const connected = client.connect();
  const primary = socketAt(sockets, 0);
  primary.open();
  await connected;
  // The fence a Stop armed while the resume's reconnect was in flight.
  const fence = new Error("Stop canceled this pending action");
  const resumed = client.resumeThread("local:owner", {
    beforeRequest: () => {
      throw fence;
    },
  });
  const rejected = expect(resumed).rejects.toBe(fence);
  const replacement = socketAt(sockets, 1);
  replacement.open();
  await rejected;
  // The throw ran after the reconnect settled and before the RPC: no resume
  // frame ever went out, on either transport.
  expect(sentFrames(replacement).some((frame) => frame.method === "thread/resume")).toBe(false);
  expect(sentFrames(primary).some((frame) => frame.method === "thread/resume")).toBe(false);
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

// The hook may be async: the Stop fence that re-reads durable state after the
// reconnect settles must gate the RPC exactly as a synchronous throw does.
// An unawaited hook would send the resume while its revalidation is still in
// flight, and its rejection would surface nowhere.
test("an async beforeRequest is awaited: its rejection sends no resume RPC, releases the resume, and keeps the primary ready", async () => {
  const { factory, sockets } = dialer();
  const client = new AppwireClient({ url: "ws://hub/rpc", socketFactory: factory });
  const connected = client.connect();
  const primary = socketAt(sockets, 0);
  primary.open();
  await connected;
  const fence = new Error("Stop canceled this pending action");
  const resumed = client.resumeThread("local:owner", {
    beforeRequest: async () => {
      await Promise.resolve();
      throw fence;
    },
  });
  const rejected = expect(resumed).rejects.toBe(fence);
  const replacement = socketAt(sockets, 1);
  replacement.open();
  // No resume frame reaches either transport while the hook settles: the
  // awaited hook is the gate, not a suggestion.
  for (let i = 0; i < 20; i += 1) await Promise.resolve();
  expect(sentFrames(replacement).some((frame) => frame.method === "thread/resume")).toBe(false);
  expect(sentFrames(primary).some((frame) => frame.method === "thread/resume")).toBe(false);
  await rejected;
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
  let settled = false;
  try {
    const connecting = client.connect();
    const primary = socketAt(sockets, 0);
    primary.open();
    await connecting;
    const resumed = client.resumeThread("local:owner");
    const observed = resumed.then(
      (result) => {
        settled = true;
        return result;
      },
      (error: unknown) => {
        settled = true;
        return error;
      },
    );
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
    expect(settled).toBe(false);
    expect(client.state).toBe("ready");
    await vi.advanceTimersByTimeAsync(HEARTBEAT_INTERVAL_MS);
    expect(settled).toBe(false);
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
    expect(settled).toBe(true);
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

test.each([
  ["thread/resume", { ref: "local:owner" }],
  ["thread/start", { cwd: "/tmp/short-start" }],
] as const)("an explicit numeric %s deadline remains authoritative", async (method, params) => {
  const socket = new FakeSocket({ autoInitialize: true });
  const client = new AppwireClient({ url: "ws://hub/rpc", socketFactory: () => socket });
  try {
    await connectReady(socket, client);
    const pending =
      method === "thread/resume"
        ? client.request(method, params, { timeoutMs: 37 })
        : client.request(method, params, { timeoutMs: 37 });
    const rejected = expect(pending).rejects.toBeInstanceOf(RequestTimeoutError);
    await vi.advanceTimersByTimeAsync(37);
    await rejected;
    expect(client.state).toBe("ready");
    expect(sentFrames(socket).filter((frame) => frame.method === method)).toHaveLength(1);
  } finally {
    client.close();
  }
  expect(vi.getTimerCount()).toBe(0);
});

test("thread/start outlives the ordinary 30s RPC deadline and resolves when the hub replies", async () => {
  const socket = new FakeSocket({ autoInitialize: true });
  const client = new AppwireClient({ url: "ws://hub/rpc", socketFactory: () => socket });
  let settled = false;
  try {
    await connectReady(socket, client);
    const started = client.request("thread/start", { cwd: "/tmp/slow-start" });
    const observed = started.then(
      (result) => {
        settled = true;
        return result;
      },
      (error: unknown) => {
        settled = true;
        return error;
      },
    );
    const startFrame = sentFrames(socket).find((frame) => frame.method === "thread/start");
    expect(startFrame?.id).toBeTypeOf("number");
    const ordinary = client.request("thread/list", {});
    const ordinaryRejected = expect(ordinary).rejects.toBeInstanceOf(RequestTimeoutError);

    // An ordinary request times out at 30s, while thread/start stays pending
    // across heartbeats so a slow spawn finishes cleanly.
    await vi.advanceTimersByTimeAsync(30_000);
    await ordinaryRejected;
    expect(settled).toBe(false);
    expect(client.state).toBe("ready");

    await vi.advanceTimersByTimeAsync(HEARTBEAT_INTERVAL_MS);
    expect(settled).toBe(false);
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

test("thread/start eventually times out after its extended budget without retiring the socket", async () => {
  const socket = new FakeSocket({ autoInitialize: true });
  const client = new AppwireClient({ url: "ws://hub/rpc", socketFactory: () => socket });
  let settled = false;
  try {
    await connectReady(socket, client);
    const started = client.request("thread/start", { cwd: "/tmp/wedged-start" });
    const rejected = expect(started).rejects.toBeInstanceOf(RequestTimeoutError);
    void started.then(
      () => {
        settled = true;
      },
      () => {
        settled = true;
      },
    );

    // Still pending right up to the extended start cap.
    await vi.advanceTimersByTimeAsync(START_REQUEST_TIMEOUT_MS - 1);
    expect(settled).toBe(false);
    expect(client.state).toBe("ready");

    // Settles at the cap without closing the primary WebSocket.
    await vi.advanceTimersByTimeAsync(1);
    await rejected;
    expect(client.state).toBe("ready");
    expect(socket.closeRequests).toEqual([]);

    // The socket stays healthy for subsequent RPCs.
    const followUp = client.request("thread/list", {});
    const listFrame = sentFrames(socket).find((frame) => frame.method === "thread/list");
    socket.receive({ id: listFrame?.id as number, result: { data: [] } });
    expect(await followUp).toEqual({ data: [] });
  } finally {
    client.close();
  }
  expect(vi.getTimerCount()).toBe(0);
});

test("evener/hub/schedule/run_now reuses START_REQUEST_TIMEOUT_MS and leaves the socket intact on expiry", async () => {
  vi.useFakeTimers();
  const socket = new FakeSocket({ autoInitialize: true });
  const client = new AppwireClient({ url: "ws://hub/rpc", socketFactory: () => socket });
  let settled = false;
  try {
    await connectReady(socket, client);
    const run = client.request("evener/hub/schedule/run_now", { id: "slow-fresh-job" });
    const rejected = expect(run).rejects.toBeInstanceOf(RequestTimeoutError);
    void run.then(
      () => {
        settled = true;
      },
      () => {
        settled = true;
      },
    );

    await vi.advanceTimersByTimeAsync(START_REQUEST_TIMEOUT_MS - 1);
    expect(settled).toBe(false);
    expect(client.state).toBe("ready");

    await vi.advanceTimersByTimeAsync(1);
    await rejected;
    expect(client.state).toBe("ready");
    expect(socket.closeRequests).toEqual([]);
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

test("a request carrying a file uses the attachment upload budget", async () => {
  const socket = new FakeSocket({ autoInitialize: true });
  const client = new AppwireClient({ url: "ws://hub/rpc", socketFactory: () => socket });
  try {
    await connectReady(socket, client);
    const started = client.request("turn/start", {
      clientMutationId: "mutation-upload",
      expectedInstanceId: "instance-upload",
      input: [{ type: "file", mediaType: "text/csv", name: "a.csv", data: "AAAA" }],
    });
    const rejected = expect(started).rejects.toBeInstanceOf(RequestTimeoutError);
    const settled = trackSettled(started);

    // The ordinary 30s transport budget must not fail an upload in flight.
    await vi.advanceTimersByTimeAsync(ATTACHMENT_UPLOAD_TIMEOUT_MS - 1);
    expect(settled()).toBe(false);
    expect(client.state).toBe("ready");

    await vi.advanceTimersByTimeAsync(1);
    await rejected;
    expect(client.state).toBe("ready");
    expect(socket.closeRequests).toEqual([]);
  } finally {
    client.close();
  }
  expect(vi.getTimerCount()).toBe(0);
});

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

test("a request carrying more than the upload threshold uses the attachment upload budget", async () => {
  const socket = new FakeSocket({ autoInitialize: true });
  const client = new AppwireClient({ url: "ws://hub/rpc", socketFactory: () => socket });
  try {
    await connectReady(socket, client);
    const started = client.request("turn/start", {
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
    });
    const rejected = expect(started).rejects.toBeInstanceOf(RequestTimeoutError);
    const settled = trackSettled(started);

    await vi.advanceTimersByTimeAsync(ATTACHMENT_UPLOAD_TIMEOUT_MS - 1);
    expect(settled()).toBe(false);
    expect(client.state).toBe("ready");

    await vi.advanceTimersByTimeAsync(1);
    await rejected;
    expect(client.state).toBe("ready");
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

test("an explicit deadline still wins over the attachment upload budget", async () => {
  const socket = new FakeSocket({ autoInitialize: true });
  const client = new AppwireClient({ url: "ws://hub/rpc", socketFactory: () => socket });
  try {
    await connectReady(socket, client);
    const started = client.request(
      "turn/start",
      {
        clientMutationId: "mutation-deadline",
        expectedInstanceId: "instance-deadline",
        input: [{ type: "file", mediaType: "text/csv", name: "a.csv", data: "AAAA" }],
      },
      { timeoutMs: 37 },
    );
    const rejected = expect(started).rejects.toBeInstanceOf(RequestTimeoutError);
    await vi.advanceTimersByTimeAsync(37);
    await rejected;
    expect(client.state).toBe("ready");
  } finally {
    client.close();
  }
  expect(vi.getTimerCount()).toBe(0);
});

test("a small image-only request keeps the ordinary deadline", async () => {
  const socket = new FakeSocket({ autoInitialize: true });
  const client = new AppwireClient({ url: "ws://hub/rpc", socketFactory: () => socket });
  let settled = false;
  try {
    await connectReady(socket, client);
    const started = client.request("turn/start", {
      clientMutationId: "mutation-small",
      expectedInstanceId: "instance-small",
      input: [{ type: "image", mediaType: "image/png", data: "AAAA", name: "a.png" }],
    });
    const rejected = expect(started).rejects.toBeInstanceOf(RequestTimeoutError);
    void started.then(
      () => {
        settled = true;
      },
      () => {
        settled = true;
      },
    );
    await vi.advanceTimersByTimeAsync(30_000);
    await rejected;
    expect(settled).toBe(true);
    expect(client.state).toBe("ready");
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
      let settled = false;
      const observed = resumed.then(
        (value) => {
          settled = true;
          return value;
        },
        (error: unknown) => {
          settled = true;
          return error;
        },
      );
      const replacement = socketAt(sockets, 1);
      replacement.open();
      const request = await requestSent;
      await vi.advanceTimersByTimeAsync(30_000);
      expect(settled).toBe(false);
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

describe("history method migration", () => {
  class HistorySocket extends FakeSocket {
    constructor(
      private readonly refusal?: number,
      private readonly extraFacts: Record<string, unknown> = {},
    ) {
      super({ autoInitialize: true });
    }
    override send(raw: string): void {
      super.send(raw);
      const frame = JSON.parse(raw) as { id: number; method: string };
      if (!frame.method.includes("thread/") || frame.method === "thread/unsubscribe") return;
      if (frame.method.startsWith("evener/") && this.refusal !== undefined) {
        this.receive({ id: frame.id, error: { code: this.refusal, message: "fixture" } });
        return;
      }
      const facts = frame.method.startsWith("evener/")
        ? { servedFrom: "live-daemon", asOf: "2026-11-08T01:02:03Z", instanceId: "instance-A", ...this.extraFacts }
        : {};
      this.receive({
        id: frame.id,
        result: frame.method.endsWith("/list")
          ? { data: [], ...facts }
          : { thread: { id: "lane", evener: { ref: "local:lane" } }, ...facts },
      });
    }
  }

  test("new history reads carry facts without caller-specific migration", async () => {
    const socket = new HistorySocket();
    const client = new AppwireClient({ url: "ws://fixture/rpc", socketFactory: () => socket });
    await connectReady(socket, client);
    try {
      const response = await client.request("thread/read", { ref: "local:lane", includeTurns: true });
      expect(response).toMatchObject({ servedFrom: "live-daemon", instanceId: "instance-A" });
      expect(lastSentFrame(socket).method).toBe("evener/thread/history/read");
    } finally {
      client.close();
    }
  });

  test("versioned history reads preserve pending-question pages", async () => {
    const pendingAskPage = {
      composites: [{ turnId: "turn-page", callId: "call-page" }],
      total: 2,
      nextOffset: 1,
      calllessCount: 1,
    };
    const socket = new HistorySocket(undefined, { pendingAskPage });
    const client = new AppwireClient({ url: "ws://fixture/rpc", socketFactory: () => socket });
    await connectReady(socket, client);
    try {
      const response = await client.request("thread/read", {
        ref: "local:lane",
        includeTurns: false,
        expectedAskRevision: 0,
        expectedAskBootGeneration: "4",
        offset: 0,
        limit: 1,
      });
      expect(response.pendingAskPage).toEqual(pendingAskPage);
      expect(response).toMatchObject({ servedFrom: "live-daemon", instanceId: "instance-A" });
      expect(lastSentFrame(socket).method).toBe("evener/thread/history/read");
    } finally {
      client.close();
    }
  });

  test("typed method-not-found degrades both history methods once per connection and retries after reconnect", async () => {
    const sockets: HistorySocket[] = [new HistorySocket(-32601), new HistorySocket()];
    let index = 0;
    const client = new AppwireClient({
      url: "ws://fixture/rpc",
      socketFactory: () => socketAt(sockets, index++),
    });
    const first = socketAt(sockets, 0);
    const second = socketAt(sockets, 1);
    await connectReady(first, client);
    try {
      await Promise.all([
        client.request("thread/read", { ref: "local:lane", includeTurns: true }),
        client.request("thread/turns/list", { ref: "local:lane" }),
      ]);
      expect(
        sentFrames(first)
          .map((frame) => frame.method)
          .filter((method) => method !== "initialize" && method !== "initialized"),
      ).toEqual(["evener/thread/history/read", "evener/thread/history/turns/list", "thread/read", "thread/turns/list"]);
      first.closeFromServer(1006);
      const ready = new Promise<void>((resolve) => {
        const stop = client.onReady(() => {
          stop();
          resolve();
        });
      });
      client.retryNow();
      second.open();
      await ready;
      const response = await client.request("thread/read", { ref: "local:lane", includeTurns: true });
      expect(response).toMatchObject({ servedFrom: "live-daemon" });
    } finally {
      client.close();
    }
  });

  test("a typed non-method error does not fall back to legacy", async () => {
    const socket = new HistorySocket(-32014);
    const client = new AppwireClient({ url: "ws://fixture/rpc", socketFactory: () => socket });
    await connectReady(socket, client);
    try {
      await expect(client.request("thread/read", { ref: "local:lane", includeTurns: true })).rejects.toMatchObject({
        code: -32014,
      });
      expect(sentFrames(socket).some((frame) => frame.method === "thread/read")).toBe(false);
    } finally {
      client.close();
    }
  });

  function historyFrames(socket: FakeSocket): Array<Record<string, unknown>> {
    return sentFrames(socket).filter((frame) =>
      ["thread/read", "thread/turns/list", "evener/thread/history/read", "evener/thread/history/turns/list"].includes(
        String(frame.method),
      ),
    );
  }

  class HeldHistorySocket extends FakeSocket {
    onHistorySend?: (frame: Record<string, unknown>) => void;

    override send(raw: string): void {
      super.send(raw);
      const frame = JSON.parse(raw) as Record<string, unknown>;
      if (!String(frame.method).includes("thread/")) return;
      const notify = this.onHistorySend;
      this.onHistorySend = undefined;
      notify?.(frame);
    }

    nextHistoryFrame(): Promise<Record<string, unknown>> {
      return new Promise((resolve) => {
        this.onHistorySend = resolve;
      });
    }
  }

  function replyHeldHistory(socket: FakeSocket, frame: Record<string, unknown>, legacy: boolean): void {
    const facts = legacy
      ? { bootGeneration: "daemonless", epoch: 9, authoritative: true }
      : { servedFrom: "live-daemon", asOf: "2026-11-08T01:02:03Z", instanceId: "instance-A" };
    const params = frame.params as { ref: string };
    socket.receive({
      id: frame.id,
      result: String(frame.method).endsWith("/list")
        ? { data: [], ...facts }
        : { thread: { id: params.ref }, ...facts },
    });
  }

  test.each([false, true])(
    "two held history reads issue before either response, established=%s",
    async (established) => {
      const socket = new HeldHistorySocket({ autoInitialize: true });
      const client = new AppwireClient({ url: "ws://fixture/rpc", socketFactory: () => socket });
      await connectReady(socket, client);
      const cleanup: Promise<unknown>[] = [];
      try {
        if (established) {
          const warm = client.request("thread/read", { ref: "local:probe", includeTurns: false });
          cleanup.push(warm.catch(() => undefined));
          replyHeldHistory(socket, lastSentFrame(socket), false);
          await warm;
        }
        const baseline = historyFrames(socket).length;
        const first = client.request("thread/read", { ref: "local:held-one", includeTurns: true });
        const second = client.request("thread/read", { ref: "local:held-two", includeTurns: true });
        cleanup.push(Promise.allSettled([first, second]));
        const requests = historyFrames(socket).slice(baseline);
        expect(requests.map((frame) => ({ method: frame.method, params: frame.params }))).toEqual([
          { method: "evener/thread/history/read", params: { ref: "local:held-one", includeTurns: true } },
          { method: "evener/thread/history/read", params: { ref: "local:held-two", includeTurns: true } },
        ]);
        for (const request of requests) replyHeldHistory(socket, request, false);
        expect(await first).toMatchObject({ thread: { id: "local:held-one" }, servedFrom: "live-daemon" });
        expect(await second).toMatchObject({ thread: { id: "local:held-two" }, servedFrom: "live-daemon" });
      } finally {
        client.close();
        await Promise.all(cleanup);
      }
    },
  );

  test.each(["thread/read", "thread/turns/list"] as const)(
    "concurrent probes each fall back and cache legacy for later calls, first=%s",
    async (firstMethod) => {
      const socket = new HeldHistorySocket({ autoInitialize: true });
      const client = new AppwireClient({ url: "ws://fixture/rpc", socketFactory: () => socket });
      await connectReady(socket, client);
      const cleanup: Promise<unknown>[] = [];
      try {
        const secondMethod = firstMethod === "thread/read" ? "thread/turns/list" : "thread/read";
        const first = client.request(
          firstMethod,
          firstMethod === "thread/read" ? { ref: "local:first", includeTurns: true } : { ref: "local:first" },
        );
        const second = client.request(
          secondMethod,
          secondMethod === "thread/read" ? { ref: "local:second", includeTurns: true } : { ref: "local:second" },
        );
        cleanup.push(Promise.allSettled([first, second]));
        const initial = historyFrames(socket);
        expect(initial.map((frame) => frame.method)).toEqual(
          firstMethod === "thread/read"
            ? ["evener/thread/history/read", "evener/thread/history/turns/list"]
            : ["evener/thread/history/turns/list", "evener/thread/history/read"],
        );
        const firstRequest = initial[0];
        const secondRequest = initial[1];
        if (!firstRequest || !secondRequest) throw new Error("missing initial history requests");
        const firstFallbackSent = socket.nextHistoryFrame();
        socket.receive({ id: firstRequest.id, error: { code: -32601, message: "fixture" } });
        const firstFallback = await firstFallbackSent;
        expect(firstFallback).toMatchObject({ method: firstMethod, params: firstRequest.params });
        // The second probe and first fallback are both still unanswered.
        for (const method of ["thread/read", "thread/turns/list"] as const) {
          const later = client.request(
            method,
            method === "thread/read" ? { ref: "local:later", includeTurns: true } : { ref: "local:later" },
          );
          cleanup.push(later.catch(() => undefined));
          const request = lastSentFrame(socket);
          expect(request.method).toBe(method);
          replyHeldHistory(socket, request, true);
          expect(await later).toMatchObject({ bootGeneration: "daemonless", epoch: 9, authoritative: true });
        }
        const secondFallbackSent = socket.nextHistoryFrame();
        socket.receive({ id: secondRequest.id, error: { code: -32601, message: "fixture" } });
        const secondFallback = await secondFallbackSent;
        expect(secondFallback).toMatchObject({ method: secondMethod, params: secondRequest.params });
        replyHeldHistory(socket, secondFallback, true);
        replyHeldHistory(socket, firstFallback, true);
        for (const response of await Promise.all([first, second])) {
          expect(response).toMatchObject({ bootGeneration: "daemonless", epoch: 9, authoritative: true });
          expect(response).not.toHaveProperty("servedFrom");
        }
        expect(historyFrames(socket).map((frame) => frame.method)).toHaveLength(6);
      } finally {
        client.close();
        await Promise.all(cleanup);
      }
    },
  );

  test("a late initial success cannot undo cached legacy mode", async () => {
    const socket = new HeldHistorySocket({ autoInitialize: true });
    const client = new AppwireClient({ url: "ws://fixture/rpc", socketFactory: () => socket });
    await connectReady(socket, client);
    const cleanup: Promise<unknown>[] = [];
    try {
      const first = client.request("thread/read", { ref: "local:first", includeTurns: true });
      const late = client.request("thread/turns/list", { ref: "local:late" });
      cleanup.push(Promise.allSettled([first, late]));
      const initial = historyFrames(socket);
      expect(initial).toHaveLength(2);
      const firstRequest = initial[0];
      const lateRequest = initial[1];
      if (!firstRequest || !lateRequest) throw new Error("missing initial requests");
      const fallbackSent = socket.nextHistoryFrame();
      socket.receive({ id: firstRequest.id, error: { code: -32601, message: "fixture" } });
      const fallback = await fallbackSent;
      expect(fallback.method).toBe("thread/read");
      replyHeldHistory(socket, fallback, true);
      await first;
      replyHeldHistory(socket, lateRequest, false);
      expect(await late).toMatchObject({ servedFrom: "live-daemon" });
      for (const method of ["thread/read", "thread/turns/list"] as const) {
        const later = client.request(
          method,
          method === "thread/read"
            ? { ref: "local:after-late-success", includeTurns: true }
            : { ref: "local:after-late-success" },
        );
        cleanup.push(later.catch(() => undefined));
        const request = lastSentFrame(socket);
        expect(request.method).toBe(method);
        replyHeldHistory(socket, request, true);
        expect(await later).not.toHaveProperty("servedFrom");
      }
    } finally {
      client.close();
      await Promise.all(cleanup);
    }
  });

  test("a generic code-shaped method-not-found error does not cache legacy mode", async () => {
    const failure = Object.assign(new Error("fixture"), { code: -32601 });
    class FailingHistorySocket extends HistorySocket {
      private failNext = true;
      override send(raw: string): void {
        const frame = JSON.parse(raw) as { method: string };
        if (this.failNext && frame.method === "evener/thread/history/read") {
          this.failNext = false;
          throw failure;
        }
        super.send(raw);
      }
    }
    const socket = new FailingHistorySocket();
    const client = new AppwireClient({ url: "ws://fixture/rpc", socketFactory: () => socket });
    await connectReady(socket, client);
    try {
      await expect(client.request("thread/read", { ref: "local:lane", includeTurns: true })).rejects.toBe(failure);
      expect(historyFrames(socket)).toHaveLength(0);
      expect(await client.request("thread/turns/list", { ref: "local:lane" })).toMatchObject({
        servedFrom: "live-daemon",
      });
      expect(lastSentFrame(socket).method).toBe("evener/thread/history/turns/list");
    } finally {
      client.close();
    }
  });

  test("a retired connection's queued method-not-found cannot downgrade its replacement", async () => {
    const firstSocket = new HeldHistorySocket({ autoInitialize: true });
    const secondSocket = new HistorySocket();
    const sockets: FakeSocket[] = [firstSocket, secondSocket];
    let index = 0;
    const client = new AppwireClient({
      url: "ws://fixture/rpc",
      socketFactory: () => socketAt(sockets, index++),
    });
    await connectReady(firstSocket, client);
    const pending = client.request("thread/read", { ref: "local:old", includeTurns: true });
    const rejected = expect(pending).rejects.toMatchObject({ code: -32601 });
    try {
      const request = lastSentFrame(firstSocket);
      // Queue the old refusal, then replace the connection before the
      // request's async catch can install a compatibility decision.
      firstSocket.receive({ id: request.id, error: { code: -32601, message: "fixture" } });
      firstSocket.closeFromServer(1006);
      const ready = new Promise<void>((resolve) => {
        const stop = client.onReady(() => {
          stop();
          resolve();
        });
      });
      client.retryNow();
      secondSocket.open();
      await ready;
      await rejected;
      expect(await client.request("thread/read", { ref: "local:new", includeTurns: true })).toMatchObject({
        servedFrom: "live-daemon",
      });
      expect(lastSentFrame(secondSocket).method).toBe("evener/thread/history/read");
      expect(historyFrames(firstSocket)).toHaveLength(1);
    } finally {
      client.close();
      await Promise.allSettled([pending]);
    }
  });

  test("explicit versioned methods use the same strict facts decoder", async () => {
    const socket = new HistorySocket(undefined, { servedFrom: "invented" });
    const client = new AppwireClient({ url: "ws://fixture/rpc", socketFactory: () => socket });
    await connectReady(socket, client);
    try {
      await expect(
        client.request("evener/thread/history/read", { ref: "local:lane", includeTurns: true }),
      ).rejects.toBeInstanceOf(TypeError);
    } finally {
      client.close();
    }
  });

  test.each([
    { servedFrom: "invented" },
    { asOf: 17 },
    { asOf: "January 1, 2026" },
    { servedFrom: undefined, asOf: undefined, instanceId: undefined },
    { fallbackReason: "live-read-failed" },
    { unexpectedField: true },
  ])("malformed versioned facts are not accepted or downgraded: %j", async (facts) => {
    const socket = new HistorySocket(undefined, facts);
    const client = new AppwireClient({ url: "ws://fixture/rpc", socketFactory: () => socket });
    await connectReady(socket, client);
    try {
      await expect(client.request("thread/read", { ref: "local:lane", includeTurns: true })).rejects.toBeInstanceOf(
        TypeError,
      );
      expect(sentFrames(socket).some((frame) => frame.method === "thread/read")).toBe(false);
    } finally {
      client.close();
    }
  });
});

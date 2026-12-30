// A transport that accepts the dial and then stays silent: every connection
// attempt ends within a bound, and a socket given up on can no longer reach
// the client.
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { AppwireClient, RECONNECT_BASE_MS } from "./client";
import { ConnectionClosedError } from "./errors";
import { FakeSocket } from "./testing/fakeSocket";

// The budget of an ordinary request, which also bounds opening the socket.
const DEADLINE_MS = 30_000;

beforeEach(() => {
  vi.useFakeTimers();
});

afterEach(() => {
  vi.useRealTimers();
});

// Dials are answered by hand: nothing opens or replies unless a test says so.
function harness(emitCloseEventOnClientClose = true) {
  const sockets: FakeSocket[] = [];
  const client = new AppwireClient({
    url: "ws://x/rpc",
    random: () => 1,
    socketFactory: () => {
      const socket = new FakeSocket({ emitCloseEventOnClientClose });
      sockets.push(socket);
      return socket;
    },
  });
  const socketAt = (index: number): FakeSocket => {
    const socket = sockets[index];
    if (!socket) throw new Error(`expected a dialed socket at index ${index}`);
    return socket;
  };
  return { client, sockets, socketAt };
}

function answerHandshake(socket: FakeSocket): void {
  socket.autoInitialize = true;
  socket.open();
}

// Leaves the client redialing after a lost connection, with socket 1 dialed.
async function redialing(emitCloseEventOnClientClose = true) {
  const h = harness(emitCloseEventOnClientClose);
  const connecting = h.client.connect();
  answerHandshake(h.socketAt(0));
  await connecting;
  h.socketAt(0).closeFromServer(1006);
  await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS);
  expect(h.sockets).toHaveLength(2);
  expect(h.client.state).toBe("reconnecting");
  return h;
}

test("a first connection whose socket never opens is given up at the deadline", async () => {
  const { client, socketAt } = harness();
  const outcome = client.connect().then(
    () => "connected",
    () => "failed",
  );
  await vi.advanceTimersByTimeAsync(DEADLINE_MS - 1);
  expect(client.state).toBe("connecting");
  await vi.advanceTimersByTimeAsync(1);
  expect(await outcome).toBe("failed");
  expect(client.state).toBe("closed");
  expect(client.terminalReason).toBeNull();
  expect(socketAt(0).closeRequests).toHaveLength(1);
  expect(vi.getTimerCount()).toBe(0);
});

test("a redial whose socket never opens returns to the backoff, and the next one connects", async () => {
  const { client, sockets, socketAt } = await redialing();
  await vi.advanceTimersByTimeAsync(DEADLINE_MS);
  expect(socketAt(1).closeRequests).toHaveLength(1);
  expect(client.state).toBe("reconnecting");
  expect(sockets).toHaveLength(2);

  await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS * 2);
  expect(sockets).toHaveLength(3);
  answerHandshake(socketAt(2));
  await vi.advanceTimersByTimeAsync(0);
  expect(client.state).toBe("ready");

  // No timer of the attempt given up acts on the connection that replaced it.
  await vi.advanceTimersByTimeAsync(DEADLINE_MS);
  expect(client.state).toBe("ready");
  expect(sockets).toHaveLength(3);
});

test("a redial whose handshake is never answered returns to the backoff, and the next one connects", async () => {
  const { client, sockets, socketAt } = await redialing();
  socketAt(1).open();
  await vi.advanceTimersByTimeAsync(DEADLINE_MS);
  expect(socketAt(1).closeRequests).toHaveLength(1);
  expect(client.state).toBe("reconnecting");

  await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS * 2);
  expect(sockets).toHaveLength(3);
  answerHandshake(socketAt(2));
  await vi.advanceTimersByTimeAsync(0);
  expect(client.state).toBe("ready");
});

test("a socket that opens just before the deadline connects and stays connected", async () => {
  const { client, sockets, socketAt } = await redialing();
  await vi.advanceTimersByTimeAsync(DEADLINE_MS - 1);
  answerHandshake(socketAt(1));
  await vi.advanceTimersByTimeAsync(1);
  expect(client.state).toBe("ready");
  expect(socketAt(1).closeRequests).toHaveLength(0);
  await vi.advanceTimersByTimeAsync(DEADLINE_MS);
  expect(client.state).toBe("ready");
  expect(sockets).toHaveLength(2);
});

test("a socket given up on that opens late is closed again and changes nothing", async () => {
  // The transport ignores a close that arrives before it has opened, as a
  // React Native socket on Android does.
  const { client, sockets, socketAt } = await redialing(false);
  const states: string[] = [];
  client.onStateChange((state) => states.push(state));
  const notified = vi.fn();
  client.onNotification(notified);
  await vi.advanceTimersByTimeAsync(DEADLINE_MS);
  const givenUp = socketAt(1);
  const closesBeforeOpen = givenUp.closeRequests.length;

  givenUp.open();
  givenUp.receive({ method: "warning", params: {} });
  givenUp.finishClientClose();
  await vi.advanceTimersByTimeAsync(0);

  expect(givenUp.closeRequests.length).toBeGreaterThan(closesBeforeOpen);
  expect(givenUp.sent).toHaveLength(0);
  expect(notified).not.toHaveBeenCalled();
  expect(states).toEqual([]);
  expect(sockets).toHaveLength(2);

  // The backoff is still the one attempt that dials next.
  await vi.advanceTimersByTimeAsync(RECONNECT_BASE_MS * 2);
  expect(sockets).toHaveLength(3);
});

test("closing while a first connection waits to open leaves no timer behind", async () => {
  const { client, socketAt } = harness();
  const outcome = client.connect().catch((error: unknown) => error);
  await vi.advanceTimersByTimeAsync(1_000);
  client.close();
  expect(await outcome).toBeInstanceOf(ConnectionClosedError);
  expect(socketAt(0).closeRequests).toHaveLength(1);
  expect(vi.getTimerCount()).toBe(0);
});

test("closing while a redial waits to open leaves no timer behind and never dials again", async () => {
  const { client, sockets } = await redialing();
  client.close();
  await vi.advanceTimersByTimeAsync(0);
  expect(vi.getTimerCount()).toBe(0);
  await vi.advanceTimersByTimeAsync(DEADLINE_MS * 2);
  expect(sockets).toHaveLength(2);
  expect(client.state).toBe("closed");
});

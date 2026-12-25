import { AppwireClient } from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { FakeSocket } from "@evener/appwire-client/testing/fakeSocket";
import { act, cleanup, render } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, test, vi } from "vitest";
import { connectionStore, resetConnectionStoreForTests } from "../stores/connection";
import { chromeStore, resetChromeStoreForTests } from "./chromeStore";
import { useBrowserConnection } from "./useBrowserConnection";

const disposals: Array<() => void> = [];
afterEach(() => {
  cleanup();
  for (const dispose of disposals.splice(0)) dispose();
  resetConnectionStoreForTests();
  vi.restoreAllMocks();
});

test("connects one injected client and releases its background owner without closing the client", async () => {
  const client = new FakeClient("ready");
  const connect = vi.spyOn(client, "connect");
  const close = vi.spyOn(client, "close");
  const dispose = vi.fn(async () => {});
  function Probe() {
    const connection = useBrowserConnection({ client, startBackground: () => ({ dispose }) });
    return <output data-testid="provided-client">{connection.client === client ? "current" : "stale"}</output>;
  }
  const view = render(<Probe />);
  expect(view.getByTestId("provided-client").textContent).toBe("current");
  expect(connectionStore.getState().client).toBe(client);
  // Navigation may independently request the same FakeClient's cached handshake.
  expect(connect).toHaveBeenCalled();
  view.unmount();
  await vi.waitFor(() => expect(dispose).toHaveBeenCalledTimes(1));
  expect(close).not.toHaveBeenCalled();
});

test("adopts a replacement in store and hook result, retiring only the old background owner, without closing injected clients", async () => {
  const stale = new FakeClient("ready");
  const fresh = new FakeClient("ready");
  const close = vi.spyOn(stale, "close");
  const owners: Array<{ dispose: ReturnType<typeof vi.fn<() => Promise<void>>> }> = [];
  const startBackground = () => {
    const owner = { dispose: vi.fn(async () => {}) };
    owners.push(owner);
    return owner;
  };
  let replace: ((client: FakeClient) => void) | undefined;
  function Probe() {
    const connection = useBrowserConnection({ client: stale, startBackground });
    replace = connection.onClientReplaced;
    return <output data-testid="provided-client">{connection.client === fresh ? "fresh" : "stale"}</output>;
  }
  const view = render(<Probe />);
  act(() => {
    connectionStore.getState().connect(fresh);
    replace?.(fresh);
  });
  expect(view.getByTestId("provided-client").textContent).toBe("fresh");
  expect(connectionStore.getState().client).toBe(fresh);
  expect(owners.map((owner) => owner.dispose.mock.calls.length)).toEqual([1, 0]);
  view.unmount();
  expect(close).not.toHaveBeenCalled();
});

test("closes its own real client after its background disposal settles", async () => {
  const close = vi.spyOn(AppwireClient.prototype, "close");
  let release!: () => void;
  const disposal = new Promise<void>((resolve) => {
    release = resolve;
  });
  function Probe() {
    useBrowserConnection({ startBackground: () => ({ dispose: () => disposal }) });
    return null;
  }
  const view = render(<Probe />);
  expect(connectionStore.getState().client).toBeInstanceOf(AppwireClient);
  view.unmount();
  expect(close).not.toHaveBeenCalled();
  await act(async () => {
    release();
    await disposal;
  });
  await vi.waitFor(() => expect(close).toHaveBeenCalledTimes(1));
});

describe("a page opened while its hub is away", () => {
  const HOUR_MS = 60 * 60_000;
  let sockets: FakeSocket[] = [];
  let hubAway = true;

  // The page's own client dials the global WebSocket, which here is a hub that
  // refuses every connection until hubAway is cleared.
  beforeEach(() => {
    sockets = [];
    hubAway = true;
    vi.useFakeTimers();
    vi.stubEnv("MODE", "production");
    vi.stubGlobal("WebSocket", function dial() {
      const socket = new FakeSocket({ autoInitialize: true });
      sockets.push(socket);
      queueMicrotask(() => (hubAway ? socket.closeFromServer(1006) : socket.open()));
      return socket;
    });
  });
  afterEach(async () => {
    cleanup();
    await vi.advanceTimersByTimeAsync(0);
    resetChromeStoreForTests();
    vi.unstubAllGlobals();
    vi.unstubAllEnvs();
    vi.useRealTimers();
  });

  function setVisibility(target: Document, value: DocumentVisibilityState): void {
    Object.defineProperty(target, "visibilityState", { configurable: true, get: () => value });
    disposals.push(() => Reflect.deleteProperty(target, "visibilityState"));
    target.dispatchEvent(new Event("visibilitychange"));
  }

  function Page() {
    useBrowserConnection({});
    return null;
  }

  async function dialsWithin(ms: number): Promise<number> {
    const before = sockets.length;
    await act(() => vi.advanceTimersByTimeAsync(ms));
    return sockets.length - before;
  }

  test("connects by itself when the hub is back, however long that takes, with the one client it began with", async () => {
    render(<Page />);
    const client = connectionStore.getState().client;
    await act(() => vi.advanceTimersByTimeAsync(24 * HOUR_MS));
    expect(connectionStore.getState().state).not.toBe("ready");

    hubAway = false;
    await act(() => vi.advanceTimersByTimeAsync(10_000));
    expect(connectionStore.getState().state).toBe("ready");
    expect(connectionStore.getState().client).toBe(client);
    expect(sockets.filter((socket) => socket.sent.length > 0)).toHaveLength(1);
  });

  test("stops when the page is gone", async () => {
    const page = render(<Page />);
    expect(await dialsWithin(60_000)).toBeGreaterThan(0);
    page.unmount();
    await vi.advanceTimersByTimeAsync(0);
    expect(await dialsWithin(HOUR_MS)).toBe(0);
  });

  test("calls the hub at most once or twice a minute while nobody can see the page", async () => {
    render(<Page />);
    setVisibility(document, "hidden");
    await dialsWithin(HOUR_MS);
    const hidden = await dialsWithin(HOUR_MS);
    expect(hidden).toBeGreaterThanOrEqual(60);
    expect(hidden).toBeLessThanOrEqual(120);
  });

  test("a pane in a window of its own keeps the page in front", async () => {
    const popout = document.implementation.createHTMLDocument();
    setVisibility(popout, "visible");
    chromeStore.getState().setPaneDocumentFor("popped-out", popout);
    render(<Page />);
    setVisibility(document, "hidden");
    await dialsWithin(HOUR_MS);
    const minute = await dialsWithin(60_000);
    expect(minute).toBeGreaterThanOrEqual(12);

    // With both windows away the page is in the background, and either one brings it back.
    setVisibility(popout, "hidden");
    await dialsWithin(HOUR_MS);
    const before = sockets.length;
    setVisibility(popout, "visible");
    expect(sockets.length).toBe(before + 1);
  });

  test.each([
    ["the network is back", () => window.dispatchEvent(new Event("online"))],
    ["the window has the focus", () => window.dispatchEvent(new Event("focus"))],
    ["the page is visible", () => setVisibility(document, "visible")],
  ])("dials at once, and only once, when %s", async (_, returns) => {
    render(<Page />);
    setVisibility(document, "hidden");
    await dialsWithin(HOUR_MS);
    hubAway = false;
    const before = sockets.length;
    returns();
    returns();
    expect(sockets.length).toBe(before + 1);
    await act(() => vi.advanceTimersByTimeAsync(0));
    expect(connectionStore.getState().state).toBe("ready");

    returns();
    expect(sockets.length).toBe(before + 1);
  });
});

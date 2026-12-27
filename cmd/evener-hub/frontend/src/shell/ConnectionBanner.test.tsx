import type { InitializeResponse } from "@evener/appwire-client";
import { AppwireClient, type ConnectionState } from "@evener/appwire-client";
import { deferred } from "@evener/appwire-client/testing/deferred";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, test, vi } from "vitest";
import { SIGN_IN_PROMPT_MESSAGE } from "../auth";
import { initNotifications, resetNotificationsForTests } from "../notifications";
import { connectionStore } from "../stores/connection";
import { ConnectionBanner } from "./ConnectionBanner";
import * as pageReload from "./pageReload";

// The "defaults to constructing a real AppwireClient..." test below (and any
// other in this file that lets handleRetry's default createClient run) dials
// a REAL AppwireClient - no test client is injected there. Once "closed", it
// runs its own real setTimeout-based exponential-backoff reconnect loop
// (protocol/client.ts) that close() is the only thing that cancels - setting
// connectionStore's client to null in afterEach below detaches THIS store's
// reference but leaves that client object's own live timer redialing through
// this file's later tests (same hazard App.test.tsx's own
// closeAllCreatedClients guards against).
//
// Nulls connectionStore's client reference BEFORE closing it: connection.ts's
// own client->store state mirror only republishes while
// `connectionStore.getState().client === client` still holds (its own
// guard), and close() synchronously fires that client's "closed" state
// change. Closing while the reference is still current lets that mirror
// republish state through it, re-running THIS component's own [state,
// client]-keyed effect with a stale client reference mid-test (see
// App.test.tsx's identical fix for the same hazard against threads.ts's
// wiring).
function closeStaleClient(): void {
  const client = connectionStore.getState().client;
  if (!(client instanceof AppwireClient)) return;
  connectionStore.setState({ client: null });
  client.close();
}

const ALL_FEATURES_OFF = {
  threadList: false,
  threadTurnsList: false,
  turnStart: false,
  turnSteer: false,
  threadClear: false,
  threadShutdown: false,
  forkFromTurn: false,
  tasks: false,
  transcriptList: false,
  modelList: false,
  directoryComplete: false,
  auth: false,
};

// Every "closed" render kicks off checkAuthStatus() + checkWebNotBuilt()
// (both fetch "/" - see ../auth.ts and ./chrome/webNotBuilt.ts), so any
// test rendering that state needs fetch stubbed or it would attempt a real
// network call. 200 satisfies both "authenticated" and "not not-built" in
// one stub, matching a healthy hub - the generic-closed describe block
// below relies on exactly that; other blocks override it per case.
beforeEach(() => {
  vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response(null, { status: 200 })));
  // The notification engine runs in the real app beside this banner, and
  // several tests here connect a fresh client straight to "ready", the exact
  // transition its "reconnect" detector (sawReady) watches for. Its module
  // state lives across every test in this file, so reset and re-init it
  // before each test: every test runs with the engine started, seeded from
  // an idle connection, with nothing armed by an earlier test. Runs after the fetch stub above so the
  // engine's baseline load hits the stub, not the network.
  resetNotificationsForTests();
  initNotifications();
});

afterEach(() => {
  cleanup();
  closeStaleClient();
  connectionStore.setState({ state: "idle", serverInfo: undefined, client: null });
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

const QUIET_STATES: ConnectionState[] = ["idle", "connecting", "ready"];

for (const state of QUIET_STATES) {
  test(`renders nothing while connection state is "${state}"`, () => {
    const { container } = render(<ConnectionBanner state={state} />);
    expect(container.textContent).toBe("");
  });
}

describe('state "reconnecting"', () => {
  test("shows a quiet, informative message", () => {
    vi.stubGlobal("fetch", vi.fn().mockReturnValue(new Promise<Response>(() => {})));
    render(<ConnectionBanner state="reconnecting" delayMs={0} />);
    expect(screen.getByText(/reconnecting to the server/i)).toBeTruthy();
    expect(screen.getByRole("status").getAttribute("data-reason")).toBeNull();
  });

  // The client's OWN auto-reconnect (protocol/client.ts's exponential
  // backoff) is already handling this - "Retry now" is a quiet nudge that
  // short-circuits the current wait via AppwireClient.retryNow(), not a
  // second, independent reconnect mechanism racing the one already in
  // flight (retryNow() itself is a no-op while a dial it started, or the
  // backoff timer's own, is already in flight - see
  // protocol/reconnect.test.ts).
  test('offers a quiet "Retry now" action, wired to the currently-connected client', async () => {
    const fake = new FakeClient("reconnecting");
    connectionStore.getState().connect(fake);
    const user = userEvent.setup();

    render(<ConnectionBanner state="reconnecting" delayMs={0} />);
    await user.click(screen.getByRole("button", { name: "Retry now" }));

    expect(fake.retryNowCalls).toBe(1);
  });

  // connectionStore's wired client can be SWAPPED mid-session (this very
  // component's own handleRetry does exactly that from "closed", below) -
  // "Retry now" must reach whichever client is wired at CLICK time, not one
  // captured when this component first mounted or rendered.
  test('"Retry now" targets whichever client is currently wired, not a stale one from an earlier render', async () => {
    const stale = new FakeClient("closed");
    connectionStore.getState().connect(stale);
    const { rerender } = render(<ConnectionBanner state="closed" delayMs={0} />);

    const fresh = new FakeClient("reconnecting");
    await act(async () => {
      connectionStore.getState().connect(fresh);
      rerender(<ConnectionBanner state="reconnecting" delayMs={0} />);
      await Promise.all(vi.mocked(fetch).mock.results.map((result) => result.value));
    });

    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Retry now" }));

    expect(fresh.retryNowCalls).toBe(1);
    expect(stale.retryNowCalls).toBe(0);
  });
});

describe('state "closed" - generic (neither probe matches)', () => {
  test("shows the generic message immediately (not gated behind the probe), and it stays that way once both probes resolve without a match", async () => {
    render(<ConnectionBanner state="closed" delayMs={0} />);
    expect(screen.getByText("Connection closed.")).toBeTruthy(); // synchronous: no dead spinner while probing
    expect(screen.getByRole("status").getAttribute("data-reason")).toBe("closed"); // synchronous: no dead spinner while probing
    await waitFor(() => expect(globalThis.fetch).toHaveBeenCalledTimes(2)); // let checkAuthStatus + checkWebNotBuilt settle before the test ends
    expect(screen.getByText("Connection closed.")).toBeTruthy();
    expect(screen.getByRole("status").getAttribute("data-reason")).toBe("closed");
  });

  test('offers a "Retry" action', async () => {
    render(<ConnectionBanner state="closed" delayMs={0} />);
    expect(screen.getByRole("button", { name: "Retry" })).toBeTruthy();
    await act(async () => {
      await Promise.all(vi.mocked(fetch).mock.results.map((result) => result.value));
    });
  });
});

describe('state "closed" - protocol skew', () => {
  // Retry builds a fresh client from THIS page's bundle, and the bundle is what
  // the server rejected, so retrying reproduces the rejection exactly. Only a
  // reload can fetch a client the server will talk to -- so the banner has to
  // say so, and offer the action that can actually work.
  test("tells the user to reload and offers Reload instead of Retry", async () => {
    const client = new FakeClient("closed");
    client.terminalReason = "protocol";
    connectionStore.getState().connect(client);

    render(<ConnectionBanner state="closed" delayMs={0} />);

    await waitFor(() => expect(screen.getByText(/Reload to continue/)).toBeTruthy());
    await waitFor(() => expect(screen.getByRole("status").getAttribute("data-reason")).toBe("protocol"));
    expect(screen.getByRole("button", { name: "Reload" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Retry" })).toBeNull();
    // The probes tell an ordinary drop apart from auth or an unbuilt frontend.
    // The client already knows this one exactly, so neither should run.
    expect(globalThis.fetch).not.toHaveBeenCalled();
  });
});

describe('state "closed" - hub below the protocol floor', () => {
  // The other skew direction: the hub serves only a protocol older than this
  // client's minimum, so neither the current bundle nor a reloaded one can
  // handshake with it. The fix lives on the hub's host, so the banner names
  // that reason and offers no in-page action instead of a Reload or Retry
  // that cannot succeed.
  test("names the host upgrade and offers no in-page action", async () => {
    const client = new FakeClient("closed");
    client.terminalReason = "hub-below-floor";
    connectionStore.getState().connect(client);

    render(<ConnectionBanner state="closed" delayMs={0} />);

    await waitFor(() => expect(screen.getByRole("status").getAttribute("data-reason")).toBe("hub-below-floor"));
    expect(screen.queryByRole("button", { name: "Reload" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Retry" })).toBeNull();
    // The client knows this reason exactly, so neither hub probe runs.
    expect(globalThis.fetch).not.toHaveBeenCalled();
  });
});

// A browser signed out from elsewhere keeps redialing a hub that refuses it.
test('state "reconnecting" on a hub that refuses this browser says so, and can still retry', async () => {
  vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response(null, { status: 401 })));
  const fake = new FakeClient("reconnecting");
  connectionStore.getState().connect(fake);
  render(<ConnectionBanner state="reconnecting" delayMs={0} />);
  await waitFor(() => expect(screen.getByRole("status").getAttribute("data-reason")).toBe("auth"));
  await userEvent.click(screen.getByRole("button"));
  expect(fake.retryNowCalls).toBe(1);
});

// The hub was stopped when the banner appeared, and refuses this browser once
// it is back. The client reports no state change between its redials.
test('state "reconnecting" notices when an unreachable hub comes back refusing this browser', async () => {
  vi.useFakeTimers();
  vi.stubGlobal("fetch", vi.fn().mockRejectedValue(new TypeError("unreachable")));
  render(<ConnectionBanner state="reconnecting" delayMs={0} />);
  await act(() => vi.advanceTimersByTimeAsync(0));
  expect(screen.getByRole("status").getAttribute("data-reason")).not.toBe("auth");

  vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response(null, { status: 401 })));
  await act(() => vi.advanceTimersByTimeAsync(60_000));
  expect(screen.getByRole("status").getAttribute("data-reason")).toBe("auth");
});

// Nobody reads the banner of a hidden page, so it asks the hub nothing until
// the page is seen again.
test('state "reconnecting" does not ask the hub while the page is hidden', async () => {
  vi.useFakeTimers();
  vi.spyOn(document, "visibilityState", "get").mockReturnValue("hidden");
  vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response(null, { status: 401 })));
  render(<ConnectionBanner state="reconnecting" delayMs={0} />);
  await act(() => vi.advanceTimersByTimeAsync(60 * 60_000));
  expect(globalThis.fetch).not.toHaveBeenCalled();

  vi.spyOn(document, "visibilityState", "get").mockReturnValue("visible");
  await act(() => vi.advanceTimersByTimeAsync(60_000));
  expect(screen.getByRole("status").getAttribute("data-reason")).toBe("auth");
});

// A page that has never been connected redials too, so a hub without its web
// app has to be told apart here as well.
test('state "reconnecting" on a hub without its web app says so, and can still retry', async () => {
  vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response(null, { status: 503 })));
  const fake = new FakeClient("reconnecting");
  connectionStore.getState().connect(fake);
  render(<ConnectionBanner state="reconnecting" delayMs={0} />);
  await waitFor(() => expect(screen.getByRole("status").getAttribute("data-reason")).toBe("not-built"));
  await userEvent.click(screen.getByRole("button"));
  expect(fake.retryNowCalls).toBe(1);
});

describe('state "closed" - unauthenticated (401)', () => {
  beforeEach(() => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response(null, { status: 401 })));
  });

  test("shows the sign-in prompt instead of the generic closed message", async () => {
    render(<ConnectionBanner state="closed" delayMs={0} />);
    await waitFor(() => expect(screen.getByRole("status").getAttribute("data-reason")).toBe("auth"));
  });

  test("still offers Retry - the user may authorize in another tab and come back", async () => {
    render(<ConnectionBanner state="closed" delayMs={0} />);
    await screen.findByText(SIGN_IN_PROMPT_MESSAGE);
    await waitFor(() => expect(screen.getByRole("status").getAttribute("data-reason")).toBe("auth"));
    expect(screen.getByRole("button", { name: "Retry" })).toBeTruthy();
  });
});

describe('state "closed" - web app not built (503)', () => {
  beforeEach(() => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response(null, { status: 503 })));
  });

  test("shows the not-built message instead of the generic closed message", async () => {
    render(<ConnectionBanner state="closed" delayMs={0} />);
    await waitFor(() => expect(screen.getByRole("status").getAttribute("data-reason")).toBe("not-built"));
  });
});

// window.location.reload is explicitly NOT used anywhere in this file's
// retry path (the previous design's stopgap - see git history) -
// AppwireClient.connect() caches a single connectPromise for its whole
// lifetime and never resets it, so retrying by calling connect() again on
// the SAME (dead) client just replays its original rejection. The fix is a
// FRESH client every retry - proven throughout this describe block via
// connectionStore.getState().client identity, never via a reload spy.
describe("clicking Retry", () => {
  test("constructs a fresh client, connects it, and wires it into connectionStore", async () => {
    const original = new FakeClient("closed");
    connectionStore.getState().connect(original);
    const fresh = new FakeClient("ready");

    const user = userEvent.setup();
    render(<ConnectionBanner state="closed" delayMs={0} createClient={() => fresh} />);
    await user.click(screen.getByRole("button", { name: "Retry" }));

    await waitFor(() => expect(connectionStore.getState().client).toBe(fresh));
    expect(connectionStore.getState().client).not.toBe(original);
    expect(connectionStore.getState().state).toBe("ready");
  });

  test("notifies onClientReplaced with the fresh client after a successful retry", async () => {
    const original = new FakeClient("closed");
    connectionStore.getState().connect(original);
    const fresh = new FakeClient("ready");
    const replaced: unknown[] = [];

    const user = userEvent.setup();
    render(
      <ConnectionBanner
        state="closed"
        delayMs={0}
        createClient={() => fresh}
        onClientReplaced={(c) => replaced.push(c)}
      />,
    );
    await user.click(screen.getByRole("button", { name: "Retry" }));

    await waitFor(() => expect(replaced).toEqual([fresh]));
  });

  test("does not notify onClientReplaced when the fresh handshake rejects", async () => {
    const fresh = new FakeClient("closed");
    fresh.scriptConnect(() => {
      throw new Error("handshake failed");
    });
    const replaced: unknown[] = [];

    const user = userEvent.setup();
    render(
      <ConnectionBanner
        state="closed"
        delayMs={0}
        createClient={() => fresh}
        onClientReplaced={(c) => replaced.push(c)}
      />,
    );
    await user.click(screen.getByRole("button", { name: "Retry" }));

    await waitFor(() => expect(connectionStore.getState().client).toBe(fresh));
    expect(replaced).toEqual([]);
  });
  test("never calls window.location.reload", async () => {
    const reloadSpy = vi.spyOn(pageReload, "reloadPage").mockImplementation(() => {});
    const fresh = new FakeClient("ready");

    const user = userEvent.setup();
    render(<ConnectionBanner state="closed" delayMs={0} createClient={() => fresh} />);
    await user.click(screen.getByRole("button", { name: "Retry" }));

    await waitFor(() => expect(connectionStore.getState().client).toBe(fresh));
    expect(reloadSpy).not.toHaveBeenCalled();
  });

  test("still wires the fresh client into connectionStore even when its own connect() rejects", async () => {
    const fresh = new FakeClient("closed");
    fresh.scriptConnect(() => {
      throw new Error("handshake failed");
    });

    const user = userEvent.setup();
    render(<ConnectionBanner state="closed" delayMs={0} createClient={() => fresh} />);
    await user.click(screen.getByRole("button", { name: "Retry" }));

    await waitFor(() => expect(connectionStore.getState().client).toBe(fresh));
    expect(connectionStore.getState().state).toBe("closed");
  });

  test("populates connection metadata from the fresh client's initialize response", async () => {
    const fresh = new FakeClient("connecting");
    const scripted: InitializeResponse = {
      serverInfo: { name: "evener-hub-retry-test", version: "9.9.9" },
      protocolVersion: "1",
      sourceId: "src_retry",
      features: ALL_FEATURES_OFF,
    };
    fresh.scriptConnect(() => {
      fresh.emitReady(scripted);
      return scripted;
    });

    const user = userEvent.setup();
    render(<ConnectionBanner state="closed" delayMs={0} createClient={() => fresh} />);
    await user.click(screen.getByRole("button", { name: "Retry" }));

    await waitFor(() => {
      expect(connectionStore.getState().serverInfo).toEqual({ name: "evener-hub-retry-test", version: "9.9.9" });
      expect(connectionStore.getState().features).toEqual(scripted.features);
    });
  });

  test("a late manual connect result cannot overwrite automatic reconnect metadata", async () => {
    const fresh = new FakeClient("connecting");
    const initial: InitializeResponse = {
      serverInfo: { name: "initial-hub", version: "1.0.0" },
      protocolVersion: "1",
      sourceId: "initial-source",
      features: ALL_FEATURES_OFF,
    };
    const reconnected = { ...initial, serverInfo: { name: "reconnected-hub", version: "2.0.0" } };
    const pending = deferred<InitializeResponse>();
    fresh.scriptConnect(() => {
      fresh.emitReady(initial);
      return pending.promise;
    });
    const replaced: unknown[] = [];
    render(
      <ConnectionBanner
        state="closed"
        delayMs={0}
        createClient={() => fresh}
        onClientReplaced={(client) => replaced.push(client)}
      />,
    );
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Retry" }));
    await waitFor(() => expect(connectionStore.getState().serverInfo).toEqual(initial.serverInfo));

    act(() => {
      fresh.emitStateChange("reconnecting");
      fresh.emitReady(reconnected);
    });
    await act(async () => {
      pending.resolve(initial);
      await pending.promise;
    });

    expect(replaced).toEqual([fresh]);
    expect(connectionStore.getState().serverInfo).toEqual(reconnected.serverInfo);
    expect(connectionStore.getState().features).toEqual(reconnected.features);
  });

  test("disables the button while a retry is in flight", async () => {
    const fresh = new FakeClient("ready");
    fresh.scriptConnect(() => new Promise<InitializeResponse>(() => {})); // never resolves - holds "in flight" for this test's assertion window

    const user = userEvent.setup();
    render(<ConnectionBanner state="closed" delayMs={0} createClient={() => fresh} />);
    await user.click(screen.getByRole("button", { name: "Retry" }));

    expect(screen.getByRole("button").hasAttribute("disabled")).toBe(true);
  });

  // Mirrors AppShell.tsx's own real-vs-injected split and its identical
  // MODE === "test" rationale: jsdom implements a global WebSocket that
  // would otherwise dial the page's own origin for real. This proves the
  // DEFAULT factory (no createClient override, the production path
  // AppShell's unmodified call site exercises) really does construct a
  // real AppwireClient - not silently a fake forever.
  test("defaults to constructing a real AppwireClient when createClient is not overridden", async () => {
    const user = userEvent.setup();
    render(<ConnectionBanner state="closed" delayMs={0} />);
    await user.click(screen.getByRole("button", { name: "Retry" }));

    await waitFor(() => expect(connectionStore.getState().client).toBeInstanceOf(AppwireClient));
  });

  // Holding `state` fixed at "closed" throughout isolates the mechanic this
  // proves - connectionStore's CLIENT reference changing is what re-triggers
  // the closed-reason probe, not the state STRING (which a real retry can
  // leave unchanged, e.g. the WS layer recovers while auth or build status
  // is what actually changed) - see ConnectionBanner.tsx's effect dependency
  // array. In the real app AppShell re-renders with a fresh `state` prop too
  // whenever connectionStore.state changes; this test's fixed prop is a
  // deliberate simplification to isolate the OTHER trigger.
  test("a retry re-probes the closed reason even though the state prop string does not change", async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(new Response(null, { status: 401 })) // initial closed: auth check
      .mockResolvedValueOnce(new Response(null, { status: 401 })) // initial closed: not-built check
      .mockResolvedValueOnce(new Response(null, { status: 200 })) // post-retry: auth check
      .mockResolvedValueOnce(new Response(null, { status: 200 })); // post-retry: not-built check
    vi.stubGlobal("fetch", fetchMock);
    // This component test isolates its closed-reason probes from the global
    // notification engine, whose capability-absence path legitimately starts
    // a navigation refresh after a ready client is published.
    resetNotificationsForTests();
    const fresh = new FakeClient("ready");

    render(<ConnectionBanner state="closed" delayMs={0} createClient={() => fresh} />);
    await screen.findByText(SIGN_IN_PROMPT_MESSAGE);
    await waitFor(() => expect(screen.getByRole("status").getAttribute("data-reason")).toBe("auth"));

    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Retry" }));

    await screen.findByText("Connection closed.");
    await waitFor(() => expect(screen.getByRole("status").getAttribute("data-reason")).toBe("closed"));
    expect(screen.queryByText(SIGN_IN_PROMPT_MESSAGE)).toBeNull();
    expect(fetchMock.mock.calls.map(([url]) => url)).toEqual(["/", "/", "/", "/"]);
  });
});

// The reveal delay: the banner stays hidden for delayMs after the state first
// needs attention, so a routine sub-second reconnect doesn't flash a warning
// over the chrome. A recovery before the delay elapses means the banner never
// appears at all. delayMs <= 0 is the synchronous test seam used by every other
// test in this file; these tests exercise the actual timer path.
describe("reveal delay", () => {
  test("stays hidden until the delay elapses, then shows", () => {
    vi.stubGlobal("fetch", vi.fn().mockReturnValue(new Promise<Response>(() => {})));
    vi.useFakeTimers();
    render(<ConnectionBanner state="reconnecting" delayMs={10_000} />);
    // Immediately: hidden.
    expect(screen.queryByText(/reconnecting to the server/i)).toBeNull();
    expect(screen.queryByRole("status")).toBeNull();
    // Just before the delay: still hidden.
    act(() => vi.advanceTimersByTime(9_999));
    expect(screen.queryByText(/reconnecting to the server/i)).toBeNull();
    expect(screen.queryByRole("status")).toBeNull();
    // At the delay: revealed.
    act(() => vi.advanceTimersByTime(1));
    expect(screen.getByText(/reconnecting to the server/i)).toBeTruthy();
    expect(screen.getByRole("status").getAttribute("data-reason")).toBeNull();
  });

  test("never shows if the connection recovers before the delay elapses", () => {
    vi.useFakeTimers();
    const { rerender } = render(<ConnectionBanner state="reconnecting" delayMs={10_000} />);
    expect(screen.queryByText(/reconnecting to the server/i)).toBeNull();
    expect(screen.queryByRole("status")).toBeNull();
    // Recover before the timer fires.
    rerender(<ConnectionBanner state="ready" delayMs={10_000} />);
    act(() => vi.advanceTimersByTime(20_000));
    expect(screen.queryByText(/reconnecting to the server/i)).toBeNull();
    expect(screen.queryByRole("status")).toBeNull();
  });

  test("re-arms the delay on a fresh attention state after recovery", async () => {
    vi.useFakeTimers();
    const { rerender } = render(<ConnectionBanner state="reconnecting" delayMs={10_000} />);
    // Recover before the first delay fires - no banner.
    rerender(<ConnectionBanner state="ready" delayMs={10_000} />);
    act(() => vi.advanceTimersByTime(20_000));
    expect(screen.queryByText(/reconnecting to the server/i)).toBeNull();
    expect(screen.queryByRole("status")).toBeNull();
    // Drop again: the delay clock starts fresh.
    rerender(<ConnectionBanner state="closed" delayMs={10_000} />);
    expect(screen.queryByText("Connection closed.")).toBeNull();
    expect(screen.queryByRole("status")).toBeNull();
    await act(async () => {
      vi.advanceTimersByTime(10_000);
      await Promise.all(vi.mocked(fetch).mock.results.map((result) => result.value));
    });
    expect(screen.getByText("Connection closed.")).toBeTruthy();
    expect(screen.getByRole("status").getAttribute("data-reason")).toBe("closed");
  });
});

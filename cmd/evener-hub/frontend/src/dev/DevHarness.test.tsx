import type { InitializeResponse, Thread, ThreadReadResponse } from "@evener/appwire-client";
import {
  APPWIRE_PROTOCOL_VERSION,
  type HubTranscriptDisplayDefault,
  shippedDesktopConfig,
  shippedMobileConfig,
  toWireDefaults,
} from "@evener/appwire-client";
import { deferred } from "@evener/appwire-client/testing/deferred";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { FAKE_INITIALIZE_RESULT } from "@evener/appwire-client/testing/fakeSocket";
import { act, cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, test, vi } from "vitest";
import { connectionStore, resetConnectionStoreForTests } from "../stores/connection";
import { resetThreadsStoreForTests } from "../stores/threads";
import { resetTranscriptDisplayStoreForTests, transcriptDisplayStore } from "../stores/transcriptDisplay";
import { connectReadyFakeClient } from "../testing/connectionTestUtils";
import { ALL_CAPABILITIES as CAPABILITIES } from "../threadTestUtils";
import { bootstrapClient, DevHarness } from "./DevHarness";

// Mirrors the fixture helpers in ../stores/threads.test.ts (duplicated
// rather than imported: the two test files share no test-utils module).

// flushUntil drains microtask turns until `done()` reports true (or a
// bounded number of turns elapse, so a genuine hang fails fast instead of
// silently). Same contract/name as protocol/client.test.ts's and
// stores/threads.test.ts's own copies; duplicated because these test files
// share no test-utils module.
async function flushUntil(done: () => boolean, maxTurns = 20): Promise<void> {
  for (let i = 0; i < maxTurns && !done(); i += 1) await Promise.resolve();
}

function testThread(ref: string, overrides: Partial<Thread> = {}): Thread {
  return {
    id: `thr_${ref}`,
    sessionId: `sess_${ref}`,
    preview: `preview for ${ref}`,
    ephemeral: false,
    modelProvider: "anthropic/claude-sonnet-4-5",
    createdAt: 1000,
    updatedAt: 1000,
    status: { type: "idle" },
    cwd: "/tmp/project",
    cliVersion: "1.0.0",
    source: "evener",
    evener: { ref, capabilities: CAPABILITIES, queue: { revision: 0 } },
    ...overrides,
  };
}

beforeEach(() => {
  resetConnectionStoreForTests();
  resetTranscriptDisplayStoreForTests();
  resetThreadsStoreForTests();
});

afterEach(() => {
  cleanup();
  resetConnectionStoreForTests();
  resetTranscriptDisplayStoreForTests();
});

describe("DevHarness", () => {
  // Go's encoding/json renders a nil slice with no `omitempty` as JSON null,
  // not `[]` — app_threadlist.go's `var threads []appwire.Thread` is exactly
  // that: nil until something is appended, so a live hub with zero matching
  // threads genuinely sends {"data":null}, not {"data":[]}. The legacy
  // client already guards this (assets/appwire.js: `resp.data || []`); this
  // component must too, or a real "no threads yet" hub response crashes the
  // render (`null.map is not a function`) instead of showing an empty list.
  test("renders an empty list without crashing when thread/list responds with data: null", async () => {
    connectReadyFakeClient();
    const fake = connectionStore.getState().client as FakeClient;
    fake.on("thread/list", () => ({ data: null }) as unknown as { data: Thread[] });

    render(<DevHarness />);
    // Wait for the thread/list round trip (and the render it triggers) to
    // actually settle before asserting — a render crash happens on THIS
    // render, not the component's first (empty-state) one.
    await act(async () => {
      await flushUntil(() => fake.calls.some((c) => c.method === "thread/list"));
    });

    expect(screen.getByText(/connection:\s*ready/i)).toBeTruthy();
    expect(screen.queryAllByRole("button")).toHaveLength(0);
  });

  test("shows the connection state and lists threads from a scripted thread/list", async () => {
    connectReadyFakeClient();
    const fake = connectionStore.getState().client as FakeClient;
    fake.on("thread/list", () => ({ data: [testThread("ref_a"), testThread("ref_b")] }));

    render(<DevHarness />);

    expect(screen.getByText(/connection:\s*ready/i)).toBeTruthy();
    expect(await screen.findByRole("button", { name: /ref_a/ })).toBeTruthy();
    expect(screen.getByRole("button", { name: /ref_b/ })).toBeTruthy();
  });

  test("clicking a thread row calls ensureThread and shows the model JSON", async () => {
    connectReadyFakeClient();
    const fake = connectionStore.getState().client as FakeClient;
    fake.on("thread/list", () => ({ data: [testThread("ref_a")] }));
    fake.on("thread/read", () => ({ thread: testThread("ref_a") }) satisfies ThreadReadResponse);

    const user = userEvent.setup();
    render(<DevHarness />);
    const row = await screen.findByRole("button", { name: /ref_a/ });
    await user.click(row);

    expect(await screen.findByText(/"threadId":\s*"thr_ref_a"/)).toBeTruthy();
    expect(fake.calls.some((c) => c.method === "thread/read")).toBe(true);
  });

  test("an injected history/updated updates the live-updating JSON view", async () => {
    connectReadyFakeClient();
    const fake = connectionStore.getState().client as FakeClient;
    fake.on("thread/list", () => ({ data: [testThread("ref_a")] }));
    fake.on(
      "thread/read",
      () =>
        ({
          thread: testThread("ref_a", {
            turns: [
              {
                id: "turn_1",
                status: "inProgress",
                itemsView: "full",
                items: [{ type: "agentMessage", id: "item_1", turnId: "turn_1", status: "inProgress" }],
              },
            ],
            evener: { ref: "ref_a", capabilities: CAPABILITIES, queue: { revision: 0 }, activeTurnId: "turn_1" },
          }),
          bootGeneration: "1",
          epoch: 0,
          snapshot: { incarnation: "inc_a", length: 1 },
        }) satisfies ThreadReadResponse,
    );

    const user = userEvent.setup();
    render(<DevHarness />);
    const row = await screen.findByRole("button", { name: /ref_a/ });
    await user.click(row);
    await screen.findByText(/"id":\s*"item_1"/);

    act(() => {
      fake.emitNotification({
        method: "history/updated",
        params: {
          threadId: "thr_ref_a",
          ref: "ref_a",
          bootGeneration: "1",
          epoch: 0,
          snapshot: { incarnation: "inc_a", length: 2 },
          items: [
            { type: "agentMessage", id: "item_1", turnId: "turn_1", status: "inProgress", text: "hello websockets" },
          ],
        },
      });
    });

    expect(screen.getByText(/hello websockets/)).toBeTruthy();
  });

  test("a late dev bootstrap connect result cannot overwrite later ready metadata", async () => {
    const fake = new FakeClient("connecting");
    const initial: InitializeResponse = {
      ...FAKE_INITIALIZE_RESULT,
      serverInfo: { name: "initial-hub", version: "1.0.0" },
    };
    const reconnected = {
      ...initial,
      serverInfo: { name: "reconnected-hub", version: "2.0.0" },
      features: { ...initial.features, auth: true, someFutureFeature: true },
    };
    const pending = deferred<InitializeResponse>();
    fake.scriptConnect(() => {
      fake.emitReady(initial);
      return pending.promise;
    });
    fake.on("thread/list", () => ({ data: [] }));
    render(<DevHarness client={fake} />);
    await waitFor(() => expect(connectionStore.getState().serverInfo).toEqual(initial.serverInfo));

    act(() => {
      fake.emitStateChange("reconnecting");
      fake.emitReady(reconnected);
    });
    let completionPublications = 0;
    const unsubscribe = connectionStore.subscribe(() => {
      completionPublications += 1;
    });
    await act(async () => {
      pending.resolve(initial);
      await pending.promise;
    });
    unsubscribe();

    expect(connectionStore.getState().client).toBe(fake);
    expect(connectionStore.getState().state).toBe("ready");
    expect.soft(connectionStore.getState().serverInfo).toEqual(reconnected.serverInfo);
    expect.soft(connectionStore.getState().features).toEqual(reconnected.features);
    expect(completionPublications).toBe(0);
  });

  test("publishes the initialize response and refreshes transcript defaults for an injected harness client", async () => {
    const fake = new FakeClient("connecting");
    const scripted: InitializeResponse = {
      serverInfo: { name: "dev-harness-hub", version: "2.0.0" },
      protocolVersion: APPWIRE_PROTOCOL_VERSION,
      sourceId: "dev-harness-test",
      features: {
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
        transcriptDisplaySettings: true,
      },
    };
    const defaults: Readonly<Record<"desktop" | "mobile", HubTranscriptDisplayDefault>> = {
      desktop: { revision: 7, config: shippedDesktopConfig },
      mobile: { revision: 8, config: shippedMobileConfig },
    };
    fake.scriptConnect(() => {
      fake.emitReady(scripted);
      return scripted;
    });
    fake.on("thread/list", () => ({ data: [] }));
    fake.on("evener/settings/transcriptDisplay/get", () => toWireDefaults(defaults));

    render(<DevHarness client={fake} />);

    await waitFor(() => {
      expect(connectionStore.getState().serverInfo).toEqual(scripted.serverInfo);
      expect(connectionStore.getState().features).toEqual(scripted.features);
      expect(transcriptDisplayStore.getState().hubSupport).toBe("supported");
      expect(transcriptDisplayStore.getState().hub.desktop?.revision).toBe(7);
      expect(transcriptDisplayStore.getState().hub.mobile?.revision).toBe(8);
    });
    expect(fake.calls.filter((call) => call.method === "evener/settings/transcriptDisplay/get")).toHaveLength(1);
  });

  test("uses the origin-scoped token for the real bootstrap client", () => {
    vi.stubEnv("MODE", "development");
    const urls: string[] = [];
    class RecordingWebSocket {
      onopen: (() => void) | null = null;
      onmessage: ((ev: { data: unknown }) => void) | null = null;
      onclose: ((ev: { code: number }) => void) | null = null;
      onerror: (() => void) | null = null;
      constructor(url: string) {
        urls.push(url);
        queueMicrotask(() => this.onopen?.());
      }
      send(): void {}
      close(): void {}
    }
    vi.stubGlobal("WebSocket", RecordingWebSocket);
    window.localStorage.setItem("evener_hub_auth_token", "secret");
    try {
      bootstrapClient();
      expect(urls.length).toBeGreaterThan(0);
      for (const raw of urls) {
        const url = new URL(raw);
        expect(url.pathname).toBe("/rpc");
        expect(url.searchParams.get("token")).toBe("secret");
      }
    } finally {
      window.localStorage.removeItem("evener_hub_auth_token");
      vi.unstubAllGlobals();
      vi.unstubAllEnvs();
    }
  });
});

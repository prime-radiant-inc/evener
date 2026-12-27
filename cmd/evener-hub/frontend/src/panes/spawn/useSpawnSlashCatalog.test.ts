import type { SpawnSlashCatalogResponse } from "@evener/appwire-client";
import { SCOPED_HOST_READ_DEBOUNCE_MS } from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, renderHook } from "@testing-library/react";
import { useLayoutEffect } from "react";
import { afterEach, describe, expect, test, vi } from "vitest";
import {
  type SpawnSlashCatalogLoadState,
  type UseSpawnSlashCatalogArgs,
  useSpawnSlashCatalog,
} from "./useSpawnSlashCatalog";

const RESPONSE: SpawnSlashCatalogResponse = { commands: [], skills: [] };

function flush(): Promise<void> {
  return Promise.resolve();
}

describe("useSpawnSlashCatalog", () => {
  afterEach(() => {
    vi.useRealTimers();
  });

  test("loads one catalog after the declared debounce with spawn-shaped params", async () => {
    vi.useFakeTimers();
    const client = new FakeClient();
    client.on("evener/spawn/slashCatalog", (params) => {
      expect(params).toEqual({ cwd: "/repo", harness: "evener", launchOverrides: { enabledPlugins: ["a"] } });
      return { commands: [], skills: [] };
    });
    const { result } = renderHook(() =>
      useSpawnSlashCatalog({
        client,
        cwd: "/repo",
        harness: "evener",
        launchOverrides: { enabledPlugins: ["a"] },
        pluginRevision: 0,
      }),
    );
    expect(result.current.state).toEqual({ status: "loading" });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(250);
      await flush();
    });
    expect(result.current.state).toEqual({ status: "ready", response: RESPONSE });
    expect(client.calls.filter((call) => call.method === "evener/spawn/slashCatalog")).toHaveLength(1);
  });

  test("enabled=false reports ready-empty with no request", async () => {
    vi.useFakeTimers();
    const client = new FakeClient();
    client.on("evener/spawn/slashCatalog", () => RESPONSE);
    const { result } = renderHook(() =>
      useSpawnSlashCatalog({
        client,
        cwd: "/repo",
        harness: "external",
        launchOverrides: {},
        pluginRevision: 0,
        enabled: false,
      }),
    );
    expect(result.current.state).toEqual({ status: "ready", response: { commands: [], skills: [] } });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(500);
      await flush();
    });
    expect(client.calls.filter((call) => call.method === "evener/spawn/slashCatalog")).toHaveLength(0);
    expect(result.current.state).toEqual({ status: "ready", response: { commands: [], skills: [] } });
  });

  // Observe committed consumer effects, not just renderHook's final result:
  // a passive reset can otherwise hide the first render's stale authority.
  // SpawnForm stays mounted across draft switches, so the previous draft's
  // ready catalog must never be exposed during that first render (the same
  // defect class usePluginPreview's render-time guard fixed).
  test.each(["cwd", "overrides", "disabled", "client"] as const)(
    "revokes ready authority on the first consumer render after %s changes",
    async (change) => {
      vi.useFakeTimers();
      const client = new FakeClient();
      const responseA: SpawnSlashCatalogResponse = {
        commands: [{ name: "stale-a", source: "test" }],
        skills: [],
      };
      client.on("evener/spawn/slashCatalog", () => responseA);
      const initialProps: UseSpawnSlashCatalogArgs = {
        client,
        cwd: "/a",
        harness: "evener",
        launchOverrides: {},
        pluginRevision: 0,
      };
      const observed: SpawnSlashCatalogLoadState[] = [];
      const { result, rerender } = renderHook(
        (args: UseSpawnSlashCatalogArgs) => {
          const catalog = useSpawnSlashCatalog(args);
          useLayoutEffect(() => {
            observed.push(catalog.state);
          });
          return catalog;
        },
        { initialProps },
      );
      await act(async () => {
        await vi.advanceTimersByTimeAsync(250);
        await flush();
      });
      expect(result.current.state).toEqual({ status: "ready", response: responseA });
      observed.length = 0;

      rerender({
        ...initialProps,
        ...(change === "cwd" ? { cwd: "/b" } : {}),
        ...(change === "overrides" ? { launchOverrides: { enabledPlugins: ["b"] } } : {}),
        ...(change === "disabled" ? { enabled: false } : {}),
        ...(change === "client" ? { client: new FakeClient() } : {}),
      });

      const expected: SpawnSlashCatalogLoadState =
        change === "cwd" || change === "client"
          ? { status: "loading" }
          : change === "overrides"
            ? { status: "loading", response: responseA }
            : { status: "ready", response: { commands: [], skills: [] } };
      expect(observed.length).toBeGreaterThan(0);
      for (const state of observed) {
        expect(state).toEqual(expected);
      }
    },
  );

  test.each([
    { change: "harness", update: { harness: "external" }, params: { cwd: "/repo", harness: "external" } },
    {
      change: "overrides",
      update: { launchOverrides: { enabledPlugins: ["b"] } },
      params: { cwd: "/repo", harness: "evener", launchOverrides: { enabledPlugins: ["b"] } },
    },
    { change: "plugin revision", update: { pluginRevision: 1 }, params: { cwd: "/repo", harness: "evener" } },
  ])("a $change change starts a new catalog request", async ({ update, params }) => {
    vi.useFakeTimers();
    const client = new FakeClient();
    client.on("evener/spawn/slashCatalog", () => RESPONSE);
    const initialProps: UseSpawnSlashCatalogArgs = {
      client,
      cwd: "/repo",
      harness: "evener",
      launchOverrides: {},
      pluginRevision: 0,
    };
    const { rerender } = renderHook((args: UseSpawnSlashCatalogArgs) => useSpawnSlashCatalog(args), {
      initialProps,
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(SCOPED_HOST_READ_DEBOUNCE_MS);
      await flush();
    });
    expect(client.calls.map((call) => call.params)).toEqual([{ cwd: "/repo", harness: "evener" }]);
    rerender({ ...initialProps, ...update });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(SCOPED_HOST_READ_DEBOUNCE_MS);
      await flush();
    });
    expect(client.calls.map((call) => call.params)).toEqual([{ cwd: "/repo", harness: "evener" }, params]);
  });

  test("omits empty harness and launchOverrides but always sends cwd", async () => {
    vi.useFakeTimers();
    const client = new FakeClient();
    client.on("evener/spawn/slashCatalog", (params) => {
      expect(params).toEqual({ cwd: "" });
      return RESPONSE;
    });
    const { result } = renderHook(() =>
      useSpawnSlashCatalog({
        client,
        cwd: "",
        harness: "",
        launchOverrides: {},
        pluginRevision: 0,
      }),
    );
    await act(async () => {
      await vi.advanceTimersByTimeAsync(250);
      await flush();
    });
    expect(result.current.state).toEqual({ status: "ready", response: RESPONSE });
    expect(client.calls.filter((call) => call.method === "evener/spawn/slashCatalog")).toHaveLength(1);
  });

  test("drops a late response from a replaced client", async () => {
    vi.useFakeTimers();
    const clientA = new FakeClient();
    const clientB = new FakeClient();
    let resolveA!: (response: SpawnSlashCatalogResponse) => void;
    clientA.on("evener/spawn/slashCatalog", () => new Promise((done) => (resolveA = done)));
    clientB.on("evener/spawn/slashCatalog", () => RESPONSE);
    const { result, rerender } = renderHook(
      ({ client }: { client: FakeClient }) =>
        useSpawnSlashCatalog({ client, cwd: "/repo", harness: "evener", launchOverrides: {}, pluginRevision: 0 }),
      { initialProps: { client: clientA } },
    );
    // Fire A's request, then swap the client before it resolves.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(250);
    });
    expect(clientA.calls.filter((call) => call.method === "evener/spawn/slashCatalog")).toHaveLength(1);
    rerender({ client: clientB });
    await act(async () => {
      resolveA({
        commands: [{ name: "stale-client", source: "test" }],
        skills: [],
      });
      await flush();
    });
    // A's late response commits nothing; B's request serves the state.
    expect(result.current.state.status).not.toBe("ready");
    await act(async () => {
      await vi.advanceTimersByTimeAsync(250);
      await flush();
    });
    expect(result.current.state).toEqual({ status: "ready", response: RESPONSE });
  });

  // Component 07b: the slash catalog is host-dependent, so a remote selection
  // resolves it through evener/host/request on the selected host.
  test("resolves the catalog on the selected remote host through the proxy", async () => {
    vi.useFakeTimers();
    const client = new FakeClient();
    client.on("evener/host/request", (params) => {
      expect(params).toEqual({ host: "buildbox", method: "evener/spawn/slashCatalog", params: { cwd: "/repo" } });
      return { commands: [], skills: [] };
    });
    const { result } = renderHook(() =>
      useSpawnSlashCatalog({ client, cwd: "/repo", host: "buildbox", launchOverrides: {}, pluginRevision: 0 }),
    );
    await act(async () => {
      await vi.advanceTimersByTimeAsync(SCOPED_HOST_READ_DEBOUNCE_MS);
      await flush();
    });
    expect(result.current.state).toEqual({ status: "ready", response: RESPONSE });
    expect(client.calls.map((call) => call.method)).toEqual(["evener/host/request"]);
  });
});

import type { SpawnSlashCatalogResponse } from "@evener/appwire-client";
import { SCOPED_HOST_READ_DEBOUNCE_MS } from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, renderHook } from "@testing-library/react";
import { afterEach, describe, expect, test, vi } from "vitest";
import { type UseSpawnSlashCatalogArgs, useSpawnSlashCatalog } from "./useSpawnSlashCatalog";

const RESPONSE: SpawnSlashCatalogResponse = { commands: [], skills: [] };

// Core debounce, authority-revocation, caching, and stale-answer rules live in
// appwire-client/typescript/scopedHostRead.test.ts (and the React render-time
// binding is pinned in usePluginPreview.test.tsx). Keep this suite focused on
// useSpawnSlashCatalog's input key, disabled state, and param shaping.
describe("useSpawnSlashCatalog", () => {
  afterEach(() => {
    vi.useRealTimers();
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
    expect(result.current.state).toEqual({ status: "ready", response: RESPONSE });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(SCOPED_HOST_READ_DEBOUNCE_MS * 2);
    });
    expect(client.calls).toHaveLength(0);
    expect(result.current.state).toEqual({ status: "ready", response: RESPONSE });
  });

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
    });
    expect(client.calls.map((call) => call.params)).toEqual([{ cwd: "/repo", harness: "evener" }]);
    rerender({ ...initialProps, ...update });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(SCOPED_HOST_READ_DEBOUNCE_MS);
    });
    expect(client.calls.map((call) => call.params)).toEqual([{ cwd: "/repo", harness: "evener" }, params]);
  });

  test.each([
    {
      label: "local with non-empty options",
      args: { cwd: "/repo", harness: "evener", launchOverrides: { enabledPlugins: ["a"] } },
      method: "evener/spawn/slashCatalog" as const,
      expectedParams: { cwd: "/repo", harness: "evener", launchOverrides: { enabledPlugins: ["a"] } },
    },
    {
      label: "empty harness and launchOverrides",
      args: { cwd: "", harness: "", launchOverrides: {} },
      method: "evener/spawn/slashCatalog" as const,
      expectedParams: { cwd: "" },
    },
    {
      label: "remote host through the proxy",
      args: { cwd: "/repo", host: "buildbox", launchOverrides: {} },
      method: "evener/host/request" as const,
      expectedParams: { host: "buildbox", method: "evener/spawn/slashCatalog", params: { cwd: "/repo" } },
    },
  ])("shapes request params for $label", async ({ args, method, expectedParams }) => {
    vi.useFakeTimers();
    const client = new FakeClient();
    client.on(method, (params) => {
      expect(params).toEqual(expectedParams);
      return RESPONSE;
    });
    const { result } = renderHook(() => useSpawnSlashCatalog({ client, pluginRevision: 0, ...args }));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(SCOPED_HOST_READ_DEBOUNCE_MS);
    });
    expect(result.current.state).toEqual({ status: "ready", response: RESPONSE });
    expect(client.calls.map((call) => call.method)).toEqual([method]);
  });
});

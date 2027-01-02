import type { PluginPreviewResponse } from "@evener/appwire-client";
import {
  type PluginPreviewLoadState,
  type PluginPreviewReadArgs,
  SCOPED_HOST_READ_DEBOUNCE_MS,
} from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, renderHook } from "@testing-library/react";
import { useLayoutEffect } from "react";
import { afterEach, describe, expect, test, vi } from "vitest";
import { usePluginPreview } from "./usePluginPreview";

const RESPONSE: PluginPreviewResponse = { plugins: [] };

// Core debounce, cancellation, caching, error-retention, and stale-answer rules
// are covered by appwire-client/typescript/scopedHostRead.test.ts (plus
// pluginPreviewReadInputs). Keep this suite focused on the React hook binding
// and host routing contract.
describe("usePluginPreview", () => {
  afterEach(() => {
    vi.useRealTimers();
  });

  // Observe committed consumer effects rather than renderHook's final result:
  // a passive reset would expose the previous scope's ready authority on the
  // first render after props change.
  test.each([
    { change: "cwd", update: { cwd: "/b" }, expected: { status: "loading" } },
    {
      change: "overrides",
      update: { launchOverrides: { enabledPlugins: ["b"] } },
      expected: { status: "loading", response: RESPONSE },
    },
  ])("revokes ready authority on the first consumer render after $change changes", async ({ update, expected }) => {
    vi.useFakeTimers();
    const client = new FakeClient();
    client.on("evener/plugin/preview", () => RESPONSE);
    const initialProps: PluginPreviewReadArgs = { client, cwd: "/a", launchOverrides: {}, pluginRevision: 0 };
    const observed: PluginPreviewLoadState[] = [];
    const { result, rerender } = renderHook(
      (args: PluginPreviewReadArgs) => {
        const preview = usePluginPreview(args);
        useLayoutEffect(() => {
          observed.push(preview.state);
        });
        return preview;
      },
      { initialProps },
    );
    await act(async () => {
      await vi.advanceTimersByTimeAsync(SCOPED_HOST_READ_DEBOUNCE_MS);
    });
    expect(result.current.state).toEqual({ status: "ready", response: RESPONSE });
    observed.length = 0;

    rerender({ ...initialProps, ...update });
    expect(observed.length).toBeGreaterThan(0);
    for (const state of observed) {
      expect(state).toEqual(expected);
    }
  });

  test.each([
    {
      label: "local",
      host: undefined,
      method: "evener/plugin/preview" as const,
      launchOverrides: { enabledPlugins: ["a"] },
      expectedParams: { cwd: "/repo", launchOverrides: { enabledPlugins: ["a"] } },
    },
    {
      label: "remote",
      host: "buildbox",
      method: "evener/host/request" as const,
      launchOverrides: {},
      expectedParams: { host: "buildbox", method: "evener/plugin/preview", params: { cwd: "/repo" } },
    },
  ])(
    "routes the $label preview request after the declared debounce",
    async ({ host, method, launchOverrides, expectedParams }) => {
      vi.useFakeTimers();
      const client = new FakeClient();
      client.on(method, (params) => {
        expect(params).toEqual(expectedParams);
        return RESPONSE;
      });
      const { result } = renderHook(() =>
        usePluginPreview({ client, cwd: "/repo", ...(host ? { host } : {}), launchOverrides, pluginRevision: 0 }),
      );
      expect(result.current.state).toEqual({ status: "loading" });
      await act(async () => {
        await vi.advanceTimersByTimeAsync(SCOPED_HOST_READ_DEBOUNCE_MS);
      });
      expect(result.current.state).toEqual({ status: "ready", response: RESPONSE });
      expect(client.calls.map((call) => call.method)).toEqual([method]);
    },
  );
});

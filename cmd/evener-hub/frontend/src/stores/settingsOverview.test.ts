import { friendlyErrorMessage, type SettingsOverviewResponse } from "@evener/appwire-client";
import { deferred } from "@evener/appwire-client/testing/deferred";
import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, test, vi } from "vitest";
import { connectReadyFakeClient } from "../testing/connectionTestUtils";
import { connectionStore, resetConnectionStoreForTests } from "./connection";
import {
  resetSettingsOverviewStoreForTests,
  settingsOverviewStore,
  useRosterOverview,
  useSettingsOverviewStore,
} from "./settingsOverview";

const SAMPLE_RESPONSE: SettingsOverviewResponse = {
  hub: {
    version: "1.2.3",
    listenAddr: "127.0.0.1:9180",
    runDir: "/tmp/run",
    daemonIdleTimeoutMillis: 3600000,
  },
  storage: { stateDir: "/home/user/.evener" },
  agents: [{ name: "default" }],
};

beforeEach(() => {
  resetConnectionStoreForTests();
  resetSettingsOverviewStoreForTests();
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("initial state", () => {
  test("data/error start null, loading starts false", () => {
    const state = settingsOverviewStore.getState();
    expect(state.data).toBeNull();
    expect(state.loading).toBe(false);
    expect(state.error).toBeNull();
  });
});

describe("fetch", () => {
  test("requests evener/settings/overview with empty params and stores the result", async () => {
    const fake = connectReadyFakeClient();
    fake.on("evener/settings/overview", () => SAMPLE_RESPONSE);

    await settingsOverviewStore.getState().fetch();

    expect(fake.calls).toEqual([{ method: "evener/settings/overview", params: {} }]);
    const state = settingsOverviewStore.getState();
    expect(state.data).toEqual(SAMPLE_RESPONSE);
    expect(state.loading).toBe(false);
    expect(state.error).toBeNull();
  });

  test("sets loading true while the request is in flight", async () => {
    const fake = connectReadyFakeClient();
    let resolveRequest: (() => void) | undefined;
    fake.on(
      "evener/settings/overview",
      () =>
        new Promise<SettingsOverviewResponse>((resolve) => {
          resolveRequest = () => resolve(SAMPLE_RESPONSE);
        }),
    );

    const pending = settingsOverviewStore.getState().fetch();
    await Promise.resolve(); // let the request handler actually be invoked
    expect(settingsOverviewStore.getState().loading).toBe(true);

    resolveRequest?.();
    await pending;
    expect(settingsOverviewStore.getState().loading).toBe(false);
  });

  test("caches: a second call after a successful load does not re-request", async () => {
    const fake = connectReadyFakeClient();
    fake.on("evener/settings/overview", () => SAMPLE_RESPONSE);

    await settingsOverviewStore.getState().fetch();
    await settingsOverviewStore.getState().fetch();

    expect(fake.calls).toHaveLength(1);
  });

  test("concurrent calls before the first resolves share one in-flight request", async () => {
    const fake = connectReadyFakeClient();
    let resolveCount = 0;
    fake.on("evener/settings/overview", () => {
      resolveCount += 1;
      return SAMPLE_RESPONSE;
    });

    await Promise.all([settingsOverviewStore.getState().fetch(), settingsOverviewStore.getState().fetch()]);

    expect(fake.calls).toHaveLength(1);
    expect(resolveCount).toBe(1);
  });

  test("a failed fetch leaves data null and populates error", async () => {
    const fake = connectReadyFakeClient();
    fake.on("evener/settings/overview", () => {
      throw new Error("boom");
    });

    await settingsOverviewStore.getState().fetch();

    const state = settingsOverviewStore.getState();
    expect(state.data).toBeNull();
    expect(state.loading).toBe(false);
    expect(state.error).toBe(friendlyErrorMessage(new Error("boom")));
  });

  test("a subsequent fetch after a failure retries (failure is not cached)", async () => {
    const fake = connectReadyFakeClient();
    fake.on("evener/settings/overview", () => {
      throw new Error("boom");
    });
    await settingsOverviewStore.getState().fetch();
    expect(settingsOverviewStore.getState().error).toBe(friendlyErrorMessage(new Error("boom")));

    fake.on("evener/settings/overview", () => SAMPLE_RESPONSE);
    await settingsOverviewStore.getState().fetch();

    expect(fake.calls).toHaveLength(2);
    expect(settingsOverviewStore.getState().data).toEqual(SAMPLE_RESPONSE);
    expect(settingsOverviewStore.getState().error).toBeNull();
  });

  test("rejects with the shared port's labelled error (not a throw) when no client is connected yet", async () => {
    await settingsOverviewStore.getState().fetch();
    const state = settingsOverviewStore.getState();
    expect(state.data).toBeNull();
    expect(state.error).toBe(
      friendlyErrorMessage(
        new Error("settingsOverview store: no client connected; call connectionStore.getState().connect(client) first"),
      ),
    );
  });
});

describe("refresh", () => {
  test("always issues a fresh request even when data is already cached", async () => {
    const fake = connectReadyFakeClient();
    fake.on("evener/settings/overview", () => SAMPLE_RESPONSE);
    await settingsOverviewStore.getState().fetch();
    expect(fake.calls).toHaveLength(1);

    await settingsOverviewStore.getState().refresh();
    expect(fake.calls).toHaveLength(2);
  });

  test("credential changes during the first overview read coalesce into one fresh speech availability check", async () => {
    const fake = connectReadyFakeClient();
    const first = deferred<SettingsOverviewResponse>();
    const speech = { revision: 1, provider: "local", model: "speech-01", available: true };
    let reads = 0;
    fake.on("evener/settings/overview", () => {
      if (++reads === 1) return first.promise;
      return { hub: { daemonIdleTimeoutMillis: 0, speech: { ...speech, available: false } } };
    });
    const pending = settingsOverviewStore.getState().fetch();
    fake.emitNotification({ method: "evener/auth/updated", params: {} });
    fake.emitNotification({ method: "evener/auth/updated", params: {} });
    first.resolve({ hub: { daemonIdleTimeoutMillis: 0, speech } });
    await pending;
    await waitFor(() => expect(settingsOverviewStore.getState().data?.hub?.speech?.available).toBe(false));
    expect(reads).toBe(2);
  });

  test("a failed refresh preserves the previously loaded data and surfaces the error", async () => {
    const fake = connectReadyFakeClient();
    fake.on("evener/settings/overview", () => SAMPLE_RESPONSE);
    await settingsOverviewStore.getState().fetch();

    fake.on("evener/settings/overview", () => {
      throw new Error("network down");
    });
    await settingsOverviewStore.getState().refresh();

    const state = settingsOverviewStore.getState();
    expect(state.data).toEqual(SAMPLE_RESPONSE); // stale data kept, not blanked
    expect(state.error).toBe(friendlyErrorMessage(new Error("network down")));
  });
});

describe("useSettingsOverviewStore hook", () => {
  test("reflects store state and re-renders on change", async () => {
    const fake = connectReadyFakeClient();
    fake.on("evener/settings/overview", () => SAMPLE_RESPONSE);

    const { result } = renderHook(() => useSettingsOverviewStore((s) => s.data));
    expect(result.current).toBeNull();

    await act(async () => {
      await settingsOverviewStore.getState().fetch();
    });
    expect(result.current).toEqual(SAMPLE_RESPONSE);
  });

  test("called with no selector returns the whole state", () => {
    const { result } = renderHook(() => useSettingsOverviewStore());
    expect(result.current.data).toBeNull();
    expect(result.current.loading).toBe(false);
  });
});

test("open agent roster refreshes on recovery but ignores same-ready publications", async () => {
  const fake = connectReadyFakeClient();
  let name = "old";
  fake.on("evener/settings/overview", () => ({ agents: [{ name }] }));
  renderHook(() => useRosterOverview(settingsOverviewStore.getState().fetch, true));
  await waitFor(() => expect(settingsOverviewStore.getState().data?.agents?.[0]?.name).toBe("old"));
  name = "updated";
  connectionStore.setState({ state: "ready" });
  expect(fake.calls).toHaveLength(1);
  connectionStore.setState({ state: "reconnecting" });
  connectionStore.setState({ state: "ready" });
  await waitFor(() => expect(settingsOverviewStore.getState().data?.agents?.[0]?.name).toBe("updated"));
  expect(fake.calls).toHaveLength(2);
});

test("the roster that was closed during a reconnect refreshes on next open only", async () => {
  const fake = connectReadyFakeClient();
  fake.on("evener/settings/overview", () => SAMPLE_RESPONSE);
  await settingsOverviewStore.getState().fetch();
  connectionStore.setState({ state: "reconnecting" });
  connectionStore.setState({ state: "ready" });
  expect(fake.calls).toHaveLength(1);
  renderHook(() => useRosterOverview(settingsOverviewStore.getState().fetch, true));
  await waitFor(() => expect(fake.calls).toHaveLength(2));
});

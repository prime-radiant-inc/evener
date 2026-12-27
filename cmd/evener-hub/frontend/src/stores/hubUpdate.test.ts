import type { UpdateCheckResponse } from "@evener/appwire-client";
import { act } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, test, vi } from "vitest";
import { connectReadyFakeClient } from "../testing/connectionTestUtils";
import { resetConnectionStoreForTests } from "./connection";
import {
  APPLY_TIMEOUT_MS,
  hubUpdateStore,
  RESTART_POLL_MS,
  RESTART_TIMEOUT_MS,
  resetHubUpdateStoreForTests,
} from "./hubUpdate";
import { resetThreadsStoreForTests } from "./threads";

const UP_TO_DATE: UpdateCheckResponse = {
  channel: "snapshot",
  buildChannel: "snapshot",
  currentVersion: "be70029",
  currentCommit: "be70029",
  latestTag: "snapshot",
  latestCommit: "be7002918fdc60dbdeab71d9dd17e00d3d006c56",
  updateAvailable: false,
  applicable: true,
  onDiskCommit: "be70029",
  installAvailable: false,
  restartPending: false,
  startedAt: "2026-10-21T12:00:00Z",
  restartSupported: true,
  installTargetMatchesLaunch: true,
};

function healthFetch(versions: string[]): typeof fetch {
  let i = 0;
  return vi.fn(async () => {
    const version = versions[Math.min(i, versions.length - 1)];
    i += 1;
    if (version === "DOWN") throw new TypeError("Failed to fetch");
    return new Response(JSON.stringify({ version }), { status: 200 });
  }) as unknown as typeof fetch;
}

function healthIdentityFetch(identities: { version: string; started_at: string }[]): typeof fetch {
  let i = 0;
  return vi.fn(async () => {
    const identity = identities[Math.min(i, identities.length - 1)];
    i += 1;
    return new Response(JSON.stringify(identity), { status: 200 });
  }) as unknown as typeof fetch;
}

beforeEach(() => {
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  resetHubUpdateStoreForTests();
});

afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
});

describe("runCheck", () => {
  test("requests evener/update/check with the selected channel and stores the result", async () => {
    const fake = connectReadyFakeClient();
    fake.on("evener/update/check", () => UP_TO_DATE);
    hubUpdateStore.getState().setChannel("snapshot");

    await act(() => hubUpdateStore.getState().runCheck());

    expect(fake.calls).toEqual([{ method: "evener/update/check", params: { channel: "snapshot" } }]);
    const state = hubUpdateStore.getState();
    expect(state.check).toEqual(UP_TO_DATE);
    expect(state.checking).toBe(false);
    expect(state.checkError).toBeNull();
  });
});

describe("apply", () => {
  test("requests evener/update/apply, then polls /api/health until the version changes and reloads", async () => {
    vi.useFakeTimers();
    const reload = vi.fn();
    const fetchImpl = healthFetch(["be70029", "DOWN", "DOWN", "3b1c5f8"]);
    resetHubUpdateStoreForTests({ fetchImpl, reload });
    const fake = connectReadyFakeClient();
    fake.on("evener/update/check", () => ({ ...UP_TO_DATE, updateAvailable: true, latestCommit: "3b1c5f8aaaa" }));
    fake.on("evener/update/apply", () => ({
      release: "snapshot",
      channel: "snapshot",
      installed: ["/x/evener", "/x/evener-dev"],
      restarting: true,
    }));
    hubUpdateStore.getState().setChannel("snapshot");
    await act(() => hubUpdateStore.getState().runCheck());

    act(() => {
      void hubUpdateStore.getState().apply();
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(0);
    });

    expect(fake.calls[1]).toEqual({
      method: "evener/update/apply",
      params: { channel: "snapshot" },
      // The hub may synchronously download + verify for up to five minutes
      // (selfupdate.defaultUpgradeTimeout); the generic 30s client timeout
      // would report a slow-but-valid download as failed and never start
      // the restart poll, so apply carries its own longer deadline.
      opts: { timeoutMs: APPLY_TIMEOUT_MS },
    });
    expect(APPLY_TIMEOUT_MS).toBeGreaterThan(5 * 60_000);
    expect(hubUpdateStore.getState().restarting).toBe(true);
    expect(hubUpdateStore.getState().applying).toBe(false);

    await act(async () => {
      await vi.advanceTimersByTimeAsync(RESTART_POLL_MS * 4);
    });

    expect(reload).toHaveBeenCalledTimes(1);
    expect(hubUpdateStore.getState().restartTimedOut).toBe(false);
    // The poll has to see the NEW hub, so it must never be answered from a cache,
    // and every attempt carries a deadline so a hung fetch cannot outlive the timeout.
    for (const call of (fetchImpl as unknown as ReturnType<typeof vi.fn>).mock.calls) {
      expect(call[0]).toBe("/api/health");
      expect(call[1]).toMatchObject({ credentials: "same-origin", cache: "no-store" });
      expect(call[1].signal).toBeInstanceOf(AbortSignal);
    }
  });

  test("gives up after RESTART_TIMEOUT_MS when the version never changes", async () => {
    vi.useFakeTimers();
    const reload = vi.fn();
    resetHubUpdateStoreForTests({ fetchImpl: healthFetch(["be70029"]), reload });
    const fake = connectReadyFakeClient();
    fake.on("evener/update/check", () => ({ ...UP_TO_DATE, updateAvailable: true }));
    fake.on("evener/update/apply", () => ({
      release: "snapshot",
      channel: "snapshot",
      installed: ["/x/evener"],
      restarting: true,
    }));
    await act(() => hubUpdateStore.getState().runCheck());
    act(() => {
      void hubUpdateStore.getState().apply();
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(0);
    });

    await act(async () => {
      await vi.advanceTimersByTimeAsync(RESTART_TIMEOUT_MS + RESTART_POLL_MS);
    });

    expect(reload).not.toHaveBeenCalled();
    expect(hubUpdateStore.getState().restarting).toBe(false);
    expect(hubUpdateStore.getState().restartTimedOut).toBe(true);
  });

  test("aborts a hung health fetch and still times out", async () => {
    vi.useFakeTimers();
    const reload = vi.fn();
    const signals: AbortSignal[] = [];
    // Never settles on its own; only the store's own deadline can end it.
    const fetchImpl = vi.fn((_input: RequestInfo | URL, init?: RequestInit) => {
      const signal = init?.signal;
      if (signal) signals.push(signal);
      return new Promise<Response>((_resolve, reject) => {
        signal?.addEventListener("abort", () => reject(new Error("aborted")));
      });
    }) as unknown as typeof fetch;
    resetHubUpdateStoreForTests({ fetchImpl, reload });
    const fake = connectReadyFakeClient();
    fake.on("evener/update/check", () => ({ ...UP_TO_DATE, updateAvailable: true }));
    fake.on("evener/update/apply", () => ({
      release: "snapshot",
      channel: "snapshot",
      installed: ["/x/evener"],
      restarting: true,
    }));
    await act(() => hubUpdateStore.getState().runCheck());
    act(() => {
      void hubUpdateStore.getState().apply();
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(0);
    });

    await act(async () => {
      await vi.advanceTimersByTimeAsync(RESTART_TIMEOUT_MS + RESTART_POLL_MS);
    });

    expect(signals.length).toBeGreaterThan(0);
    expect(signals.every((signal) => signal.aborted)).toBe(true);
    expect(reload).not.toHaveBeenCalled();
    expect(hubUpdateStore.getState().restartTimedOut).toBe(true);
  });
});

describe("restart", () => {
  test("polls started_at, so a same-version restart still reloads", async () => {
    vi.useFakeTimers();
    const reload = vi.fn();
    const fetchImpl = healthIdentityFetch([
      { version: "be70029", started_at: "2026-10-21T12:00:00Z" },
      { version: "be70029", started_at: "2026-10-21T12:00:01Z" },
    ]);
    resetHubUpdateStoreForTests({ fetchImpl, reload });
    const fake = connectReadyFakeClient();
    fake.on("evener/update/check", () => ({
      ...UP_TO_DATE,
      updateAvailable: true,
      startedAt: "2026-10-21T12:00:00Z",
      restartSupported: true,
      installTargetMatchesLaunch: true,
    }));
    fake.on("evener/hub/restart", () => ({
      restarting: true,
      incarnation: "2026-10-21T12:00:00Z",
      currentVersion: "be70029",
      targetVersion: "be70029",
    }));
    hubUpdateStore.getState().setChannel("snapshot");
    await act(() => hubUpdateStore.getState().runCheck());

    let restarting: Promise<void>;
    act(() => {
      restarting = hubUpdateStore.getState().restart();
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(0);
    });
    expect(hubUpdateStore.getState().restarting).toBe(true);

    await act(async () => {
      await vi.advanceTimersByTimeAsync(RESTART_POLL_MS);
      await restarting!;
    });
    expect(reload).toHaveBeenCalledTimes(1);
    expect(hubUpdateStore.getState().restartTimedOut).toBe(false);
  });

  test("installAndRestart installs, restarts, and reloads when the new hub incarnation comes up", async () => {
    vi.useFakeTimers();
    const reload = vi.fn();
    const fetchImpl = healthIdentityFetch([
      { version: "3b1c5f8", started_at: "2026-10-21T12:00:00Z" },
      { version: "be70029", started_at: "2026-10-21T12:00:05Z" },
    ]);
    resetHubUpdateStoreForTests({ fetchImpl, reload });
    const fake = connectReadyFakeClient();
    fake.on("evener/update/check", () => ({
      ...UP_TO_DATE,
      updateAvailable: true,
      installAvailable: true,
      startedAt: "2026-10-21T12:00:00Z",
      restartSupported: true,
      installTargetMatchesLaunch: true,
    }));
    fake.on("evener/upgrade", () => ({
      release: "snapshot",
      channel: "snapshot",
      url: "https://github.com/prime-radiant-inc/evener/releases/tag/snapshot",
      archive: "evener.tar.gz",
      prefix: "/tmp",
      binDir: "/tmp/bin",
      shareBinDir: "/tmp/share/evener/bin",
      installed: ["/tmp/share/evener/bin/evener"],
      restartMessage: "restart to apply",
    }));
    fake.on("evener/hub/restart", () => ({
      restarting: true,
      incarnation: "2026-10-21T12:00:00Z",
      currentVersion: "3b1c5f8",
      targetVersion: "be70029",
    }));
    hubUpdateStore.getState().setChannel("snapshot");
    await act(() => hubUpdateStore.getState().runCheck());

    let updating: Promise<void>;
    act(() => {
      updating = hubUpdateStore.getState().installAndRestart();
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(0);
    });
    expect(hubUpdateStore.getState().restarting).toBe(true);

    await act(async () => {
      await vi.advanceTimersByTimeAsync(RESTART_POLL_MS);
      await updating!;
    });
    expect(fake.calls.map((c) => c.method)).toEqual(["evener/update/check", "evener/upgrade", "evener/hub/restart"]);
    expect(reload).toHaveBeenCalledTimes(1);
  });
});

import type { ScheduleJobView, ScheduleListResponse, ScheduleRun } from "@evener/appwire-client";
import { RequestTimeoutError, WireError } from "@evener/appwire-client";
import { callsTo, FakeClient, gateSettlements } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, test } from "vitest";
import { connectionStore, resetConnectionStoreForTests } from "../../stores/connection";
import { useSchedules } from "./useSchedules";

function makeJob(overrides: Partial<ScheduleJobView> = {}): ScheduleJobView {
  return {
    id: "morning",
    name: "Morning PR review",
    enabled: true,
    cron: "30 8 * * MON-FRI",
    timezone: "America/Los_Angeles",
    session: "sticky",
    model: "anthropic/claude-sonnet-4-5",
    cwd: "/home/jesse/git/repo",
    prompt: "Review pull requests opened since the last run.",
    grace: "6h",
    maxRun: "45m",
    keepRuns: 20,
    createdBy: "file",
    ...overrides,
  };
}

let client: FakeClient;

beforeEach(() => {
  resetConnectionStoreForTests();
  client = new FakeClient("ready");
  connectionStore.getState().connect(client);
});

afterEach(() => {
  cleanup();
  resetConnectionStoreForTests();
});

test("issues evener/hub/schedule/list once on mount and exposes jobs, warnings, and schedulesDir", async () => {
  const response: ScheduleListResponse = {
    jobs: [makeJob({ id: "morning", name: "Morning review" })],
    warnings: ["/var/lib/evener/schedules/broken.toml: invalid cron"],
    schedulesDir: "/var/lib/evener/schedules",
  };
  client.on("evener/hub/schedule/list", () => response);

  const { result } = renderHook(() => useSchedules());

  expect(result.current.state.status).toBe("loading");

  await waitFor(() => expect(result.current.state.status).toBe("ready"));
  expect(callsTo(client, "evener/hub/schedule/list")).toBe(1);
  expect(client.calls[0]?.params).toEqual({});
  expect(result.current.state.jobs).toEqual(response.jobs);
  expect(result.current.state.warnings).toEqual(response.warnings);
  expect(result.current.state.schedulesDir).toBe(response.schedulesDir);
});

test("yields status error on failure and re-issues list when refresh() is called", async () => {
  let attempt = 0;
  const recovered: ScheduleListResponse = {
    jobs: [makeJob({ id: "nightly", name: "Nightly check" })],
    warnings: [],
    schedulesDir: "/srv/evener/schedules",
  };
  client.on("evener/hub/schedule/list", () => {
    attempt += 1;
    if (attempt === 1) throw new Error("hub unavailable");
    return recovered;
  });

  const { result } = renderHook(() => useSchedules());

  await waitFor(() => expect(result.current.state.status).toBe("error"));
  expect(callsTo(client, "evener/hub/schedule/list")).toBe(1);

  act(() => {
    result.current.refresh();
  });

  await waitFor(() => expect(result.current.state.status).toBe("ready"));
  expect(callsTo(client, "evener/hub/schedule/list")).toBe(2);
  expect(result.current.state.jobs).toEqual(recovered.jobs);
  expect(result.current.state.schedulesDir).toBe("/srv/evener/schedules");
});

test("ignores superseded responses when refresh() settles out of order", async () => {
  const settlements = gateSettlements(client, "evener/hub/schedule/list");

  const { result } = renderHook(() => useSchedules());
  await waitFor(() => expect(settlements).toHaveLength(1));

  act(() => {
    result.current.refresh();
  });
  await waitFor(() => expect(settlements).toHaveLength(2));

  act(() => {
    settlements[1]?.resolve({
      jobs: [makeJob({ id: "newer", name: "Newer job" })],
      warnings: [],
      schedulesDir: "/schedules/new",
    } satisfies ScheduleListResponse);
  });
  await waitFor(() => expect(result.current.state.status).toBe("ready"));

  act(() => {
    settlements[0]?.resolve({
      jobs: [makeJob({ id: "stale", name: "Stale job" })],
      warnings: ["stale warning"],
      schedulesDir: "/schedules/stale",
    } satisfies ScheduleListResponse);
  });
  await Promise.resolve();

  expect(result.current.state.jobs.map((job) => job.id)).toEqual(["newer"]);
  expect(result.current.state.warnings).toEqual([]);
  expect(result.current.state.schedulesDir).toBe("/schedules/new");
});

test("waits for a connecting client to become ready before issuing the initial list request", async () => {
  const connecting = new FakeClient("connecting");
  connecting.on("evener/hub/schedule/list", () => ({
    jobs: [makeJob({ id: "after-ready", name: "After ready" })],
    warnings: [],
    schedulesDir: "/ready/schedules",
  }));
  connectionStore.getState().connect(connecting);

  const { result } = renderHook(() => useSchedules());
  await Promise.resolve();

  expect(callsTo(connecting, "evener/hub/schedule/list")).toBe(0);
  expect(result.current.state.status).toBe("loading");

  act(() => {
    connecting.emitReady();
  });

  await waitFor(() => expect(result.current.state.status).toBe("ready"));
  expect(callsTo(connecting, "evener/hub/schedule/list")).toBe(1);
  expect(result.current.state.jobs.map((job) => job.id)).toEqual(["after-ready"]);
});

test("runs, runNow, setEnabled, and deleteJob issue exact RPC params and update state after confirmation", async () => {
  const manualRun: ScheduleRun = {
    runId: "run_now_1",
    slot: "2026-12-07T17:00:00Z",
    manual: true,
    status: "running",
  };
  let hubJobs: ScheduleJobView[] = [
    makeJob({ id: "morning", name: "Morning review", enabled: true }),
    makeJob({ id: "nightly", name: "Nightly check", enabled: false }),
  ];
  client.on("evener/hub/schedule/list", () => ({
    jobs: hubJobs,
    warnings: [],
    schedulesDir: "/tmp/schedules",
  }));
  client.on("evener/hub/schedule/runs", () => ({
    runs: [{ runId: "run_hist_1", slot: "2026-12-07T16:30:00Z", status: "succeeded" }],
  }));
  client.on("evener/hub/schedule/run_now", (params) => {
    hubJobs = hubJobs.map((job) => (job.id === params.id ? { ...job, activeRun: manualRun } : job));
    return { run: manualRun };
  });
  client.on("evener/hub/schedule/set_enabled", (params) => {
    hubJobs = hubJobs.map((job) =>
      job.id === params.id
        ? {
            ...job,
            enabled: params.enabled,
            pausedBy: params.enabled ? "" : job.pausedBy,
            failStreak: params.enabled ? 0 : job.failStreak,
          }
        : job,
    );
    return {};
  });
  client.on("evener/hub/schedule/delete", (params) => {
    hubJobs = hubJobs.filter((job) => job.id !== params.id);
    return {};
  });

  const { result } = renderHook(() => useSchedules());
  await waitFor(() => expect(result.current.state.status).toBe("ready"));

  const page = await result.current.runs("morning", 20, 40);
  expect(page.map((run) => run.runId)).toEqual(["run_hist_1"]);
  expect(client.calls.find((call) => call.method === "evener/hub/schedule/runs")?.params).toEqual({
    id: "morning",
    limit: 20,
    offset: 40,
  });

  let started: ScheduleRun | undefined;
  await act(async () => {
    started = await result.current.runNow("morning");
  });
  expect(started).toEqual(manualRun);
  expect(client.calls.find((call) => call.method === "evener/hub/schedule/run_now")?.params).toEqual({ id: "morning" });
  expect(result.current.state.jobs.find((job) => job.id === "morning")?.activeRun).toEqual(manualRun);

  await act(async () => {
    await result.current.setEnabled("morning", false);
  });
  expect(client.calls.find((call) => call.method === "evener/hub/schedule/set_enabled")?.params).toEqual({
    id: "morning",
    enabled: false,
  });
  expect(result.current.state.jobs.find((job) => job.id === "morning")?.enabled).toBe(false);

  await act(async () => {
    await result.current.setEnabled("nightly", true);
  });
  expect(result.current.state.jobs.find((job) => job.id === "nightly")?.enabled).toBe(true);

  await act(async () => {
    await result.current.deleteJob("morning");
  });
  expect(client.calls.find((call) => call.method === "evener/hub/schedule/delete")?.params).toEqual({ id: "morning" });
  expect(result.current.state.jobs.map((job) => job.id)).toEqual(["nightly"]);
});

test("mutation settling during a post-error list retry re-fetches and lands in ready instead of stranding in loading", async () => {
  const listSettlements = gateSettlements(client, "evener/hub/schedule/list");
  client.on("evener/hub/schedule/set_enabled", () => ({}));

  const { result } = renderHook(() => useSchedules());
  await waitFor(() => expect(listSettlements).toHaveLength(1));
  act(() => {
    listSettlements[0]?.resolve({
      jobs: [makeJob({ id: "morning", enabled: true })],
      warnings: [],
      schedulesDir: "/tmp/schedules",
    } satisfies ScheduleListResponse);
  });
  await waitFor(() => expect(result.current.state.status).toBe("ready"));

  // Trigger a transient refresh failure so rows stay mounted under status "error".
  act(() => {
    result.current.refresh();
  });
  await waitFor(() => expect(listSettlements).toHaveLength(2));
  act(() => {
    listSettlements[1]?.reject(new Error("transient outage"));
  });
  await waitFor(() => expect(result.current.state.status).toBe("error"));

  // Start a retry (transitions status back to "loading") and settle a mutation mid-flight.
  act(() => {
    result.current.refresh();
  });
  await waitFor(() => expect(listSettlements).toHaveLength(3));
  expect(result.current.state.status).toBe("loading");

  await act(async () => {
    await result.current.setEnabled("morning", false);
  });

  // The superseded retry list resolves late; the re-triggered list settles cleanly to ready.
  await waitFor(() => expect(listSettlements).toHaveLength(4));
  act(() => {
    listSettlements[2]?.resolve({
      jobs: [makeJob({ id: "morning", enabled: true })],
      warnings: [],
      schedulesDir: "/tmp/schedules",
    } satisfies ScheduleListResponse);
  });
  act(() => {
    listSettlements[3]?.resolve({
      jobs: [makeJob({ id: "morning", enabled: false, pausedBy: "fail_streak" })],
      warnings: [],
      schedulesDir: "/tmp/schedules",
    } satisfies ScheduleListResponse);
  });
  await waitFor(() => expect(result.current.state.status).toBe("ready"));
  expect(result.current.state.jobs[0]?.enabled).toBe(false);
});

test("client swap mid-mutation ignores late settlement from the old client and keeps the new client list intact", async () => {
  client.on("evener/hub/schedule/list", () => ({
    jobs: [makeJob({ id: "old-job", name: "Old hub job" })],
    warnings: [],
    schedulesDir: "/old/schedules",
  }));
  const oldDelete = gateSettlements(client, "evener/hub/schedule/delete");

  const { result } = renderHook(() => useSchedules());
  await waitFor(() => expect(result.current.state.status).toBe("ready"));

  const pendingDelete = result.current.deleteJob("old-job");
  await waitFor(() => expect(oldDelete).toHaveLength(1));

  const nextClient = new FakeClient("ready");
  const nextLists = gateSettlements(nextClient, "evener/hub/schedule/list");
  act(() => {
    connectionStore.getState().connect(nextClient);
  });
  await waitFor(() => expect(nextLists).toHaveLength(1));
  expect(result.current.state.status).toBe("loading");

  // Old client's delete resolves while the new client's initial list is still in flight.
  await act(async () => {
    oldDelete[0]?.resolve({});
    await pendingDelete;
  });

  act(() => {
    nextLists[0]?.resolve({
      jobs: [makeJob({ id: "new-job", name: "New hub job" })],
      warnings: [],
      schedulesDir: "/new/schedules",
    } satisfies ScheduleListResponse);
  });
  await waitFor(() => expect(result.current.state.status).toBe("ready"));
  expect(result.current.state.jobs.map((job) => job.id)).toEqual(["new-job"]);
});

test("setEnabled never invents a user pause and clears a fail-streak pause on enable", async () => {
  let hubJob = makeJob({
    id: "broken",
    enabled: true,
    pausedBy: "fail_streak",
    failStreak: 5,
  });
  client.on("evener/hub/schedule/list", () => ({
    jobs: [hubJob],
    warnings: [],
    schedulesDir: "/tmp/schedules",
  }));
  client.on("evener/hub/schedule/set_enabled", (params) => {
    hubJob = params.enabled ? { ...hubJob, enabled: true, pausedBy: "", failStreak: 0 } : { ...hubJob, enabled: false };
    return {};
  });

  const { result } = renderHook(() => useSchedules());
  await waitFor(() => expect(result.current.state.status).toBe("ready"));

  await act(async () => {
    await result.current.setEnabled("broken", false);
  });
  expect(result.current.state.jobs[0]?.enabled).toBe(false);
  expect(result.current.state.jobs[0]?.pausedBy).toBe("fail_streak");

  await act(async () => {
    await result.current.setEnabled("broken", true);
  });
  await waitFor(() => expect(result.current.state.jobs[0]?.pausedBy).toBe(""));
  expect(result.current.state.jobs[0]?.enabled).toBe(true);
  expect(result.current.state.jobs[0]?.failStreak).toBe(0);
});

test("swapping to a non-ready client immediately resets stale jobs and status to loading", async () => {
  client.on("evener/hub/schedule/list", () => ({
    jobs: [makeJob({ id: "old-job", name: "Old hub job" })],
    warnings: ["old warning"],
    schedulesDir: "/old/schedules",
  }));

  const { result } = renderHook(() => useSchedules());
  await waitFor(() => expect(result.current.state.status).toBe("ready"));
  expect(result.current.state.jobs.map((job) => job.id)).toEqual(["old-job"]);

  const connectingClient = new FakeClient("connecting");
  act(() => {
    connectionStore.getState().connect(connectingClient);
  });

  await waitFor(() => expect(result.current.state.status).toBe("loading"));
  expect(result.current.state.jobs).toEqual([]);
  expect(result.current.state.warnings).toEqual([]);
  expect(result.current.state.schedulesDir).toBe("");
  expect(callsTo(connectingClient, "evener/hub/schedule/list")).toBe(0);
});

test("refreshes schedule list when deleteJob, runNow, or setEnabled rejects with not_found so zombie rows clear", async () => {
  let hubJobs: ScheduleJobView[] = [
    makeJob({ id: "ghost-del", name: "Ghost delete" }),
    makeJob({ id: "ghost-run", name: "Ghost run" }),
    makeJob({ id: "ghost-toggle", name: "Ghost toggle" }),
    makeJob({ id: "busy-job", name: "Busy job" }),
  ];
  client.on("evener/hub/schedule/list", () => ({
    jobs: hubJobs,
    warnings: [],
    schedulesDir: "/tmp/schedules",
  }));
  client.on("evener/hub/schedule/delete", (params) => {
    hubJobs = hubJobs.filter((job) => job.id !== params.id);
    throw new WireError("schedule not found", -32602, { evenerErrorInfo: "resourceNotFound" });
  });
  client.on("evener/hub/schedule/run_now", (params) => {
    if (params.id === "busy-job") {
      throw new WireError("target busy", -32013, { evenerErrorInfo: "conflict", cause: "target_busy" });
    }
    hubJobs = hubJobs.filter((job) => job.id !== params.id);
    throw new WireError("schedule not found", -32602, { evenerErrorInfo: "resourceNotFound", cause: "not_found" });
  });
  client.on("evener/hub/schedule/set_enabled", (params) => {
    hubJobs = hubJobs.filter((job) => job.id !== params.id);
    throw new WireError("schedule not found", -32602, { evenerErrorInfo: "resourceNotFound" });
  });

  const { result } = renderHook(() => useSchedules());
  await waitFor(() => expect(result.current.state.status).toBe("ready"));
  expect(callsTo(client, "evener/hub/schedule/list")).toBe(1);

  // Non-not_found rejection must not trigger a spurious refresh.
  await expect(result.current.runNow("busy-job")).rejects.toThrow(WireError);
  await Promise.resolve();
  expect(callsTo(client, "evener/hub/schedule/list")).toBe(1);

  // deleteJob not_found refreshes the list and clears the zombie row.
  await act(async () => {
    await expect(result.current.deleteJob("ghost-del")).rejects.toThrow(WireError);
  });
  await waitFor(() => expect(result.current.state.jobs.map((job) => job.id)).not.toContain("ghost-del"));

  // runNow not_found refreshes the list and clears the zombie row.
  await act(async () => {
    await expect(result.current.runNow("ghost-run")).rejects.toThrow(WireError);
  });
  await waitFor(() => expect(result.current.state.jobs.map((job) => job.id)).not.toContain("ghost-run"));

  // setEnabled not_found refreshes the list and clears the zombie row.
  await act(async () => {
    await expect(result.current.setEnabled("ghost-toggle", false)).rejects.toThrow(WireError);
  });
  await waitFor(() => expect(result.current.state.jobs.map((job) => job.id)).toEqual(["busy-job"]));
});

test("refreshes the schedule list when evener/hub/schedule/updated fires and unsubscribes on unmount", async () => {
  let version = 1;
  client.on("evener/hub/schedule/list", () => ({
    jobs: [makeJob({ id: "job-push", name: version === 1 ? "Initial name" : "Updated via push" })],
    warnings: [],
    schedulesDir: "/var/lib/evener/schedules",
  }));

  const { result, unmount } = renderHook(() => useSchedules());
  await waitFor(() => expect(result.current.state.status).toBe("ready"));
  expect(result.current.state.jobs[0]?.name).toBe("Initial name");
  expect(callsTo(client, "evener/hub/schedule/list")).toBe(1);

  version = 2;
  act(() => {
    client.emitNotification({
      method: "evener/hub/schedule/updated",
      params: { jobId: "job-push", reason: "updated" },
    });
  });

  await waitFor(() => expect(result.current.state.jobs[0]?.name).toBe("Updated via push"));
  expect(callsTo(client, "evener/hub/schedule/list")).toBe(2);

  unmount();
  act(() => {
    client.emitNotification({
      method: "evener/hub/schedule/updated",
      params: { jobId: "job-push", reason: "deleted" },
    });
  });
  expect(callsTo(client, "evener/hub/schedule/list")).toBe(2);
});

test("refreshes the schedule list when runNow fails with an ambiguous RequestTimeoutError", async () => {
  let startedRun: ScheduleRun | undefined;
  client.on("evener/hub/schedule/list", () => ({
    jobs: [makeJob({ id: "slow-fresh", activeRun: startedRun })],
    warnings: [],
    schedulesDir: "/tmp/schedules",
  }));
  client.on("evener/hub/schedule/run_now", () => {
    startedRun = {
      runId: "run_started",
      slot: "2026-12-11T02:00:00Z",
      manual: true,
      status: "running",
      ref: "local:fresh-1",
      startedAt: "2026-12-11T02:00:35Z",
    };
    throw new RequestTimeoutError("evener/hub/schedule/run_now timed out");
  });

  const { result } = renderHook(() => useSchedules());
  await waitFor(() => expect(result.current.state.status).toBe("ready"));
  expect(callsTo(client, "evener/hub/schedule/list")).toBe(1);

  await act(async () => {
    await expect(result.current.runNow("slow-fresh")).rejects.toBeInstanceOf(RequestTimeoutError);
  });
  await waitFor(() => expect(result.current.state.jobs[0]?.activeRun?.runId).toBe("run_started"));
  expect(callsTo(client, "evener/hub/schedule/list")).toBe(2);
});

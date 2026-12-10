import type { ScheduleJobView, ScheduleListResponse } from "@evener/appwire-client";
import { callsTo, FakeClient, gateSettlements } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { paneFor } from "../../shell/paneRegistry";
import { resetWorkspaceStoreForTests } from "../../shell/workspace";
import { connectionStore, resetConnectionStoreForTests } from "../../stores/connection";
import { openSchedules } from "./openSchedules";
import SchedulesPane from "./SchedulesPane";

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
  resetWorkspaceStoreForTests();
  client = new FakeClient("ready");
  connectionStore.getState().connect(client);
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  resetConnectionStoreForTests();
  resetWorkspaceStoreForTests();
});

function renderPane() {
  return render(<SchedulesPane params={{}} paneId="pane_schedules_1" focused={true} />);
}

test("while loading, renders no job rows and no empty state", async () => {
  const settlements = gateSettlements(client, "evener/hub/schedule/list");

  renderPane();
  await waitFor(() => expect(settlements).toHaveLength(1));

  expect(screen.getByRole("status")).toBeTruthy();
  expect(screen.queryAllByRole("listitem")).toHaveLength(0);
  expect(screen.queryByTestId("empty-state")).toBeNull();

  act(() => {
    settlements[0]?.resolve({ jobs: [], warnings: [], schedulesDir: "/tmp/schedules" } satisfies ScheduleListResponse);
  });
  await waitFor(() => expect(screen.getByTestId("empty-state")).toBeTruthy());
});

test("renders one accessible row per fixture job with schedule fields and enable state", async () => {
  const nextIso = "2026-12-08T16:30:00Z";
  const endedIso = "2026-12-07T16:31:12Z";
  const jobs: ScheduleJobView[] = [
    makeJob({
      id: "morning-pr",
      name: "Morning PR review",
      enabled: true,
      cron: "30 8 * * MON-FRI",
      timezone: "America/Los_Angeles",
      session: "",
      nextOccurrences: [nextIso, "2026-12-09T16:30:00Z"],
      activeRun: {
        runId: "run_live_1",
        slot: "2026-12-07T16:30:00Z",
        status: "running",
      },
      lastRun: {
        runId: "run_prev_1",
        slot: "2026-12-06T16:30:00Z",
        status: "succeeded",
        endedAt: endedIso,
      },
    }),
    makeJob({
      id: "nightly-audit",
      name: "Nightly audit",
      enabled: true,
      cron: "@daily",
      timezone: "UTC",
      session: "fresh",
      nextOccurrences: ["2026-12-08T00:00:00Z"],
      failStreak: 5,
      pausedBy: "fail_streak",
      lastRun: {
        runId: "run_prev_2",
        slot: "2026-12-06T00:00:00Z",
        status: "failed",
        endedAt: endedIso,
      },
    }),
    makeJob({
      id: "pinned-check",
      name: "Pinned session check",
      enabled: true,
      cron: "0 * * * *",
      timezone: "Europe/London",
      session: "local:01J8Z4K7Q2",
    }),
  ];
  client.on("evener/hub/schedule/list", () => ({
    jobs,
    warnings: [],
    schedulesDir: "/home/jesse/.local/state/evener/schedules",
  }));

  renderPane();

  const morningRow = await screen.findByRole("listitem", { name: "Morning PR review" });
  const nightlyRow = screen.getByRole("listitem", { name: "Nightly audit" });
  const pinnedRow = screen.getByRole("listitem", { name: "Pinned session check" });

  expect(within(morningRow).getByText("morning-pr")).toBeTruthy();
  expect(within(morningRow).getByText("30 8 * * MON-FRI")).toBeTruthy();
  expect(within(morningRow).getByText("America/Los_Angeles")).toBeTruthy();
  expect(within(morningRow).getByText("sticky")).toBeTruthy();
  expect(within(morningRow).getByText("running")).toBeTruthy();
  expect(within(morningRow).getByText("succeeded")).toBeTruthy();
  const morningTimes = Array.from(morningRow.querySelectorAll("time")).map((el) => el.getAttribute("dateTime"));
  expect(morningTimes).toContain(new Date(nextIso).toISOString());
  expect(morningTimes).toContain(new Date(endedIso).toISOString());

  const morningSwitch = within(morningRow).getByRole("switch");
  expect(morningSwitch.getAttribute("aria-checked")).toBe("true");

  expect(within(nightlyRow).getByText("nightly-audit")).toBeTruthy();
  expect(within(nightlyRow).getByText("@daily")).toBeTruthy();
  expect(within(nightlyRow).getByText("UTC")).toBeTruthy();
  expect(within(nightlyRow).getByText("fresh")).toBeTruthy();
  expect(within(nightlyRow).getByText("failed")).toBeTruthy();
  expect(within(nightlyRow).getByText("5")).toBeTruthy();
  expect(within(nightlyRow).getByText(/fail_streak/)).toBeTruthy();
  const nightlyTimes = Array.from(nightlyRow.querySelectorAll("time")).map((el) => el.getAttribute("dateTime"));
  expect(nightlyTimes).not.toContain(new Date("2026-12-08T00:00:00Z").toISOString());
  expect(nightlyTimes).toContain(new Date(endedIso).toISOString());
  const nightlySwitch = within(nightlyRow).getByRole("switch");
  expect(nightlySwitch.getAttribute("aria-checked")).toBe("false");

  expect(within(pinnedRow).getByText("pinned-check")).toBeTruthy();
  expect(within(pinnedRow).getByText("local:01J8Z4K7Q2")).toBeTruthy();
});

test("hides Next occurrence for disabled and streak-paused jobs even when nextOccurrences is populated", async () => {
  const disabledNext = "2026-12-08T09:00:00Z";
  const pausedNext = "2026-12-08T10:00:00Z";
  client.on("evener/hub/schedule/list", () => ({
    jobs: [
      makeJob({
        id: "disabled-job",
        name: "Disabled job",
        enabled: false,
        pausedBy: "user",
        nextOccurrences: [disabledNext],
      }),
      makeJob({
        id: "paused-job",
        name: "Streak paused job",
        enabled: true,
        pausedBy: "fail_streak",
        nextOccurrences: [pausedNext],
      }),
    ],
    warnings: [],
    schedulesDir: "/tmp/schedules",
  }));

  renderPane();
  const disabledRow = await screen.findByRole("listitem", { name: "Disabled job" });
  const pausedRow = screen.getByRole("listitem", { name: "Streak paused job" });

  expect(disabledRow.querySelectorAll("time")).toHaveLength(0);
  expect(pausedRow.querySelectorAll("time")).toHaveLength(0);
});

test("warns-and-keeps-row: surfaces server warning text while keeping cached job rows visible", async () => {
  const warningText = "/home/jesse/.local/state/evener/schedules/morning.toml: cron: invalid field count";
  client.on("evener/hub/schedule/list", () => ({
    jobs: [makeJob({ id: "morning", name: "Morning PR review" })],
    warnings: [warningText],
    schedulesDir: "/home/jesse/.local/state/evener/schedules",
  }));

  renderPane();

  const row = await screen.findByRole("listitem", { name: "Morning PR review" });
  expect(row).toBeTruthy();
  expect(screen.getByText(warningText)).toBeTruthy();
});

test("jobs empty renders empty state exposing the fixture schedulesDir and copyable example TOML", async () => {
  const user = userEvent.setup();
  const writeText = vi.spyOn(navigator.clipboard, "writeText");
  const schedulesDir = "/custom/state/root/schedules";
  client.on("evener/hub/schedule/list", () => ({
    jobs: [],
    warnings: [],
    schedulesDir,
  }));

  renderPane();

  const emptyState = await screen.findByTestId("empty-state");
  expect(emptyState.getAttribute("data-reason")).toBe("empty");
  expect(emptyState.textContent).toContain(schedulesDir);
  expect(screen.queryAllByRole("listitem")).toHaveLength(0);

  const dirCopyButton = within(emptyState).getByRole("button");
  await user.click(dirCopyButton);
  expect(writeText).toHaveBeenNthCalledWith(1, schedulesDir);

  const schedulesActions = screen.getByTestId("schedules-actions");
  const exampleCopyButtons = screen
    .getAllByRole("button")
    .filter((button) => !emptyState.contains(button) && !schedulesActions.contains(button));
  expect(exampleCopyButtons).toHaveLength(1);
  const exampleCopyButton = exampleCopyButtons[0];
  if (!exampleCopyButton) throw new Error("expected example copy button");
  await user.click(exampleCopyButton);

  const copiedToml = writeText.mock.calls[1]?.[0] ?? "";
  expect(copiedToml).toMatch(/^\s*name\s*=/m);
  expect(copiedToml).toMatch(/^\s*cron\s*=/m);
  expect(copiedToml).toMatch(/^\s*timezone\s*=/m);
  expect(copiedToml).toMatch(/^\s*prompt\s*=/m);
  expect(copiedToml).toMatch(/^\s*session\s*=/m);
  expect(copiedToml).toMatch(/^\s*cwd\s*=/m);
  expect(copiedToml).toMatch(/^\s*model\s*=/m);
  expect(copiedToml).not.toMatch(/^\s*id\s*=/m);
});

test("error-retry: failed list shows retryable alert without empty state and retry re-issues list", async () => {
  let attempt = 0;
  client.on("evener/hub/schedule/list", () => {
    attempt += 1;
    if (attempt === 1) throw new Error("schedule store offline");
    return {
      jobs: [makeJob({ id: "recovered", name: "Recovered job" })],
      warnings: [],
      schedulesDir: "/tmp/schedules",
    };
  });

  renderPane();

  const alert = await screen.findByRole("alert");
  expect(screen.queryByTestId("empty-state")).toBeNull();
  expect(screen.queryAllByRole("listitem")).toHaveLength(0);

  const user = userEvent.setup();
  await user.click(within(alert).getByRole("button"));

  const row = await screen.findByRole("listitem", { name: "Recovered job" });
  expect(row).toBeTruthy();
  expect(callsTo(client, "evener/hub/schedule/list")).toBe(2);
});

test("transient refresh failure keeps already-loaded rows mounted alongside the retryable alert", async () => {
  let attempt = 0;
  client.on("evener/hub/schedule/list", () => {
    attempt += 1;
    if (attempt === 2) throw new Error("temporary disconnect");
    return {
      jobs: [makeJob({ id: "morning", name: "Morning PR review" })],
      warnings: [],
      schedulesDir: "/tmp/schedules",
    };
  });

  renderPane();

  const rowBefore = await screen.findByRole("listitem", { name: "Morning PR review" });

  const user = userEvent.setup();
  await user.click(within(screen.getByTestId("schedules-actions")).getByRole("button"));

  const alert = await screen.findByRole("alert");
  expect(screen.queryByTestId("empty-state")).toBeNull();
  expect(screen.getByRole("listitem", { name: "Morning PR review" })).toBe(rowBefore);

  await user.click(within(alert).getByRole("button"));

  await waitFor(() => expect(screen.queryByRole("alert")).toBeNull());
  expect(screen.getByRole("listitem", { name: "Morning PR review" })).toBe(rowBefore);
  expect(callsTo(client, "evener/hub/schedule/list")).toBe(3);
});

test("importing openSchedules registers the schedules pane and navigates to /schedules", () => {
  expect(paneFor("schedules").id).toBe("schedules");
  expect(paneFor("schedules").singleton).toBe(true);

  window.history.pushState({}, "", "/");
  openSchedules();
  expect(window.location.pathname).toBe("/schedules");
});

test("renders an in-body refresh control outside PaneScaffold header actions", async () => {
  client.on("evener/hub/schedule/list", () => ({
    jobs: [makeJob({ id: "morning", name: "Morning PR review" })],
    warnings: [],
    schedulesDir: "/tmp/schedules",
  }));

  renderPane();
  await screen.findByRole("listitem", { name: "Morning PR review" });

  expect(screen.queryByTestId("pane-actions")).toBeNull();
  const refreshButton = within(screen.getByTestId("schedules-actions")).getByRole("button");
  const user = userEvent.setup();
  await user.click(refreshButton);
  await waitFor(() => expect(callsTo(client, "evener/hub/schedule/list")).toBe(2));
});

test("polls list while an active run exists until it settles, and stops polling with no active run", async () => {
  vi.useFakeTimers();
  try {
    let attempt = 0;
    client.on("evener/hub/schedule/list", () => {
      attempt += 1;
      if (attempt === 1) {
        return {
          jobs: [
            makeJob({
              id: "morning",
              name: "Morning PR review",
              activeRun: { runId: "run_live_1", slot: "2026-12-07T16:30:00Z", status: "running" },
            }),
          ],
          warnings: [],
          schedulesDir: "/tmp/schedules",
        };
      }
      return {
        jobs: [
          makeJob({
            id: "morning",
            name: "Morning PR review",
            activeRun: undefined,
            lastRun: {
              runId: "run_live_1",
              slot: "2026-12-07T16:30:00Z",
              status: "succeeded",
              endedAt: "2026-12-07T16:31:00Z",
            },
          }),
        ],
        warnings: [],
        schedulesDir: "/tmp/schedules",
      };
    });

    renderPane();
    await act(async () => {
      await Promise.resolve();
    });
    const row = screen.getByRole("listitem", { name: "Morning PR review" });
    expect(within(row).getByText("running")).toBeTruthy();
    expect(callsTo(client, "evener/hub/schedule/list")).toBe(1);

    await act(async () => {
      await vi.advanceTimersByTimeAsync(5_000);
    });
    expect(callsTo(client, "evener/hub/schedule/list")).toBe(2);
    expect(within(row).queryByText("running")).toBeNull();
    expect(within(row).getByText("succeeded")).toBeTruthy();

    await act(async () => {
      await vi.advanceTimersByTimeAsync(20_000);
    });
    expect(callsTo(client, "evener/hub/schedule/list")).toBe(2);
  } finally {
    vi.useRealTimers();
  }
});

test("polls list when an enabled idle job has a due next occurrence and stops once future", async () => {
  vi.useFakeTimers();
  vi.setSystemTime(Date.parse("2026-12-07T16:30:00Z"));
  try {
    let attempt = 0;
    client.on("evener/hub/schedule/list", () => {
      attempt += 1;
      return {
        jobs: [
          makeJob({
            id: "morning",
            name: "Morning PR review",
            enabled: true,
            nextOccurrences: [attempt === 1 ? "2026-12-07T16:29:59Z" : "2026-12-08T16:30:00Z"],
          }),
        ],
        warnings: [],
        schedulesDir: "/tmp/schedules",
      };
    });

    renderPane();
    await act(async () => {
      await Promise.resolve();
    });
    expect(callsTo(client, "evener/hub/schedule/list")).toBe(1);

    await act(async () => {
      await vi.advanceTimersByTimeAsync(5_000);
    });
    expect(callsTo(client, "evener/hub/schedule/list")).toBe(2);

    // Next occurrence is now in the future -> no more polling while idle.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(20_000);
    });
    expect(callsTo(client, "evener/hub/schedule/list")).toBe(2);
  } finally {
    vi.useRealTimers();
  }
});

test("does not overlap slow polls (>5s) and disables Refresh while a refresh is in flight", async () => {
  vi.useFakeTimers();
  try {
    const listSettlements = gateSettlements(client, "evener/hub/schedule/list");
    renderPane();
    await act(async () => {
      await Promise.resolve();
    });
    await act(async () => {
      listSettlements[0]?.resolve({
        jobs: [
          makeJob({
            id: "morning",
            name: "Morning PR review",
            activeRun: { runId: "run_live_1", slot: "2026-12-07T16:30:00Z", status: "running" },
          }),
        ],
        warnings: [],
        schedulesDir: "/tmp/schedules",
      } satisfies ScheduleListResponse);
      await Promise.resolve();
    });

    const refreshBtn = within(screen.getByTestId("schedules-actions")).getByRole("button");
    expect(refreshBtn.hasAttribute("disabled")).toBe(false);

    // First poll fires at 5s and stays pending past 15s -> must NOT stack a 3rd request.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(5_000);
    });
    expect(listSettlements).toHaveLength(2);
    expect(refreshBtn.hasAttribute("disabled")).toBe(true);

    await act(async () => {
      await vi.advanceTimersByTimeAsync(15_000);
    });
    expect(listSettlements).toHaveLength(2);
  } finally {
    vi.useRealTimers();
  }
});

test("pauses active-run polling on error so the error alert stays mounted without flapping", async () => {
  vi.useFakeTimers();
  try {
    const listSettlements = gateSettlements(client, "evener/hub/schedule/list");
    renderPane();
    await act(async () => {
      await Promise.resolve();
    });
    await act(async () => {
      listSettlements[0]?.resolve({
        jobs: [
          makeJob({
            id: "morning",
            name: "Morning PR review",
            activeRun: { runId: "run_live_1", slot: "2026-12-07T16:30:00Z", status: "running" },
          }),
        ],
        warnings: [],
        schedulesDir: "/tmp/schedules",
      } satisfies ScheduleListResponse);
      await Promise.resolve();
    });

    await act(async () => {
      await vi.advanceTimersByTimeAsync(5_000);
    });
    expect(listSettlements).toHaveLength(2);
    await act(async () => {
      listSettlements[1]?.reject(new Error("hub unreachable"));
      await Promise.resolve();
    });
    const alertBefore = screen.getByRole("alert");

    await act(async () => {
      await vi.advanceTimersByTimeAsync(20_000);
    });
    expect(listSettlements).toHaveLength(2);
    expect(screen.getByRole("alert")).toBe(alertBefore);
  } finally {
    vi.useRealTimers();
  }
});

test("does not poll list while status is loading on initial load or active-run retry", async () => {
  vi.useFakeTimers();
  try {
    const listSettlements = gateSettlements(client, "evener/hub/schedule/list");
    renderPane();
    await act(async () => {
      await Promise.resolve();
    });
    expect(listSettlements).toHaveLength(1);

    await act(async () => {
      await vi.advanceTimersByTimeAsync(20_000);
    });
    expect(listSettlements).toHaveLength(1);

    // Load a job with an active run, fail a refresh, then enter loading via Retry.
    await act(async () => {
      listSettlements[0]?.resolve({
        jobs: [
          makeJob({
            id: "morning",
            name: "Morning PR review",
            activeRun: { runId: "run_live_1", slot: "2026-12-07T16:30:00Z", status: "running" },
          }),
        ],
        warnings: [],
        schedulesDir: "/tmp/schedules",
      } satisfies ScheduleListResponse);
      await Promise.resolve();
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(5_000);
    });
    expect(listSettlements).toHaveLength(2);
    await act(async () => {
      listSettlements[1]?.reject(new Error("transient outage"));
      await Promise.resolve();
    });

    const retryButton = within(screen.getByRole("alert")).getByRole("button");
    await act(async () => {
      retryButton.click();
      await Promise.resolve();
    });
    expect(listSettlements).toHaveLength(3);

    await act(async () => {
      await vi.advanceTimersByTimeAsync(20_000);
    });
    expect(listSettlements).toHaveLength(3);
  } finally {
    vi.useRealTimers();
  }
});

test("orphaned active-run warning exposes retry cancel button that invokes delete RPC", async () => {
  client.on("evener/hub/schedule/list", () => ({
    jobs: [],
    warnings: ["schedule orphan_1 has an uncancelled running run while its definition is absent or invalid"],
    schedulesDir: "/tmp/schedules",
  }));
  const deleteCalls: unknown[] = [];
  client.on("evener/hub/schedule/delete", (params) => {
    deleteCalls.push(params);
    return {};
  });

  renderPane();
  const alert = await screen.findByRole("alert");
  const retryCancel = within(alert).getByRole("button");
  const user = userEvent.setup();
  await user.click(retryCancel);

  await waitFor(() => expect(deleteCalls).toEqual([{ id: "orphan_1" }]));
});

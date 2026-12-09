import type {
  EmptyResponse,
  ScheduleJobView,
  ScheduleListResponse,
  ScheduleRun,
  ScheduleRunNowResponse,
} from "@evener/appwire-client";
import { WireError } from "@evener/appwire-client";
import { callsTo, FakeClient, gateSettlements } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { lazy } from "react";
import { afterAll, afterEach, beforeEach, expect, test } from "vitest";
import { registerPaneForTests } from "../../shell/paneRegistry";
import { resetWorkspaceStoreForTests } from "../../shell/workspace";
import { connectionStore, resetConnectionStoreForTests } from "../../stores/connection";
import { Toast } from "../../widgets";
import { resetToastStoreForTests } from "../../widgets/toast/store";
import SchedulesPane from "./SchedulesPane";

afterAll(
  registerPaneForTests({
    id: "session",
    title: () => "test session",
    component: lazy(() => Promise.resolve({ default: () => null })),
  }),
);

const CODE_CONFLICT = -32013;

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
  resetToastStoreForTests();
  resetWorkspaceStoreForTests();
  window.history.replaceState({}, "", "/");
  client = new FakeClient("ready");
  connectionStore.getState().connect(client);
});

afterEach(() => {
  cleanup();
  resetConnectionStoreForTests();
  resetToastStoreForTests();
  resetWorkspaceStoreForTests();
  window.history.replaceState({}, "", "/");
});

function renderPaneWithToasts() {
  return render(
    <>
      <SchedulesPane params={{}} paneId="pane_schedules_1" focused={true} />
      <Toast />
    </>,
  );
}

test("switch issues set_enabled with next value and reflects it only after the scripted response", async () => {
  let enabled = true;
  client.on("evener/hub/schedule/list", () => ({
    jobs: [makeJob({ id: "morning", name: "Morning PR review", enabled, pausedBy: enabled ? "" : "user" })],
    warnings: [],
    schedulesDir: "/tmp/schedules",
  }));
  const toggleSettlements = gateSettlements(client, "evener/hub/schedule/set_enabled");

  renderPaneWithToasts();
  const row = await screen.findByRole("listitem", { name: "Morning PR review" });
  const toggle = within(row).getByRole("switch");
  expect(toggle.getAttribute("aria-checked")).toBe("true");

  const user = userEvent.setup();
  await user.click(toggle);

  await waitFor(() => expect(toggleSettlements).toHaveLength(1));
  expect(client.calls.find((call) => call.method === "evener/hub/schedule/set_enabled")?.params).toEqual({
    id: "morning",
    enabled: false,
  });
  // Never optimistic: remains checked while the RPC is still in flight.
  expect(toggle.getAttribute("aria-checked")).toBe("true");
  expect(toggle.getAttribute("aria-disabled")).toBe("true");

  enabled = false;
  act(() => {
    toggleSettlements[0]?.resolve({} satisfies EmptyResponse);
  });

  await waitFor(() => expect(toggle.getAttribute("aria-checked")).toBe("false"));
  expect(toggle.getAttribute("aria-disabled")).toBeNull();
});

test("switch failure preserves prior enabled state and surfaces an inline alert", async () => {
  client.on("evener/hub/schedule/list", () => ({
    jobs: [makeJob({ id: "morning", name: "Morning PR review", enabled: true })],
    warnings: [],
    schedulesDir: "/tmp/schedules",
  }));
  client.on("evener/hub/schedule/set_enabled", () => {
    throw new Error("read-only store");
  });

  renderPaneWithToasts();
  const row = await screen.findByRole("listitem", { name: "Morning PR review" });
  const toggle = within(row).getByRole("switch");

  const user = userEvent.setup();
  await user.click(toggle);

  await within(row).findByRole("alert");
  expect(toggle.getAttribute("aria-checked")).toBe("true");
  expect(toggle.getAttribute("aria-disabled")).toBeNull();
});

test("run-now success surfaces the returned run as the row live state, toasts, and triggers refresh()", async () => {
  const listSettlements = gateSettlements(client, "evener/hub/schedule/list");
  const manualRun: ScheduleRun = {
    runId: "run_manual_9",
    slot: "2026-12-07T17:00:00Z",
    manual: true,
    status: "running",
    ref: "local:01J8Z4K7Q2",
    startedAt: "2026-12-07T17:00:00Z",
  };
  client.on("evener/hub/schedule/run_now", () => ({ run: manualRun }));

  renderPaneWithToasts();
  await waitFor(() => expect(listSettlements).toHaveLength(1));
  act(() => {
    listSettlements[0]?.resolve({
      jobs: [makeJob({ id: "morning", name: "Morning PR review", activeRun: undefined })],
      warnings: [],
      schedulesDir: "/tmp/schedules",
    } satisfies ScheduleListResponse);
  });

  const row = await screen.findByRole("listitem", { name: "Morning PR review" });
  expect(within(row).queryByText("running")).toBeNull();

  const user = userEvent.setup();
  await user.click(within(row).getByRole("button", { name: /run now/i }));

  await waitFor(() => expect(within(row).getByText("running")).toBeTruthy());
  expect(client.calls.find((call) => call.method === "evener/hub/schedule/run_now")?.params).toEqual({ id: "morning" });
  await waitFor(() => expect(listSettlements).toHaveLength(2));
  const toastRegion = screen.getByRole("region");
  expect(toastRegion.querySelector('[data-reason="schedule-run-started"]')).not.toBeNull();

  act(() => {
    listSettlements[1]?.resolve({
      jobs: [makeJob({ id: "morning", name: "Morning PR review", activeRun: manualRun })],
      warnings: [],
      schedulesDir: "/tmp/schedules",
    } satisfies ScheduleListResponse);
  });
  await waitFor(() => expect(within(row).getByText("running")).toBeTruthy());
});

test.each(["active_run", "target_busy"] as const)(
  "run-now refusal (%s) surfaces an inline notice on the row and restores the control without a second request",
  async (cause) => {
    client.on("evener/hub/schedule/list", () => ({
      jobs: [makeJob({ id: "morning", name: "Morning PR review" })],
      warnings: [],
      schedulesDir: "/tmp/schedules",
    }));
    client.on("evener/hub/schedule/run_now", () => {
      throw new WireError("opaque refusal message", CODE_CONFLICT, {
        evenerErrorInfo: "conflict",
        cause,
      });
    });

    renderPaneWithToasts();
    const row = await screen.findByRole("listitem", { name: "Morning PR review" });
    const runNowButton = within(row).getByRole("button", { name: /run now/i });

    const user = userEvent.setup();
    await user.click(runNowButton);

    const alert = await within(row).findByRole("alert");
    expect(alert.getAttribute("data-refusal-cause")).toBe(cause);
    expect(runNowButton.hasAttribute("disabled")).toBe(false);
    expect(callsTo(client, "evener/hub/schedule/run_now")).toBe(1);
    expect(callsTo(client, "evener/hub/schedule/list")).toBe(1);
  },
);

test("delete issues nothing until the confirm dialog is confirmed, then issues {id}, removes the row, and toasts", async () => {
  let jobs = [makeJob({ id: "morning", name: "Morning PR review" }), makeJob({ id: "nightly", name: "Nightly audit" })];
  client.on("evener/hub/schedule/list", () => ({
    jobs,
    warnings: [],
    schedulesDir: "/tmp/schedules",
  }));
  client.on("evener/hub/schedule/delete", (params) => {
    jobs = jobs.filter((job) => job.id !== params.id);
    return {};
  });

  renderPaneWithToasts();
  const row = await screen.findByRole("listitem", { name: "Morning PR review" });

  const user = userEvent.setup();
  await user.click(within(row).getByRole("button", { name: /delete/i }));

  const dialog = await screen.findByRole("dialog");
  expect(callsTo(client, "evener/hub/schedule/delete")).toBe(0);

  // Cancelling leaves the row in place and sends no RPC.
  await user.click(within(dialog).getByRole("button", { name: /cancel/i }));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  expect(callsTo(client, "evener/hub/schedule/delete")).toBe(0);
  expect(screen.getByRole("listitem", { name: "Morning PR review" })).toBeTruthy();

  // Confirming issues delete with {id}, removes the row, and toasts.
  await user.click(within(row).getByRole("button", { name: /delete/i }));
  const confirmDialog = await screen.findByRole("dialog");
  await user.click(within(confirmDialog).getByRole("button", { name: /delete/i }));

  await waitFor(() => expect(screen.queryByRole("listitem", { name: "Morning PR review" })).toBeNull());
  expect(screen.getByRole("listitem", { name: "Nightly audit" })).toBeTruthy();
  expect(callsTo(client, "evener/hub/schedule/delete")).toBe(1);
  expect(client.calls.find((call) => call.method === "evener/hub/schedule/delete")?.params).toEqual({ id: "morning" });
  const toastRegion = screen.getByRole("region");
  expect(toastRegion.querySelector('[data-reason="schedule-deleted"]')).not.toBeNull();
});

test("second action click while one action is in flight on the row issues no request", async () => {
  client.on("evener/hub/schedule/list", () => ({
    jobs: [makeJob({ id: "morning", name: "Morning PR review", enabled: true })],
    warnings: [],
    schedulesDir: "/tmp/schedules",
  }));
  const runNowSettlements = gateSettlements(client, "evener/hub/schedule/run_now");
  client.on("evener/hub/schedule/set_enabled", () => ({}));
  client.on("evener/hub/schedule/delete", () => ({}));

  renderPaneWithToasts();
  const row = await screen.findByRole("listitem", { name: "Morning PR review" });
  const runNowButton = within(row).getByRole("button", { name: /run now/i });
  const toggle = within(row).getByRole("switch");
  const deleteButton = within(row).getByRole("button", { name: /delete/i });

  const user = userEvent.setup();
  await user.click(runNowButton);
  await waitFor(() => expect(runNowSettlements).toHaveLength(1));

  expect(runNowButton.hasAttribute("disabled")).toBe(true);
  expect(toggle.hasAttribute("disabled")).toBe(true);
  expect(deleteButton.hasAttribute("disabled")).toBe(true);

  await user.click(runNowButton);
  await user.click(toggle);
  await user.click(deleteButton);

  expect(callsTo(client, "evener/hub/schedule/run_now")).toBe(1);
  expect(callsTo(client, "evener/hub/schedule/set_enabled")).toBe(0);
  expect(callsTo(client, "evener/hub/schedule/delete")).toBe(0);
  expect(screen.queryByRole("dialog")).toBeNull();

  act(() => {
    runNowSettlements[0]?.resolve({
      run: { runId: "run_manual_1", slot: "2026-12-07T17:00:00Z", manual: true, status: "running" },
    } satisfies ScheduleRunNowResponse);
  });
  await waitFor(() => expect(runNowButton.hasAttribute("disabled")).toBe(false));
});

test("expanded RunsDisclosure state survives a transient refresh failure", async () => {
  let listAttempt = 0;
  client.on("evener/hub/schedule/list", () => {
    listAttempt += 1;
    if (listAttempt === 2) throw new Error("transient failure");
    return {
      jobs: [makeJob({ id: "morning", name: "Morning PR review" })],
      warnings: [],
      schedulesDir: "/tmp/schedules",
    };
  });
  client.on("evener/hub/schedule/runs", () => ({
    runs: [{ runId: "run_kept_1", slot: "2026-12-07T16:30:00Z", status: "succeeded" }],
  }));

  renderPaneWithToasts();
  const row = await screen.findByRole("listitem", { name: "Morning PR review" });

  const user = userEvent.setup();
  await user.click(within(row).getByLabelText("Run history for Morning PR review"));
  await within(row).findByRole("listitem", { name: "run_kept_1" });

  await user.click(within(screen.getByTestId("schedules-actions")).getByRole("button"));
  await screen.findByRole("alert");

  expect(within(row).getByRole("listitem", { name: "run_kept_1" })).toBeTruthy();
  expect(callsTo(client, "evener/hub/schedule/runs")).toBe(1);
});

test("expanded RunsDisclosure reloads when a refresh advances job.lastRun.runId", async () => {
  let listAttempt = 0;
  client.on("evener/hub/schedule/list", () => {
    listAttempt += 1;
    return {
      jobs: [
        makeJob({
          id: "morning",
          name: "Morning PR review",
          lastRun:
            listAttempt >= 2
              ? {
                  runId: "run_settled_9",
                  slot: "2026-12-07T16:30:00Z",
                  status: "succeeded",
                  endedAt: "2026-12-07T16:31:00Z",
                }
              : undefined,
        }),
      ],
      warnings: [],
      schedulesDir: "/tmp/schedules",
    };
  });
  client.on("evener/hub/schedule/runs", () => ({
    runs: listAttempt >= 2 ? [{ runId: "run_settled_9", slot: "2026-12-07T16:30:00Z", status: "succeeded" }] : [],
  }));

  renderPaneWithToasts();
  const row = await screen.findByRole("listitem", { name: "Morning PR review" });
  const user = userEvent.setup();
  await user.click(within(row).getByLabelText("Run history for Morning PR review"));
  await within(row).findByTestId("empty-state");

  await user.click(within(screen.getByTestId("schedules-actions")).getByRole("button"));
  await within(row).findByRole("listitem", { name: "run_settled_9" });
});

test("surfaces non-empty repairError on the row and renders no repair notice when empty", async () => {
  const repairMessage = "creator session local:gone is no longer present";
  client.on("evener/hub/schedule/list", () => ({
    jobs: [
      makeJob({
        id: "repair-failed",
        name: "Repair failed job",
        enabled: true,
        pausedBy: "fail_streak",
        failStreak: 5,
        repairError: repairMessage,
      }),
      makeJob({
        id: "healthy",
        name: "Healthy job",
        repairError: "",
      }),
    ],
    warnings: [],
    schedulesDir: "/tmp/schedules",
  }));

  renderPaneWithToasts();
  const failedRow = await screen.findByRole("listitem", { name: "Repair failed job" });
  const healthyRow = screen.getByRole("listitem", { name: "Healthy job" });

  const repairAlert = within(failedRow).getByRole("alert");
  expect(repairAlert.getAttribute("data-kind")).toBe("repair-error");
  expect(repairAlert.textContent).toContain(repairMessage);
  expect(within(healthyRow).queryByRole("alert")).toBeNull();
});

test("streak-paused job renders switch unchecked and one click issues set_enabled(true) to resume and re-read rebased Next", async () => {
  const staleNext = "2026-12-07T08:00:00Z";
  const rebasedNext = "2026-12-08T08:30:00Z";
  let resumed = false;
  client.on("evener/hub/schedule/list", () => ({
    jobs: [
      makeJob({
        id: "flaky",
        name: "Flaky review",
        enabled: true,
        pausedBy: resumed ? "" : "fail_streak",
        failStreak: resumed ? 0 : 5,
        repairError: resumed ? "" : "creator session gone",
        nextOccurrences: [resumed ? rebasedNext : staleNext],
      }),
    ],
    warnings: [],
    schedulesDir: "/tmp/schedules",
  }));
  client.on("evener/hub/schedule/set_enabled", (params) => {
    if (params.enabled) resumed = true;
    return {};
  });

  renderPaneWithToasts();
  const row = await screen.findByRole("listitem", { name: "Flaky review" });
  const toggle = within(row).getByRole("switch");
  expect(toggle.getAttribute("aria-checked")).toBe("false");
  expect(row.querySelectorAll("time")).toHaveLength(0);

  const user = userEvent.setup();
  await user.click(toggle);

  await waitFor(() => expect(toggle.getAttribute("aria-checked")).toBe("true"));
  expect(client.calls.find((call) => call.method === "evener/hub/schedule/set_enabled")?.params).toEqual({
    id: "flaky",
    enabled: true,
  });
  await waitFor(() => expect(callsTo(client, "evener/hub/schedule/list")).toBe(2));
  await waitFor(() =>
    expect(Array.from(row.querySelectorAll("time")).map((el) => el.getAttribute("dateTime"))).toContain(
      new Date(rebasedNext).toISOString(),
    ),
  );
  expect(within(row).queryByRole("alert")).toBeNull();
});

test("delete re-reads list so warnings from the removed schedule file clear", async () => {
  const staleWarning = "/tmp/schedules/broken.toml: invalid cron";
  let deleted = false;
  client.on("evener/hub/schedule/list", () => ({
    jobs: deleted
      ? [makeJob({ id: "nightly", name: "Nightly audit" })]
      : [makeJob({ id: "broken", name: "Broken job" }), makeJob({ id: "nightly", name: "Nightly audit" })],
    warnings: deleted ? [] : [staleWarning],
    schedulesDir: "/tmp/schedules",
  }));
  client.on("evener/hub/schedule/delete", () => {
    deleted = true;
    return {};
  });

  renderPaneWithToasts();
  const row = await screen.findByRole("listitem", { name: "Broken job" });
  expect(screen.getByText(staleWarning)).toBeTruthy();

  const user = userEvent.setup();
  await user.click(within(row).getByRole("button", { name: /delete/i }));
  const dialog = await screen.findByRole("dialog");
  await user.click(within(dialog).getByRole("button", { name: /delete/i }));

  await waitFor(() => expect(screen.queryByRole("listitem", { name: "Broken job" })).toBeNull());
  await waitFor(() => expect(callsTo(client, "evener/hub/schedule/list")).toBe(2));
  await waitFor(() => expect(screen.queryByText(staleWarning)).toBeNull());
});

test("renders prompt, cwd, model, and clickable links for active, sticky, and explicit session targets", async () => {
  client.on("evener/hub/schedule/list", () => ({
    jobs: [
      makeJob({
        id: "sticky-live",
        name: "Sticky live review",
        session: "sticky",
        targetSession: "local:sess-sticky-01",
        cwd: "/srv/repos/evener",
        model: "anthropic/claude-sonnet-4-6",
        effort: "high",
        prompt: "Check overnight CI failures.",
        activeRun: {
          runId: "run_live_1",
          slot: "2026-12-07T16:30:00Z",
          status: "running",
          ref: "local:sess-live-02",
          startedAt: "2026-12-07T16:30:01Z",
        },
      }),
      makeJob({
        id: "explicit-target",
        name: "Explicit target job",
        session: "peer-a:sess-explicit-09",
        cwd: "/srv/repos/other",
        model: "",
        prompt: "Summarize metrics.",
      }),
    ],
    warnings: [],
    schedulesDir: "/tmp/schedules",
  }));

  renderPaneWithToasts();
  const stickyRow = await screen.findByRole("listitem", { name: "Sticky live review" });
  expect(within(stickyRow).getByText("/srv/repos/evener")).toBeTruthy();
  expect(within(stickyRow).getByText("anthropic/claude-sonnet-4-6 (high)")).toBeTruthy();
  expect(within(stickyRow).getByText("Check overnight CI failures.")).toBeTruthy();

  const liveLink = within(stickyRow).getByRole("link", { name: "local:sess-live-02" });
  expect(liveLink.getAttribute("href")).toBe("/s/local%3Asess-live-02");
  const stickyLink = within(stickyRow).getByRole("link", { name: "local:sess-sticky-01" });
  expect(stickyLink.getAttribute("href")).toBe("/s/local%3Asess-sticky-01");

  const explicitRow = screen.getByRole("listitem", { name: "Explicit target job" });
  expect(within(explicitRow).getByText("/srv/repos/other")).toBeTruthy();
  expect(within(explicitRow).getByText("Summarize metrics.")).toBeTruthy();
  const explicitLink = within(explicitRow).getByRole("link", { name: "peer-a:sess-explicit-09" });
  expect(explicitLink.getAttribute("href")).toBe("/s/peer-a%3Asess-explicit-09");

  const user = userEvent.setup();
  await user.click(liveLink);
  expect(window.location.pathname).toBe("/s/local%3Asess-live-02");
});

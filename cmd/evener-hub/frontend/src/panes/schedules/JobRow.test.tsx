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
import { afterEach, beforeEach, expect, test } from "vitest";
import { connectionStore, resetConnectionStoreForTests } from "../../stores/connection";
import { Toast } from "../../widgets";
import { resetToastStoreForTests } from "../../widgets/toast/store";
import SchedulesPane from "./SchedulesPane";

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
  client = new FakeClient("ready");
  connectionStore.getState().connect(client);
});

afterEach(() => {
  cleanup();
  resetConnectionStoreForTests();
  resetToastStoreForTests();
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
  client.on("evener/hub/schedule/list", () => ({
    jobs: [makeJob({ id: "morning", name: "Morning PR review", enabled: true })],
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
  client.on("evener/hub/schedule/list", () => ({
    jobs: [makeJob({ id: "morning", name: "Morning PR review" }), makeJob({ id: "nightly", name: "Nightly audit" })],
    warnings: [],
    schedulesDir: "/tmp/schedules",
  }));
  client.on("evener/hub/schedule/delete", () => ({}));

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
        enabled: false,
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

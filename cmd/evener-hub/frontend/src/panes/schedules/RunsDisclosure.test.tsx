import type { ScheduleRun, ScheduleRunsResponse } from "@evener/appwire-client";
import { callsTo, FakeClient, gateSettlements } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, expect, test } from "vitest";
import { connectionStore, resetConnectionStoreForTests } from "../../stores/connection";
import { RunsDisclosure } from "./RunsDisclosure";
import { useSchedules } from "./useSchedules";

function makeRun(overrides: Partial<ScheduleRun> = {}): ScheduleRun {
  return {
    runId: "run_1",
    slot: "2026-12-07T16:30:00Z",
    status: "succeeded",
    startedAt: "2026-12-07T16:30:01Z",
    endedAt: "2026-12-07T16:31:12Z",
    ref: "local:01J8Z4K7Q2",
    ...overrides,
  };
}

function Harness({
  latestRunId,
  keepRuns,
  isReady = true,
}: {
  latestRunId?: string;
  keepRuns?: number;
  isReady?: boolean;
}) {
  const { runs } = useSchedules();
  return (
    <RunsDisclosure
      jobId="morning"
      jobName="Morning PR review"
      latestRunId={latestRunId}
      keepRuns={keepRuns}
      isReady={isReady}
      now={Date.parse("2026-12-07T17:00:00Z")}
      onLoadRuns={runs}
    />
  );
}

let client: FakeClient;
const runsCalls = () => client.calls.filter((call) => call.method === "evener/hub/schedule/runs");
const lastRunsParams = () => runsCalls().at(-1)?.params;

beforeEach(() => {
  resetConnectionStoreForTests();
  client = new FakeClient("ready");
  client.on("evener/hub/schedule/list", () => ({ jobs: [], warnings: [], schedulesDir: "/tmp/schedules" }));
  connectionStore.getState().connect(client);
});

afterEach(() => {
  cleanup();
  resetConnectionStoreForTests();
});

test("expanding fetches one page at offset 0, caps at keepRuns, and refetches on re-expand", async () => {
  client.on("evener/hub/schedule/runs", () => ({ runs: [makeRun({ runId: "run_a" })] }));
  const { rerender } = render(<Harness />);
  expect(callsTo(client, "evener/hub/schedule/runs")).toBe(0);

  const user = userEvent.setup();
  const trigger = screen.getByLabelText("Run history for Morning PR review");
  await user.click(trigger);
  await screen.findByRole("listitem", { name: "run_a" });
  expect(lastRunsParams()).toEqual({ id: "morning", limit: 20, offset: 0 });

  rerender(<Harness keepRuns={250} />);
  await waitFor(() => expect(lastRunsParams()).toEqual({ id: "morning", limit: 100, offset: 0 }));

  await user.click(trigger);
  await user.click(trigger);
  await waitFor(() => expect(callsTo(client, "evener/hub/schedule/runs")).toBe(3));
});

test("renders fixture runs with slot, manual, status, reason, duration, and session link", async () => {
  client.on("evener/hub/schedule/runs", () => ({
    runs: [
      makeRun({ runId: "run_ok_1", manual: true }),
      makeRun({
        runId: "run_fail_2",
        status: "failed",
        reason: "target_missing",
        startedAt: "2026-12-07T15:30:00Z",
        endedAt: "2026-12-07T15:30:45Z",
        ref: "",
      }),
    ],
  }));
  render(<Harness />);
  const user = userEvent.setup();
  await user.click(screen.getByLabelText("Run history for Morning PR review"));

  const okRow = await screen.findByRole("listitem", { name: "run_ok_1" });
  const failRow = screen.getByRole("listitem", { name: "run_fail_2" });
  expect(within(okRow).getByText("succeeded")).toBeTruthy();
  expect(within(okRow).getByText("1m11s")).toBeTruthy();
  expect(okRow.querySelector('[data-kind="manual"]')).not.toBeNull();
  expect(within(okRow).getByRole("link", { name: "local:01J8Z4K7Q2" })).toBeTruthy();
  expect(within(failRow).getByText("failed")).toBeTruthy();
  expect(within(failRow).getByText("target_missing")).toBeTruthy();
  expect(within(failRow).getByText("45s")).toBeTruthy();
});

test("a failed load retries from the alert and on reconnect", async () => {
  const settlements = gateSettlements(client, "evener/hub/schedule/runs");
  const { rerender } = render(<Harness latestRunId="run_1" />);
  const user = userEvent.setup();
  await user.click(screen.getByLabelText("Run history for Morning PR review"));

  await waitFor(() => expect(settlements).toHaveLength(1));
  act(() => settlements[0]?.reject(new Error("runs store unavailable")));
  const alert = await screen.findByRole("alert");
  await user.click(within(alert).getByRole("button"));
  await waitFor(() => expect(settlements).toHaveLength(2));
  act(() => settlements[1]?.resolve({ runs: [makeRun({ runId: "run_recovered" })] } satisfies ScheduleRunsResponse));
  await screen.findByRole("listitem", { name: "run_recovered" });
  expect(screen.queryByRole("alert")).toBeNull();

  rerender(<Harness latestRunId="run_2" />);
  await waitFor(() => expect(settlements).toHaveLength(3));
  act(() => settlements[2]?.reject(new Error("offline")));
  await screen.findByRole("alert");
  rerender(<Harness latestRunId="run_2" isReady={false} />);
  rerender(<Harness latestRunId="run_2" isReady={true} />);
  await waitFor(() => expect(settlements).toHaveLength(4));
  act(() => settlements[3]?.resolve({ runs: [makeRun({ runId: "run_online" })] } satisfies ScheduleRunsResponse));
  await screen.findByRole("listitem", { name: "run_online" });
});

test("reloads the open history when latestRunId changes", async () => {
  let runsFixture: ScheduleRun[] = [];
  client.on("evener/hub/schedule/runs", () => ({ runs: runsFixture }));
  const { rerender } = render(<Harness latestRunId="run_1" />);
  const user = userEvent.setup();
  await user.click(screen.getByLabelText("Run history for Morning PR review"));
  await screen.findByTestId("empty-state");

  runsFixture = [makeRun({ runId: "run_2" })];
  rerender(<Harness latestRunId="run_2" />);
  await screen.findByRole("listitem", { name: "run_2" });
  expect(callsTo(client, "evener/hub/schedule/runs")).toBe(2);
});

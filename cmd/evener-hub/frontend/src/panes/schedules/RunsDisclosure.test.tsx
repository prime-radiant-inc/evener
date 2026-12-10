import type { ScheduleRun, ScheduleRunsResponse } from "@evener/appwire-client";
import { callsTo, FakeClient, gateSettlements } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { lazy } from "react";
import { afterAll, afterEach, beforeEach, expect, test } from "vitest";
import { registerPaneForTests } from "../../shell/paneRegistry";
import { resetWorkspaceStoreForTests, workspaceStore } from "../../shell/workspace";
import { connectionStore, resetConnectionStoreForTests } from "../../stores/connection";
import { RunsDisclosure } from "./RunsDisclosure";
import { useSchedules } from "./useSchedules";

afterAll(
  registerPaneForTests({
    id: "session",
    title: () => "test session",
    component: lazy(() => Promise.resolve({ default: () => null })),
  }),
);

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
  jobId = "morning",
  jobName = "Morning PR review",
  latestRunId,
  keepRuns,
  isReady = true,
}: {
  jobId?: string;
  jobName?: string;
  latestRunId?: string;
  keepRuns?: number;
  isReady?: boolean;
}) {
  const { runs } = useSchedules();
  return (
    <RunsDisclosure
      jobId={jobId}
      jobName={jobName}
      latestRunId={latestRunId}
      keepRuns={keepRuns}
      isReady={isReady}
      now={Date.parse("2026-12-07T17:00:00Z")}
      onLoadRuns={runs}
    />
  );
}

let client: FakeClient;

beforeEach(() => {
  resetConnectionStoreForTests();
  resetWorkspaceStoreForTests();
  window.history.pushState({}, "", "/");
  client = new FakeClient("ready");
  client.on("evener/hub/schedule/list", () => ({ jobs: [], warnings: [], schedulesDir: "/tmp/schedules" }));
  connectionStore.getState().connect(client);
});

afterEach(() => {
  cleanup();
  resetConnectionStoreForTests();
  resetWorkspaceStoreForTests();
  window.history.pushState({}, "", "/");
});

test("expanding lazily issues evener/hub/schedule/runs with {id, limit: 20, offset: 0} once", async () => {
  client.on("evener/hub/schedule/runs", () => ({ runs: [makeRun({ runId: "run_a" })] }));

  render(<Harness jobId="morning" jobName="Morning PR review" />);
  expect(callsTo(client, "evener/hub/schedule/runs")).toBe(0);

  const user = userEvent.setup();
  const trigger = screen.getByLabelText("Run history for Morning PR review");
  await user.click(trigger);

  await screen.findByRole("listitem", { name: "run_a" });
  expect(callsTo(client, "evener/hub/schedule/runs")).toBe(1);
  expect(client.calls.find((call) => call.method === "evener/hub/schedule/runs")?.params).toEqual({
    id: "morning",
    limit: 20,
    offset: 0,
  });

  // Collapsing and re-expanding reuses the loaded page without re-fetching.
  await user.click(trigger);
  expect(screen.queryByRole("listitem", { name: "run_a" })).toBeNull();
  await user.click(trigger);
  expect(screen.getByRole("listitem", { name: "run_a" })).toBeTruthy();
  expect(callsTo(client, "evener/hub/schedule/runs")).toBe(1);
});

test("renders fixture runs by runId with slot, manual, status, reason, duration, collapsedCount, and session link", async () => {
  const runsFixture: ScheduleRun[] = [
    makeRun({
      runId: "run_ok_1",
      slot: "2026-12-07T16:30:00Z",
      manual: true,
      status: "succeeded",
      startedAt: "2026-12-07T16:30:01Z",
      endedAt: "2026-12-07T16:31:12Z",
      ref: "local:01J8Z4K7Q2",
    }),
    makeRun({
      runId: "run_fail_2",
      slot: "2026-12-07T15:30:00Z",
      status: "failed",
      reason: "target_missing",
      collapsedCount: 3,
      startedAt: "2026-12-07T15:30:00Z",
      endedAt: "2026-12-07T15:30:45Z",
      ref: "",
    }),
    makeRun({
      runId: "run_int_3",
      slot: "2026-12-07T15:00:00Z",
      status: "interrupted",
      startedAt: "2026-12-07T15:00:00Z",
      endedAt: "2026-12-07T15:00:00Z",
      ref: "",
    }),
    makeRun({
      runId: "run_skip_3",
      slot: "2026-12-07T14:30:00Z",
      status: "skipped",
      reason: "overlap_skip",
      startedAt: undefined,
      endedAt: undefined,
      ref: "",
    }),
  ];
  client.on("evener/hub/schedule/runs", () => ({ runs: runsFixture }));

  render(<Harness />);
  const user = userEvent.setup();
  await user.click(screen.getByLabelText("Run history for Morning PR review"));

  const okRow = await screen.findByRole("listitem", { name: "run_ok_1" });
  const failRow = screen.getByRole("listitem", { name: "run_fail_2" });
  const intRow = screen.getByRole("listitem", { name: "run_int_3" });
  const skipRow = screen.getByRole("listitem", { name: "run_skip_3" });

  expect(within(okRow).getByText("succeeded")).toBeTruthy();
  expect(within(okRow).getByText("1m11s")).toBeTruthy();
  expect(okRow.querySelector("time")?.getAttribute("dateTime")).toBe(new Date("2026-12-07T16:30:00Z").toISOString());
  expect(okRow.querySelector('[data-kind="manual"]')).not.toBeNull();

  expect(within(failRow).getByText("failed")).toBeTruthy();
  expect(within(failRow).getByText("target_missing")).toBeTruthy();
  expect(within(failRow).getByText("45s")).toBeTruthy();
  expect(within(failRow).getByText(/3/)).toBeTruthy();

  expect(within(intRow).getByText("interrupted")).toBeTruthy();
  expect(within(intRow).getByText("0s")).toBeTruthy();

  expect(within(skipRow).getByText("skipped")).toBeTruthy();
  expect(within(skipRow).getByText("overlap_skip")).toBeTruthy();

  // Clicking the session link opens that session via openSessionByRef.
  const sessionLink = within(okRow).getByRole("link", { name: "local:01J8Z4K7Q2" });
  await user.click(sessionLink);

  expect(window.location.pathname).toBe("/s/local%3A01J8Z4K7Q2");
  expect(
    workspaceStore
      .getState()
      .panes.some((pane) => pane.type === "session" && (pane.params as { ref?: string }).ref === "local:01J8Z4K7Q2"),
  ).toBe(true);
});

test("full 20-run page shows load-more issuing offset 20 and hides it once a partial page returns", async () => {
  const firstPage = Array.from({ length: 20 }, (_, index) =>
    makeRun({
      runId: `run_p1_${index + 1}`,
      slot: new Date(Date.parse("2026-12-07T16:00:00Z") - index * 60_000).toISOString(),
    }),
  );
  const secondPage = [
    makeRun({ runId: "run_p2_1", slot: "2026-12-07T15:00:00Z" }),
    makeRun({ runId: "run_p2_2", slot: "2026-12-07T14:59:00Z" }),
  ];
  client.on("evener/hub/schedule/runs", (params) => ({
    runs: params.offset === 0 ? firstPage : secondPage,
  }));

  render(<Harness />);
  const user = userEvent.setup();
  await user.click(screen.getByLabelText("Run history for Morning PR review"));

  await screen.findByRole("listitem", { name: "run_p1_1" });
  expect(screen.getAllByRole("listitem")).toHaveLength(20);

  const loadMore = screen.getByRole("button", { name: /load more/i });
  await user.click(loadMore);

  await screen.findByRole("listitem", { name: "run_p2_2" });
  expect(screen.getAllByRole("listitem")).toHaveLength(22);

  const runCalls = client.calls.filter((call) => call.method === "evener/hub/schedule/runs");
  expect(runCalls.map((call) => call.params)).toEqual([
    { id: "morning", limit: 20, offset: 0 },
    { id: "morning", limit: 20, offset: 20 },
  ]);
  expect(screen.queryByRole("button", { name: /load more/i })).toBeNull();
});

test("partial initial page shows no load-more control", async () => {
  const partialPage = Array.from({ length: 3 }, (_, index) => makeRun({ runId: `run_short_${index + 1}` }));
  client.on("evener/hub/schedule/runs", () => ({ runs: partialPage }));

  render(<Harness />);
  const user = userEvent.setup();
  await user.click(screen.getByLabelText("Run history for Morning PR review"));

  await screen.findByRole("listitem", { name: "run_short_3" });
  expect(screen.queryByRole("button", { name: /load more/i })).toBeNull();
});

test("failed runs load surfaces a retryable alert that re-issues offset 0", async () => {
  const settlements = gateSettlements(client, "evener/hub/schedule/runs");

  render(<Harness />);
  const user = userEvent.setup();
  await user.click(screen.getByLabelText("Run history for Morning PR review"));

  await waitFor(() => expect(settlements).toHaveLength(1));
  act(() => {
    settlements[0]?.reject(new Error("runs store unavailable"));
  });

  const alert = await screen.findByRole("alert");
  await user.click(within(alert).getByRole("button"));

  await waitFor(() => expect(settlements).toHaveLength(2));
  act(() => {
    settlements[1]?.resolve({ runs: [makeRun({ runId: "run_recovered" })] } satisfies ScheduleRunsResponse);
  });

  await screen.findByRole("listitem", { name: "run_recovered" });
  expect(screen.queryByRole("alert")).toBeNull();
});

test("reloads page 0 when latestRunId advances while expanded, and on next expand when collapsed", async () => {
  let runsFixture: ScheduleRun[] = [];
  client.on("evener/hub/schedule/runs", () => ({ runs: runsFixture }));

  const { rerender } = render(<Harness latestRunId={undefined} />);
  const user = userEvent.setup();
  const trigger = screen.getByLabelText("Run history for Morning PR review");
  await user.click(trigger);

  await screen.findByTestId("empty-state");
  expect(callsTo(client, "evener/hub/schedule/runs")).toBe(1);

  // While expanded, a newly settled run advances latestRunId -> immediate reload.
  runsFixture = [makeRun({ runId: "run_fresh_1" })];
  rerender(<Harness latestRunId="run_fresh_1" />);

  await screen.findByRole("listitem", { name: "run_fresh_1" });
  expect(callsTo(client, "evener/hub/schedule/runs")).toBe(2);

  // While collapsed, another settled run invalidates the cache without eager fetch.
  await user.click(trigger);
  runsFixture = [makeRun({ runId: "run_fresh_2" }), makeRun({ runId: "run_fresh_1" })];
  rerender(<Harness latestRunId="run_fresh_2" />);
  await Promise.resolve();
  expect(callsTo(client, "evener/hub/schedule/runs")).toBe(2);

  // Re-expanding fetches page 0 with the newer run.
  await user.click(trigger);
  await screen.findByRole("listitem", { name: "run_fresh_2" });
  expect(callsTo(client, "evener/hub/schedule/runs")).toBe(3);
});

test("collapsing mid-flight and advancing latestRunId cancels the stale fetch so re-expanding refetches", async () => {
  const settlements = gateSettlements(client, "evener/hub/schedule/runs");

  const { rerender } = render(<Harness latestRunId={undefined} />);
  const user = userEvent.setup();
  const trigger = screen.getByLabelText("Run history for Morning PR review");

  await user.click(trigger);
  await waitFor(() => expect(settlements).toHaveLength(1));

  // Collapse while page 0 is still in flight, then advance latestRunId.
  await user.click(trigger);
  rerender(<Harness latestRunId="run_new_2" />);

  // Late stale settlement must not latch loadedRef with stale runs.
  act(() => {
    settlements[0]?.resolve({ runs: [makeRun({ runId: "run_stale_1" })] } satisfies ScheduleRunsResponse);
  });
  await Promise.resolve();

  // Re-expanding must issue a fresh page-0 request.
  await user.click(trigger);
  await waitFor(() => expect(settlements).toHaveLength(2));
  act(() => {
    settlements[1]?.resolve({ runs: [makeRun({ runId: "run_new_2" })] } satisfies ScheduleRunsResponse);
  });

  await screen.findByRole("listitem", { name: "run_new_2" });
  expect(screen.queryByRole("listitem", { name: "run_stale_1" })).toBeNull();
});

test("retrying a failed auto-reload replaces page 0 in newest-first order instead of appending", async () => {
  const settlements = gateSettlements(client, "evener/hub/schedule/runs");

  const { rerender } = render(<Harness latestRunId="run_1" />);
  const user = userEvent.setup();
  await user.click(screen.getByLabelText("Run history for Morning PR review"));
  await waitFor(() => expect(settlements).toHaveLength(1));
  act(() => {
    settlements[0]?.resolve({ runs: [makeRun({ runId: "run_1" })] } satisfies ScheduleRunsResponse);
  });
  await screen.findByRole("listitem", { name: "run_1" });

  // Advance latestRunId while open; auto-reload fails while run_1 stays rendered.
  rerender(<Harness latestRunId="run_2" />);
  await waitFor(() => expect(settlements).toHaveLength(2));
  act(() => {
    settlements[1]?.reject(new Error("temporary runs outage"));
  });

  const alert = await screen.findByRole("alert");
  await user.click(within(alert).getByRole("button"));
  await waitFor(() => expect(settlements).toHaveLength(3));

  act(() => {
    settlements[2]?.resolve({
      runs: [makeRun({ runId: "run_2" }), makeRun({ runId: "run_1" })],
    } satisfies ScheduleRunsResponse);
  });
  await screen.findByRole("listitem", { name: "run_2" });
  expect(screen.getAllByRole("listitem").map((el) => el.getAttribute("aria-label"))).toEqual(["run_2", "run_1"]);
});

test("clears stale runs when latestRunId resets to undefined and reloads open disclosure on keepRuns change or reconnect", async () => {
  const settlements = gateSettlements(client, "evener/hub/schedule/runs");

  const { rerender } = render(<Harness latestRunId="run_2" keepRuns={20} isReady={true} />);
  const user = userEvent.setup();
  const trigger = screen.getByLabelText("Run history for Morning PR review");

  await user.click(trigger);
  await waitFor(() => expect(settlements).toHaveLength(1));
  act(() => {
    settlements[0]?.resolve({
      runs: [makeRun({ runId: "run_2" }), makeRun({ runId: "run_1" })],
    } satisfies ScheduleRunsResponse);
  });
  await screen.findByRole("listitem", { name: "run_2" });

  // Reducing keepRuns with the same latestRunId reloads the open disclosure.
  rerender(<Harness latestRunId="run_2" keepRuns={1} isReady={true} />);
  await waitFor(() => expect(settlements).toHaveLength(2));
  act(() => {
    settlements[1]?.resolve({ runs: [makeRun({ runId: "run_2" })] } satisfies ScheduleRunsResponse);
  });
  await waitFor(() => expect(screen.queryByRole("listitem", { name: "run_1" })).toBeNull());

  // When latestRunId drops to undefined and runs fails (corrupt state.json), stale rows are cleared.
  rerender(<Harness latestRunId={undefined} keepRuns={1} isReady={true} />);
  await waitFor(() => expect(settlements).toHaveLength(3));
  act(() => {
    settlements[2]?.reject(new Error("state unreadable"));
  });
  await screen.findByRole("alert");
  expect(screen.queryByRole("listitem", { name: "run_2" })).toBeNull();

  // Reconnecting (isReady false -> true) automatically retries the failed open disclosure.
  rerender(<Harness latestRunId={undefined} keepRuns={1} isReady={false} />);
  rerender(<Harness latestRunId={undefined} keepRuns={1} isReady={true} />);
  await waitFor(() => expect(settlements).toHaveLength(4));
  act(() => {
    settlements[3]?.resolve({ runs: [makeRun({ runId: "run_recovered" })] } satisfies ScheduleRunsResponse);
  });
  await screen.findByRole("listitem", { name: "run_recovered" });
});

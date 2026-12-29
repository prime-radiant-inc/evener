import { installMobileViewport } from "../../panes/session/testing/mobileViewport";
import { OVERVIEW_HISTORY_KEY } from "../routing";
import { openActivityJob } from "./openActivityJob";
import "../../panes/session";
import { jobStatusDisplay } from "@evener/appwire-client";
import { createNavigationStore } from "@evener/appwire-client/state/navigation";
import { memoryNavigationPersistence } from "@evener/appwire-client/testing/navigationPersistence";
import { activityChangedNotification } from "@evener/appwire-client/testing/notifications";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, test, vi } from "vitest";
import "../../panes/transcript";
import { connectionStore, resetConnectionStoreForTests } from "../../stores/connection";
import {
  activityClient,
  activityContext,
  activityJob,
  activitySummary,
  activityWatch,
} from "../../stores/sessionActivityTestUtils";
import { resetDisclosureStoreForTests } from "../../widgets/disclosure/disclosureStore";
import { deriveScope } from "../statusbar/statusScope";
import { resetWorkspaceStoreForTests, workspaceStore } from "../workspace";
import { ActivityViewport } from "./ActivityViewport";
import { ActivityBoundaryObserver } from "./activityPagingTestUtils";
import { activitySidebarStore, resetActivitySidebarStoreForTests } from "./activitySidebarStore";
import { JobsTab } from "./JobsTab";
import { WatchesTab } from "./WatchesTab";

const NOW = Date.parse("2026-10-05T00:00:00Z");

const scope = () =>
  deriveScope(
    createNavigationStore({ persistence: memoryNavigationPersistence() }).getState(),
    "remote:owner",
    null,
    null,
  );
afterEach(() => {
  cleanup();
  resetDisclosureStoreForTests();
  resetActivitySidebarStoreForTests();
  resetWorkspaceStoreForTests();
  vi.restoreAllMocks();
  resetConnectionStoreForTests();
  ActivityBoundaryObserver.reset();
});
test("jobs show supplied terminal status and have no invented transcript action", async () => {
  const client = activityClient();
  client.on("evener/thread/activity/read", ({ ref, scope }) => ({
    ...activitySummary(ref, scope),
    jobs: { known: true, total: 1, active: 0, completed: 1, failed: 1 },
  }));
  client.on("evener/thread/jobs/list", ({ ref, scope }) => ({
    context: activityContext(ref),
    scope: scope ?? "session",
    jobs: [
      activityJob({
        description: "",
        transcriptRef: undefined,
        command: "real status",
        status: "command_exited_nonzero",
        terminal: true,
        outcome: "failure",
        reason: "exit 2",
      }),
    ],
    page: { complete: true, issues: [] },
  }));
  connectionStore.getState().connect(client);
  render(<JobsTab now={NOW} scope={scope()} />);
  expect(await screen.findByText("real status")).toBeTruthy();
  expect(screen.queryByText("1 completed job")).toBeNull();
  const row = screen.getByText("real status").closest("[aria-description]");
  expect(row?.getAttribute("aria-description")).toBe("Command failed");
  // The strip states the failed word visibly, in the row's own status voice.
  expect(row?.querySelector("[data-activity-word]")?.textContent).toBe("Command failed");
  expect(screen.queryByRole("button", { name: /real status/ })).toBeNull();
});
test("job history uses its direct-session summary and waits for unknown totals", async () => {
  const client = activityClient();
  client.on("evener/thread/activity/read", ({ ref, scope }) => ({
    ...activitySummary(ref, scope),
    jobs: { known: true, total: 51, active: 1, completed: 50, failed: 0 },
  }));
  client.on("evener/thread/jobs/list", ({ ref, scope }) => ({
    context: activityContext(ref),
    scope: scope ?? "session",
    jobs: [
      activityJob({ description: "Current job" }),
      activityJob({ jobId: "done", description: "Finished job", terminal: true, status: "completed" }),
    ],
    page: { complete: true, issues: [] },
  }));
  connectionStore.getState().connect(client);
  const view = render(<JobsTab now={NOW} scope={scope()} />);
  expect(await screen.findByText("50 completed jobs")).toBeTruthy();
  view.unmount();
  resetConnectionStoreForTests();
  const unknownClient = activityClient();
  unknownClient.on("evener/thread/activity/read", ({ ref, scope }) => ({
    ...activitySummary(ref, scope),
    jobs: { known: false, total: 0, active: 0, completed: 0, failed: 0 },
  }));
  unknownClient.on("evener/thread/jobs/list", ({ ref, scope }) => ({
    context: activityContext(ref),
    scope: scope ?? "session",
    jobs: [
      activityJob({ description: "Current job" }),
      activityJob({ jobId: "done", description: "Finished job", terminal: true, status: "completed" }),
    ],
    page: { complete: true, issues: [] },
  }));
  connectionStore.getState().connect(unknownClient);
  render(<JobsTab now={NOW} scope={scope()} />);
  await screen.findByRole("button", { name: /Current job/ });
  const history = await screen.findByText("Completed jobs");
  expect(history.closest("details")?.open).toBe(false);
  expect(screen.queryByText("Finished job")).toBeNull();
});
test("watch tab reads typed receiver state and preserves cadence/delivery vocabulary", async () => {
  const client = activityClient();
  client.on("evener/thread/watches/list", ({ ref, scope }) => ({
    context: activityContext(ref),
    scope: scope ?? "session",
    watches: [
      activityWatch({ note: "heartbeat", cadence: [{ kind: "every", seconds: 300 }] }),
      activityWatch({
        id: "fired",
        note: "one shot",
        active: false,
        deliveries: 1,
        cadence: [{ kind: "after", seconds: 600 }],
      }),
    ],
    page: { complete: true, issues: [] },
  }));
  connectionStore.getState().connect(client);
  render(<WatchesTab now={NOW} scope={scope()} />);
  expect(await screen.findByText("heartbeat")).toBeTruthy();
  expect(screen.getByText("armed · every 5m")).toBeTruthy();
  expect(screen.getByText("ended · after 10m · 1 delivery")).toBeTruthy();
  expect(client.calls.filter((c) => c.method === "evener/thread/jobs/list")).toHaveLength(0);
});

test("watch disclosure reveals its complete condition and keeps equal IDs in different receivers separate", async () => {
  const client = activityClient();
  const note = "Follow the release monitor until the readiness marker appears in its output";
  client.on("evener/thread/watches/list", ({ ref, scope }) => ({
    context: activityContext(ref),
    scope: scope ?? "session",
    watches: [activityWatch({ note, outputMatch: "READY_FOR_REVIEW", target: "release-monitor" }, ref)],
    page: { complete: true, issues: [] },
  }));
  connectionStore.getState().connect(client);
  const view = render(<WatchesTab now={NOW} scope={scope()} />);
  const summary = await screen.findByText(note);
  expect(screen.queryByTestId("watch-facts")).toBeNull();
  fireEvent.click(summary);
  expect(screen.getAllByText(note)).toHaveLength(1);
  expect(screen.queryByTestId("watch-no-schedule")).toBeNull();
  expect(screen.getByTestId("watch-facts").textContent).toContain("READY_FOR_REVIEW");
  expect(screen.getByTestId("watch-facts").textContent).toContain("release-monitor");
  expect(client.calls.filter((call) => call.method === "evener/thread/watches/list")).toHaveLength(1);
  view.rerender(
    <WatchesTab
      now={NOW}
      scope={deriveScope(
        createNavigationStore({ persistence: memoryNavigationPersistence() }).getState(),
        "other:receiver",
        null,
        null,
      )}
    />,
  );
  await screen.findByText(note);
  expect(screen.queryByTestId("watch-facts")).toBeNull();
});

test("all terminal jobs fold, and revealed output opens its authoritative owner pane", async () => {
  const client = activityClient();
  client.on("evener/thread/activity/read", ({ ref, scope }) => ({
    ...activitySummary(ref, scope),
    jobs: { known: true, total: 8, active: 1, completed: 7, failed: 0 },
  }));
  client.on("evener/thread/jobs/list", ({ ref, scope }) => ({
    context: activityContext(ref),
    scope: scope ?? "session",
    jobs: [
      activityJob({
        description: "",
        jobId: "ok",
        command: "successful command",
        status: "completed",
        terminal: true,
        outcome: "success",
        ownerRef: "source:owner",
        transcriptRef: "job:raw-output",
      }),
      activityJob({
        description: "",
        jobId: "ok-no-output",
        command: "successful no output",
        status: "completed",
        terminal: true,
        outcome: "success",
        transcriptRef: undefined,
      }),
      ...["running", "command_exited_nonzero", "killed", "cancelled", "stopped", "unknown"].map((status) =>
        activityJob({
          description: "",
          jobId: status,
          command: `command ${status}`,
          status,
          terminal: status !== "running",
          outcome: status === "running" ? "success" : ["cancelled", "stopped"].includes(status) ? "stopped" : "failed",
        }),
      ),
    ],
    page: { complete: true, issues: [] },
  }));
  connectionStore.getState().connect(client);
  resetWorkspaceStoreForTests();
  render(<JobsTab now={NOW} scope={scope()} />);
  await screen.findByText("command running");
  expect(screen.queryByText("successful command")).toBeNull();
  for (const status of ["command_exited_nonzero", "killed", "cancelled", "stopped", "unknown"])
    expect(screen.queryByText(`command ${status}`)).toBeNull();
  fireEvent.click(screen.getByText("7 completed jobs"));
  for (const status of ["command_exited_nonzero", "killed", "cancelled", "stopped", "unknown"])
    expect(screen.getByText(`command ${status}`)).toBeTruthy();
  for (const status of ["command_exited_nonzero", "killed", "cancelled", "stopped", "unknown"]) {
    const row = screen.getByText(`command ${status}`).closest("[aria-description]");
    expect(row?.getAttribute("aria-description")).toBe(jobStatusDisplay(status));
    expect(row?.querySelector("[data-activity-status]")?.getAttribute("data-status")).toBe(status);
  }
  fireEvent.click(screen.getByRole("button", { name: /successful command/ }));
  const opened = workspaceStore.getState().panes.find((pane) => pane.type === "transcript");
  expect(opened).toMatchObject({
    slot: "secondary",
    params: { ref: "job:raw-output", parentRef: "source:owner" },
  });
  expect(workspaceStore.getState().focusedPaneId).toBe(opened?.id);
  expect(screen.getByText("successful no output")).toBeTruthy();
  expect(screen.queryByRole("button", { name: /successful no output/ })).toBeNull();
  expect(client.calls.filter((call) => call.method === "evener/thread/jobs/list")).toHaveLength(1);
});

test("job history disclosure survives remount only for its selected session", async () => {
  const client = activityClient();
  client.on("evener/thread/activity/read", ({ ref, scope }) => ({
    ...activitySummary(ref, scope),
    jobs: { known: true, total: 6, active: 0, completed: 6, failed: 0 },
  }));
  client.on("evener/thread/jobs/list", ({ ref, scope }) => ({
    context: activityContext(ref),
    scope: scope ?? "session",
    jobs: Array.from({ length: 6 }, (_, index) =>
      activityJob({
        jobId: String(index),
        description: "",
        ownerRef: ref,
        command: index === 0 ? ref : `${ref} job ${index}`,
        terminal: true,
        outcome: "success",
        status: "completed",
      }),
    ),
    page: { complete: true, issues: [] },
  }));
  connectionStore.getState().connect(client);
  const view = render(<JobsTab now={NOW} scope={scope()} />);
  fireEvent.click(await screen.findByText("6 completed jobs"));
  expect(screen.getByText("remote:owner")).toBeTruthy();
  view.unmount();
  const again = render(<JobsTab now={NOW} scope={scope()} />);
  expect(await screen.findByText("remote:owner")).toBeTruthy();
  again.rerender(
    <JobsTab
      now={NOW}
      scope={deriveScope(
        createNavigationStore({ persistence: memoryNavigationPersistence() }).getState(),
        "other:owner",
        null,
        null,
      )}
    />,
  );
  await screen.findByText("6 completed jobs");
  expect(screen.queryByText("other:owner")).toBeNull();
});

test("closed terminal history discovers page-three live work and keeps its settled anchor and output", async () => {
  const client = activityClient();
  client.on("evener/thread/activity/read", ({ ref, scope }) => ({
    ...activitySummary(ref, scope),
    jobs: { known: true, total: 4, active: finished ? 0 : 1, completed: finished ? 4 : 3, failed: 0 },
  }));
  let finished = false;
  vi.stubGlobal("IntersectionObserver", ActivityBoundaryObserver);
  client.on("evener/thread/jobs/list", ({ ref, scope, cursor }) => ({
    context: activityContext(ref),
    scope: scope ?? "session",
    jobs:
      cursor === "third"
        ? [
            activityJob({
              description: "",
              jobId: "older-active",
              command: "older active",
              ownerRef: "source:owner",
              transcriptRef: "job:later-output",
              terminal: finished,
              status: finished ? "completed" : "running",
              outcome: finished ? "success" : undefined,
            }),
          ]
        : cursor
          ? [
              activityJob({
                description: "",
                jobId: "older-failed",
                command: "older failure",
                status: "command_exited_nonzero",
                terminal: true,
                outcome: "failed",
              }),
            ]
          : [
              activityJob({
                description: "",
                jobId: "ok",
                command: "hidden success",
                status: "completed",
                terminal: true,
                outcome: "success",
              }),
            ],
    page:
      cursor === "third"
        ? { complete: true, issues: [] }
        : { complete: false, nextCursor: cursor ? "third" : "next", issues: [] },
  }));
  try {
    connectionStore.getState().connect(client);
    activitySidebarStore.getState().openFor("remote:owner", "jobs");
    await act(async () => {
      render(
        <ActivityViewport sessionRef="remote:owner" tab="jobs" className="activity-viewport">
          <JobsTab now={NOW} scope={scope()} />
        </ActivityViewport>,
      );
    });
    expect(screen.queryByText("hidden success")).toBeNull();
    await act(async () => ActivityBoundaryObserver.intersect());
    expect(screen.queryByText("older active")).toBeNull();
    expect(screen.queryByText("older failure")).toBeNull();
    await act(async () => ActivityBoundaryObserver.intersect());
    await screen.findByText("older active");
    expect(screen.queryByText("older failure")).toBeNull();
    expect(screen.queryByText("hidden success")).toBeNull();
    expect(client.calls.filter((call) => call.method === "evener/thread/jobs/list")).toHaveLength(3);
    finished = true;
    act(() =>
      client.emitNotification(activityChangedNotification({ ref: "remote:owner", threadId: "owner" }, ["jobs"])),
    );
    await screen.findByText("3 completed jobs");
    await waitFor(() => expect(screen.queryByText("older active")).toBeNull());
    fireEvent.click(screen.getByText("3 completed jobs"));
    expect(screen.getByText("older failure")).toBeTruthy();
    const late = screen.getByRole("button", { name: /older active/ });
    expect(late.dataset.activityAnchor).toBe('job:["source:owner","older-active"]');
    expect(document.querySelectorAll('[data-activity-anchor=\'job:["source:owner","older-active"]\']')).toHaveLength(1);
    fireEvent.click(late);
    const opened = workspaceStore.getState().panes.find((pane) => pane.type === "transcript");
    expect(opened).toMatchObject({ slot: "secondary", params: { ref: "job:later-output", parentRef: "source:owner" } });
    expect(workspaceStore.getState().focusedPaneId).toBe(opened?.id);
  } finally {
    vi.unstubAllGlobals();
  }
});
test("an ended watch describes its condition once in past tense", async () => {
  const client = activityClient();
  client.on("evener/thread/watches/list", ({ ref, scope }) => ({
    context: activityContext(ref),
    scope: scope ?? "session",
    watches: [
      activityWatch(
        {
          note: "Check regression",
          active: false,
          endReason: "completed",
          deliveries: 1,
          outputMatch: "READY",
          target: "release-monitor",
        },
        ref,
      ),
    ],
    page: { complete: true, issues: [] },
  }));
  connectionStore.getState().connect(client);
  render(<WatchesTab now={NOW} scope={scope()} />);
  fireEvent.click(await screen.findByText("Check regression"));
  expect(screen.getByTestId("watch-facts").textContent).toBe("Watched release-monitor, matching READY");
  expect(screen.getAllByText("Check regression")).toHaveLength(1);
});
test("mobile toolbar Back from a job consumes the sheet history entry once", () => {
  const restore = installMobileViewport();
  const prior = window.history.state;
  try {
    const ws = workspaceStore.getState();
    const id = ws.openPane("session", { ref: "remote:owner" });
    activitySidebarStore.getState().openFor("remote:owner", "jobs");
    window.history.replaceState({ [OVERVIEW_HISTORY_KEY]: "overlay" }, "");
    const back = vi.spyOn(window.history, "back").mockImplementation(() => {});
    openActivityJob("job:output", "remote:owner");
    expect(activitySidebarStore.getState().open).toBe(false);
    expect(workspaceStore.getState().focusedPaneId).not.toBe(id);
    expect(back).not.toHaveBeenCalled();
    ws.focusPane(id);
    expect(back).toHaveBeenCalledOnce();
  } finally {
    restore();
    window.history.replaceState(prior, "");
  }
});

import { deferred } from "@evener/appwire-client/testing/deferred";
import { activityChangedNotification } from "@evener/appwire-client/testing/notifications";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { Profiler } from "react";
import { afterEach, expect, test, vi } from "vitest";
import { MotionProvider } from "../../motion";
import { LivenessLine } from "../../panes/session/transcript/flow/LivenessLine";
import { connectionStore, resetConnectionStoreForTests } from "../../stores/connection";
import { settleSessionActivityForTests } from "../../stores/sessionActivity";
import { activityClient, activityContext, activityJob, activitySummary } from "../../stores/sessionActivityTestUtils";
import { ActivitySidebar } from "../activitybar/ActivitySidebar";
import { ActivityBoundaryObserver } from "../activitybar/activityPagingTestUtils";
import { activitySidebarStore, resetActivitySidebarStoreForTests } from "../activitybar/activitySidebarStore";
import { resetMobileViewportForTests } from "../useIsMobile";
import { resetWorkspaceStoreForTests, workspaceStore } from "../workspace";
import { StatusBar } from "./StatusBar";
import { installFocusedScope, summaryOf } from "./scopeTestUtils";

afterEach(() => {
  cleanup();
  resetWorkspaceStoreForTests();
  resetActivitySidebarStoreForTests();
  resetConnectionStoreForTests();
  resetMobileViewportForTests();
});

test("four footer categories keep their owning pane and About has no chip", async () => {
  const ref = "remote:pane";
  installFocusedScope(ref, summaryOf({ ref, title: "Pane owner", tasks: { total: 5, done: 2 } }));
  workspaceStore.setState({
    panes: [
      { id: "selected", type: "transcript", params: { ref: "remote:focused" }, slot: "main" },
      { id: "pane-secondary", type: "transcript", params: { ref }, slot: "secondary" },
    ],
    focusedPaneId: "selected",
  });
  connectionStore.getState().connect(activityClient());
  render(<StatusBar sessionRef={ref} paneId="pane-secondary" leading={null} />);
  await screen.findByRole("button", { name: /Jobs, 2 of 201 running/ });
  const chips = screen.getAllByRole("button");
  expect(chips.map((chip) => chip.dataset.activityTab)).toEqual(["agents", "jobs", "watches", "tasks"]);
  expect(chips.every((chip) => chip.dataset.sessionRef === ref)).toBe(true);
  expect(chips.every((chip) => chip.dataset.paneId === "pane-secondary")).toBe(true);
  expect(chips.every((chip) => chip.dataset.chrome === "pill" && chip.dataset.orientation === "row")).toBe(true);
  expect(chips.every((chip) => chip.dataset.compact === undefined)).toBe(true);
  expect(chips.every((chip) => chip.getAttribute("aria-label")?.endsWith(" - open Overview"))).toBe(true);
  expect(screen.queryByRole("button", { name: /About/ })).toBeNull();
  for (const tab of ["agents", "jobs", "watches", "tasks"] as const) {
    act(() => workspaceStore.getState().focusPane("selected"));
    const chip = chips.find((chip) => chip.dataset.activityTab === tab);
    if (!chip) throw new Error(`Missing ${tab} chip`);
    fireEvent.click(chip);
    expect(workspaceStore.getState().focusedPaneId).toBe("pane-secondary");
    expect(activitySidebarStore.getState()).toMatchObject({ open: true, tab });
  }
});

test("uses its owning pane's session and focuses that pane before opening activity", async () => {
  const user = userEvent.setup();
  const client = activityClient();
  installFocusedScope("remote:focused");
  workspaceStore.setState({
    panes: [
      { id: "selected", type: "transcript", params: { ref: "remote:focused" }, slot: "main" },
      { id: "pane-secondary", type: "transcript", params: { ref: "remote:pane" }, slot: "secondary" },
    ],
    focusedPaneId: "selected",
  });
  connectionStore.getState().connect(client);

  render(<StatusBar sessionRef="remote:pane" paneId="pane-secondary" leading={<span>/work/pane</span>} />);

  expect(await screen.findByText("/work/pane")).toBeTruthy();
  await user.click(screen.getByRole("button", { name: /Jobs, 2 of 201 running/ }));
  expect(workspaceStore.getState().focusedPaneId).toBe("pane-secondary");
  expect(activitySidebarStore.getState()).toMatchObject({ open: true, tab: "jobs" });
  expect(
    client.calls
      .filter((call) => call.method.includes("activity"))
      .every((call) => (call.params as { ref?: string }).ref === "remote:pane"),
  ).toBe(true);
});

test.each(["button", "Escape"])("closing activity with %s restores its keyboard opener", async (gesture) => {
  const user = userEvent.setup();
  installFocusedScope("remote:keyboard");
  connectionStore.getState().connect(activityClient());
  render(
    <MotionProvider>
      <StatusBar sessionRef="remote:keyboard" paneId="selected" leading={null} />
      <ActivitySidebar />
    </MotionProvider>,
  );
  const opener = await screen.findByRole("button", { name: /Jobs, 2 of 201 running/ });
  opener.focus();
  await user.keyboard("{Enter}");
  const close = await screen.findByRole("button", { name: "Hide Overview" });
  close.focus();
  await user.keyboard(gesture === "button" ? "{Enter}" : "{Escape}");
  expect(activitySidebarStore.getState().open).toBe(false);
  expect(document.activeElement).toBe(opener);
});

test("an open activity sidebar returns focus to the latest pane's replacement chip", async ({ onTestFinished }) => {
  const user = userEvent.setup();
  installFocusedScope("remote:first");
  workspaceStore.setState({
    panes: [
      { id: "pane-first", type: "transcript", params: { ref: "remote:first" }, slot: "main" },
      { id: "pane-second", type: "transcript", params: { ref: "remote:second" }, slot: "secondary" },
    ],
    focusedPaneId: "pane-first",
  });
  connectionStore.getState().connect(activityClient());
  const first = render(<StatusBar sessionRef="remote:first" paneId="pane-first" leading={null} />);
  const second = render(<StatusBar sessionRef="remote:second" paneId="pane-second" leading={null} />);
  render(
    <MotionProvider>
      <ActivitySidebar />
    </MotionProvider>,
  );
  let focusedPaneWhenSidebarChanged: string | null = null;
  const stopObserving = activitySidebarStore.subscribe((state, previous) => {
    if (state.tab !== previous.tab) focusedPaneWhenSidebarChanged = workspaceStore.getState().focusedPaneId;
  });
  onTestFinished(stopObserving);

  await user.click(await within(first.container).findByRole("button", { name: /Agents, counts unknown/ }));
  await user.click(await within(second.container).findByRole("button", { name: /Jobs, 2 of 201 running/ }));

  expect(focusedPaneWhenSidebarChanged).toBe("pane-second");
  const close = await screen.findByRole("button", { name: "Hide Overview" });
  close.focus();
  second.unmount();
  const replacement = render(<StatusBar sessionRef="remote:second" paneId="pane-second" leading={null} />);
  const replacementChip = await within(replacement.container).findByRole("button", {
    name: /Jobs, 2 of 201 running/,
  });
  await user.click(close);

  expect(document.activeElement).toBe(replacementChip);
});

test("dismissing activity while focus is outside keeps the user's current focus", async () => {
  const user = userEvent.setup();
  installFocusedScope("remote:keyboard");
  connectionStore.getState().connect(activityClient());
  render(
    <MotionProvider>
      <StatusBar sessionRef="remote:keyboard" paneId="selected" leading={null} />
      <ActivitySidebar />
      <input aria-label="Message recipient" />
    </MotionProvider>,
  );
  const opener = await screen.findByRole("button", { name: /Jobs, 2 of 201 running/ });
  await user.click(opener);
  const input = screen.getByRole("textbox", { name: "Message recipient" });
  input.focus();
  await user.keyboard("{Escape}");
  expect(activitySidebarStore.getState().open).toBe(false);
  expect(document.activeElement).toBe(input);
});

test("closing after a transient opener disappears returns to the selected activity chip", async () => {
  const user = userEvent.setup();
  installFocusedScope("remote:keyboard");
  connectionStore.getState().connect(activityClient());
  render(
    <MotionProvider>
      <StatusBar sessionRef="remote:keyboard" paneId="selected" leading={null} />
      <ActivitySidebar />
    </MotionProvider>,
  );
  const trigger = render(
    <button type="button" onClick={() => activitySidebarStore.getState().openWith("jobs")}>
      Inspect job activity
    </button>,
  );
  await user.click(screen.getByRole("button", { name: "Inspect job activity" }));
  trigger.unmount();
  await user.click(await screen.findByRole("button", { name: "Hide Overview" }));
  expect(document.activeElement).toBe(screen.getByRole("button", { name: /Jobs, 2 of 201 running/ }));
});

test("a footer chip releases a held column scope and describes the focused conversation", async () => {
  const user = userEvent.setup();
  const client = activityClient();
  const context = (ref: string) => ({ ...activityContext(ref), sessionId: `sess-${ref}` });
  client.on("evener/thread/activity/read", ({ ref, scope }) => ({
    ...activitySummary(ref, scope),
    context: context(ref),
  }));
  client.on("evener/thread/jobs/list", ({ ref, scope }) => ({
    context: context(ref),
    scope: scope ?? "session",
    jobs: [activityJob({ ownerRef: ref, description: `job owned by ${ref}` })],
    page: { complete: true, issues: [] },
  }));
  connectionStore.getState().connect(client);
  installFocusedScope("remote:leaf");
  workspaceStore.setState({
    panes: [
      {
        id: "zoom",
        type: "sessionZoom",
        params: {
          ref: "remote:leaf",
          source: { type: "session", params: { ref: "remote:root" } },
          edges: [{ ownerRef: "remote:root", childRef: "remote:leaf", delegateId: "d1" }],
        },
        slot: "main",
      },
    ],
    focusedPaneId: "zoom",
  });
  // The inspector's footer names the focused leaf; a parent column's Overview
  // holds its scope first.
  render(
    <MotionProvider>
      <StatusBar sessionRef="remote:leaf" paneId="zoom" leading={null} />
      <ActivitySidebar />
    </MotionProvider>,
  );
  act(() => activitySidebarStore.getState().openFor("remote:column", "jobs"));
  const sidebar = () => within(screen.getByTestId("activity-sidebar"));
  await sidebar().findByRole("button", { name: /job owned by remote:column/ });
  // The footer chip is a focus-based request: it releases the held column
  // and describes the focused conversation instead.
  await user.click(await screen.findByRole("button", { name: /Jobs,/ }));
  await sidebar().findByRole("button", { name: /job owned by remote:leaf/ });
  expect(sidebar().queryByRole("button", { name: /job owned by remote:column/ })).toBeNull();
});

test("selected child gets authoritative counts before its navigation location exists", async () => {
  const ref = "remote:deep-child",
    client = activityClient();
  client.on("evener/thread/activity/read", ({ scope }) => ({
    ...activitySummary(ref, scope),
    context: {
      ...activityContext(ref),
      sessionId: "child",
      rootRef: "remote:root",
      parentRef: "remote:parent",
      ancestors: [
        { ref: "remote:root", sessionId: "root", title: "Root" },
        { ref: "remote:parent", sessionId: "parent", title: "Parent" },
      ],
    },
    delegates: { known: true, total: 20, active: 3, failed: 0, completed: 17 },
  }));
  installFocusedScope(ref);
  connectionStore.getState().connect(client);
  render(<StatusBar sessionRef={ref} paneId="selected" leading={null} />);
  expect(await screen.findByRole("button", { name: /Agents, 3 of 20 active/ })).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Root" })).toBeNull();
  expect(screen.queryByRole("button", { name: "Parent" })).toBeNull();
  expect(screen.queryByText("Finding session context…")).toBeNull();
  // The session's summary and its subtree's (the subagent count).
  expect(client.calls.map((c) => c.method)).toEqual([
    "thread/read",
    "evener/thread/activity/read",
    "evener/thread/activity/read",
  ]);
  expect(client.calls.every((c) => (c.params as { ref?: string }).ref === ref)).toBe(true);
  fireEvent.click(screen.getByRole("button", { name: /Jobs, 2 of 201 running/ }));
  expect(activitySidebarStore.getState()).toMatchObject({ open: true, tab: "jobs" });
});

test("unknown counts remain unknown and pending ancestry is explicit", async () => {
  const ref = "remote:pending",
    client = activityClient();
  client.on("evener/thread/activity/read", ({ scope }) => ({
    ...activitySummary(ref, scope),
    context: { ...activityContext(ref), ancestryKnown: false },
    delegates: { known: false, active: 17, total: 99, completed: 0, failed: 0 },
  }));
  client.on("evener/thread/delegates/list", ({ scope }) => ({
    context: { ...activityContext(ref), ancestryKnown: false },
    scope: scope ?? "session",
    delegates: [],
    page: { complete: true, issues: [] },
  }));
  installFocusedScope(ref);
  connectionStore.getState().connect(client);
  activitySidebarStore.getState().openWith("agents");
  render(
    <MotionProvider>
      <StatusBar sessionRef={ref} paneId="selected" leading={null} />
      <ActivitySidebar />
    </MotionProvider>,
  );
  await waitFor(() => expect(screen.getByRole("button", { name: /Agents, counts unknown/ })).toBeTruthy());
  expect(screen.getByRole("tab", { name: "Agents, counts unknown" }).textContent).toContain("—");
  expect(screen.getByRole("button", { name: /Agents, counts unknown/ }).textContent).toContain("—");
  expect(screen.getAllByText("Finding session context…")).toHaveLength(1);
  expect(screen.queryByRole("button", { name: /Agents, 0 of/ })).toBeNull();
  expect(client.calls.filter((c) => c.method === "evener/thread/jobs/list")).toHaveLength(0);
});

test("activity chips follow tasks and watches without committing equal summary or navigation counts", async () => {
  const ref = "remote:tasks",
    client = activityClient();
  let watches = 0;
  client.on("evener/thread/activity/read", ({ ref, scope }) => ({
    ...activitySummary(ref, scope),
    watches: { known: true, active: watches, total: watches, completed: 0, failed: 0 },
  }));
  const publishTasks = (done: number) =>
    installFocusedScope(ref, summaryOf({ ref, title: "Tasks owner", tasks: { total: 5, done } }));
  publishTasks(2);
  connectionStore.getState().connect(client);
  let commits = 0;
  const { container } = render(
    <Profiler
      id="statusbar"
      onRender={() => {
        commits++;
      }}
    >
      <StatusBar sessionRef={ref} paneId="selected" leading={null} />
    </Profiler>,
  );
  const counts = (tab: string) => container.querySelector(`[data-activity-tab="${tab}"]`)?.textContent?.match(/\d+/g);
  await waitFor(() => expect(counts("watches")).toEqual(["0", "0"]));
  expect(counts("tasks")).toEqual(["2", "5"]);
  const refresh = () =>
    act(async () => {
      client.emitNotification(activityChangedNotification({ ref, threadId: "owner" }, ["summary"]));
      await settleSessionActivityForTests(client, ref, "session", "summary");
      await settleSessionActivityForTests(client, ref, "subtree", "summary");
    });
  commits = 0;
  await refresh();
  expect(client.calls.filter(({ method }) => method === "evener/thread/activity/read")).toHaveLength(4);
  expect.soft(commits).toBe(0);
  commits = 0;
  act(() => publishTasks(2));
  expect.soft(commits).toBe(0);
  act(() => publishTasks(3));
  expect(counts("tasks")).toEqual(["3", "5"]);
  watches = 1;
  await refresh();
  expect(counts("watches")).toEqual(["1", "1"]);
  fireEvent.click(screen.getByRole("button", { name: /3\D+5/ }));
  expect(activitySidebarStore.getState().tab).toBe("tasks");
});

test("the Tasks chip counts cancelled tasks toward its settled count", async () => {
  const ref = "remote:tasks-cancelled",
    client = activityClient();
  installFocusedScope(ref, summaryOf({ ref, title: "Tasks owner", tasks: { total: 5, done: 2, cancelled: 1 } }));
  connectionStore.getState().connect(client);
  render(<StatusBar sessionRef={ref} paneId="selected" leading={null} />);
  const chip = await screen.findByRole("button", { name: /Tasks, 3 of 5 settled/ });
  expect(chip.textContent).toContain("3/5");
});

test("footer and tabs explain summary counts through paging and activity changes", async () => {
  vi.stubGlobal("IntersectionObserver", ActivityBoundaryObserver);
  const ref = "remote:counts";
  const client = activityClient();
  let active = 2;
  let total = 6;
  const summary = ({ scope }: { scope?: "session" | "subtree" }) => ({
    ...activitySummary(ref, scope),
    delegates: { known: true, active: 0, total: 2, completed: 2, failed: 0 },
    jobs: { known: true, active, total, completed: total - active, failed: 0 },
    watches: { known: true, active: 2, total: 3, completed: 1, failed: 0 },
  });
  const page = deferred<{
    context: ReturnType<typeof activityContext>;
    scope: "session";
    jobs: ReturnType<typeof activityJob>[];
    page: { complete: boolean; issues: [] };
  }>();
  client.on("evener/thread/activity/read", summary);
  client.on("evener/thread/jobs/list", ({ cursor }) =>
    cursor
      ? page.promise
      : {
          context: activityContext(ref),
          scope: "session",
          jobs: [activityJob({ ownerRef: ref })],
          page: { complete: false, issues: [], nextCursor: "next" },
        },
  );
  installFocusedScope(ref, summaryOf({ ref, title: "Count owner", tasks: { done: 1, total: 4 } }));
  connectionStore.getState().connect(client);
  activitySidebarStore.getState().openWith("jobs");
  render(
    <MotionProvider>
      <StatusBar sessionRef={ref} paneId="selected" leading={null} />
      <ActivitySidebar />
    </MotionProvider>,
  );
  const footer = within(screen.getByTestId("statusbar"));
  await screen.findByRole("tab", { name: "Jobs, 2 of 6 running" });
  const expectCounts = (running: number, retained: number) => {
    expect(
      footer.getByRole("button", { name: `Jobs, ${running} of ${retained} running - open Overview` }).textContent,
    ).toContain(`${running}/${retained}`);
    expect(screen.getByRole("tab", { name: `Jobs, ${running} of ${retained} running` }).textContent).toContain(
      `${running}/${retained}`,
    );
  };
  expectCounts(2, 6);
  expect(footer.getByText("Jobs")).toBeTruthy();
  expect(footer.getByRole("button", { name: /Jobs, 2 of 6 running/ }).title).toBe("Jobs, 2 of 6 running");
  // The tab carries its label and its count as two separate elements.
  const watchesTab = within(screen.getByRole("tab", { name: "Watches, 2 of 3 armed" }));
  expect(watchesTab.getByText("Watches")).not.toBe(watchesTab.getByText("2/3"));
  expect(footer.getByRole("button", { name: /Agents, 0 of 2 active/ }).textContent).toContain("0/2");
  expect(screen.getByRole("tab", { name: "Agents, 0 of 2 active" })).toBeTruthy();
  expect(screen.getByRole("tab", { name: "Watches, 2 of 3 armed" })).toBeTruthy();
  expect(screen.getByRole("tab", { name: "Tasks, 1 of 4 settled" })).toBeTruthy();
  expect(screen.queryByText("Overview kind")).toBeNull();
  await act(async () => ActivityBoundaryObserver.intersect());
  expectCounts(2, 6);
  await act(async () => {
    page.resolve({
      context: activityContext(ref),
      scope: "session",
      jobs: [activityJob({ jobId: "second", ownerRef: ref, description: "Second job", command: "Second job" })],
      page: { complete: true, issues: [] },
    });
    await page.promise;
  });
  await screen.findByRole("button", { name: /Second job/ });
  expectCounts(2, 6);
  active = 1;
  total = 7;
  act(() => client.emitNotification(activityChangedNotification({ ref, threadId: "owner" }, ["summary"])));
  await screen.findByRole("tab", { name: "Jobs, 1 of 7 running" });
  expectCounts(1, 7);
});

// "Running subagents" means every open subagent at every depth, on every web
// surface that counts them. In this tree the session has one child of its
// own, still running, and that child runs two more: the chip, the sidebar's
// Agents tab and the liveness line all say 3 of 4, never the session's own 1.
test("the chip, the sidebar and the liveness line count subagents at every depth", async () => {
  const ref = "remote:nested";
  const client = activityClient();
  client.on("evener/thread/activity/read", ({ ref, scope }) => ({
    ...activitySummary(ref, scope),
    delegates:
      scope === "subtree"
        ? { known: true, total: 4, active: 3, failed: 0, completed: 1 }
        : { known: true, total: 1, active: 1, failed: 0, completed: 0 },
  }));
  installFocusedScope(ref);
  connectionStore.getState().connect(client);
  render(
    <MotionProvider>
      <StatusBar sessionRef={ref} paneId="selected" leading={null} />
      <ActivitySidebar />
      <LivenessLine lastFrameAt={0} now={60_000} active={true} sessionRef={ref} turnId="turn_0" />
    </MotionProvider>,
  );
  const chip = await screen.findByRole("button", { name: /Agents, 3 of 4 active/ });
  await waitFor(() => expect(screen.getByTestId("liveness-line").textContent).toBe("Waiting on 3 subagents"));
  fireEvent.click(chip);
  expect(await screen.findByRole("tab", { name: "Agents, 3 of 4 active" })).toBeTruthy();
});

import type { AppwireClientLike, GitHeadParams, GitHeadResponse, ThreadReadResponse } from "@evener/appwire-client";
import { deferred } from "@evener/appwire-client/testing/deferred";
import { activityChangedNotification } from "@evener/appwire-client/testing/notifications";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { MotionProvider } from "../../motion";
import { WORK_TICK_MS } from "../../panes/session/liveness";
import { CommittedSession } from "../../panes/session/testing/CommittedSession";
import { installLocalStorage, MemoryStorage } from "../../storageTestUtils";
import { connectionStore, resetConnectionStoreForTests } from "../../stores/connection";
import { sessionActivitySnapshot } from "../../stores/sessionActivity";
import {
  activityClient,
  activityDetailsThread,
  activityThread,
  answerActivityRead,
} from "../../stores/sessionActivityTestUtils";
import { resetThreadsStoreForTests, threadsStore } from "../../stores/threads";
import { ClientProvider } from "../clientContext";
import { installFocusedScope, summaryOf } from "../statusbar/scopeTestUtils";
import { documentPaneState, resetWorkspaceStoreForTests, workspaceStore } from "../workspace";
import { ActivitySidebar } from "./ActivitySidebar";
import { activitySidebarStore, resetActivitySidebarStoreForTests } from "./activitySidebarStore";

const ref = "remote:about-owner";
function mountSidebar(client: AppwireClientLike) {
  return render(
    <ClientProvider client={client}>
      <MotionProvider>
        <ActivitySidebar />
      </MotionProvider>
    </ClientProvider>,
  );
}

// The About tests' shared scaffold: a client answering thread/read (and
// evener/git/head when given), connected, with the scope focused and the
// sidebar opened on About. Returns the client for injections and call audits.
function mountAbout(
  scopeRef: string,
  options: {
    thread?: (ref: string | undefined) => ThreadReadResponse;
    gitHead?: (params: GitHeadParams) => GitHeadResponse | Promise<GitHeadResponse>;
  } = {},
) {
  const client = activityClient();
  client.on("thread/read", ({ ref }) => (options.thread ?? activityDetailsThread)(ref));
  if (options.gitHead) client.on("evener/git/head", options.gitHead);
  connectionStore.getState().connect(client);
  installFocusedScope(scopeRef);
  activitySidebarStore.getState().openWith("about");
  mountSidebar(client);
  return client;
}
beforeEach(() => installLocalStorage(new MemoryStorage()));
afterEach(() => {
  cleanup();
  resetWorkspaceStoreForTests();
  resetActivitySidebarStoreForTests();
  resetThreadsStoreForTests();
  resetConnectionStoreForTests();
  vi.restoreAllMocks();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

test("About renders the explicit remote session's hydrated accounting", async () => {
  const current = "Review the release notes";
  const updated = "2026-11-30T20:15:00.000Z";
  const client = activityClient();
  client.on("evener/thread/activity/read", (params) => {
    const summary = answerActivityRead(params);
    if (params.scope === "subtree")
      summary.delegates = { known: true, active: 5, failed: 3, completed: 113, total: 121 };
    return summary;
  });
  client.on("thread/read", ({ ref }) => {
    const response = activityDetailsThread(ref);
    if (response.thread.evener) {
      response.thread.evener.goal = { objective: "Ship the release notes", status: "blocked", iterations: 1 };
      response.thread.evener.sessionUrls = [
        {
          id: "u-web",
          url: "https://example.com/pr/1",
          label: "Pull request",
          addedBy: "human",
          addedAt: Math.floor(Date.now() / 1000) - 120,
        },
        {
          id: "u-file",
          url: "file:///work/session/README.md",
          label: "Spec",
          addedBy: "human",
          addedAt: Math.floor(Date.now() / 1000) - 3600,
        },
        { id: "u-custom", url: "custom://item/42", label: "Custom ref", addedBy: "human" },
      ];
    }
    return response;
  });
  connectionStore.getState().connect(client);
  installFocusedScope(
    ref,
    summaryOf({
      ref,
      title: "Release",
      updated_at: updated,
      subagents: { running: 1, done: 2, failed: 0 },
      tasks: { total: 7, done: 3, cancelled: 1, current_id: 5, current },
    }),
  );
  activitySidebarStore.getState().openWith("about");
  mountSidebar(client);
  await findSessionId("about-owner");
  expect(screen.getByTestId("session-details-goal").textContent).toContain("Ship the release notes");
  expect(screen.getByTestId("session-details-goal-status").textContent).toBe("blocked");
  expect(screen.getByTestId("session-details-model").textContent).toContain("anthropic/claude-sonnet");
  expect(screen.getByTestId("session-details-state").textContent).toContain("Idle");
  const region = screen.getByTestId("session-details-context").closest("section")!;
  const heading = within(region).getByRole("heading", { level: 3 });
  expect(heading.id).toBeTruthy();
  expect(region.getAttribute("aria-labelledby")).toBe(heading.id);
  expect(screen.getByTestId("session-details-context").textContent).toContain("42%");
  expect(screen.getByTestId("session-details-context").textContent).toContain("58K left");
  expect(screen.getByTestId("session-details-tokens").textContent).toContain("↑100K");
  expect(screen.getByTestId("session-details-tokens").textContent).toContain("↓20K");
  expect(screen.getByTestId("session-details-cost").textContent).toContain("~$1.00");
  expect(screen.getByTestId("session-details-work-time").textContent).toContain("4s");
  // Progress lives in the tab labels. Delegate totals include active work.
  const counts = (name: RegExp) => screen.getByRole("tab", { name }).getAttribute("aria-label")?.match(/\d+/g);
  await waitFor(() => expect(counts(/^Agents/)).toEqual(["5", "121"]));
  expect(counts(/^Tasks/)).toEqual(["4", "7"]);
  expect(screen.getByTestId("session-details-cwd").textContent).toContain("/work/session");
  expect(screen.getByTestId("session-details-project").textContent).toContain("/work");
  expect(screen.getByTestId("session-details-branch").textContent).toContain("feature/overview");
  expect(screen.getByTestId("session-details-created")).toBeTruthy();
  expect(screen.getByTestId("session-details-updated").querySelector("time")?.dateTime).toBe(updated);
  expect(screen.getAllByRole("tab").map((el) => el.getAttribute("aria-label")?.split(",")[0])).toEqual([
    "About",
    "Links",
    "Agents",
    "Jobs",
    "Watches",
    "Tasks",
  ]);
  expect(screen.getByRole("tab", { name: "About" }).textContent).toBe("About");
  expect(screen.getByRole("tab", { name: /^Links/ }).getAttribute("aria-label")).toContain("3");
  // About no longer buries links beneath metadata; they live on the dedicated Links tab.
  expect(screen.queryByTestId("about-link-u-web")).toBeNull();
  fireEvent.click(screen.getByRole("tab", { name: /^Links/ }));
  const webLink = await screen.findByTestId("about-link-u-web");
  expect(webLink.tagName).toBe("A");
  expect(webLink.getAttribute("href")).toBe("https://example.com/pr/1");
  expect(webLink.getAttribute("target")).toBe("_blank");
  expect(webLink.getAttribute("rel")?.split(/\s+/)).toEqual(expect.arrayContaining(["noopener", "noreferrer"]));
  expect(screen.getByText("Pull Requests")).toBeTruthy();
  expect(within(webLink).queryByText("https://example.com/pr/1")).toBeNull();
  expect(webLink.getAttribute("title")).toBe(webLink.getAttribute("href"));
  expect(webLink.querySelector("[data-destination]")?.getAttribute("data-destination")).toBe(
    webLink.getAttribute("href"),
  );
  fireEvent.focus(webLink);
  fireEvent.pointerOver(webLink);
  expect(screen.queryByTestId("session-links-destination")).toBeNull();
  // Every link carries its added time in either order. A local file row is
  // itself the control that opens it beside: no separate open symbol.
  const fileLink = screen.getByTestId("about-link-u-file");
  expect(screen.getByRole("link", { name: /^Spec/ })).toBe(fileLink);
  expect(within(fileLink).queryByRole("button")).toBeNull();
  const addedTime = (row: HTMLElement) => row.querySelector('[data-activity-time][data-meaning="added"]');
  expect(addedTime(webLink)?.textContent?.trim()).toBeTruthy();
  expect(addedTime(fileLink)?.textContent?.trim()).toBeTruthy();
  fireEvent.click(screen.getByRole("radio", { name: "Recent" }));
  expect(addedTime(screen.getByTestId("about-link-u-web"))).toBeTruthy();
  expect(addedTime(screen.getByTestId("about-link-u-file"))).toBeTruthy();
  const customRow = screen.getByTestId("about-link-u-custom");
  expect(customRow.querySelector("[data-activity-time]")).toBeNull();
  expect(within(customRow).queryByRole("link")).toBeNull();
  expect(within(customRow).queryByRole("button")).toBeNull();
  // Mode toggle switches cleanly between Recent and Grouped categories, and
  // filter narrows the list.
  fireEvent.click(screen.getByRole("radio", { name: "Grouped" }));
  expect(screen.getByText("Pull Requests")).toBeTruthy();
  expect(screen.getByText("Local files")).toBeTruthy();
  fireEvent.change(screen.getByRole("searchbox", { name: "Filter links" }), { target: { value: "Spec" } });
  expect(screen.queryByTestId("about-link-u-web")).toBeNull();
  expect(screen.getByTestId("about-link-u-file")).toBeTruthy();
  // The shell's eager catalog warm (stores/commandCatalog) reads
  // evener/command/list on connect; About's own contract is no collection
  // reads, which is what the remaining /list methods would be.
  expect(client.calls.some((call) => call.method.endsWith("/list") && call.method !== "evener/command/list")).toBe(
    false,
  );
});

test.each([
  { root: "artifacts", dir: "/state/projects/p/sessions/s/artifacts", path: "reports/audit.md" },
  { root: "scratch", dir: "/tmp/evener-1000/scratch/s/s", path: "notes/report.md" },
] as const)("Links opens a file URL under the session's $root root", async ({ root, dir, path }) => {
  const client = activityClient();
  client.on("thread/read", ({ ref: readRef }) => {
    const response = activityDetailsThread(readRef);
    const evener = response.thread.evener;
    if (evener) {
      evener.artifactsDir = root === "artifacts" ? dir : undefined;
      evener.scratchDir = root === "scratch" ? dir : undefined;
      evener.sessionUrls = [{ id: "u-file", url: `file://${dir}/${path}`, label: "Local report", addedBy: "agent" }];
    }
    return response;
  });
  connectionStore.getState().connect(client);
  installFocusedScope(ref, summaryOf({ ref, title: "Release" }));
  activitySidebarStore.getState().openWith("about");
  mountSidebar(client);
  await findSessionId("about-owner");
  fireEvent.click(screen.getByRole("tab", { name: /^Links/ }));
  const row = await screen.findByTestId("about-link-u-file");
  // A modified click stays with the browser, as it does for a transcript file
  // link; only a plain click opens the document beside the session.
  fireEvent.click(row, { metaKey: true });
  expect(workspaceStore.getState().panes.find((pane) => pane.type === "doc")).toBeUndefined();
  fireEvent.click(row);

  const document = workspaceStore.getState().panes.find((pane) => pane.type === "doc");
  if (!document) throw new Error("open beside did not create a document pane");
  expect(document.params).toMatchObject({
    session: ref,
    path,
    root,
    ...(root === "artifacts" ? { artifactTarget: `${dir}/${path}` } : { scratchTarget: `${dir}/${path}` }),
    kind: "file",
  });
  expect(documentPaneState(document)?.reference).toMatchObject({ root, readTarget: `${dir}/${path}` });
});

test.each(["ended", "closed"] as const)("About preserves %s accounting without live context", async (status) => {
  const client = activityClient();
  client.on("thread/read", ({ ref }) => activityDetailsThread(ref, { status: { type: status } }));
  connectionStore.getState().connect(client);
  installFocusedScope(ref);
  activitySidebarStore.getState().openWith("about");
  mountSidebar(client);
  await findSessionId("about-owner");
  expect(screen.getByText("Ended")).toBeTruthy();
  expect(screen.queryByTestId("session-details-context")).toBeNull();
  expect(screen.getByTestId("session-details-work-time").textContent?.match(/\d+/g)).toEqual(["4"]);
  expect(screen.getByTestId("session-details-cost").textContent).toContain("~$1.00");
  expect(screen.getByTestId("session-details-tokens").textContent).toContain("↑100K");
  expect(screen.getByTestId("session-details-tokens").textContent).toContain("↓20K");
});

test("About omits unavailable accounting and empty sections", async () => {
  const client = activityClient();
  client.on("thread/read", ({ ref }) => {
    const response = activityThread(ref);
    response.thread.cwd = "";
    return response;
  });
  connectionStore.getState().connect(client);
  installFocusedScope(ref);
  activitySidebarStore.getState().openWith("about");
  mountSidebar(client);
  await findSessionId("owner");
  expect(screen.queryByRole("region", { name: "Context window" })).toBeNull();
  expect(screen.queryByRole("region", { name: "Usage" })).toBeNull();
  expect(screen.queryByTestId("session-progress-subagents")).toBeNull();
  expect(screen.queryByTestId("about-link-u-web")).toBeNull();
  // This session runs on another host, which its ref alone establishes, so
  // Location keeps that one row; the directory the read left out stays absent.
  expect(screen.queryByTestId("session-details-cwd")).toBeNull();
  expect(screen.getByTestId("session-details-host").textContent).toContain("remote");
  expect(screen.queryByTestId("session-details-goal")).toBeNull();
  expect(screen.queryByTestId("session-details-context")).toBeNull();
  expect(screen.queryByTestId("session-details-cost")).toBeNull();
  expect(screen.queryByTestId("session-details-tokens")).toBeNull();
  expect(screen.queryByTestId("session-details-work-time")).toBeNull();
});

test("About clears A immediately while B's model read is pending", async () => {
  const pendingB = deferred<ThreadReadResponse>();
  const client = activityClient();
  client.on("thread/read", ({ ref }) =>
    ref === "remote:b" ? pendingB.promise : activityDetailsThread(ref, { id: "identity-A" }),
  );
  connectionStore.getState().connect(client);
  installFocusedScope("remote:a");
  activitySidebarStore.getState().openWith("about");
  mountSidebar(client);
  await findSessionId("identity-A");
  act(() => installFocusedScope("remote:b"));
  expect(screen.queryByText("identity-A")).toBeNull();
  expect(screen.getByRole("status", { name: "Loading" })).toBeTruthy();
  await act(async () => pendingB.resolve(activityDetailsThread("remote:b", { id: "identity-B" })));
  await findSessionId("identity-B");
  expect(screen.queryByText("identity-A")).toBeNull();
});

test.each(["close", "switch-tab"] as const)(
  "About fences an abandoned read after %s and reacquisition",
  async (leave) => {
    const oldRead = deferred<ThreadReadResponse>();
    const newRead = deferred<ThreadReadResponse>();
    let richReads = 0;
    const client = activityClient();
    client.on("thread/read", (params) => {
      if (!params.includeTurns) return activityThread(params.ref);
      richReads += 1;
      return richReads === 1 ? oldRead.promise : newRead.promise;
    });
    connectionStore.getState().connect(client);
    installFocusedScope(ref);
    activitySidebarStore.getState().openWith("about");
    mountSidebar(client);
    await waitFor(() => expect(richReads).toBe(1));
    const sidebar = screen.getByTestId("activity-sidebar");
    act(() => {
      if (leave === "close") activitySidebarStore.getState().close();
      else activitySidebarStore.getState().setTab("jobs");
    });
    if (leave === "close") await waitFor(() => expect(sidebar.isConnected).toBe(false));
    await waitFor(() => expect(threadsStore.getState().threads.has(ref)).toBe(false));
    if (leave === "switch-tab") {
      await waitFor(() => expect(screen.getByRole("tab", { name: /Jobs/ }).getAttribute("aria-selected")).toBe("true"));
    }
    act(() => activitySidebarStore.getState().openWith("about"));
    await waitFor(() => expect(richReads).toBe(2));
    await act(async () => newRead.resolve(activityDetailsThread(ref, { id: "accepted-new" })));
    await findSessionId("accepted-new");
    await act(async () => oldRead.resolve(activityDetailsThread(ref, { id: "obsolete-old" })));
    expect(screen.queryByText("obsolete-old")).toBeNull();
    expect(screen.getByText("accepted-new")).toBeTruthy();
  },
);

test("rapid reopen during About exit preserves its pending reader", async () => {
  const pending = deferred<ThreadReadResponse>();
  let richReads = 0;
  const client = activityClient();
  client.on("thread/read", (params) => {
    if (!params.includeTurns) return activityThread(params.ref);
    richReads += 1;
    return pending.promise;
  });
  connectionStore.getState().connect(client);
  installFocusedScope(ref);
  activitySidebarStore.getState().openWith("about");
  mountSidebar(client);
  await waitFor(() => expect(richReads).toBe(1));
  const sidebar = screen.getByTestId("activity-sidebar");
  act(() => activitySidebarStore.getState().close());
  expect(sidebar.isConnected).toBe(true);
  act(() => activitySidebarStore.getState().openWith("about"));
  expect(screen.getByTestId("activity-sidebar")).toBe(sidebar);
  await act(async () => pending.resolve(activityDetailsThread(ref, { id: "preserved-read" })));
  await findSessionId("preserved-read");
  expect(richReads).toBe(1);
});

test("About accepts a replacement instance at the same public ref", async () => {
  let instance = "instance-first";
  const client = activityClient();
  client.on("thread/read", ({ ref }) => {
    const response = activityDetailsThread(ref, { id: instance });
    if (response.thread.evener) response.thread.evener.instanceId = instance;
    return response;
  });
  connectionStore.getState().connect(client);
  installFocusedScope(ref);
  activitySidebarStore.getState().openWith("about");
  mountSidebar(client);
  await findSessionId("instance-first");
  instance = "instance-replacement";
  act(() => client.emitNotification({ method: "evener/thread/resync", params: { ref, threadId: "instance-first" } }));
  await findSessionId("instance-replacement");
  expect(screen.queryByText("instance-first")).toBeNull();
  expect(threadsStore.getState().threads.get(ref)?.instanceId).toBe("instance-replacement");
});

test("About releases prior collection demand through invalidation and reconnect", async () => {
  const client = activityClient();
  let summaries = 0;
  client.on("evener/thread/activity/read", (params) => {
    summaries += 1;
    return answerActivityRead(params);
  });
  client.on("thread/read", ({ ref }) => activityDetailsThread(ref));
  connectionStore.getState().connect(client);
  installFocusedScope(ref);
  activitySidebarStore.getState().openWith("agents");
  mountSidebar(client);
  await screen.findByRole("button", { name: /inspect/ });
  fireEvent.click(screen.getByRole("tab", { name: "About" }));
  await findSessionId("about-owner");
  const delegateReads = client.calls.filter((call) => call.method === "evener/thread/delegates/list").length;
  const summaryReads = summaries;
  act(() => client.emitNotification(activityChangedNotification({ ref, threadId: "owner" }, ["summary", "delegates"])));
  await waitFor(() => {
    expect(summaries).toBeGreaterThan(summaryReads);
    expect(sessionActivitySnapshot(client, ref, "session")?.summaryState.loading).toBe(false);
  });
  expect(client.calls.filter((call) => call.method === "evener/thread/delegates/list")).toHaveLength(delegateReads);
  const beforeReconnect = summaries;
  const hydration = threadsStore.getState().hydrations.get(ref) ?? 0;
  act(() => client.emitStateChange("reconnecting"));
  act(() => client.emitReady());
  await waitFor(() => {
    expect(summaries).toBeGreaterThan(beforeReconnect);
    expect(sessionActivitySnapshot(client, ref, "session")?.summaryState.loading).toBe(false);
    expect(threadsStore.getState().hydrations.get(ref)).toBeGreaterThan(hydration);
  });
  expect(screen.getByText("about-owner")).toBeTruthy();
  expect(client.calls.filter((call) => call.method === "evener/thread/delegates/list")).toHaveLength(delegateReads);
  expect(
    client.calls.filter(
      (call) =>
        call.method === "evener/thread/jobs/list" ||
        call.method === "evener/thread/watches/list" ||
        call.method === "evener/tasks/list",
    ),
  ).toHaveLength(0);
});

test("leaving About releases its rich model while the sidebar keeps its summary", async () => {
  const client = activityClient();
  client.on("thread/read", ({ ref }) => activityDetailsThread(ref));
  connectionStore.getState().connect(client);
  installFocusedScope(ref);
  activitySidebarStore.getState().openWith("about");
  mountSidebar(client);
  await findSessionId("about-owner");
  expect(
    client.calls.some(
      (call) => call.method === "thread/read" && (call.params as { includeTurns: boolean }).includeTurns,
    ),
  ).toBe(true);
  fireEvent.click(screen.getByRole("tab", { name: /Jobs/ }));
  await screen.findByText("No jobs at this level.");
  await waitFor(() => expect(threadsStore.getState().threads.has(ref)).toBe(false));
  expect(sessionActivitySnapshot(client, ref, "session")?.summary?.context.ref).toBe(ref);
});

test("closing About preserves the independent conversation's updating model", async () => {
  const client = activityClient();
  client.on("thread/read", ({ ref }) => {
    const details = activityDetailsThread(ref);
    // A session the status notification makes working has a Stop; an
    // all-false capability set would trip the stopless-composer breadcrumb
    // (kata 5gdv) that exists to describe the live defect.
    details.thread.evener = {
      ...details.thread.evener,
      capabilities: {
        send: false,
        steer: true,
        interrupt: true,
        compact: true,
        clear: true,
        forkFromTurn: false,
        shutdown: true,
        changeModel: true,
        changeVisionModel: true,
        queue: false,
        goal: false,
        sharedNotes: false,
        rename: false,
      },
    };
    return details;
  });
  connectionStore.getState().connect(client);
  installFocusedScope(ref);
  activitySidebarStore.getState().openWith("about");
  mountSidebar(client);
  await findSessionId("about-owner");
  const conversation = render(
    <ClientProvider client={client}>
      <MotionProvider>
        <CommittedSession focused={false} params={{ ref }} paneId="conversation-proof" />
      </MotionProvider>
    </ClientProvider>,
  );
  await screen.findByText("Send the first message");
  const sidebar = screen.getByTestId("activity-sidebar");
  act(() => activitySidebarStore.getState().close());
  await waitFor(() => expect(sidebar.isConnected).toBe(false));
  expect(threadsStore.getState().threads.has(ref)).toBe(true);
  const unsubscribes = client.calls.filter((call) => call.method === "thread/unsubscribe").length;
  act(() =>
    client.emitNotification({
      method: "thread/status/changed",
      params: { ref, threadId: "about-owner", status: { type: "active" } },
    }),
  );
  await waitFor(() => expect(threadsStore.getState().threads.get(ref)?.status.type).toBe("active"));
  // The conversation's empty face follows the status: the active turn turns
  // the dormant empty state into the waiting one.
  expect(screen.getByText("Waiting for the first reply")).toBeTruthy();
  expect(client.calls.filter((call) => call.method === "thread/unsubscribe")).toHaveLength(unsubscribes);
  conversation.unmount();
  await waitFor(() => expect(threadsStore.getState().threads.has(ref)).toBe(false));
});

test("visible About work time advances during an active turn", async () => {
  const now = 1_780_000_000_000;
  const client = activityClient();
  client.on("thread/read", ({ ref }) => {
    const response = activityDetailsThread(ref, { status: { type: "active" } });
    if (response.thread.evener) response.thread.evener.activeTurnStartedAt = now - 10_000;
    return response;
  });
  connectionStore.getState().connect(client);
  await threadsStore.getState().ensureThread(ref);
  installFocusedScope(ref);
  vi.useFakeTimers({ now });
  activitySidebarStore.getState().openWith("about");
  await act(async () => {
    mountSidebar(client);
  });
  act(() => threadsStore.getState().releaseThread(ref));
  expect(screen.getByTestId("session-details-work-time").textContent).toContain("14s");
  act(() => vi.advanceTimersByTime(WORK_TICK_MS * 2));
  expect(screen.getByTestId("session-details-work-time").textContent).toContain(`${14 + (2 * WORK_TICK_MS) / 1000}s`);
  expect(activitySidebarStore.getState().tab).toBe("about");
  act(() =>
    client.emitNotification({
      method: "thread/status/changed",
      params: { ref, threadId: "about-owner", status: { type: "ended" } },
    }),
  );
  expect(screen.getByText("Ended")).toBeTruthy();
  expect(screen.queryByTestId("session-details-context")).toBeNull();
  const usage = screen.getByRole("region", { name: "Usage" });
  expect(within(usage).getByTestId("session-details-tokens")).toBeTruthy();
});

test("About keeps accepted accounting during disconnection and refreshes on ready", async () => {
  let cost = "~$1.00";
  const client = activityClient();
  client.on("thread/read", ({ ref, requestGeneration }) => {
    const response = activityDetailsThread(ref);
    if (response.thread.evener) response.thread.evener.cost = cost;
    response.bootGeneration = "1";
    response.epoch = 1;
    response.snapshot = { incarnation: "inc-about", length: 0 };
    response.requestGeneration = requestGeneration;
    return response;
  });
  connectionStore.getState().connect(client);
  installFocusedScope(ref);
  activitySidebarStore.getState().openWith("about");
  mountSidebar(client);
  await findSessionId("about-owner");
  expect(screen.getByTestId("session-details-cost").textContent).toContain("~$1.00");
  act(() => client.emitStateChange("reconnecting"));
  expect(screen.getByText("about-owner")).toBeTruthy();
  expect(screen.getByTestId("session-details-cost").textContent).toContain("~$1.00");
  cost = "~$2.00";
  act(() => client.emitReady());
  await waitFor(() => expect(screen.getByTestId("session-details-cost").textContent).toContain("~$2.00"));
});

// About is the phone's Git surface. Only a local ref can fill a gap in the
// recorded identity by looking at a checkout on this hub.
const localRef = "local:about-owner";

test("About resolves a local session's repo and branch together when the wire carries neither", async () => {
  const client = mountAbout(localRef, {
    thread: (threadRef) => activityDetailsThread(threadRef, { gitInfo: undefined }),
    gitHead: ({ includeOrigin }) => ({
      head: "trunk",
      originUrl: includeOrigin ? "git@gitlab.com:forge/team/repo.git" : undefined,
    }),
  });
  await findSessionId("about-owner");
  const branch = await screen.findByTestId("session-details-branch");
  expect(branch.textContent).toBe("trunk");
  const repo = screen.getByTestId("session-details-repo");
  expect(repo.textContent).toBe("forge/team/repo");
  expect(repo.closest("dl")?.querySelector("dd")).toBe(repo.closest("dd"));
  expect(repo.closest("dd")?.parentElement?.nextElementSibling).toBe(branch.closest("dd")?.parentElement);
  expect(client.calls.find((call) => call.method === "evener/git/head")?.params).toEqual({
    cwd: "/work/session",
    includeOrigin: true,
  });
});

test("About resolves no branch for a source-backed session's cwd", async () => {
  const client = mountAbout(ref, {
    thread: (threadRef) => activityDetailsThread(threadRef, { gitInfo: undefined }),
  });
  await findSessionId("about-owner");
  expect(client.calls.some((call) => call.method === "evener/git/head")).toBe(false);
  expect(screen.queryByTestId("session-details-branch")).toBeNull();
  const branch = "release/navigation-only";
  act(() => installFocusedScope(ref, summaryOf({ ref, title: "Release", branch })));
  expect((await screen.findByTestId("session-details-branch")).textContent).toBe(branch);
  expect(screen.queryByTestId("session-details-repo")).toBeNull();
  expect(client.calls.some((call) => call.method === "evener/git/head")).toBe(false);
});

test.each([
  [localRef, "active", "github.com", "current"],
  [localRef, "idle", "gitlab.com", "unverified"],
  [localRef, "idle", "", "unverified"],
  [localRef, "notLoaded", "github.com", "unprobed"],
  [localRef, "restartRequired", "github.com", "unprobed"],
  [localRef, "resumeRequired", "github.com", "unprobed"],
  [ref, "idle", "github.com", "unprobed"],
] as const)("About reconciles %s (%s) with checkout origin %s", async (target, state, host, result) => {
  const repo = `org/${"repository-".repeat(14)}source`;
  const branch = `feature/${"branch-".repeat(22)}tip`;
  const current = "release/current";
  const checkout = deferred<GitHeadResponse>();
  const client = mountAbout(target, {
    thread: (threadRef) => {
      const read = activityDetailsThread(threadRef, {
        status: { type: state === "resumeRequired" ? "idle" : state },
        gitInfo: { branch, originUrl: `https://github.com/${repo}.git` },
      });
      if (state === "resumeRequired" && read.thread.evener) read.thread.evener.resumeRequired = true;
      return read;
    },
    gitHead: () => checkout.promise,
  });
  await findSessionId("about-owner");
  expect(screen.getByTestId("session-details-branch").textContent).toBe(branch);
  await act(async () => checkout.resolve({ head: current, originUrl: host ? `git@${host}:${repo}.git` : undefined }));
  expect(screen.getByTestId("session-details-branch").textContent).toBe(result === "current" ? current : branch);
  expect(screen.getByTestId("session-details-repo").textContent).toBe(repo);
  expect(client.calls.filter((call) => call.method === "evener/git/head").map((call) => call.params)).toEqual(
    result === "unprobed" ? [] : [{ cwd: "/work/session", includeOrigin: true }],
  );
});

test("About does not pair a wire branch with the origin of a different local HEAD", async () => {
  const client = mountAbout(localRef, {
    gitHead: () => ({ head: "different-head", originUrl: "git@github.com:other/checkout.git" }),
  });
  await findSessionId("about-owner");
  await waitFor(() => expect(client.calls.some((call) => call.method === "evener/git/head")).toBe(true));
  expect(screen.getByTestId("session-details-branch").textContent).toBe("feature/overview");
  expect(screen.queryByTestId("session-details-repo")).toBeNull();
});

test("About omits the branch when the local lookup finds no repository", async () => {
  const client = mountAbout(localRef, {
    thread: (threadRef) => activityDetailsThread(threadRef, { gitInfo: undefined }),
    gitHead: () => ({ head: "" }),
  });
  await findSessionId("about-owner");
  await waitFor(() => expect(client.calls.some((call) => call.method === "evener/git/head")).toBe(true));
  expect(screen.queryByTestId("session-details-branch")).toBeNull();
  expect(screen.queryByTestId("session-details-repo")).toBeNull();
});

// A lookup attempted while the hub is away fails soft to "" — and neither
// `client` nor `cwd` changes when the SAME client reconnects, so only a
// connection-state transition can tell About the lookup is worth retrying
// (issue #1355, the same contract RepoLocation's footer line keeps).
test("About retries a branch lookup that failed while the hub was away", async () => {
  let head = "";
  const client = mountAbout(localRef, {
    thread: (threadRef) => activityDetailsThread(threadRef, { gitInfo: undefined }),
    gitHead: () => ({ head }),
  });
  await findSessionId("about-owner");
  await waitFor(() => expect(client.calls.some((call) => call.method === "evener/git/head")).toBe(true));
  expect(screen.queryByTestId("session-details-branch")).toBeNull();
  head = "main";
  act(() => client.emitStateChange("reconnecting"));
  act(() => client.emitReady());
  await waitFor(() => expect(screen.getByTestId("session-details-branch").textContent).toContain("main"));
});

test("About fences a branch answer from a cwd it has left", async () => {
  const pendingA = deferred<{ head: string }>();
  mountAbout("local:a", {
    thread: (threadRef) =>
      threadRef === "local:a"
        ? activityDetailsThread(threadRef, { gitInfo: undefined, id: "session-a", cwd: "/repo-a" })
        : activityDetailsThread(threadRef, { gitInfo: undefined, id: "session-b", cwd: "/repo-b" }),
    gitHead: ({ cwd }) => (cwd === "/repo-a" ? pendingA.promise : { head: "branch-b" }),
  });
  await findSessionId("session-a");
  act(() => installFocusedScope("local:b"));
  await findSessionId("session-b");
  expect((await screen.findByTestId("session-details-branch")).textContent).toContain("branch-b");
  await act(async () => pendingA.resolve({ head: "branch-a" }));
  expect(screen.getByTestId("session-details-branch").textContent).toContain("branch-b");
  expect(screen.queryByText("branch-a")).toBeNull();
});

async function findSessionId(id: string) {
  const launch = await screen.findByText("Launch settings");
  if (!launch.closest("details")?.open) fireEvent.click(launch);
  return screen.findByText(id);
}

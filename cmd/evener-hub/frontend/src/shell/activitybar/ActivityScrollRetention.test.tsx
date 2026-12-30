import { activityNodeID, buildWatchRows } from "@evener/appwire-client";
import { activityChangedNotification } from "@evener/appwire-client/testing/notifications";
import { act, cleanup, fireEvent, render, screen, waitFor, waitForElementToBeRemoved } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { MotionProvider } from "../../motion";
import { installLocalStorage, MemoryStorage } from "../../storageTestUtils";
import { connectionStore, resetConnectionStoreForTests } from "../../stores/connection";
import { sessionActivitySnapshot, settleSessionActivityForTests } from "../../stores/sessionActivity";
import {
  activityClient,
  activityContext,
  activityDelegate,
  activityJob,
  activitySummary,
  activityWatch,
} from "../../stores/sessionActivityTestUtils";
import { resetThreadsStoreForTests } from "../../stores/threads";
import { resetDisclosureStoreForTests, setDisclosureOpen } from "../../widgets/disclosure/disclosureStore";
import { requireClass } from "../../widgets/internal/requireClass";
import { installFocusedScope } from "../statusbar/scopeTestUtils";
import { resetWorkspaceStoreForTests } from "../workspace";
import { ActivityViewport } from "./ActivityViewport";
import styles from "./activitybar.module.css";
import { ActivityBoundaryObserver as Visibility } from "./activityPagingTestUtils";
import { activitySidebarStore, resetActivitySidebarStoreForTests } from "./activitySidebarStore";
import { ActivitySidebar } from "./activitySidebarTestUtils";

const ref = "remote:owner";
const ROW_HEIGHT = 48;
const VIEW_HEIGHT = 100;
const BODY_CLASS = requireClass(styles.body, "activitybar.module.css", "body");
const jobs = Array.from({ length: 30 }, (_, index) =>
  activityJob({ jobId: `job-${index}`, description: `History ${index}` }),
);
const target = jobs[22];
if (!target) throw new Error("fixture target missing");
const anchor = { id: activityNodeID({ ...target, kind: "shell" }), offset: -12 };

function serveJobSummary(client: ReturnType<typeof activityClient>, total = 30, active = 0) {
  client.on("evener/thread/activity/read", ({ ref, scope }) => ({
    ...activitySummary(ref, scope),
    jobs: { known: true, total, active, completed: total - active, failed: 0 },
  }));
}

function targetJob() {
  return screen.findByRole("button", {
    name: (_name, element) => (element as HTMLElement).dataset.activityAnchor === anchor.id,
  });
}

function viewport(): HTMLElement {
  const body = screen.getByTestId("activity-sidebar").getElementsByClassName(BODY_CLASS).item(0);
  if (!(body instanceof HTMLElement)) throw new Error("activity body missing");
  return body;
}

function rows(body: HTMLElement) {
  return [...body.querySelectorAll<HTMLButtonElement>("button")].filter((row) => row.textContent?.includes("History"));
}

// jsdom has no layout or visibility engine. Supply those browser boundaries,
// keeping real sidebar components, store lifetimes and typed transport reads.
function installGeometry() {
  const nativeRect = HTMLElement.prototype.getBoundingClientRect;
  vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (this: HTMLElement) {
    const body = this.closest('[data-testid="activity-sidebar"]')?.getElementsByClassName(BODY_CLASS).item(0);
    if (!(body instanceof HTMLElement)) return nativeRect.call(this);
    if (this === body) return new DOMRect(0, 0, 320, VIEW_HEIGHT);
    const index = rows(body).indexOf(this as HTMLButtonElement);
    const top = (index >= 0 ? index : rows(body).length) * ROW_HEIGHT - body.scrollTop;
    return new DOMRect(0, top, 320, ROW_HEIGHT);
  });
  vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockReturnValue(VIEW_HEIGHT);
  vi.spyOn(HTMLElement.prototype, "scrollHeight", "get").mockImplementation(function (this: HTMLElement) {
    return rows(this).length * ROW_HEIGHT + ROW_HEIGHT;
  });
  const tops = new WeakMap<HTMLElement, number>();
  vi.spyOn(HTMLElement.prototype, "scrollTop", "get").mockImplementation(function (this: HTMLElement) {
    return tops.get(this) ?? 0;
  });
  vi.spyOn(HTMLElement.prototype, "scrollTop", "set").mockImplementation(function (this: HTMLElement, value) {
    tops.set(this, Math.max(0, Math.min(value, this.scrollHeight - this.clientHeight)));
  });
}

function mount() {
  return render(
    <MotionProvider>
      <ActivitySidebar />
    </MotionProvider>,
  );
}

function resetLive() {
  cleanup();
  resetWorkspaceStoreForTests();
  resetActivitySidebarStoreForTests({ preserveStorage: true });
  resetDisclosureStoreForTests();
  resetThreadsStoreForTests();
  resetConnectionStoreForTests();
  Visibility.reset();
}

function prepareRetainedAnchor() {
  installFocusedScope(ref);
  activitySidebarStore.getState().openWith("jobs");
  activitySidebarStore.getState().setCategoryView(ref, "jobs", { anchor });
}

// The jobs-list handler both round-trip tests serve from: each 10-row page
// comes from the shared fixture stamped with the current revision, and while
// `slowWhile` reads true every page answer is delayed 350ms so the walk the
// store paces takes real wall-clock time.
function serveRevisionedJobs(
  client: ReturnType<typeof activityClient>,
  slowWhile?: () => boolean,
): { set revision(next: number) } {
  let revision = 0;
  client.on("evener/thread/jobs/list", async ({ cursor }) => {
    if (slowWhile?.()) await new Promise<void>((resolve) => setTimeout(resolve, 350));
    const offset = cursor ? Number(cursor) : 0;
    return {
      context: activityContext(),
      scope: "session",
      jobs: jobs.slice(offset, offset + 10).map((job) => ({
        ...job,
        terminal: true,
        outcome: "success",
        status: "completed",
        description: `${job.description} revision ${revision}`,
      })),
      page: { complete: offset === 20, issues: [], ...(offset < 20 ? { nextCursor: String(offset + 10) } : {}) },
    };
  });
  return {
    set revision(next: number) {
      revision = next;
    },
  };
}

// Open the jobs category from a fresh client and walk to the retained
// boundary row: the connect/scope/open/mount sequence and the two visibility
// rounds both round-trip tests start from.
async function openJobsToRetainedBoundary(client: ReturnType<typeof activityClient>): Promise<void> {
  serveJobSummary(client);
  connectionStore.getState().connect(client);
  installFocusedScope(ref);
  activitySidebarStore.getState().openWith("jobs");
  mount();
  fireEvent.click(await screen.findByText("30 completed jobs"));
  await act(async () => Visibility.latest().emit(true));
  await screen.findByRole("button", { name: /History 19 revision 0/ });
  await act(async () => Visibility.latest().emit(true));
  await screen.findByRole("button", { name: /History 22 revision 0/ });
}

beforeEach(() => {
  installLocalStorage(new MemoryStorage());
  installGeometry();
  vi.stubGlobal("IntersectionObserver", Visibility);
});
afterEach(() => {
  resetLive();
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

test("a real scroll survives reload and restores its semantic row through fresh paced page visibility", async () => {
  const warm = activityClient();
  warm.on("evener/thread/jobs/list", () => ({
    context: activityContext(),
    scope: "session",
    jobs,
    page: { complete: true, issues: [] },
  }));
  connectionStore.getState().connect(warm);
  installFocusedScope(ref);
  activitySidebarStore.getState().openWith("jobs");
  mount();
  await targetJob();
  viewport().scrollTop = 22 * ROW_HEIGHT + 12;
  fireEvent.scroll(viewport());
  resetLive();

  const cold = activityClient();
  const inserted = activityJob({ jobId: "new", description: "History inserted" });
  const current = [inserted, ...jobs];
  cold.on("evener/thread/jobs/list", ({ cursor }) => {
    const offset = cursor ? Number(cursor) : 0;
    return {
      context: activityContext(),
      scope: "session",
      jobs: current.slice(offset, offset + 10),
      page: { complete: offset >= 20, issues: [], ...(offset < 20 ? { nextCursor: String(offset + 10) } : {}) },
    };
  });
  connectionStore.getState().connect(cold);
  installFocusedScope(ref);
  mount();
  await screen.findByRole("button", { name: /History inserted/ });
  expect(viewport().scrollTop).toBeGreaterThan(0);
  expect(cold.calls.filter((call) => call.method === "evener/thread/jobs/list")).toHaveLength(1);
  const firstBoundary = Visibility.latest();
  await act(async () => firstBoundary.emit(true));
  await screen.findByRole("button", { name: /History 18/ });
  expect(cold.calls.filter((call) => call.method === "evener/thread/jobs/list")).toHaveLength(2);
  act(() => firstBoundary.emit(true));
  expect(cold.calls.filter((call) => call.method === "evener/thread/jobs/list")).toHaveLength(2);
  await act(async () => Visibility.latest().emit(true));
  const restored = await targetJob();
  expect(restored.getBoundingClientRect().top).toBe(-12);
  expect(viewport().scrollTop).toBe(23 * ROW_HEIGHT + 12);
  expect(cold.calls.filter((call) => call.method === "evener/thread/jobs/list").map((call) => call.params)).toEqual([
    { ref, scope: "session" },
    { ref, scope: "session", cursor: "10" },
    { ref, scope: "session", cursor: "20" },
  ]);
});

test.each(["refresh", "reconnect"] as const)(
  "About round trip preserves a later-page job anchor and expanded history through %s",
  async (recovery) => {
    const client = activityClient();
    const serve = serveRevisionedJobs(client);
    await openJobsToRetainedBoundary(client);
    viewport().scrollTop = 22 * ROW_HEIGHT + 12;
    fireEvent.scroll(viewport());
    const saved = activitySidebarStore.getState().views.get(ref)?.categories.jobs?.anchor;
    expect(saved).toEqual(anchor);
    expect(client.calls.filter((call) => call.method === "evener/thread/jobs/list").map((call) => call.params)).toEqual(
      [
        { ref, scope: "session" },
        { ref, scope: "session", cursor: "10" },
        { ref, scope: "session", cursor: "20" },
      ],
    );

    fireEvent.click(screen.getByRole("tab", { name: "About" }));
    await screen.findByRole("tabpanel", { name: "About" });
    fireEvent.click(screen.getByRole("tab", { name: /Jobs/ }));
    // The re-observed jobs read walks to the retained boundary page by page,
    // paced by the store's own clock. Await the walk's registered read span —
    // an awaitable completion — instead of polling a condition ceiling that
    // load can push the pacing past.
    await act(async () => {
      await settleSessionActivityForTests(client, ref, "session", "jobs");
    });
    const restored = screen.getByRole("button", { name: /History 22 revision 0/ });
    expect(client.calls.filter((call) => call.method === "evener/thread/jobs/list")).toHaveLength(6);
    expect(sessionActivitySnapshot(client, ref, "session")?.jobs.loading).toBe(false);
    expect(restored.getBoundingClientRect().top).toBe(-12);
    expect(screen.getByText("30 completed jobs").closest("details")?.open).toBe(true);
    expect(activitySidebarStore.getState().views.get(ref)?.categories.jobs?.anchor).toEqual(saved);

    serve.revision = 1;
    act(() => {
      if (recovery === "refresh")
        client.emitNotification(activityChangedNotification({ ref, threadId: "owner" }, ["jobs"]));
      else {
        client.emitStateChange("reconnecting");
        client.emitReady();
      }
    });
    // Same for the recovery walk: it re-reads every page to the boundary on
    // the store's pacing, so await its span rather than watching a deadline.
    await act(async () => {
      await settleSessionActivityForTests(client, ref, "session", "jobs");
    });
    const fresh = screen.getByRole("button", { name: /History 22 revision 1/ });
    expect(sessionActivitySnapshot(client, ref, "session")?.jobs.loading).toBe(false);
    expect(fresh.getBoundingClientRect().top).toBe(-12);
    expect(screen.getByText("30 completed jobs").closest("details")?.open).toBe(true);
    expect(activitySidebarStore.getState().views.get(ref)?.categories.jobs?.anchor).toEqual(saved);
    expect(client.calls.filter((call) => call.method === "evener/thread/jobs/list")).toHaveLength(9);
  },
);

test("a refresh walk whose paced pages answer slower than a condition-watch ceiling still restores the anchored display", async () => {
  // The walk's pages can answer slower than any condition-watch ceiling, so
  // the assertions await its registered read span rather than poll a
  // deadline: geometry, calls and the saved anchor stay decided by the
  // store's own pacing, never by how long the pages took.
  const client = activityClient();
  let slowPages = false;
  const serve = serveRevisionedJobs(client, () => slowPages);
  await openJobsToRetainedBoundary(client);
  viewport().scrollTop = 22 * ROW_HEIGHT + 12;
  fireEvent.scroll(viewport());
  const saved = activitySidebarStore.getState().views.get(ref)?.categories.jobs?.anchor;
  expect(saved).toEqual(anchor);

  serve.revision = 1;
  slowPages = true;
  act(() => client.emitNotification(activityChangedNotification({ ref, threadId: "owner" }, ["jobs"])));
  await act(async () => {
    await settleSessionActivityForTests(client, ref, "session", "jobs");
  });
  const fresh = screen.getByRole("button", { name: /History 22 revision 1/ });
  expect(fresh.getBoundingClientRect().top).toBe(-12);
  expect(activitySidebarStore.getState().views.get(ref)?.categories.jobs?.anchor).toEqual(saved);
  expect(client.calls.filter((call) => call.method === "evener/thread/jobs/list")).toHaveLength(6);
});

test("reload retains a clamped anchor until existing page demand supplies its trailing extent", async () => {
  prepareRetainedAnchor();
  const client = activityClient();
  client.on("evener/thread/jobs/list", ({ cursor }) => ({
    context: activityContext(),
    scope: "session",
    jobs: cursor ? jobs.slice(23) : jobs.slice(0, 23),
    page: { complete: Boolean(cursor), issues: [], ...(!cursor ? { nextCursor: "remaining" } : {}) },
  }));
  connectionStore.getState().connect(client);
  mount();
  const row = await targetJob();
  expect(row.getBoundingClientRect().top).toBe(4);
  expect(viewport().scrollTop).toBe(viewport().scrollHeight - VIEW_HEIGHT);
  fireEvent.scroll(viewport());
  await act(async () => Visibility.latest().emit(true));
  expect((await screen.findByText("History 29")).closest("button")).toBeTruthy();
  expect(row.getBoundingClientRect().top).toBe(anchor.offset);
  expect(client.calls.filter((call) => call.method === "evener/thread/jobs/list")).toHaveLength(2);
});

test("an authoritative complete short collection settles at its available extent", async () => {
  prepareRetainedAnchor();
  const client = activityClient();
  client.on("evener/thread/jobs/list", () => ({
    context: activityContext(),
    scope: "session",
    jobs: jobs.slice(0, 23),
    page: { complete: true, issues: [] },
  }));
  connectionStore.getState().connect(client);
  mount();
  const row = await targetJob();
  expect(row.getBoundingClientRect().top).toBe(4);
  expect(viewport().scrollTop).toBe(viewport().scrollHeight - VIEW_HEIGHT);
  expect(client.calls.filter((call) => call.method === "evener/thread/jobs/list")).toHaveLength(1);
});

test.each([false, true])(
  "missing anchor clears only when the loaded collection is authoritative complete: %s",
  async (complete) => {
    prepareRetainedAnchor();
    const client = activityClient();
    client.on("evener/thread/jobs/list", () => ({
      context: activityContext(),
      scope: "session",
      jobs: jobs.slice(0, 10),
      page: { complete, issues: complete ? [] : [{ ref, code: "unavailable" }] },
    }));
    connectionStore.getState().connect(client);
    mount();
    await screen.findByRole("button", { name: /History 0/ });
    expect(activitySidebarStore.getState().views.get(ref)?.categories.jobs?.anchor).toEqual(
      complete ? undefined : anchor,
    );
    expect(client.calls.filter((call) => call.method === "evener/thread/jobs/list")).toHaveLength(1);
  },
);

test("the shared store's empty-page progress reaches the retained anchor without another paging owner", async () => {
  prepareRetainedAnchor();
  const client = activityClient();
  client.on("evener/thread/jobs/list", ({ cursor }) => ({
    context: activityContext(),
    scope: "session",
    jobs: cursor ? jobs : [],
    page: { complete: !!cursor, issues: [], ...(!cursor ? { nextCursor: "after-empty" } : {}) },
  }));
  connectionStore.getState().connect(client);
  mount();
  expect((await targetJob()).getBoundingClientRect().top).toBe(-12);
  expect(client.calls.filter((call) => call.method === "evener/thread/jobs/list").map((call) => call.params)).toEqual([
    { ref, scope: "session" },
    { ref, scope: "session", cursor: "after-empty" },
  ]);
});

test("a saved anchor waits for its successful-history disclosure to hydrate on a cold complete page", async () => {
  const connect = () => {
    const client = activityClient();
    serveJobSummary(client);
    client.on("evener/thread/jobs/list", () => ({
      context: activityContext(),
      scope: "session",
      jobs: jobs.map((job) => ({ ...job, terminal: true, outcome: "success", status: "completed" })),
      page: { complete: true, issues: [] },
    }));
    connectionStore.getState().connect(client);
  };
  connect();
  installFocusedScope(ref);
  activitySidebarStore.getState().openWith("jobs");
  mount();
  fireEvent.click(await screen.findByText("30 completed jobs"));
  viewport().scrollTop = 22 * ROW_HEIGHT + 12;
  fireEvent.scroll(viewport());
  resetLive();
  connect();
  installFocusedScope(ref);
  mount();
  const restored = await targetJob();
  await waitFor(() => expect(restored.getBoundingClientRect().top).toBe(-12));
});

test.each(["close", "tab", "scope"])(
  "%s cancels old view restoration and fences obsolete visibility callbacks",
  async (change) => {
    prepareRetainedAnchor();
    const client = activityClient();
    let finish: (() => void) | undefined;
    client.on("evener/thread/jobs/list", async ({ ref: requested, cursor }) => {
      if (cursor)
        await new Promise<void>((resolve) => {
          finish = resolve;
        });
      return {
        context: activityContext(requested),
        scope: "session",
        jobs: requested === ref ? (cursor ? jobs.slice(10, 20) : jobs.slice(0, 10)) : [],
        page:
          requested === ref
            ? { complete: false, nextCursor: cursor ? "last" : "next", issues: [] }
            : { complete: true, issues: [] },
      };
    });
    connectionStore.getState().connect(client);
    mount();
    await screen.findByRole("button", { name: /History 0/ });
    const obsolete = Visibility.latest();
    await act(async () => obsolete.emit(true));
    await waitFor(() => expect(finish).toBeTypeOf("function"));
    act(() => {
      if (change === "close") activitySidebarStore.getState().close();
      if (change === "tab") activitySidebarStore.getState().setTab("watches");
      if (change === "scope") installFocusedScope("remote:other");
    });
    await act(async () => {
      finish?.();
      obsolete.emit(true);
    });
    expect(
      client.calls.filter(
        (call) => call.method === "evener/thread/jobs/list" && (call.params as { ref?: string }).ref === ref,
      ),
    ).toHaveLength(2);
    expect(activitySidebarStore.getState().views.get(ref)?.categories.jobs?.anchor).toEqual(anchor);
    if (change !== "close") expect(viewport().scrollTop).toBe(0);
  },
);

test("reopening during sidebar exit resumes the same viewport and its pending anchor", async () => {
  prepareRetainedAnchor();
  const client = activityClient();
  client.on("evener/thread/jobs/list", ({ cursor }) => ({
    context: activityContext(),
    scope: "session",
    jobs: cursor ? jobs.slice(10) : jobs.slice(0, 10),
    page: { complete: !!cursor, issues: [], ...(!cursor ? { nextCursor: "next" } : {}) },
  }));
  connectionStore.getState().connect(client);
  mount();
  await screen.findByRole("button", { name: /History 0/ });
  const original = viewport();
  const boundary = Visibility.latest();
  vi.useFakeTimers();
  act(() => activitySidebarStore.getState().close());
  // Real AnimatePresence keeps its one exiting aside mounted until motion ends.
  expect(original.isConnected).toBe(true);
  act(() => boundary.emit(true));
  expect(client.calls.filter((call) => call.method === "evener/thread/jobs/list")).toHaveLength(1);
  act(() => activitySidebarStore.getState().openWith("jobs"));
  expect(screen.getAllByTestId("activity-sidebar")).toHaveLength(1);
  expect(viewport()).toBe(original);
  await act(async () => boundary.emit(true));
  const target = screen.getByRole("button", {
    name: (_name, element) => (element as HTMLElement).dataset.activityAnchor === anchor.id,
  });
  expect(target.getBoundingClientRect().top).toBe(anchor.offset);
  expect(client.calls.filter((call) => call.method === "evener/thread/jobs/list")).toHaveLength(2);
});

test.each(["tab", "scope", "completed exit"])(
  "%s replacement leaves old viewport callbacks inert after the original selection returns",
  async (replacement) => {
    prepareRetainedAnchor();
    const client = activityClient();
    client.on("evener/thread/jobs/list", ({ ref: requested, cursor }) => ({
      context: activityContext(requested),
      scope: "session",
      jobs: requested === ref ? (cursor ? jobs.slice(10) : jobs.slice(0, 10)) : [],
      page:
        requested === ref
          ? { complete: !!cursor, issues: [], ...(!cursor ? { nextCursor: "next" } : {}) }
          : { complete: true, issues: [] },
    }));
    connectionStore.getState().connect(client);
    mount();
    await screen.findByRole("button", { name: /History 0/ });
    const obsoleteBody = viewport();
    const obsoleteBoundary = Visibility.latest();
    if (replacement !== "completed exit") vi.useFakeTimers();
    act(() => activitySidebarStore.getState().close());
    expect(obsoleteBody.isConnected).toBe(true);
    if (replacement === "tab") {
      act(() => activitySidebarStore.getState().openWith("watches"));
    } else if (replacement === "scope") {
      act(() => installFocusedScope("remote:other"));
      act(() => activitySidebarStore.getState().openWith("jobs"));
      act(() => installFocusedScope(ref));
    } else {
      await waitForElementToBeRemoved(obsoleteBody);
    }
    expect(obsoleteBody.isConnected).toBe(false);
    await act(async () => activitySidebarStore.getState().openWith("jobs"));
    const current = viewport();
    expect(current).not.toBe(obsoleteBody);
    expect(screen.getAllByTestId("activity-sidebar")).toHaveLength(1);
    const reads = client.calls.filter((call) => call.method === "evener/thread/jobs/list").length;
    const position = current.scrollTop;
    const saved = activitySidebarStore.getState().views.get(ref)?.categories.jobs?.anchor;
    await act(async () => {
      obsoleteBoundary.emit(true);
      fireEvent.scroll(obsoleteBody);
    });
    expect(client.calls.filter((call) => call.method === "evener/thread/jobs/list")).toHaveLength(reads);
    expect(current.scrollTop).toBe(position);
    expect(activitySidebarStore.getState().views.get(ref)?.categories.jobs?.anchor).toEqual(saved);
    await act(async () => Visibility.latest().emit(true));
    expect(
      screen
        .getByRole("button", {
          name: (_name, element) => (element as HTMLElement).dataset.activityAnchor === anchor.id,
        })
        .getBoundingClientRect().top,
    ).toBe(anchor.offset);
  },
);

test("a scroll inside expanded watch details retains that watch instead of the next summary", async () => {
  vi.spyOn(HTMLElement.prototype, "scrollHeight", "get").mockReturnValue(1400);
  vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (this: HTMLElement) {
    const body = this.closest('[data-testid="activity-sidebar"]')?.getElementsByClassName(BODY_CLASS).item(0);
    if (!(body instanceof HTMLElement)) return new DOMRect();
    if (this === body) return new DOMRect(0, 0, 320, VIEW_HEIGHT);
    const details = this.closest("details") ?? this.querySelector("details");
    const index = details ? [...body.querySelectorAll("details")].indexOf(details) : -1;
    const wholeRow = this === details || this.querySelector("details") !== null;
    return new DOMRect(0, Math.max(index, 0) * 900 - body.scrollTop, 320, wholeRow ? 900 : ROW_HEIGHT);
  });
  const watches = [
    activityWatch({ id: "long", note: "Long condition", outputMatch: "ready" }),
    activityWatch({ id: "next", note: "Next condition" }),
  ];
  const connect = () => {
    const client = activityClient();
    client.on("evener/thread/watches/list", () => ({
      context: activityContext(),
      scope: "session",
      watches,
      page: { complete: true, issues: [] },
    }));
    connectionStore.getState().connect(client);
  };
  connect();
  installFocusedScope(ref);
  activitySidebarStore.getState().openWith("watches");
  mount();
  fireEvent.click(await screen.findByText("Long condition"));
  viewport().scrollTop = 500;
  fireEvent.scroll(viewport());
  expect(activitySidebarStore.getState().views.get(ref)?.categories.watches?.anchor).toEqual({
    id: buildWatchRows(watches)[0]?.id,
    offset: -500,
  });
  resetLive();
  connect();
  installFocusedScope(ref);
  mount();
  await screen.findByTestId("watch-facts");
  await waitFor(() => expect(viewport().scrollTop).toBe(500));
});

test("retained agent history stays revealed after viewport restoration is cancelled", async () => {
  const delegates = Array.from({ length: 30 }, (_, index) =>
    activityDelegate({
      delegateId: `delegate-${index}`,
      childRef: `remote:child-${index}`,
      description: `History agent ${index}`,
      terminal: true,
      status: "completed",
      outcome: "success",
    }),
  );
  const target = delegates[24];
  if (!target) throw new Error("agent target missing");
  installFocusedScope(ref);
  activitySidebarStore.getState().openWith("agents");
  activitySidebarStore.getState().setCategoryView(ref, "agents", {
    anchor: { id: activityNodeID({ ...target, kind: "delegate" }), offset: 0 },
  });
  setDisclosureOpen(`${ref}\0inactive-delegates`, true);
  const client = activityClient();
  let finish: (() => void) | undefined;
  client.on("evener/thread/delegates/list", async ({ cursor, scope }) => {
    if (cursor)
      await new Promise<void>((resolve) => {
        finish = resolve;
      });
    return {
      context: activityContext(),
      scope: scope ?? "session",
      delegates: cursor ? delegates.slice(10) : delegates.slice(0, 10),
      page: { complete: !!cursor, issues: [], ...(!cursor ? { nextCursor: "next" } : {}) },
    };
  });
  connectionStore.getState().connect(client);
  mount();
  await screen.findByRole("button", { name: /History agent 0/ });
  await act(async () => Visibility.latest().emit(true));
  await waitFor(() => expect(finish).toBeTypeOf("function"));
  fireEvent.wheel(viewport(), { deltaY: -100 });
  viewport().scrollTop = 0;
  fireEvent.scroll(viewport());
  await act(async () => finish?.());
  expect(screen.getByRole("button", { name: /History agent 24/ })).toBeTruthy();
});

test.each(["Tab", "Shift", "Control", "Alt", "Meta", "a"])(
  "%s without activation or scrolling preserves the pending row and offset through a deferred page",
  async (key) => {
    prepareRetainedAnchor();
    const client = activityClient();
    let finish: (() => void) | undefined;
    client.on("evener/thread/jobs/list", async ({ cursor }) => {
      if (cursor)
        await new Promise<void>((resolve) => {
          finish = resolve;
        });
      return {
        context: activityContext(),
        scope: "session",
        jobs: cursor ? jobs.slice(10) : jobs.slice(0, 10),
        page: { complete: !!cursor, issues: [], ...(!cursor ? { nextCursor: "next" } : {}) },
      };
    });
    connectionStore.getState().connect(client);
    mount();
    const first = await screen.findByRole("button", { name: /History 0/ });
    await act(async () => Visibility.latest().emit(true));
    await waitFor(() => expect(finish).toBeTypeOf("function"));
    fireEvent.keyDown(first, { key });
    await act(async () => finish?.());
    const restored = await targetJob();
    expect(restored.getBoundingClientRect().top).toBe(anchor.offset);
    expect(client.calls.filter((call) => call.method === "evener/thread/jobs/list")).toHaveLength(2);
  },
);

test("keyboard activation of a history disclosure cancels its pending anchor before the deferred page arrives", async () => {
  prepareRetainedAnchor();
  setDisclosureOpen(`${ref}\0completed-jobs`, true);
  const client = activityClient();
  serveJobSummary(client);
  let finish: (() => void) | undefined;
  client.on("evener/thread/jobs/list", async ({ cursor }) => {
    if (cursor)
      await new Promise<void>((resolve) => {
        finish = resolve;
      });
    return {
      context: activityContext(),
      scope: "session",
      jobs: (cursor ? jobs.slice(10) : jobs.slice(0, 10)).map((job) => ({
        ...job,
        terminal: true,
        outcome: "success",
        status: "completed",
      })),
      page: { complete: !!cursor, issues: [], ...(!cursor ? { nextCursor: "next" } : {}) },
    };
  });
  connectionStore.getState().connect(client);
  mount();
  const disclosure = (await screen.findByText("30 completed jobs")).closest("summary");
  if (!disclosure) throw new Error("completed history disclosure missing");
  await screen.findByRole("button", { name: /History 0/ });
  await act(async () => Visibility.latest().emit(true));
  await waitFor(() => expect(finish).toBeTypeOf("function"));
  act(() => disclosure.focus());
  const user = userEvent.setup();
  await user.keyboard("{Enter}");
  // jsdom has no native summary activation; supply its keyboard-generated
  // click, as the Disclosure component's own keyboard tests do.
  fireEvent.click(disclosure, { detail: 0 });
  expect(disclosure.closest("details")?.open).toBe(false);
  expect(activitySidebarStore.getState().views.get(ref)?.categories.jobs?.anchor?.id).not.toBe(anchor.id);
  const position = viewport().scrollTop;
  await act(async () => finish?.());
  await screen.findByText("30 completed jobs");
  expect(
    screen.queryByRole("button", {
      name: (_name, element) => (element as HTMLElement).dataset.activityAnchor === anchor.id,
    }),
  ).toBeNull();
  expect(viewport().scrollTop).toBe(position);
  expect(disclosure.closest("details")?.open).toBe(false);
});

test.each(["wheel", "touch", "pointer", "key", "scroll"])(
  "user %s cancels pending anchor restoration while normal collection demand remains usable",
  async (gesture) => {
    prepareRetainedAnchor();
    const client = activityClient();
    let finish: (() => void) | undefined;
    client.on("evener/thread/jobs/list", async ({ cursor }) => {
      if (cursor)
        await new Promise<void>((resolve) => {
          finish = resolve;
        });
      return {
        context: activityContext(),
        scope: "session",
        jobs: cursor ? jobs.slice(10) : jobs.slice(0, 10),
        page: { complete: !!cursor, issues: [], ...(!cursor ? { nextCursor: "next" } : {}) },
      };
    });
    connectionStore.getState().connect(client);
    mount();
    await screen.findByRole("button", { name: /History 0/ });
    await act(async () => Visibility.latest().emit(true));
    await waitFor(() => expect(finish).toBeTypeOf("function"));
    const body = viewport();
    if (gesture === "wheel") fireEvent.wheel(body, { deltaY: -100 });
    if (gesture === "touch") fireEvent.touchStart(body);
    if (gesture === "pointer") fireEvent.pointerDown(body);
    if (gesture === "key") fireEvent.keyDown(body, { key: "Home" });
    if (gesture !== "key") {
      body.scrollTop = 0;
      fireEvent.scroll(body);
    }
    const position = body.scrollTop;
    await act(async () => finish?.());
    await targetJob();
    expect(body.scrollTop).toBe(position);
    expect(activitySidebarStore.getState().views.get(ref)?.categories.jobs?.anchor?.id).not.toBe(anchor.id);
  },
);

test.each(["about", "links"] as const)("%s keeps independent offsets on a shared tree", (tab) => {
  const owner = "remote:child";
  const store = activitySidebarStore.getState();
  store.openFor(owner, tab);
  const view = (inspectedRef: string) => (
    <ActivityViewport key={inspectedRef} sessionRef={ref} inspectedRef={inspectedRef} className="viewport" tab={tab}>
      <button type="button">History one</button>
      <button type="button">History two</button>
      <button type="button">History three</button>
    </ActivityViewport>
  );
  const result = render(view(owner));
  const current = () => result.container.firstElementChild as HTMLElement;
  current().scrollTop = 41;
  fireEvent.scroll(current());
  store.selectOwner(ref);
  result.rerender(view(ref));
  expect(current().scrollTop).toBe(0);
  current().scrollTop = 14;
  fireEvent.scroll(current());
  store.selectOwner(owner);
  result.rerender(view(owner));
  expect(current().scrollTop).toBe(41);
  expect(activitySidebarStore.getState().views.get(ref)?.categories[tab]?.scrollTop).toBe(14);
});

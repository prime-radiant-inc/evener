import type { ThreadCapabilities, ThreadModel, ThreadStatus } from "@evener/appwire-client";
import { act, render, screen } from "@testing-library/react";
import type { IDockviewPanelHeaderProps } from "dockview-core";
import { beforeEach, expect, test } from "vitest";
import { resetThreadsStoreForTests, threadsStore } from "../stores/threads";
import { PaneTab } from "./PaneTab";
import type { PanePanelParams } from "./workspace";

// This suite exercises the tab's status dot only - title rendering and the
// close affordance are dockview's own DockviewDefaultTab, exercised by
// DockHost.test.tsx's live-host tests.

const NO_CAPABILITIES: ThreadCapabilities = {
  send: false,
  steer: false,
  interrupt: false,
  compact: false,
  clear: false,
  forkFromTurn: false,
  shutdown: false,
  changeModel: false,
  changeVisionModel: false,
  queue: false,
  goal: false,
  sharedNotes: false,
  rename: false,
};

function fixtureThread(ref: string, status: ThreadStatus): ThreadModel {
  return {
    ref,
    threadId: `thr_${ref}`,
    name: `Thread ${ref}`,
    status,
    modelProvider: "anthropic",
    model: "claude",
    visionModel: "",
    askPending: false,
    awaitingAnswer: false,
    pendingEscalations: [],
    turns: [],
    queue: null,
    tasks: null,
    jobsUpdatedAt: null,
    lastFrameAt: 0,
    capabilities: NO_CAPABILITIES,
    goal: null,
    humanNote: "",
    agentNote: "",
    sessionUrls: [],
    contextUsed: 0,
    contextWindow: 0,
    contextPressure: 0,
    contextAssumed: false,
    compactionThreshold: 0,
    usage: null,
    workMillis: 0,
    reasoningEffortLevels: [],
    supportsReasoning: false,
    cwd: "/tmp/project",
    jobsTreeRevision: null,
  };
}

// A minimal IDockviewPanelHeaderProps stand-in - PaneTab reads api.title (via
// DockviewDefaultTab's own useTitle hook) and params off the (much wider)
// real props, same loose-cast technique PopoutHeaderAction.test.tsx uses for
// DockviewApi.
function tabProps(params: PanePanelParams, title = "a pane"): IDockviewPanelHeaderProps<PanePanelParams> {
  return {
    api: { title, onDidTitleChange: () => ({ dispose: () => {} }) },
    containerApi: {},
    params,
    tabLocation: "header",
  } as unknown as IDockviewPanelHeaderProps<PanePanelParams>;
}

beforeEach(() => {
  resetThreadsStoreForTests();
});

test("renders the panel's title", () => {
  render(<PaneTab {...tabProps({ paneType: "doc", paneParams: { ref: "doc_a" } }, "A document")} />);
  expect(screen.getByText("A document")).toBeTruthy();
});

test("shows no status dot for a non-session pane", () => {
  render(<PaneTab {...tabProps({ paneType: "doc", paneParams: { ref: "doc_a" } })} />);
  expect(screen.queryByRole("img")).toBeNull();
});

test("shows no status dot for a session pane with no tracked thread", () => {
  render(<PaneTab {...tabProps({ paneType: "session", paneParams: { ref: "ref_untracked" } })} />);
  expect(screen.queryByRole("img")).toBeNull();
});

test("shows no status dot when the thread is idle", () => {
  threadsStore.setState({ threads: new Map([["ref_a", fixtureThread("ref_a", { type: "idle" })]]) });
  render(<PaneTab {...tabProps({ paneType: "session", paneParams: { ref: "ref_a" } })} />);
  expect(screen.queryByRole("img")).toBeNull();
});

test("shows no status dot when the thread has ended", () => {
  threadsStore.setState({ threads: new Map([["ref_a", fixtureThread("ref_a", { type: "closed" })]]) });
  render(<PaneTab {...tabProps({ paneType: "session", paneParams: { ref: "ref_a" } })} />);
  expect(screen.queryByRole("img")).toBeNull();
});

test("shows a 'needs you' dot when the thread is awaiting", () => {
  threadsStore.setState({
    threads: new Map([["ref_a", { ...fixtureThread("ref_a", { type: "awaiting" }), askPending: true }]]),
  });
  render(<PaneTab {...tabProps({ paneType: "session", paneParams: { ref: "ref_a" } })} />);
  expect(screen.getByRole("img", { name: "Needs you" })).toBeTruthy();
});

test("shows no status dot for a finished awaiting turn", () => {
  threadsStore.setState({ threads: new Map([["ref_a", fixtureThread("ref_a", { type: "awaiting" })]]) });
  render(<PaneTab {...tabProps({ paneType: "session", paneParams: { ref: "ref_a" } })} />);
  expect(screen.queryByRole("img")).toBeNull();
});

test("shows a 'working' dot when the thread is active", () => {
  threadsStore.setState({ threads: new Map([["ref_a", fixtureThread("ref_a", { type: "active" })]]) });
  render(<PaneTab {...tabProps({ paneType: "session", paneParams: { ref: "ref_a" } })} />);
  expect(screen.getByRole("img", { name: "Working" })).toBeTruthy();
});

test("shows a 'failed' dot when the thread has a system error", () => {
  threadsStore.setState({ threads: new Map([["ref_a", fixtureThread("ref_a", { type: "systemError" })]]) });
  render(<PaneTab {...tabProps({ paneType: "session", paneParams: { ref: "ref_a" } })} />);
  expect(screen.getByRole("img", { name: "Failed" })).toBeTruthy();
});

test("the dot re-renders when the thread's status changes, with no remount", async () => {
  threadsStore.setState({ threads: new Map([["ref_a", fixtureThread("ref_a", { type: "idle" })]]) });
  render(<PaneTab {...tabProps({ paneType: "session", paneParams: { ref: "ref_a" } })} />);
  expect(screen.queryByRole("img")).toBeNull();

  act(() => {
    threadsStore.setState((s) => {
      const next = new Map(s.threads);
      next.set("ref_a", { ...next.get("ref_a")!, status: { type: "awaiting" }, askPending: true });
      return { threads: next };
    });
  });
  expect(await screen.findByRole("img", { name: "Needs you" })).toBeTruthy();
});

const dotCases: Array<{
  name: string;
  pane: PanePanelParams;
  threads: Array<[string, ThreadModel]>;
  labels: string[];
}> = [
  {
    name: "shows no status dot for a non-session pane",
    pane: { paneType: "doc", paneParams: { ref: "doc_a" } },
    threads: [],
    labels: [],
  },
  {
    name: "shows no status dot for a session pane with no tracked thread",
    pane: { paneType: "session", paneParams: { ref: "ref_untracked" } },
    threads: [],
    labels: [],
  },
  {
    name: "shows no status dot when the thread is idle",
    pane: { paneType: "session", paneParams: { ref: "ref_a" } },
    threads: [["ref_a", fixtureThread("ref_a", { type: "idle" })]],
    labels: [],
  },
  {
    name: "shows no status dot when the thread has ended",
    pane: { paneType: "session", paneParams: { ref: "ref_a" } },
    threads: [["ref_a", fixtureThread("ref_a", { type: "closed" })]],
    labels: [],
  },
  {
    name: "shows a 'needs you' dot when the thread is awaiting",
    pane: { paneType: "session", paneParams: { ref: "ref_a" } },
    threads: [["ref_a", { ...fixtureThread("ref_a", { type: "awaiting" }), askPending: true }]],
    labels: ["Needs you"],
  },
  {
    name: "shows no status dot for a finished awaiting turn",
    pane: { paneType: "session", paneParams: { ref: "ref_a" } },
    threads: [["ref_a", fixtureThread("ref_a", { type: "awaiting" })]],
    labels: [],
  },
  {
    name: "shows a 'working' dot when the thread is active",
    pane: { paneType: "session", paneParams: { ref: "ref_a" } },
    threads: [["ref_a", fixtureThread("ref_a", { type: "active" })]],
    labels: ["Working"],
  },
  {
    name: "shows a 'failed' dot when the thread has a system error",
    pane: { paneType: "session", paneParams: { ref: "ref_a" } },
    threads: [["ref_a", fixtureThread("ref_a", { type: "systemError" })]],
    labels: ["Failed"],
  },
];

test.each(dotCases)("$name", ({ pane, threads, labels }) => {
  threadsStore.setState({ threads: new Map(threads) });
  render(<PaneTab {...tabProps(pane)} />);
  expect(screen.queryAllByRole("img").map((img) => img.getAttribute("aria-label"))).toEqual(labels);
});

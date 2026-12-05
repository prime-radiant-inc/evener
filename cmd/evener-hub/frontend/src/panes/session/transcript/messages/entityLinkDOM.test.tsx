import {
  type ActivityDelegate,
  type ActivityJob,
  type ActivityTree,
  buildEntityView,
  type ItemModel,
  QUIET_YIELD_EVENT_KIND,
  type TaskListResponse,
  type ThreadModel,
  type TranscriptDisplayConfigV1,
} from "@evener/appwire-client";
import { createNavigationStore } from "@evener/appwire-client/state/navigation";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { memoryNavigationPersistence } from "@evener/appwire-client/testing/navigationPersistence";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeAll, beforeEach, expect, test, vi } from "vitest";
import { ActivityViewport } from "../../../../shell/activitybar/ActivityViewport";
import {
  activitySidebarStore,
  resetActivitySidebarStoreForTests,
} from "../../../../shell/activitybar/activitySidebarStore";
import { TasksTab } from "../../../../shell/activitybar/TasksTab";
import { deriveScope } from "../../../../shell/statusbar/statusScope";
import { resetWorkspaceStoreForTests, workspaceStore } from "../../../../shell/workspace";
import { connectionStore, resetConnectionStoreForTests } from "../../../../stores/connection";
import { resetTasksPanelStoreForTests } from "../../../../stores/tasksPanel";
import { resetThreadsStoreForTests, threadsStore } from "../../../../stores/threads";
import { ALL_CAPABILITIES } from "../../../../threadTestUtils";
import { EntityViewsProvider } from "../../../../transcriptDisplay/entityViews";
import { TranscriptRenderProvider } from "../../../../transcriptDisplay/renderContext";
import {
  isDisclosureOpenExplicitly,
  resetDisclosureStoreForTests,
} from "../../../../widgets/disclosure/disclosureStore";
import { taskDisclosureId } from "../../chrome/TasksPanel";
import { systemMessageTexts } from "../../find/systemNoticeHits";
import { AgentMarkdown } from "./AgentMarkdown";
import { SystemNoticeItem } from "./SystemNoticeItem";

const OWNER = "02wMz5TxvEMoJEDTDGOTil";
const JOB_ID = `job_${OWNER}_000000000123`;
const DLG_ID = `dlg_${OWNER}`;
const WATCH_ID = `watch_${OWNER}`;
const SESSION_REF = "local:sess_main";

function makeThread(cwd = "/work/a"): ThreadModel {
  return {
    ref: SESSION_REF,
    threadId: "thr_main",
    name: "Main",
    status: { type: "idle" },
    cwd,
    modelProvider: "anthropic/claude-sonnet-4-5",
    model: "anthropic/claude-sonnet-4-5",
    visionModel: "",
    reasoningEffortLevels: [],
    supportsReasoning: false,
    askPending: false,
    pendingEscalations: [],
    turns: [],
    queue: null,
    tasks: null,
    jobsUpdatedAt: null,
    jobsTreeRevision: null,
    lastFrameAt: 0,
    capabilities: ALL_CAPABILITIES,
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
  };
}

function makeEntities() {
  const job: ActivityJob = {
    jobId: JOB_ID,
    ownerSessionId: OWNER,
    ownerRef: SESSION_REF,
    type: "shell",
    status: "completed",
    outcome: "success",
    terminal: true,
    background: false,
    hasOutput: true,
    description: "Run benchmark",
    command: "npm test",
    startedAt: "2026-09-13T20:00:00Z",
    endedAt: "2026-09-13T20:00:05Z",
    exitCode: 0,
    outputBytes: 64,
  };
  const delegate: ActivityDelegate = {
    delegateId: DLG_ID,
    ownerSessionId: OWNER,
    ownerRef: SESSION_REF,
    childSessionId: "child_1",
    childRef: "local:child_1",
    transcriptRef: "local:child_1",
    type: "delegate",
    status: "idle",
    outcome: "completed",
    terminal: true,
    task: "Inspect entity links",
    runStartedAt: "2026-09-13T20:00:00Z",
    runEndedAt: "2026-09-13T20:00:10Z",
    branch: {},
  };
  const tree: ActivityTree = {
    revision: 1,
    root: {
      kind: "session",
      sessionId: OWNER,
      ref: SESSION_REF,
      label: "root",
      aggregate: "completed",
      counts: { active: 0, failed: 0, completed: 2, complete: true },
      entries: [
        { kind: "shell", job },
        { kind: "delegate", delegate },
      ],
      branch: {},
    },
  };
  const watchTurn = {
    id: "turn_w",
    status: "completed" as const,
    items: [
      {
        id: "item_w",
        turnId: "turn_w",
        position: { entry: 1, item: 1 },
        type: "commandExecution" as const,
        text: "",
        toolName: "job_watch",
        argumentsJSON: "{}",
        output: "",
        raw: { watch_id: WATCH_ID, watching: true, source: JOB_ID, condition: "output_match: ready", deliveries: 1 },
        status: "completed" as const,
      },
    ],
  };
  return buildEntityView({ sessionRef: SESSION_REF, tree, turns: [watchTurn], stale: false, ended: false });
}

beforeAll(async () => {
  await import("../..");
});

beforeEach(() => {
  resetWorkspaceStoreForTests();
  resetActivitySidebarStoreForTests();
  resetDisclosureStoreForTests();
  resetTasksPanelStoreForTests();
  resetThreadsStoreForTests();
  resetConnectionStoreForTests();
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

test("job, scheme-less job, and session wikilinks open transcripts beside without misclassifying as files", () => {
  vi.useFakeTimers();
  const entities = makeEntities();
  render(
    <TranscriptRenderProvider
      sessionRef={SESSION_REF}
      sourcePaneId="pane_main"
      thread={makeThread()}
      entities={entities}
    >
      <AgentMarkdown source={`See [bench](job:${JOB_ID}), [raw job](${JOB_ID}), and [child](session:local:other_1).`} />
    </TranscriptRenderProvider>,
  );

  // Entity links do not get file OpenButtons.
  expect(screen.queryByRole("button")).toBeNull();

  const benchLink = screen.getByRole("link", { name: "bench" });
  fireEvent.focus(benchLink);
  act(() => {
    vi.advanceTimersByTime(300);
  });
  expect(screen.getByRole("tooltip").textContent).toContain("Run benchmark");

  fireEvent.click(benchLink);
  fireEvent.click(screen.getByRole("link", { name: "raw job" }));
  fireEvent.click(screen.getByRole("link", { name: "child" }));

  const refs = workspaceStore
    .getState()
    .panes.map((p) => (p.params as { ref?: string }).ref)
    .filter((ref): ref is string => ref !== undefined);
  expect(refs).toEqual([SESSION_REF, `job:${JOB_ID}`, "local:other_1"]);
});

test("agent wikilink opens resolved child transcript or falls back to Agents tab with lookup demand", () => {
  const entities = makeEntities();
  const { unmount } = render(
    <TranscriptRenderProvider
      sessionRef={SESSION_REF}
      sourcePaneId="pane_main"
      thread={makeThread()}
      entities={entities}
    >
      <AgentMarkdown source={`Check [reviewer](agent:${DLG_ID}).`} />
    </TranscriptRenderProvider>,
  );

  fireEvent.click(screen.getByRole("link", { name: "reviewer" }));
  expect(workspaceStore.getState().panes.some((p) => (p.params as { ref?: string }).ref === "local:child_1")).toBe(
    true,
  );
  unmount();

  const requestMore = vi.fn();
  render(
    <TranscriptRenderProvider sessionRef={SESSION_REF} sourcePaneId="pane_main" thread={makeThread()}>
      <EntityViewsProvider entities={new Map()} ownerRef={SESSION_REF} requestMoreDelegates={requestMore}>
        <AgentMarkdown source={`Check [missing](${DLG_ID}).`} />
      </EntityViewsProvider>
    </TranscriptRenderProvider>,
  );

  expect(requestMore).toHaveBeenCalledTimes(1);
  fireEvent.click(screen.getByRole("link", { name: "missing" }));
  expect(activitySidebarStore.getState()).toMatchObject({ open: true, ref: SESSION_REF, tab: "agents" });
});

test("task wikilink reveals a settled task even when Tasks fetches after click or viewport is already open", async () => {
  let resolveList: ((value: TaskListResponse) => void) | undefined;
  const client = new FakeClient("ready");
  client.on(
    "evener/tasks/list",
    () =>
      new Promise<TaskListResponse>((resolve) => {
        resolveList = resolve;
      }),
  );
  connectionStore.getState().connect(client);

  const thread = makeThread();
  threadsStore.setState((state) => ({ threads: new Map(state.threads).set(SESSION_REF, thread) }));
  const scope = deriveScope(
    createNavigationStore({ persistence: memoryNavigationPersistence() }).getState(),
    SESSION_REF,
    null,
    null,
  );

  render(
    <TranscriptRenderProvider sessionRef={SESSION_REF} sourcePaneId="pane_main" thread={thread}>
      <AgentMarkdown source="Finish [task 7](task:7) and [task 2](task:2)." />
      <ActivityViewport sessionRef={SESSION_REF} tab="tasks" className="tasks-vp">
        <TasksTab scope={scope} now={1000} />
      </ActivityViewport>
    </TranscriptRenderProvider>,
  );

  const viewport = document.querySelector(".tasks-vp") as HTMLElement;
  Object.defineProperty(viewport, "clientHeight", { value: 200, configurable: true });
  Object.defineProperty(viewport, "scrollHeight", { value: 1000, configurable: true });
  Object.defineProperty(viewport, "getBoundingClientRect", {
    value: () => ({ top: 0, bottom: 200, left: 0, right: 200, width: 200, height: 200 }),
  });

  // 1. Click before Tasks has fetched any rows.
  fireEvent.click(screen.getByRole("link", { name: "task 7" }));
  expect(activitySidebarStore.getState()).toMatchObject({ open: true, ref: SESSION_REF, tab: "tasks" });

  // Rows arrive after click: TasksTab opens the settled fold so task 7 mounts and expands.
  await waitFor(() => expect(resolveList).toBeDefined());
  act(() => {
    resolveList?.({
      data: [
        {
          id: 7,
          type: "chore",
          status: "done",
          description: "Settled task seven",
          prompt: "",
          notes: ["Done note"],
          depends_on: [],
        },
        {
          id: 2,
          type: "chore",
          status: "open",
          description: "Open task two",
          prompt: "",
          notes: [],
          depends_on: [],
        },
      ],
    });
  });

  await waitFor(() => expect(screen.getByText("Settled task seven")).toBeTruthy());
  expect(isDisclosureOpenExplicitly(`${SESSION_REF}\0settled-group`)).toBe(true);
  expect(isDisclosureOpenExplicitly(taskDisclosureId(SESSION_REF, 7))).toBe(true);

  // 2. While Tasks viewport is already open, clicking task 2 scrolls to its row.
  const task2Anchor = [...document.querySelectorAll<HTMLElement>("[data-activity-anchor]")].find(
    (el) => el.dataset.activityAnchor === taskDisclosureId(SESSION_REF, 2),
  );
  if (!task2Anchor) throw new Error("expected task 2 anchor element");
  Object.defineProperty(task2Anchor, "getBoundingClientRect", {
    value: () => ({ top: 340, bottom: 380, left: 0, right: 200, width: 200, height: 40 }),
  });
  fireEvent.click(screen.getByRole("link", { name: "task 2" }));
  expect(viewport.scrollTop).toBe(340);
});

test("watch link opens Watches tab and malformed entity schemes degrade to inert text", () => {
  const entities = makeEntities();
  render(
    <TranscriptRenderProvider
      sessionRef={SESSION_REF}
      sourcePaneId="pane_main"
      thread={makeThread()}
      entities={entities}
    >
      <AgentMarkdown
        source={`Watch [build](${WATCH_ID}), bad [job](job:bad), bad [task](task:0), bad [agent](agent:bad), bad [sess](session:bad).`}
      />
    </TranscriptRenderProvider>,
  );

  fireEvent.click(screen.getByRole("link", { name: "build" }));
  expect(activitySidebarStore.getState()).toMatchObject({ open: true, ref: SESSION_REF, tab: "watches" });

  for (const label of ["job", "task", "agent", "sess"]) {
    expect(screen.queryByRole("link", { name: label })).toBeNull();
    expect(screen.getByText(label).closest("a")).toBeNull();
  }
});

test("quiet yield renders clickable entity links and Find extracts visible link labels", () => {
  const item: ItemModel = {
    id: "qy_1",
    turnId: "turn_1",
    position: { entry: 1, item: 0 },
    type: "systemMessage",
    eventKind: QUIET_YIELD_EVENT_KIND,
    text: `Waiting for [bench](job:${JOB_ID})`,
    raw: { commentary: `Follow up on [task 3](task:3)` },
    status: "completed",
  };

  render(
    <TranscriptRenderProvider sessionRef={SESSION_REF} sourcePaneId="pane_main" thread={makeThread()}>
      <SystemNoticeItem
        item={item}
        turn={{ id: "turn_1", status: "completed", items: [item] }}
        sessionRef={SESSION_REF}
        live={false}
      />
    </TranscriptRenderProvider>,
  );

  fireEvent.click(screen.getByRole("link", { name: "bench" }));
  expect(
    workspaceStore
      .getState()
      .panes.some((p) => p.type === "transcript" && (p.params as { ref?: string }).ref === `job:${JOB_ID}`),
  ).toBe(true);

  const config = { advanced: { hookExits: false } } as unknown as TranscriptDisplayConfigV1;
  expect(systemMessageTexts(item, undefined, config, 0).map((s) => s.trim())).toEqual([
    "Waiting for bench",
    "Follow up on task 3",
  ]);
});

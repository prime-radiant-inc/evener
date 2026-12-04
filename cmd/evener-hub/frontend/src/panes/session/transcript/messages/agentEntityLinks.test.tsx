import type { ActivityJob, ActivityTree, ItemModel, ThreadModel } from "@evener/appwire-client";
import { buildEntityView, type EntityView } from "@evener/appwire-client";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { StrictMode, useCallback, useRef } from "react";
import { afterEach, expect, test, vi } from "vitest";
import {
  activitySidebarStore,
  resetActivitySidebarStoreForTests,
} from "../../../../shell/activitybar/activitySidebarStore";
import { documentPaneState, resetWorkspaceStoreForTests, workspaceStore } from "../../../../shell/workspace";
import { resetTasksPanelStoreForTests, tasksPanelStore } from "../../../../stores/tasksPanel";
import { TranscriptRenderProvider } from "../../../../transcriptDisplay/renderContext";
import { isDisclosureOpenNow, resetDisclosureStoreForTests } from "../../../../widgets/disclosure/disclosureStore";
import "../../../doc";
import "../../index";
import { taskDisclosureId } from "../../chrome/TasksPanel";
import { useEntityTextEnhancement } from "../EntityText";
import { AgentMessageItem } from "./AgentMessageItem";
import { UserMessageItem } from "./UserMessageItem";

const OWNER = "02wMz5TxvEMoJEDTDGOTil";
const JOB = `job_${OWNER}_000000000123`;
const UNRESOLVED = "dlg_02wMz5TxvEMoJEDTDGOTil";
const WATCH = "watch_02wMz5TxvEMoJEDTDGOTil";

const thread: ThreadModel = {
  ref: `local:${OWNER}`,
  threadId: OWNER,
  name: "Entity links",
  status: { type: "idle" },
  modelProvider: "",
  model: "",
  visionModel: "",
  askPending: false,
  pendingEscalations: [],
  turns: [],
  queue: null,
  tasks: null,
  jobsUpdatedAt: null,
  jobsTreeRevision: null,
  lastFrameAt: 0,
  capabilities: {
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
    rename: false,
    sharedNotes: false,
  },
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
  cwd: "/workspace/project",
};

function entityViews(): ReadonlyMap<string, EntityView> {
  const job: ActivityJob = {
    jobId: JOB,
    ownerSessionId: OWNER,
    ownerRef: thread.ref,
    type: "shell",
    status: "completed",
    outcome: "success",
    terminal: true,
    background: false,
    hasOutput: true,
    description: "Compile the frontend",
    command: "npm run build",
    startedAt: "2026-09-13T20:00:00Z",
    exitCode: 0,
    outputBytes: 12,
  };
  const tree: ActivityTree = {
    revision: 1,
    root: {
      kind: "session",
      sessionId: OWNER,
      ref: thread.ref,
      label: "root",
      aggregate: "completed",
      counts: { active: 0, failed: 0, completed: 2, complete: true },
      entries: [
        { kind: "shell", job },
        {
          kind: "delegate",
          delegate: {
            delegateId: UNRESOLVED,
            ownerSessionId: OWNER,
            rootSessionId: OWNER,
            childSessionId: "child",
            childRef: "local:child",
            type: "delegate",
            runGeneration: 1,
            lifecycle: "ended",
            phase: "ended",
            status: "completed",
            terminal: true,
            resumable: true,
            branch: {},
          },
        },
      ],
      branch: {},
    },
  };
  return buildEntityView({ sessionRef: thread.ref, tree, turns: [], stale: false, ended: false });
}

const entities = entityViews();
const turn = { id: "turn", status: "completed" as const, items: [] };

function watchEntities(): ReadonlyMap<string, EntityView> {
  const watchItem: ItemModel = {
    id: "watch-item",
    turnId: "turn",
    type: "commandExecution",
    text: "",
    toolName: "job_watch",
    argumentsJSON: `{"operation":"inspect","watch_id":"${WATCH}"}`,
    output: "",
    raw: { watch_id: WATCH, watching: true, source: "job_x", condition: "output_match: ready", deliveries: 2 },
    status: "completed",
  };
  return buildEntityView({
    sessionRef: thread.ref,
    turns: [{ id: "turn", status: "completed", items: [watchItem] }],
    stale: false,
    ended: false,
  });
}

function advance(ms: number) {
  act(() => {
    vi.advanceTimersByTime(ms);
  });
}

function focusTooltip(link: HTMLElement): HTMLElement {
  fireEvent.focus(link);
  advance(300);
  return screen.getByRole("tooltip");
}

function agentMessage(
  markdown: string,
  resolved: ReadonlyMap<string, EntityView> = entities,
  live = false,
  options: { snapshot?: ThreadModel; sourcePaneId?: string; requestMoreDelegates?: () => void } = {},
) {
  const snapshot = options.snapshot ?? thread;
  return (
    <TranscriptRenderProvider
      sessionRef={snapshot.ref}
      thread={snapshot}
      sourcePaneId={options.sourcePaneId ?? "pane_fixture"}
      entities={resolved}
      requestMoreDelegates={options.requestMoreDelegates}
    >
      <AgentMessageItem
        item={{ id: "agent", turnId: turn.id, type: "agentMessage", text: markdown, pendingText: [markdown] }}
        turn={turn}
        sessionRef={snapshot.ref}
        live={live}
      />
    </TranscriptRenderProvider>
  );
}

function ExistingEntityHostHarness() {
  const root = useRef<HTMLDivElement>(null);
  const portals = useEntityTextEnhancement(root, []);
  return (
    <>
      <div ref={root} data-testid="existing-host-root">
        <span data-entity-host data-testid="existing-entity-host">
          {JOB}
        </span>
        <span>{` outside ${JOB}`}</span>
      </div>
      {portals}
    </>
  );
}

const DIAGRAM_EXCLUSION_HTML = `<p>plain ${JOB} text</p><div data-mermaid-diagram=""><svg><text>${JOB}</text></svg></div>`;

function DiagramExclusionHarness() {
  const root = useRef<HTMLDivElement>(null);
  const portals = useEntityTextEnhancement(root, []);
  // Hand-built DOM (the walker's exclusion, not a real mermaid render): written
  // in a stable ref callback so it is present before the layout effect and is
  // not rewritten when setPortals re-renders this harness.
  const mountRoot = useCallback((node: HTMLDivElement | null) => {
    root.current = node;
    if (node) node.innerHTML = DIAGRAM_EXCLUSION_HTML;
  }, []);
  return (
    <>
      <div ref={mountRoot} data-testid="diagram-exclusion-root" />
      {portals}
    </>
  );
}

function userMessage(text: string) {
  return (
    <TranscriptRenderProvider sessionRef={thread.ref} thread={thread} sourcePaneId="pane_fixture" entities={entities}>
      <UserMessageItem
        item={{ id: "user", turnId: turn.id, type: "userMessage", text }}
        turn={turn}
        sessionRef={thread.ref}
        live={false}
      />
    </TranscriptRenderProvider>
  );
}

afterEach(() => {
  cleanup();
  resetWorkspaceStoreForTests();
  resetActivitySidebarStoreForTests();
  resetTasksPanelStoreForTests();
  resetDisclosureStoreForTests();
  vi.useRealTimers();
});

test("an id in agent prose links and opens", () => {
  render(agentMessage(`Started ${JOB}.`));

  expect(screen.getByTestId("entity-trigger").textContent).toBe(JOB);
  fireEvent.click(screen.getByRole("button", { name: "Open job log" }));
  const transcriptPanes = workspaceStore.getState().panes.filter((pane) => pane.type === "transcript");
  expect(transcriptPanes).toMatchObject([{ type: "transcript", params: { ref: `job:${JOB}`, parentRef: thread.ref } }]);
});

test("ids in inline and fenced code are untouched", () => {
  const source = `\`${JOB}\` and\n\n\`\`\`\n${JOB}\n\`\`\``;
  const { container } = render(agentMessage(source));

  expect(screen.queryByTestId("entity-trigger")).toBeNull();
  expect(screen.queryByRole("button", { name: "Open job log" })).toBeNull();
  expect([...container.querySelectorAll("code")].map((node) => node.textContent)).toEqual([JOB, JOB]);
});

test("an id inside an existing Markdown link stays literal while a prose id links", () => {
  const source = `[${JOB}](README.md) and outside ${JOB}.`;
  const { container } = render(agentMessage(source));

  const link = screen.getByRole("link", { name: JOB });
  expect(link.textContent).toBe(JOB);
  expect(link.querySelector('[data-testid="entity-trigger"]')).toBeNull();
  expect(screen.getAllByTestId("entity-trigger")).toHaveLength(1);
  expect(container.querySelectorAll("[data-entity-host]")).toHaveLength(1);

  fireEvent.click(screen.getByRole("button", { name: "Open beside: README.md" }));
  expect(workspaceStore.getState().panes).toMatchObject([{ type: "doc", params: { path: "README.md" } }]);
});

test("stream growth and settlement keep one affordance per id occurrence", () => {
  const initial = `First ${JOB}.`;
  const final = `${initial} Then ${JOB}.`;
  const { container, rerender } = render(agentMessage(initial, entities, true));

  expect(screen.getByTestId("agent-bubble").textContent).toBe(`${initial}\n`);
  expect(screen.getAllByTestId("entity-trigger")).toHaveLength(1);
  expect(screen.getAllByRole("button", { name: "Open job log" })).toHaveLength(1);
  expect(container.querySelectorAll("[data-entity-host]")).toHaveLength(1);

  rerender(agentMessage(final, entities, true));
  expect(screen.getByTestId("agent-bubble").textContent).toBe(`${final}\n`);
  expect(screen.getAllByTestId("entity-trigger")).toHaveLength(2);
  expect(screen.getAllByRole("button", { name: "Open job log" })).toHaveLength(2);
  expect(container.querySelectorAll("[data-entity-host]")).toHaveLength(2);

  rerender(agentMessage(final));
  expect(screen.getByTestId("agent-bubble").textContent).toBe(`${final}\n`);
  expect(screen.getAllByTestId("entity-trigger")).toHaveLength(2);
  expect(screen.getAllByRole("button", { name: "Open job log" })).toHaveLength(2);
  expect(container.querySelectorAll("[data-entity-host]")).toHaveLength(2);
});

test("an effect replay with unchanged source preserves visible text", () => {
  const source = `Before ${JOB}, after.`;
  const { container, rerender } = render(<StrictMode>{agentMessage(source)}</StrictMode>);
  const canonical = `${source}\n`;

  expect(screen.getByTestId("agent-bubble").textContent).toBe(canonical);

  // Changing live replays the enhancement effect while leaving source byte-for-byte
  // unchanged. StrictMode also replays the initial mount before the first assertion.
  rerender(<StrictMode>{agentMessage(source, entities, true)}</StrictMode>);

  expect(screen.getByTestId("agent-bubble").textContent).toBe(canonical);
  expect(container.querySelectorAll("[data-entity-host]")).toHaveLength(1);
  expect(screen.getAllByTestId("entity-trigger")).toHaveLength(1);
});

test("user message prose links entity ids while inline and fenced code stay literal", () => {
  const text = `${JOB},${JOB} and \`${JOB}\`\n\n\`\`\`\n${JOB}\n\`\`\``;
  const { container } = render(userMessage(text));

  expect(screen.getAllByTestId("entity-trigger")).toHaveLength(2);
  expect(screen.getAllByRole("button", { name: "Open job log" })).toHaveLength(2);
  expect([...container.querySelectorAll("code")].map((node) => node.textContent)).toEqual([JOB, JOB]);
});

test("an unresolved id in prose stays plain text with no button", () => {
  const { container } = render(agentMessage(`Unknown ${UNRESOLVED}.`, new Map()));

  expect(container.textContent).toContain(UNRESOLVED);
  expect(screen.queryByTestId("entity-trigger")).toBeNull();
  expect(screen.queryByRole("button")).toBeNull();
});

test("an unresolved id gains one affordance without changing surrounding text", () => {
  const source = `Before ${JOB} after.`;
  const { container, rerender } = render(agentMessage(source, new Map()));
  const bubble = screen.getByTestId("agent-bubble");
  const before = bubble.textContent;

  expect(before).toBe(`${source}\n`);
  expect(screen.queryByTestId("entity-trigger")).toBeNull();
  expect(container.querySelectorAll("[data-entity-host]")).toHaveLength(1);

  rerender(agentMessage(source));
  expect(screen.getByTestId("agent-bubble").textContent).toBe(before);
  expect(screen.getAllByTestId("entity-trigger")).toHaveLength(1);
  expect(screen.getAllByRole("button", { name: "Open job log" })).toHaveLength(1);
  expect(container.querySelectorAll("[data-entity-host]")).toHaveLength(1);
});

test("a pre-existing entity host subtree is not wrapped", () => {
  render(
    <TranscriptRenderProvider sessionRef={thread.ref} thread={thread} entities={entities}>
      <ExistingEntityHostHarness />
    </TranscriptRenderProvider>,
  );

  const root = screen.getByTestId("existing-host-root");
  const existingHost = screen.getByTestId("existing-entity-host");
  expect(root.textContent).toBe(`${JOB} outside ${JOB}`);
  expect(existingHost.textContent).toBe(JOB);
  expect(existingHost.querySelector('[data-testid="entity-trigger"]')).toBeNull();
  expect(root.querySelectorAll("[data-entity-host]")).toHaveLength(2);
  expect(screen.getAllByTestId("entity-trigger")).toHaveLength(1);
});

test("never enhances entity ids inside a diagram", () => {
  render(
    <TranscriptRenderProvider sessionRef={thread.ref} thread={thread} entities={entities}>
      <DiagramExclusionHarness />
    </TranscriptRenderProvider>,
  );

  const root = screen.getByTestId("diagram-exclusion-root");
  expect(root.querySelector("[data-mermaid-diagram] [data-entity-host]")).toBeNull();
  expect(root.querySelector("p [data-entity-host]")).not.toBeNull();
  expect(screen.getAllByTestId("entity-trigger")).toHaveLength(1);
});

test.each([false, true])(
  "hydration recognizes the whole file before enhancing its delegate substring (resolved=%s)",
  (resolved) => {
    const sourcePaneId = workspaceStore.getState().openPane("session", { ref: thread.ref });
    const filename = "reports/dlg_02wMz5TxvEMoJEDTDGOTil.md";
    const body = `${filename} and ${UNRESOLVED}`;
    const show = (snapshot: ThreadModel, live = false) => (
      <TranscriptRenderProvider
        sessionRef={snapshot.ref}
        thread={snapshot}
        sourcePaneId={sourcePaneId}
        entities={resolved ? entities : new Map()}
      >
        <AgentMessageItem
          item={{ id: "message", turnId: "turn", type: "agentMessage", text: body, pendingText: [body] }}
          turn={turn}
          sessionRef={snapshot.ref}
          live={live}
        />
      </TranscriptRenderProvider>
    );
    const { container, rerender, unmount } = render(<StrictMode>{show({ ...thread, cwd: "" })}</StrictMode>);
    expect(screen.queryByRole("link", { name: filename })).toBeNull();
    rerender(<StrictMode>{show(thread)}</StrictMode>);
    const link = screen.getByRole("link", { name: filename });
    expect(link.querySelector("[data-entity-host]")).toBeNull();
    expect(container.querySelectorAll("[data-entity-host]")).toHaveLength(1);
    expect(container.querySelector("[data-entity-host]")?.textContent).toContain(UNRESOLVED);
    if (resolved) {
      expect(screen.getAllByTestId("entity-trigger")).toHaveLength(1);
      fireEvent.click(screen.getByRole("button", { name: "Open delegate transcript" }));
      expect(workspaceStore.getState().panes).toEqual(
        expect.arrayContaining([expect.objectContaining({ type: "session", params: { ref: "local:child" } })]),
      );
    }
    fireEvent.click(link);
    const doc = workspaceStore.getState().panes.find((pane) => pane.type === "doc");
    expect(doc && documentPaneState(doc)).toMatchObject({
      reference: { path: filename, cwd: thread.cwd, readTarget: `${thread.cwd}/${filename}` },
      origin: { id: sourcePaneId },
      reopen: 0,
    });
    rerender(<StrictMode>{show({ ...thread, cwd: "/workspace/other" }, true)}</StrictMode>);
    expect(screen.getAllByRole("link", { name: filename })).toHaveLength(1);
    expect(container.querySelectorAll("[data-entity-host]")).toHaveLength(1);
    fireEvent.click(screen.getByRole("link", { name: filename }));
    expect(doc && documentPaneState(doc)).toMatchObject({
      reference: { cwd: "/workspace/other", readTarget: `/workspace/other/${filename}` },
      reopen: 1,
    });
    rerender(<StrictMode>{show({ ...thread, cwd: "/workspace/other" })}</StrictMode>);
    const bubble = screen.getByTestId("agent-bubble");
    unmount();
    expect(bubble.querySelector("[data-entity-host]")).toBeNull();
    expect(bubble.querySelector("a")).toBeNull();
    expect(bubble.textContent?.trimEnd()).toBe(body);
  },
);

function EntityTextReactHarness({ text }: { text: string }) {
  const root = useRef<HTMLDivElement>(null);
  const portals = useEntityTextEnhancement(root, [text]);
  return (
    <>
      <div ref={root} data-testid="react-entity-root">
        <span />
        {text}
      </div>
      {portals}
    </>
  );
}

test("entity-only callers retire old hosts without restoring over React's updated text node", () => {
  const show = (text: string) => (
    <TranscriptRenderProvider sessionRef={thread.ref} thread={thread} entities={entities}>
      <EntityTextReactHarness text={text} />
    </TranscriptRenderProvider>
  );
  const { rerender, unmount } = render(<StrictMode>{show(`Before ${JOB}`)}</StrictMode>);
  expect(screen.getByTestId("react-entity-root").textContent).toBe(`Before ${JOB}`);
  rerender(<StrictMode>{show(`After ${JOB}`)}</StrictMode>);
  const root = screen.getByTestId("react-entity-root");
  expect(root.textContent).toBe(`After ${JOB}`);
  expect(root.querySelectorAll("[data-entity-host]")).toHaveLength(1);
  unmount();
  expect(root.textContent).toBe(`After ${JOB}`);
  expect(root.querySelector("[data-entity-host]")).toBeNull();
});

// --- Markdown entity links ---------------------------------------------------

function transcriptPanes() {
  return workspaceStore.getState().panes.filter((pane) => pane.type === "transcript");
}

test.each([
  ["job: scheme", `job:${JOB}`],
  ["raw id", JOB],
])("a %s job link keeps its destination, shows a card, and opens the job transcript", (_kind, href) => {
  vi.useFakeTimers();
  render(agentMessage(`Waiting for [shootout](${href}) to finish.`));
  const link = screen.getByRole("link", { name: "shootout" });
  expect(link.getAttribute("href")).toBe(href);
  expect(link.getAttribute("target")).toBeNull();
  expect(link.getAttribute("data-entity-link")).toBe("job");
  expect(focusTooltip(link).querySelector('[data-entity-kind="job"]')).not.toBeNull();

  fireEvent.click(link);
  expect(transcriptPanes()).toMatchObject([{ params: { ref: `job:${JOB}`, parentRef: thread.ref } }]);
});

test("a raw entity id link is never held as a file click while cwd is missing", () => {
  render(agentMessage(`[shootout](${JOB})`, entities, false, { snapshot: { ...thread, cwd: "" } }));

  fireEvent.click(screen.getByRole("link", { name: "shootout" }));
  expect(transcriptPanes()).toMatchObject([{ params: { ref: `job:${JOB}`, parentRef: thread.ref } }]);
  expect(workspaceStore.getState().panes.some((pane) => pane.type === "doc")).toBe(false);
});

test.each([
  ["agent: scheme", `agent:${UNRESOLVED}`],
  ["raw id", UNRESOLVED],
])("a %s delegate link shows a card and opens the child session", (_kind, href) => {
  vi.useFakeTimers();
  render(agentMessage(`Ask the [reviewer](${href}).`));
  const link = screen.getByRole("link", { name: "reviewer" });
  expect(focusTooltip(link).querySelector('[data-entity-kind="delegate"]')).not.toBeNull();

  fireEvent.click(link);
  expect(workspaceStore.getState().panes).toEqual(
    expect.arrayContaining([expect.objectContaining({ type: "session", params: { ref: "local:child" } })]),
  );
});

test("an unresolved delegate link asks for more delegates and falls back to the agents tab", async () => {
  const requestMoreDelegates = vi.fn();
  render(
    agentMessage(`[missing](${UNRESOLVED})`, new Map(), false, {
      requestMoreDelegates,
    }),
  );
  await waitFor(() => expect(requestMoreDelegates).toHaveBeenCalled());

  fireEvent.click(screen.getByRole("link", { name: "missing" }));
  expect(activitySidebarStore.getState()).toMatchObject({ open: true, tab: "agents", ref: thread.ref });
  expect(workspaceStore.getState().panes.some((pane) => pane.type === "session")).toBe(false);
});

test("a task link opens the tasks tab, expands the task, and expands the settled group only when settled", () => {
  tasksPanelStore.getState().setRows(thread.ref, [
    { id: 7, type: "task", description: "still open", prompt: "p", status: "open" },
    { id: 8, type: "task", description: "finished", prompt: "p", status: "done" },
  ]);
  render(agentMessage(`[open task](task:7) and [done task](task:8)`));

  fireEvent.click(screen.getByRole("link", { name: "open task" }));
  const openDisclosure = taskDisclosureId(thread.ref, 7);
  expect(isDisclosureOpenNow(openDisclosure, false)).toBe(true);
  expect(isDisclosureOpenNow(`${thread.ref}\0settled-group`, false)).toBe(false);
  expect(activitySidebarStore.getState()).toMatchObject({ open: true, tab: "tasks", ref: thread.ref });
  expect(activitySidebarStore.getState().views.get(thread.ref)?.categories.tasks?.anchor).toEqual({
    id: openDisclosure,
    offset: 0,
  });

  fireEvent.click(screen.getByRole("link", { name: "done task" }));
  expect(isDisclosureOpenNow(taskDisclosureId(thread.ref, 8), false)).toBe(true);
  expect(isDisclosureOpenNow(`${thread.ref}\0settled-group`, false)).toBe(true);
});

test("a session link opens its conversation beside", () => {
  render(agentMessage("[child session](session:local:child)"));

  fireEvent.click(screen.getByRole("link", { name: "child session" }));
  expect(workspaceStore.getState().panes).toEqual(
    expect.arrayContaining([expect.objectContaining({ type: "session", params: { ref: "local:child" } })]),
  );
});

test("a raw watch link shows its card and opens the watches tab", () => {
  vi.useFakeTimers();
  render(agentMessage(`[watcher](${WATCH})`, watchEntities()));
  const link = screen.getByRole("link", { name: "watcher" });
  expect(focusTooltip(link).querySelector('[data-entity-kind="watch"]')).not.toBeNull();

  fireEvent.click(link);
  expect(activitySidebarStore.getState()).toMatchObject({ open: true, tab: "watches", ref: thread.ref });
});

test("an entity link keeps its inline label formatting", () => {
  render(agentMessage(`[**shootout**](job:${JOB})`));
  const link = screen.getByRole("link", { name: "shootout" });
  expect(link.querySelector("strong")?.textContent).toBe("shootout");

  fireEvent.click(link);
  expect(transcriptPanes()).toHaveLength(1);
});

test.each(["task:abc", "job:bogus", "session:bare"])("a malformed entity link %s degrades to inert text", (href) => {
  render(agentMessage(`[bad](${href})`));
  const link = screen.getByText("bad");
  expect(link.getAttribute("href")).toBeNull();
  expect(link.getAttribute("target")).toBeNull();

  fireEvent.click(link);
  expect(workspaceStore.getState().panes).toEqual([]);
});

test.each([`job:${JOB}`, JOB])("an entity link degrades without a session context (%s)", (href) => {
  render(
    <TranscriptRenderProvider sourcePaneId="pane_fixture">
      <AgentMessageItem
        item={{ id: "agent", turnId: turn.id, type: "agentMessage", text: `[shootout](${href})`, pendingText: [] }}
        turn={turn}
        live={false}
      />
    </TranscriptRenderProvider>,
  );
  const link = screen.getByText("shootout");
  expect(link.getAttribute("href")).toBeNull();
  fireEvent.click(link);
  expect(workspaceStore.getState().panes).toEqual([]);
});

test("a middle click on an entity link never opens a pane or navigates", () => {
  render(agentMessage(`[shootout](job:${JOB})`));
  const link = screen.getByRole("link", { name: "shootout" });
  const middle = new MouseEvent("auxclick", { bubbles: true, cancelable: true, button: 1 });
  fireEvent(link, middle);
  expect(middle.defaultPrevented).toBe(true);
  expect(workspaceStore.getState().panes).toEqual([]);
});

test("a streaming entity link survives StrictMode and unmount restores its DOM", () => {
  const initial = `Waiting for [shootout](job:${JOB}).`;
  const final = `${initial} Still waiting.`;
  const { container, rerender, unmount } = render(<StrictMode>{agentMessage(initial, entities, true)}</StrictMode>);
  expect(screen.getAllByRole("link", { name: "shootout" })).toHaveLength(1);

  rerender(<StrictMode>{agentMessage(final, entities, true)}</StrictMode>);
  expect(screen.getAllByRole("link", { name: "shootout" })).toHaveLength(1);
  expect(container.querySelectorAll("[data-entity-host]")).toHaveLength(1);

  const bubble = screen.getByTestId("agent-bubble");
  unmount();
  expect(bubble.querySelector("[data-entity-host]")).toBeNull();
  expect(bubble.querySelector("[data-entity-link]")).toBeNull();
  expect(bubble.textContent?.trim()).toBe("Waiting for shootout. Still waiting.");
});

test("a file link beside an entity link still opens the document pane", () => {
  const sourcePaneId = workspaceStore.getState().openPane("session", { ref: thread.ref });
  const filename = "reports/dlg_02wMz5TxvEMoJEDTDGOTil.md";
  render(
    agentMessage(`[report](${filename}) and [shootout](job:${JOB})`, entities, false, {
      sourcePaneId,
    }),
  );

  fireEvent.click(screen.getByRole("link", { name: "report" }));
  const doc = workspaceStore.getState().panes.find((pane) => pane.type === "doc");
  expect(doc && documentPaneState(doc)).toMatchObject({
    reference: { path: filename, cwd: thread.cwd, readTarget: `${thread.cwd}/${filename}` },
    origin: { id: sourcePaneId },
    reopen: 0,
  });

  fireEvent.click(screen.getByRole("link", { name: "shootout" }));
  expect(transcriptPanes()).toHaveLength(1);
});

test("an entity link preserves markdown title and data-long-token attributes", () => {
  const longLabel = "benchmark_cross_model_decision_grade_shootout";
  render(agentMessage(`[${longLabel}](job:${JOB} "Run log")`));
  const link = screen.getByRole("link", { name: longLabel });
  expect(link.getAttribute("title")).toBe("Run log");
  expect(link.getAttribute("data-long-token")).toBe("");
});

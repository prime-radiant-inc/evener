import type { ActivityJob, ActivityTree, ItemModel, ThreadModel } from "@evener/appwire-client";
import { buildEntityView, type EntityView } from "@evener/appwire-client";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { StrictMode, useCallback, useRef } from "react";
import { afterEach, expect, onTestFinished, test, vi } from "vitest";
import {
  activitySidebarStore,
  resetActivitySidebarStoreForTests,
} from "../../../../shell/activitybar/activitySidebarStore";
import { refParam } from "../../../../shell/routing";
import { documentPaneState, resetWorkspaceStoreForTests, workspaceStore } from "../../../../shell/workspace";
import { TranscriptRenderProvider } from "../../../../transcriptDisplay/renderContext";
import "../../../doc";
import "../../index";
import { installMobileViewport } from "../../testing/mobileViewport";
import { useEntityTextEnhancement } from "../EntityText";
import { AgentMessageItem } from "./AgentMessageItem";
import { UserMessageItem } from "./UserMessageItem";

const OWNER = "02wMz5TxvEMoJEDTDGOTil";
const JOB_SUFFIX = "000000000123";
const JOB = `job_${OWNER}_${JOB_SUFFIX}`;
const JOB_TITLE = "FIXTURE_JOB_TITLE";
const DELEGATE = "dlg_02wMz5TxvEMoJEDTDGOTil";
const DELEGATE_NAME = "FIXTURE_DELEGATE_NAME";
const WATCH = "watch_02wMz5TxvEMoJEDTDGOTil";
const WATCH_NOTE = "FIXTURE_WATCH_NOTE";

const thread: ThreadModel = {
  ref: `local:${OWNER}`,
  threadId: OWNER,
  name: "Entity links",
  status: { type: "idle" },
  modelProvider: "",
  model: "",
  visionModel: "",
  askPending: false,
  awaitingAnswer: false,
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

function entityViews({
  description = JOB_TITLE,
  command = "npm run build",
  delegateName = DELEGATE_NAME,
  childId = "child",
} = {}): ReadonlyMap<string, EntityView> {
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
    description,
    command,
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
            delegateId: DELEGATE,
            ownerSessionId: OWNER,
            rootSessionId: OWNER,
            childSessionId: childId,
            childRef: `local:${childId}`,
            name: delegateName,
            mandate: "FIXTURE_DELEGATE_MANDATE",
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

const watchInspection = {
  watching: true,
  source: JOB,
  condition: "output_match: ready",
  deliveries: 2,
  note: WATCH_NOTE,
};
const emptyWatchClear = { operation: "clear", watching: false, source: "", replaced_existing: false, fired: false };

function watchEntities(...receipts: Record<string, unknown>[]): ReadonlyMap<string, EntityView> {
  const items: ItemModel[] = receipts.map(({ operation = "inspect", ...result }, index) => ({
    id: `watch-${index}`,
    turnId: "turn",
    type: "commandExecution",
    text: "",
    toolName: "job_watch",
    argumentsJSON: JSON.stringify({ operation, watch_id: WATCH }),
    output: "",
    raw: { watch_id: WATCH, ...result },
    status: "completed",
  }));
  return buildEntityView({
    sessionRef: thread.ref,
    turns: [{ id: "turn", status: "completed", items }],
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

function entityLinks(root: ParentNode) {
  return [...root.querySelectorAll<HTMLAnchorElement>("a[data-entity-link]")];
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
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

test.each(["focus", "touch", "hybrid", "mouse"])("a job link previews its ID on %s and opens separately", (input) => {
  vi.useFakeTimers();
  if (input !== "focus") onTestFinished(installMobileViewport(input === "hybrid" ? "(hover: hover)" : "(hover: none)"));
  const command = "printf 'step completed'\n".repeat(160);
  render(agentMessage(`Started ${JOB}.`, entityViews({ command })));

  const link = screen.getByRole("link", { name: `${JOB_TITLE} job` });
  expect(link.getAttribute("href")).toBe(`job:${JOB}`);
  const bubble = screen.getByTestId("agent-bubble");
  expect(bubble.textContent).not.toContain(JOB);
  expect(bubble.querySelector("button")).toBeNull();
  const touch = { button: 0, pointerType: "touch", pointerId: 1 };
  const hold = input === "touch" || input === "hybrid";
  if (input === "mouse") {
    fireEvent.pointerOver(link, { pointerType: "mouse" });
    fireEvent.mouseOver(link);
    advance(750);
  } else if (hold) {
    fireEvent.pointerDown(link, touch);
    advance(750);
  }
  const card = input === "focus" ? focusTooltip(link) : screen.getByRole("tooltip");
  const preview = card.textContent ?? "";
  expect(preview).toContain(JOB);
  expect(preview.indexOf(JOB)).toBeLessThan(preview.indexOf(JOB_TITLE));
  // The card previews the command bounded (the approved excerpt clamp): the
  // first line follows the title in reading order, and the full script never
  // dumps into the bubble.
  expect(preview.indexOf(JOB)).toBeLessThan(preview.indexOf(command.split("\n")[0] ?? command));
  expect(preview).not.toContain(command);
  if (hold) {
    fireEvent.pointerUp(link, touch);
    fireEvent.click(link);
    expect(workspaceStore.getState().panes.some((pane) => pane.type === "transcript")).toBe(false);
    expect(link.getAttribute("aria-describedby")).toBe(card.id);
    fireEvent.pointerDown(link, touch);
    fireEvent.pointerUp(link, touch);
  }
  fireEvent.click(link);
  const transcriptPanes = workspaceStore.getState().panes.filter((pane) => pane.type === "transcript");
  expect(transcriptPanes).toMatchObject([{ type: "transcript", params: { ref: `job:${JOB}`, parentRef: thread.ref } }]);
});

test("ids in inline and fenced code are untouched", () => {
  const source = `\`${JOB}\` and\n\n\`\`\`\n${JOB}\n\`\`\``;
  const { container } = render(agentMessage(source));

  expect(entityLinks(container)).toHaveLength(0);
  expect([...container.querySelectorAll("code")].map((node) => node.textContent)).toEqual([JOB, JOB]);
});

test("an id inside an existing Markdown link stays literal while a prose id links", () => {
  const source = `[${JOB}](README.md) and outside ${JOB}.`;
  const { container } = render(agentMessage(source));

  const link = screen.getByRole("link", { name: JOB });
  expect(link.textContent).toBe(JOB);
  expect(entityLinks(link)).toHaveLength(0);
  expect(entityLinks(container)).toEqual([screen.getByRole("link", { name: `${JOB_TITLE} job` })]);
  expect(container.querySelectorAll("[data-entity-host]")).toHaveLength(1);

  fireEvent.click(screen.getByRole("button", { name: "Open beside: README.md" }));
  expect(workspaceStore.getState().panes).toMatchObject([{ type: "doc", params: { path: "README.md" } }]);
});

test("stream growth and settlement keep one affordance per id occurrence", () => {
  const initial = `First ${JOB}.`;
  const final = `${initial} Then ${JOB}.`;
  const { container, rerender } = render(agentMessage(initial, entities, true));

  function expectMessage(source: string, occurrences: number) {
    const bubble = screen.getByTestId("agent-bubble");
    expect(bubble.textContent).toBe(`${source.replaceAll(JOB, JOB_TITLE)}\n`);
    expect(entityLinks(container)).toHaveLength(occurrences);
    expect(bubble.querySelectorAll("[data-entity-host]")).toHaveLength(occurrences);
    expect(bubble.querySelector("button")).toBeNull();
  }

  expectMessage(initial, 1);
  rerender(agentMessage(final, entities, true));
  expectMessage(final, 2);
  rerender(agentMessage(final));
  expectMessage(final, 2);
});

test("an effect replay with unchanged source preserves visible text", () => {
  const source = `Before ${JOB}, after.`;
  const { container, rerender } = render(<StrictMode>{agentMessage(source)}</StrictMode>);
  const visible = `${source.replace(JOB, JOB_TITLE)}\n`;

  expect(screen.getByTestId("agent-bubble").textContent).toBe(visible);

  // Changing live replays the enhancement effect while leaving source byte-for-byte
  // unchanged. StrictMode also replays the initial mount before the first assertion.
  rerender(<StrictMode>{agentMessage(source, entities, true)}</StrictMode>);

  expect(screen.getByTestId("agent-bubble").textContent).toBe(visible);
  expect(entityLinks(container)).toHaveLength(1);
});

test("user prose links bare IDs, preserves an explicit ID label, and leaves code literal", () => {
  const text = `${JOB},${JOB} and [${JOB}](${JOB}) and \`${JOB}\`\n\n\`\`\`\n${JOB}\n\`\`\``;
  const { container } = render(userMessage(text));

  expect(entityLinks(container).map((link) => [link.textContent, link.getAttribute("href")])).toEqual([
    [JOB_TITLE, `job:${JOB}`],
    [JOB_TITLE, `job:${JOB}`],
    [JOB, JOB],
  ]);
  expect(container.querySelector("[data-entity-host] button")).toBeNull();
  expect([...container.querySelectorAll("code")].map((node) => node.textContent)).toEqual([JOB, JOB]);
});

test.each([
  [DELEGATE, new Map<string, EntityView>()],
  [WATCH, watchEntities({ watching: false })],
] as const)("an unresolved id in prose stays plain text with no button: %s", (id, views) => {
  const { container } = render(agentMessage(`Unknown ${id}.`, views));

  expect(container.textContent).toContain(id);
  expect(entityLinks(container)).toHaveLength(0);
  expect(screen.queryByRole("button")).toBeNull();
});

test("an ambiguous bare delegate stays literal alongside an authored link to the same ID", () => {
  const ambiguous = new Map([...entities, ...entityViews({ childId: "other-child" })]);
  const authored = "FIXTURE_AUTHORED_LABEL";
  const { container } = render(agentMessage(`${DELEGATE}, [${authored}](${DELEGATE})`, ambiguous));

  const link = screen.getByRole("link", { name: `${authored} agent` });
  expect(entityLinks(container)).toEqual([link]);
  expect(screen.getByTestId("agent-bubble").textContent?.trim()).toBe(`${DELEGATE}, ${authored}`);
  fireEvent.click(link);
  expect(activitySidebarStore.getState()).toMatchObject({ open: true, tab: "agents", ref: thread.ref });
});

test.each([
  { evidence: "no match", receipts: [emptyWatchClear], bareLabels: [] },
  { evidence: "a prior inspect", receipts: [watchInspection, emptyWatchClear], bareLabels: [WATCH_NOTE] },
  {
    evidence: "a prior terminal record",
    receipts: [{ watching: false, end_reason: "job_completed", note: WATCH_NOTE }, emptyWatchClear],
    bareLabels: [WATCH_NOTE],
  },
  {
    evidence: "a matched clear",
    receipts: [{ ...emptyWatchClear, source: "self" }],
    bareLabels: [`watch ${WATCH.slice(-8)}`],
  },
])(
  "a watch clear with $evidence preserves the authored link and only links a verified bare ID",
  ({ receipts, bareLabels }) => {
    const authored = "FIXTURE_AUTHORED_LABEL";
    const { container } = render(agentMessage(`${WATCH}, [${authored}](${WATCH})`, watchEntities(...receipts)));

    expect(entityLinks(container).map((link) => link.textContent)).toEqual([...bareLabels, authored]);
    expect(screen.getByTestId("agent-bubble").textContent?.trim()).toBe(`${bareLabels[0] ?? WATCH}, ${authored}`);
    fireEvent.click(screen.getByRole("link", { name: `${authored} watch` }));
    expect(activitySidebarStore.getState()).toMatchObject({ open: true, tab: "watches", ref: thread.ref });
  },
);

test("known untitled entities link by typed handle, retaining the job's whole suffix", () => {
  const unnamed = entityViews({ description: "", delegateName: "" });
  const { container } = render(agentMessage(`${JOB}, ${DELEGATE}`, unnamed));

  expect(entityLinks(container).map((link) => [link.textContent, link.getAttribute("href")])).toEqual([
    [`job ${JOB_SUFFIX}`, `job:${JOB}`],
    [`agent ${DELEGATE.slice(-8)}`, `agent:${DELEGATE}`],
  ]);
});

test("an unresolved id gains one affordance without changing surrounding text", () => {
  const source = `Before ${JOB} after.`;
  const { container, rerender } = render(agentMessage(source, new Map()));
  const bubble = screen.getByTestId("agent-bubble");
  const before = bubble.textContent;

  expect(before).toBe(`${source}\n`);
  expect(entityLinks(container)).toHaveLength(0);

  rerender(agentMessage(source));
  expect(bubble.textContent).toBe(`${source.replace(JOB, JOB_TITLE)}\n`);
  expect(entityLinks(container)).toEqual([screen.getByRole("link", { name: `${JOB_TITLE} job` })]);
});

test("a pre-existing entity host subtree is not wrapped", () => {
  render(
    <TranscriptRenderProvider sessionRef={thread.ref} thread={thread} entities={entities}>
      <ExistingEntityHostHarness />
    </TranscriptRenderProvider>,
  );

  const root = screen.getByTestId("existing-host-root");
  const existingHost = screen.getByTestId("existing-entity-host");
  expect(root.textContent).toBe(`${JOB} outside ${JOB_TITLE}`);
  expect(existingHost.textContent).toBe(JOB);
  expect(entityLinks(existingHost)).toHaveLength(0);
  expect(root.querySelectorAll("[data-entity-host]")).toHaveLength(2);
  expect(entityLinks(root)).toHaveLength(1);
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
  expect(entityLinks(root)).toHaveLength(1);
});

test.each([false, true])(
  "hydration recognizes the whole file before enhancing its delegate substring (resolved=%s)",
  (resolved) => {
    const sourcePaneId = workspaceStore.getState().openPane("session", { ref: thread.ref });
    const filename = "reports/dlg_02wMz5TxvEMoJEDTDGOTil.md";
    const body = `${filename} and ${DELEGATE}`;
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
    if (resolved) {
      const delegate = screen.getByRole("link", { name: `${DELEGATE_NAME} agent` });
      expect(entityLinks(container)).toEqual([delegate]);
      expect(delegate.getAttribute("href")).toBe(`agent:${DELEGATE}`);
      fireEvent.click(delegate);
      expect(workspaceStore.getState().panes.find((pane) => pane.type === "sessionZoom")).toMatchObject({
        slot: "secondary",
        params: { edges: [{ ownerRef: thread.ref, childRef: "local:child", delegateId: DELEGATE }] },
      });
    } else {
      expect(entityLinks(container)).toHaveLength(0);
      expect(screen.getByTestId("agent-bubble").textContent?.trim()).toBe(body);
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
    expect(entityLinks(container)).toHaveLength(resolved ? 1 : 0);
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
  expect(screen.getByTestId("react-entity-root").textContent).toBe(`Before ${JOB_TITLE}`);
  rerender(<StrictMode>{show(`After ${JOB}`)}</StrictMode>);
  const root = screen.getByTestId("react-entity-root");
  expect(root.textContent).toBe(`After ${JOB_TITLE}`);
  expect(entityLinks(root)).toHaveLength(1);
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
  const link = screen.getByRole("link", { name: "shootout job" });
  expect(link.getAttribute("href")).toBe(href);
  expect(link.getAttribute("target")).toBeNull();
  expect(link.getAttribute("data-entity-link")).toBe("job");
  expect(focusTooltip(link).querySelector('[data-entity-kind="job"]')).not.toBeNull();

  fireEvent.click(link);
  expect(transcriptPanes()).toMatchObject([{ params: { ref: `job:${JOB}`, parentRef: thread.ref } }]);
});

test("a raw entity id link is never held as a file click while cwd is missing", () => {
  render(agentMessage(`[shootout](${JOB})`, entities, false, { snapshot: { ...thread, cwd: "" } }));

  fireEvent.click(screen.getByRole("link", { name: "shootout job" }));
  expect(transcriptPanes()).toMatchObject([{ params: { ref: `job:${JOB}`, parentRef: thread.ref } }]);
  expect(workspaceStore.getState().panes.some((pane) => pane.type === "doc")).toBe(false);
});

test.each([
  ["agent: scheme", `agent:${DELEGATE}`],
  ["raw id", DELEGATE],
])("a %s delegate link shows a card and opens the child session", (_kind, href) => {
  vi.useFakeTimers();
  render(agentMessage(`Ask the [reviewer](${href}).`));
  const link = screen.getByRole("link", { name: "reviewer agent" });
  expect(focusTooltip(link).querySelector('[data-entity-kind="delegate"]')).not.toBeNull();

  fireEvent.click(link);
  expect(workspaceStore.getState().panes).toEqual(
    expect.arrayContaining([expect.objectContaining({ type: "session", params: { ref: "local:child" } })]),
  );
});

test("an unresolved delegate link asks for more delegates and falls back to the agents tab", async () => {
  const requestMoreDelegates = vi.fn();
  render(
    agentMessage(`[missing](${DELEGATE})`, new Map(), false, {
      requestMoreDelegates,
    }),
  );
  await waitFor(() => expect(requestMoreDelegates).toHaveBeenCalled());

  fireEvent.click(screen.getByRole("link", { name: "missing agent" }));
  expect(activitySidebarStore.getState()).toMatchObject({ open: true, tab: "agents", ref: thread.ref });
  expect(workspaceStore.getState().panes.some((pane) => pane.type === "session")).toBe(false);
});

test("a task link opens the tasks tab and records the requested task reveal", () => {
  render(agentMessage(`[open task](task:7) and [done task](task:8)`));

  fireEvent.click(screen.getByRole("link", { name: "open task task" }));
  expect(activitySidebarStore.getState()).toMatchObject({
    open: true,
    tab: "tasks",
    ref: thread.ref,
    taskReveal: { ref: thread.ref, taskId: 7 },
  });
  const firstSeq = activitySidebarStore.getState().taskReveal?.seq;

  fireEvent.click(screen.getByRole("link", { name: "done task task" }));
  expect(activitySidebarStore.getState()).toMatchObject({
    open: true,
    tab: "tasks",
    ref: thread.ref,
    taskReveal: { ref: thread.ref, taskId: 8 },
  });
  expect(activitySidebarStore.getState().taskReveal?.seq).not.toBe(firstSeq);
});

test("unlabeled task and session links pick up the matching description and title when loaded", () => {
  const current = { id: 7, description: "FIXTURE_TASK_DESCRIPTION" };
  const snapshot = { ...thread, name: "FIXTURE_SESSION_TITLE", tasks: { total: 1, done: 0, current } };
  const source = `[](task:${current.id}), [](session:${thread.ref})`;
  const { container, rerender } = render(agentMessage(source, entities, false, { snapshot: { ...thread, name: "" } }));

  const [task, session] = entityLinks(container);
  expect(task?.textContent).toBe(`task ${current.id}`);
  expect(session?.textContent).toMatch(/^session \S+$/);
  expect(session?.textContent).not.toContain(OWNER);
  rerender(agentMessage(source, entities, false, { snapshot }));
  expect(entityLinks(container).map((link) => [link.textContent, link.getAttribute("href")])).toEqual([
    [current.description, `task:${current.id}`],
    [snapshot.name, `session:${thread.ref}`],
  ]);
});

test("a session link opens its conversation beside", () => {
  render(agentMessage("[child session](session:local:child)"));

  fireEvent.click(screen.getByRole("link", { name: "child session session" }));
  expect(workspaceStore.getState().panes).toEqual(
    expect.arrayContaining([expect.objectContaining({ type: "session", params: { ref: "local:child" } })]),
  );
});

test("a session:local link in a remote transcript qualifies against its host source", () => {
  const remote: ThreadModel = { ...thread, ref: "remote:viewer" };
  render(agentMessage("[sibling session](session:local:sibling)", new Map(), false, { snapshot: remote }));

  fireEvent.click(screen.getByRole("link", { name: "sibling session session" }));
  expect(workspaceStore.getState().panes).toEqual(
    expect.arrayContaining([expect.objectContaining({ type: "session", params: { ref: "remote:sibling" } })]),
  );
  expect(workspaceStore.getState().panes.some((pane) => refParam(pane.params) === "local:sibling")).toBe(false);
});

test("a session link with an explicit source stays as written in a remote transcript", () => {
  const remote: ThreadModel = { ...thread, ref: "remote:viewer" };
  render(agentMessage("[other session](session:other:sibling)", new Map(), false, { snapshot: remote }));

  fireEvent.click(screen.getByRole("link", { name: "other session session" }));
  expect(workspaceStore.getState().panes).toEqual(
    expect.arrayContaining([expect.objectContaining({ type: "session", params: { ref: "other:sibling" } })]),
  );
});

test("a remote session link publishes its qualified URL on mobile", () => {
  const restore = installMobileViewport();
  onTestFinished(() => {
    restore();
    window.history.replaceState({}, "", "/");
  });
  const remote: ThreadModel = { ...thread, ref: "remote:viewer" };
  render(agentMessage("[sibling session](session:local:sibling)", new Map(), false, { snapshot: remote }));

  fireEvent.click(screen.getByRole("link", { name: "sibling session session" }));
  expect(window.location.pathname).toBe("/s/remote%3Asibling");
});

test.each([
  [false, undefined],
  [true, undefined],
  [false, { watching: false, end_reason: "job_completed", note: WATCH_NOTE }],
  [true, { watching: false }],
] as const)("a watch link opens its source column's watches tab (authored=%s, result=%j)", (authored, result) => {
  vi.useFakeTimers();
  const sourcePaneId = "zoom";
  const childRef = "local:child";
  const params = {
    ref: childRef,
    source: { type: "session", params: { ref: thread.ref } },
    edges: [{ ownerRef: thread.ref, childRef, delegateId: DELEGATE }],
  };
  workspaceStore.setState({
    panes: [
      { id: sourcePaneId, type: "sessionZoom", params, slot: "main" },
      { id: "ordinary", type: "session", params: { ref: thread.ref }, slot: "secondary" },
    ],
    focusedPaneId: sourcePaneId,
  });
  const label = authored ? "FIXTURE_WATCH_LABEL" : WATCH_NOTE;
  render(
    agentMessage(authored ? `[${label}](${WATCH})` : WATCH, watchEntities(result ?? watchInspection), false, {
      sourcePaneId,
    }),
  );
  const link = screen.getByRole("link", { name: `${label} watch` });
  expect(link.getAttribute("href")).toBe(WATCH);
  expect(focusTooltip(link).querySelector('[data-entity-kind="watch"]')).not.toBeNull();
  fireEvent.click(link);
  expect(activitySidebarStore.getState()).toMatchObject({ open: true, tab: "watches", ref: thread.ref });
  expect(workspaceStore.getState().focusedPaneId).toBe(sourcePaneId);
});

test.each([
  { labelSource: "structured note", note: `${WATCH_NOTE}; events: [*]`, authored: undefined },
  { labelSource: "condition-only note", note: undefined, authored: undefined },
  { labelSource: "authored text", note: undefined, authored: "FIXTURE_AUTHORED_LABEL" },
])("watch link and preview use the available note with $labelSource", ({ note, authored }) => {
  vi.useFakeTimers();
  const condition = `output_match: ready; note: ${note ?? WATCH_NOTE}`;
  const views = watchEntities({ watching: true, source: JOB, condition, ...(note ? { note } : {}) });
  render(agentMessage(authored ? `[${authored}](${WATCH})` : WATCH, views));
  const link = screen.getByRole("link");

  expect(focusTooltip(link).querySelector('[data-field="note"]')?.textContent).toBe(note ?? WATCH_NOTE);
  expect(link.textContent).toBe(authored ?? note ?? WATCH_NOTE);
});

test("an entity link keeps its inline label formatting", () => {
  render(agentMessage(`[**${JOB}**](job:${JOB}) and [${JOB}](task:7)`));
  const link = screen.getByRole("link", { name: `${JOB} job` });
  expect(screen.getByRole("link", { name: `${JOB} task` }).getAttribute("href")).toBe("task:7");
  expect(link.querySelector("strong")?.textContent).toBe(JOB);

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
  const link = screen.getByRole("link", { name: "shootout job" });
  const middle = new MouseEvent("auxclick", { bubbles: true, cancelable: true, button: 1 });
  fireEvent(link, middle);
  expect(middle.defaultPrevented).toBe(true);
  expect(workspaceStore.getState().panes).toEqual([]);
});

test("a streaming entity link survives StrictMode and unmount restores its DOM", () => {
  const initial = `Waiting for [shootout](job:${JOB}).`;
  const final = `${initial} Still waiting.`;
  const { container, rerender, unmount } = render(<StrictMode>{agentMessage(initial, entities, true)}</StrictMode>);
  expect(screen.getAllByRole("link", { name: "shootout job" })).toHaveLength(1);

  rerender(<StrictMode>{agentMessage(final, entities, true)}</StrictMode>);
  expect(screen.getAllByRole("link", { name: "shootout job" })).toHaveLength(1);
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

  fireEvent.click(screen.getByRole("link", { name: "shootout job" }));
  expect(transcriptPanes()).toHaveLength(1);
});

test("a job link for a delegate-owned job routes to the delegate's same-source session ref", () => {
  const childSessionId = "034MXwo6BpPH0QQCgdICSf";
  const childJob = `job_${childSessionId}_000000000456`;
  render(agentMessage(`[delegate run](job:${childJob})`, new Map()));

  fireEvent.click(screen.getByRole("link", { name: "delegate run job" }));
  expect(transcriptPanes()).toMatchObject([
    { params: { ref: `job:${childJob}`, parentRef: `local:${childSessionId}` } },
  ]);
});

test("an entity link preserves markdown title and data-long-token attributes", () => {
  const longLabel = "benchmark_cross_model_decision_grade_shootout";
  render(agentMessage(`[${longLabel}](job:${JOB} "Run log")`));
  const link = screen.getByRole("link", { name: `${longLabel} job` });
  expect(link.getAttribute("title")).toBe("Run log");
  expect(link.getAttribute("data-long-token")).toBe("");
});

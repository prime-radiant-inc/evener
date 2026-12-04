import type { ActivityJob, ActivityTree, ThreadModel } from "@evener/appwire-client";
import { buildEntityView, type EntityView } from "@evener/appwire-client";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { StrictMode, useCallback, useRef } from "react";
import { afterEach, expect, test } from "vitest";
import { documentPaneState, resetWorkspaceStoreForTests, workspaceStore } from "../../../../shell/workspace";
import { TranscriptRenderProvider } from "../../../../transcriptDisplay/renderContext";
import "../../../doc";
import "../../index";
import { useEntityTextEnhancement } from "../EntityText";
import { AgentMessageItem } from "./AgentMessageItem";
import { UserMessageItem } from "./UserMessageItem";

const OWNER = "02wMz5TxvEMoJEDTDGOTil";
const JOB = `job_${OWNER}_000000000123`;
const UNRESOLVED = "dlg_02wMz5TxvEMoJEDTDGOTil";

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

function agentMessage(markdown: string, resolved: ReadonlyMap<string, EntityView> = entities, live = false) {
  return (
    <TranscriptRenderProvider sessionRef={thread.ref} thread={thread} sourcePaneId="pane_fixture" entities={resolved}>
      <AgentMessageItem
        item={{ id: "agent", turnId: turn.id, type: "agentMessage", text: markdown, pendingText: [markdown] }}
        turn={turn}
        sessionRef={thread.ref}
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

// @vitest-environment jsdom

import type { ThreadItem } from "@evener/appwire-client";
import {
  AppwireClient,
  hydrateThread,
  makeTranscriptDisplayConfig,
  type TranscriptDisplayConfigV1,
  wireItemToModel,
} from "@evener/appwire-client";
import { FAKE_INITIALIZE_RESULT, FakeSocket } from "@evener/appwire-client/testing/fakeSocket";
import { wireThread } from "@evener/appwire-client/testing/notifications";
import { outlineParityCase } from "@evener/appwire-client/testing/outlineParityFixtures";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { IDBFactory, IDBKeyRange } from "fake-indexeddb";
import type { ReactElement } from "react";
import { afterEach, expect, onTestFinished, test, vi } from "vitest";
import callsFixture from "../../../../../../../agent/testdata/toolwire/calls.json?raw";
import memoryCalls from "../../../../../../../agent/testdata/toolwire/memory.json?raw";
import type { BodyHydrator } from "../../../stores/bodyHydrator";
import { connectionStore, resetConnectionStoreForTests } from "../../../stores/connection";
import { IndexedDBTranscriptCachePort } from "../../../stores/indexedDBTranscriptCache";
import {
  captureOutlineHistory,
  closeOutlineSession,
  commitOutlineRead,
  openCachedOutline,
  setTranscriptCachePortForTests,
} from "../../../stores/outlineTranscriptSync";
import { makeTranscriptPreviewModel } from "../../../transcriptDisplay/previewFixture";
import {
  createTranscriptRenderContext,
  defaultDisclosureScope,
  TranscriptRenderProvider,
} from "../../../transcriptDisplay/renderContext";
import { resetDisclosureStoreForTests } from "../../../widgets/disclosure/disclosureStore";
import { BodyHydrationProvider, hydrateThreadModel } from "./bodyHydration";
import { SUMMARY_ENTITY_JOB, summaryEntityView } from "./entityView.testFixture";
import { ThinkBlock } from "./messages/ThinkBlock";
import { ToolCallItem } from "./ToolCallItem";
import itemStyles from "./toolcallitem.module.css";
import { registerToolRenderer, type ToolRendererDescriptor, type ToolRenderProps } from "./toolRenderers";
import { type ignoringTurn, itemRendererFor } from "./types";
import "./tools/shellTool"; // registers the real "shell" descriptor
import "./tools/fsTools"; // registers the real "read_file" (openBesidePath) + grep/list_dir/glob (opt-out)
import "./tools/editTools"; // registers the real "write_file" (openBesidePath)
import "./tools/jobTools"; // registers the real "delegate_send" (openTranscriptRef/openTranscriptInline)
import "./tools/jobWatch"; // registers the real "job_watch" (hasBody predicate)
import "./tools/compactContext"; // registers the real "compact_context" (hasBody predicate)
import "./tools/linkTools"; // registers the real "urls_add" (file link open-beside)
import "./tools/notesTools"; // registers the real "notes_agent_set" (hasBody predicate)
import "./tools/memoryTools"; // registers the real memory summaries
import "./tools/useSkillTool"; // registers the real "use_skill" summary
import type { ItemModel, ThreadModel, TurnModel } from "@evener/appwire-client";
import { documentPaneState, resetWorkspaceStoreForTests, workspaceStore } from "../../../shell/workspace";
import { navigationStore } from "../../../stores/navigation/store";
import { resetThreadsStoreForTests, threadsStore } from "../../../stores/threads";
import { seedCurrentDelegate } from "./tools/currentDelegate.testFixture";
import { resetSubagentModuleStoreForTests } from "./tools/subagentModuleStore";
import { seedSources, textAround } from "./transcriptTestUtils";

// The expand/collapse state now lives in the shared disclosureStore keyed by
// item.id (yt2q), so it MUST be reset between tests - every test's default
// item id is "item_1", so a prior test's toggle would otherwise leak in.
afterEach(() => {
  cleanup();
  resetDisclosureStoreForTests();
  resetSubagentModuleStoreForTests();
  resetThreadsStoreForTests();
  resetWorkspaceStoreForTests();
  navigationStore.setState({ resources: new Map(), manifest: undefined });
  resetConnectionStoreForTests();
});

const turn: TurnModel = { id: "turn_1", status: "inProgress", items: [] };

function item(overrides: Partial<ItemModel> = {}): ItemModel {
  return { id: "item_1", turnId: "turn_1", type: "commandExecution", text: "", ...overrides };
}

// An outline row exactly as the daemon strips it, so the open-beside
// assertions read the same metadata the client decodes in production.
function outlinedItem(prefix: string): ItemModel {
  return wireItemToModel(outlineParityCase(prefix).outlined);
}

test.each(["memory_read", "memory_search"])(
  "renders real %s output and its artifact route through the generic body",
  (name) => {
    const fixture = JSON.parse(memoryCalls) as { cwd: string; items: ThreadItem[] };
    const model = hydrateThread(
      {
        thread: wireThread("ref-memory", {
          cwd: fixture.cwd,
          turns: [{ id: "turn_1", itemsView: "full", status: "completed", items: fixture.items }],
        }),
      },
      "ref-memory",
      0,
    );
    const recordedTurn = model.turns[0];
    const step = recordedTurn?.items.find((entry) => entry.callId === `call_${name}`);
    if (!step || !recordedTurn) throw new Error(`missing recorded ${name}`);
    const ref = step.output?.match(/artifact:[a-zA-Z0-9]+/)?.[0];
    expect(ref).toBeDefined();
    renderAtLevel(
      makeTranscriptDisplayConfig({ kind: "preset", level: "full" }),
      "test:memory",
      <ToolCallItem item={step} turn={recordedTurn} live={false} />,
    );
    const body = screen.getByTestId("tool-call-body");
    expect(body.textContent).toContain("opaque-delivery-040-");
    expect(body.textContent).toContain(ref);
    // At the 100-line fold window this 24-line output renders unfolded: the
    // earlier marker is visible with no fold control on the body at all.
    expect(within(body).queryByRole("button", { name: /earlier lines/ })).toBeNull();
    expect(body.textContent).toContain("opaque-delivery-001-");
  },
);

test("a generic body over the fold window folds in the expanded row and reveals its head", () => {
  // 101 lines at a 100-line window: exactly one earlier line, worded in the
  // singular - the boundary the CodeBlock unit suite pins, proven here
  // through a real tool row's expanded body, the journey the recorded memory
  // fixture's test above no longer exercises once its output stops folding.
  const lines = Array.from({ length: 101 }, (_, i) => (i === 0 ? "FIRST LINE MARKER" : `output line ${i}`));
  const generic = item({ toolName: "some_unregistered_tool", output: lines.join("\n"), status: "completed" });
  renderAtLevel(
    makeTranscriptDisplayConfig({ kind: "preset", level: "full" }),
    "test:fold",
    <ToolCallItem item={generic} turn={turn} live={false} />,
  );
  const body = screen.getByTestId("tool-call-body");
  expect(within(body).queryByText("FIRST LINE MARKER")).toBeNull();
  fireEvent.click(within(body).getByRole("button", { name: "Show 1 earlier line" }));
  expect(within(body).getByText("FIRST LINE MARKER")).toBeTruthy();
  expect(within(body).getByRole("button", { name: "Show fewer lines" })).toBeTruthy();
});

test.each(["running", "completed"])(
  "a historical %s receipt is not current lifecycle without an owner projection",
  (status) => {
    const thread = makeTranscriptPreviewModel();
    thread.delegates = [];
    const output = JSON.stringify({ delegate_id: "dlg_receipt", status, transcript_ref: "local:receipt_child" });
    const receipt = item({ toolName: "delegate", status: "completed", output });
    const context = createTranscriptRenderContext({
      config: makeTranscriptDisplayConfig({ kind: "preset", level: "full" }),
      surface: "preview",
      thread,
    });
    render(
      <TranscriptRenderProvider value={context}>
        <ToolCallItem
          item={receipt}
          turn={turn}
          live={false}
          sessionRef={thread.ref}
          thread={thread}
          renderContext={context}
        />
      </TranscriptRenderProvider>,
    );

    // Expanded at settle, the card's merged status line carries the word; the
    // standalone lifecycle div is suppressed while the card is mounted.
    expect(screen.queryByTestId("delegate-lifecycle")).toBeNull();
    expect(screen.getByTestId("subagent-stats").dataset.kind).toBe("unknown");
    expect(screen.getByTestId("subagent-row").dataset.kind).toBe("unknown");
    expect(screen.queryByRole("img", { name: "Working" })).toBeNull();
    expect(screen.getByRole("button", { name: "Open conversation" }).closest("button[aria-expanded]")).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Show recent activity" }));
    expect(screen.getByTestId("subagent-receipt").textContent).toContain(`Launch receipt: ${status}`);
    expect(receipt.output).toBe(output);
    const body = screen.getByTestId("tool-call-body");
    fireEvent.click(screen.getByTestId("tool-row").querySelector(`button[aria-controls="${body.id}"]`)!);
    expect(screen.queryByTestId("tool-call-body")).toBeNull();
    expect(screen.getByTestId("delegate-lifecycle").dataset.kind).toBe("unknown");
    expect(screen.getByRole("button", { name: "Open conversation" })).toBeTruthy();
  },
);

test("is memoized ignoring turn identity - a fresh turn object on every streaming delta must not re-render an unrelated settled tool call", () => {
  const compare = (ToolCallItem as unknown as { compare: typeof ignoringTurn }).compare;
  const props = { item: item({ toolName: "write_file", status: "completed" }), turn, live: false };
  expect(compare(props, { ...props, turn: { ...turn, items: [props.item, item({ id: "streaming" })] } })).toBe(true);
  expect(compare(props, { ...props, live: true })).toBe(false);
});

const registeredItemRendererRows = [
  ["the commandExecution item renderer self-registers as a memoized renderer", "commandExecution", ToolCallItem],
  ["the reasoning item renderer self-registers as a memoized renderer", "reasoning", ThinkBlock],
] as const;

test.each(registeredItemRendererRows)("%s", (_name, type, Renderer) => {
  expect(itemRendererFor(type)).toBe(Renderer);
  expect(Renderer.$$typeof).toBe(Symbol.for("react.memo"));
});

test("renders the resolved descriptor's summary", () => {
  registerToolRenderer({ match: "tci_tool_a", summary: () => "did a thing" });
  renderItem({ toolName: "tci_tool_a" });
  expect(screen.getByText("did a thing")).toBeTruthy();
});

// The descriptor's statusLine hook mounts in the row's status slot on BOTH
// render paths - the summary-only branch (no body) and the expandable one.
// The descriptor owns WHETHER it renders; the row owns where. (The expanded
// prop's live flow is proven by the delegate tests, which collapse real rows.)
test("mounts a descriptor statusLine on both row render paths", () => {
  const StatusLine = ({ item }: { item: ItemModel }) => <div data-testid="tt-status-line" data-id={item.id} />;
  registerToolRenderer({ match: "tci_statusline", summary: () => "statusline tool", statusLine: StatusLine });
  const summaryOnly = render(<ToolCallItem item={item({ toolName: "tci_statusline" })} turn={turn} live={false} />);
  expect(summaryOnly.getByTestId("tt-status-line").dataset.id).toBe("item_1");
  summaryOnly.unmount();

  registerToolRenderer({
    match: "tci_statusline_body",
    summary: () => "statusline tool with body",
    body: () => <div data-testid="tt-body" />,
    statusLine: StatusLine,
  });
  const expandable = render(<ToolCallItem item={item({ toolName: "tci_statusline_body" })} turn={turn} live={false} />);
  expect(expandable.getByTestId("tt-status-line").dataset.id).toBe("item_1");
});

test("settled intent-bearing commandExecution rows stack intent over the demoted summary", () => {
  registerToolRenderer({ match: "tci_one_line", summary: () => "Ran npm test -- src/foo" });
  render(
    <ToolCallItem
      item={item({
        toolName: "tci_one_line",
        description: "Running the foo tests",
        output: "done",
      })}
      turn={turn}
      live={false}
    />,
  );
  // Two lines through the real consumer: no composed "intent — summary"
  // single line (tried in tiered density, reverted on review).
  expect(screen.getByTestId("tool-row-intent").textContent).toBe("Running the foo tests");
  expect(screen.getByTestId("tool-row-summary").textContent).toBe("Ran npm test -- src/foo");
  expect(screen.getByTestId("tool-row-intent").textContent).not.toContain(" — ");
});

function renderItem(
  overrides: Partial<ItemModel> = {},
  options: { live?: boolean; sessionRef?: string; turn?: TurnModel } = {},
) {
  return render(
    <ToolCallItem
      item={item(overrides)}
      turn={options.turn ?? turn}
      live={options.live ?? false}
      sessionRef={options.sessionRef}
    />,
  );
}

// The expanded content mounts only while the row is open (the same shape
// widgets/disclosure uses), so a body assertion has to open the row first.
function expandRow(): void {
  fireEvent.click(screen.getByTestId("tool-row-trigger"));
}

// At activity level (the default config when no provider is used),
// expandByDefault is now true — bodies auto-expand. Tests that need a
// collapsed-by-default row (e.g. to test the collapsed→expanded transition)
// use a tools-level config where expandByDefault is false.
const toolsConfig = makeTranscriptDisplayConfig({ kind: "preset", level: "tools" });
const intentConfig = makeTranscriptDisplayConfig({ kind: "preset", level: "intent" });

// One provider wrapper for the verbosity-level renders below; the two named
// renderers keep each test reading in the level it is about.
interface SourceFixture {
  thread: ThreadModel;
  sourcePaneId: string;
}

function renderAtLevel(
  config: TranscriptDisplayConfigV1,
  disclosureScope: string,
  node: ReactElement,
  source?: SourceFixture,
) {
  return render(
    <TranscriptRenderProvider
      config={config}
      surface="readOnly"
      disclosureScope={disclosureScope}
      thread={source?.thread}
      sourcePaneId={source?.sourcePaneId}
    >
      {node}
    </TranscriptRenderProvider>,
  );
}

function renderTools(node: ReactElement, source?: SourceFixture) {
  return renderAtLevel(toolsConfig, "test:tools", node, source);
}

interface OutlineDisclosureRow {
  ref: string;
  key: string;
  row: ThreadItem;
}

async function outlineDisclosureFixture(
  { ref, key, row }: OutlineDisclosureRow,
  itemsView: "full" | "outline" = "full",
) {
  const response = {
    thread: wireThread(ref, { turns: [{ id: turn.id, itemsView, status: "completed", items: [row] }] }),
    bootGeneration: "1",
    epoch: 1,
    snapshot: { incarnation: `inc-${key}`, length: 2 },
  };
  const options = { indexedDB: new IDBFactory(), keyRange: IDBKeyRange };
  const disk = new IndexedDBTranscriptCachePort(options);
  setTranscriptCachePortForTests(disk);
  const socket = new FakeSocket({
    autoInitialize: true,
    initializeResult: {
      ...FAKE_INITIALIZE_RESULT,
      features: { ...FAKE_INITIALIZE_RESULT.features, historyOutlineV1: true },
    },
  });
  const client = new AppwireClient({ url: "ws://fixture/rpc", socketFactory: () => socket });
  onTestFinished(() => {
    closeOutlineSession(ref);
    client.close();
  });
  const connected = client.connect();
  socket.open();
  await connected;
  const model = hydrateThread(response, ref, 0);
  const committed = await commitOutlineRead({ client, ref, response, model, readFreshFence: true });
  if (committed?.outcome !== "applied") throw new Error("missing durable outline");
  const { session } = committed;
  const online = captureOutlineHistory(ref, model);
  function renderRow(model: ThreadModel, hydrator: BodyHydrator, config = toolsConfig) {
    const recorded = hydrateThreadModel(model, hydrator).turns[0]!;
    const item = recorded.items[0]!;
    return renderAtLevel(
      config,
      ref,
      <BodyHydrationProvider hydrator={hydrator}>
        <ToolCallItem item={item} turn={recorded} live={item.status === "inProgress"} sessionRef={ref} />
      </BodyHydrationProvider>,
    );
  }
  let writes = 0;
  disk.subscribeWrites(() => {
    writes++;
  });
  const bodyRequests = () =>
    socket.sent
      .map((frame) => JSON.parse(frame))
      .filter((frame) => frame.method === "evener/thread/history/items/fetch");
  const settle = () => expect.poll(() => session.hydrator.isPinned("liveWrite", key)).toBe(false);
  const readBodies = () => disk.getBodies(session.hubScope, session.cacheKey, [key]);
  return {
    ref,
    key,
    row,
    response,
    session,
    online,
    options,
    socket,
    client,
    renderRow,
    bodyRequests,
    settle,
    readBodies,
    writes: () => writes,
  };
}

async function shellDisclosureFixture(overrides: Partial<ThreadItem> = {}, itemsView: "full" | "outline" = "full") {
  const command = "pwd";
  const output = "/worktrees/inline-shell";
  const shell: ThreadItem = {
    type: "commandExecution",
    id: "shell-1",
    turnId: turn.id,
    toolName: "shell",
    status: "completed",
    transcriptKey: "shell:1",
    position: { entry: 1, item: 0 },
    version: 1,
    argumentsJson: JSON.stringify({ command }),
    output,
    ...overrides,
  };
  const fixture = await outlineDisclosureFixture({ ref: "local:inline-shell", key: "shell:1", row: shell }, itemsView);
  return {
    ...fixture,
    command,
    output,
    shell,
    renderShell: (model: ThreadModel, hydrator: BodyHydrator, config = toolsConfig) =>
      fixture.renderRow(model, hydrator, config),
  };
}

function shellBlocks() {
  return Array.from(screen.getByTestId("tool-call-body").querySelectorAll("pre"), (pre) => pre.textContent);
}

test.each(["outline", "full"] as const)(
  "a folded shell from a %s read keeps its command on a cold offline open",
  async (itemsView) => {
    const command = "git diff --stat";
    const { ref, session, online, options, renderShell, readBodies, bodyRequests } = await shellDisclosureFixture(
      {
        argumentsJson: JSON.stringify({ command }),
        outlineMeta: itemsView === "outline" ? { summaryTarget: command } : undefined,
      },
      itemsView,
    );
    const view = renderShell(online, session.hydrator);
    const summary = screen.getByTestId("tool-row-summary").textContent;
    expect(summary).toContain(command);
    expect(screen.queryByTestId("tool-call-body")).toBeNull();
    view.unmount();
    closeOutlineSession(ref);
    setTranscriptCachePortForTests(new IndexedDBTranscriptCachePort(options));
    const reopened = await openCachedOutline(undefined, ref);
    if (!reopened?.model || !reopened.session) throw new Error("missing offline outline");
    expect((await readBodies()).size).toBe(0);
    expect(reopened.model.turns[0]?.items[0]).toMatchObject({ bodyOmitted: true, argumentsJSON: "", output: "" });
    renderShell(reopened.model, reopened.session.hydrator);
    expect(bodyRequests()).toHaveLength(0);
    expect(screen.getByTestId("tool-row-summary").textContent).toBe(summary);
  },
);

test.each(["resident", "evicted", "stale"])(
  "opening an inline shell preserves its detail offline when its body is %s",
  async (residency) => {
    const {
      ref,
      key,
      command,
      output,
      shell,
      online,
      session,
      options,
      renderShell,
      bodyRequests,
      settle,
      readBodies,
      writes,
    } = await shellDisclosureFixture();
    if (residency !== "resident") session.hydrator.evictUnpinned();
    if (residency === "stale") session.hydrator.remember([wireItemToModel({ ...shell, version: 0, output: "stale" })]);
    expect(session.hydrator.bodyFor(shell) !== undefined).toBe(residency === "resident");
    const view = renderShell(online, session.hydrator);
    expect(screen.queryByTestId("tool-call-body")).toBeNull();
    expect((await readBodies()).size).toBe(0);
    expandRow();
    expect(shellBlocks()).toEqual([command, output]);
    await settle();
    expandRow();
    view.unmount();
    // Remounting the same logical row may layer its resident body onto a fresh display item.
    const next = renderShell(online, session.hydrator);
    expandRow();
    await settle();
    expandRow();
    next.unmount();
    closeOutlineSession(ref);
    const offline = new IndexedDBTranscriptCachePort(options);
    setTranscriptCachePortForTests(offline);
    const reopened = await openCachedOutline(undefined, ref);
    if (!reopened?.model || !reopened.session) throw new Error("missing offline outline");
    expect(reopened.model.turns[0]?.items[0]).toMatchObject({ bodyOmitted: true, argumentsJSON: "", output: "" });
    expect(bodyRequests()).toHaveLength(0);
    let offlineWrites = 0;
    offline.subscribeWrites(() => {
      offlineWrites++;
    });
    const first = renderShell(reopened.model, reopened.session.hydrator);
    expandRow();
    await waitFor(() => expect(shellBlocks()).toEqual([command, output]));
    expect(writes()).toBe(1);
    expandRow();
    first.unmount();
    // A cached body layered over the outline is already durable.
    renderShell(reopened.model, reopened.session.hydrator);
    expandRow();
    expect(shellBlocks()).toEqual([command, output]);
    await expect.poll(() => reopened.session?.hydrator.isPinned("liveWrite", key)).toBe(false);
    expect(offlineWrites).toBe(0);
  },
);

test.each([
  ["empty", { argumentsJson: "", output: "" }],
  ["live", { status: "inProgress" }],
  ["ephemeral", { ephemeralFlush: true }],
] as const)("opening a %s shell leaves no detail on disk and sends no body request", async (_kind, overrides) => {
  const { online, session, renderShell, settle, readBodies, bodyRequests, writes } =
    await shellDisclosureFixture(overrides);
  renderShell(online, session.hydrator);
  expandRow();
  await settle();
  expect((await readBodies()).size).toBe(0);
  expect(bodyRequests()).toHaveLength(0);
  expect(writes()).toBe(0);
});

test.each(["click", "held landing"])(
  "opening a partial shell fetches and stores only the full detail on %s",
  async (opening) => {
    const { online, session, shell, socket, renderShell, settle, readBodies, bodyRequests } =
      await shellDisclosureFixture({ bodyOmitted: true, output: "" });
    if (opening === "held landing") {
      session.hydrator.holdFetches();
      renderShell(online, session.hydrator, makeTranscriptDisplayConfig({ kind: "preset", level: "full" }));
      expect(session.hydrator.remainingPositions).toEqual([shell.position]);
      expect(bodyRequests()).toHaveLength(0);
      expect((await readBodies()).size).toBe(0);
      session.hydrator.releaseFetchHold();
    } else {
      renderShell(online, session.hydrator);
      expect(bodyRequests()).toHaveLength(0);
      expandRow();
    }
    await waitFor(() => expect(bodyRequests()).toHaveLength(1));
    const full = {
      ...shell,
      bodyOmitted: false,
      argumentsJson: JSON.stringify({ command: "pwd -P" }),
      output: "/worktrees/physical",
    };
    await act(async () => socket.receive({ id: bodyRequests()[0].id, result: { items: [full] } }));
    await waitFor(() => expect(shellBlocks()).toEqual(["pwd -P", full.output]));
    await settle();
    expect((await readBodies()).get(shell.transcriptKey!)?.item).toMatchObject({
      argumentsJSON: full.argumentsJson,
      output: full.output,
    });
  },
);

// A second tab reads the row from the shared disk cache, which omits the call's
// arguments and output.
async function secondTabNote(note: string) {
  const ref = `local:agent-note-${note === "" ? "cleared" : "set"}`;
  const key = "note:1";
  const row: ThreadItem = {
    type: "commandExecution",
    id: "note-1",
    turnId: turn.id,
    toolName: "notes_agent_set",
    status: "completed",
    transcriptKey: key,
    position: { entry: 1, item: 0 },
    version: 1,
    argumentsJson: JSON.stringify({ content: note }),
    output: "CONFIRMATION_5D1E",
    raw: { agentNote: note },
  };
  const fixture = await outlineDisclosureFixture({ ref, key, row });
  const firstTab = fixture.renderRow(fixture.online, fixture.session.hydrator);
  const summary = screen.getByTestId("tool-row-summary").textContent;
  firstTab.unmount();
  closeOutlineSession(ref);
  setTranscriptCachePortForTests(new IndexedDBTranscriptCachePort(fixture.options));
  const reopened = await openCachedOutline(fixture.client, ref);
  if (!reopened?.model || !reopened.session) throw new Error("missing cached outline");
  const cached = reopened.model.turns[0]!.items[0]!;
  expect(cached).toMatchObject({ bodyOmitted: true, argumentsJSON: "", output: "" });
  // A browser's IndexedDB returns this page's objects; fake-indexeddb returns
  // another realm's, which the package's plain-object guard rejects.
  if (cached.raw !== undefined) cached.raw = JSON.parse(JSON.stringify(cached.raw));
  fixture.renderRow(reopened.model, reopened.session.hydrator);
  return { ...fixture, row, summary };
}

test("an agent note read from the disk cache opens and fetches its note", async () => {
  const note = "NOTE_LINE_A41C\nNOTE_LINE_B72F";
  const { row, summary, socket, bodyRequests } = await secondTabNote(note);
  expect(screen.getByTestId("tool-row-summary").textContent).toBe(summary);
  expect(bodyRequests()).toHaveLength(0);
  expandRow();
  await waitFor(() => expect(bodyRequests()).toHaveLength(1));
  await act(async () => socket.receive({ id: bodyRequests()[0].id, result: { items: [row] } }));
  await waitFor(() => expect(screen.getByTestId("whiteboard-note").textContent).toBe(note));
});

test("a cleared agent note read from the disk cache keeps its summary and offers no empty body", async () => {
  const { summary } = await secondTabNote("");
  expect(screen.getByTestId("tool-row-summary").textContent).toBe(summary);
  expect(screen.queryByTestId("tool-row-trigger")).toBeNull();
});

// Intent level (toolCalls=false) collapses every intent-bearing row's summary
// line, leaving only the stated rationale - the view in which an open
// affordance must NOT appear, because there is no tool-call line to ride.
function renderIntentLevel(node: ReactElement, source?: SourceFixture) {
  return renderAtLevel(intentConfig, "test:intent", node, source);
}

// The disclosure trigger is a real button[aria-expanded] (see ToolRow.tsx),
// not a native <details>/<summary> - the open/closed state is
// read off aria-expanded on the tool-row, and toggled by clicking it. These
// helpers keep the per-test assertions to the same one-liner shape the old
// `details.open` / `details.querySelector("summary")` idioms had.
function rowIsOpen(root: HTMLElement = screen.getByTestId("tool-call-item")): boolean {
  const trigger = root.querySelector('[data-testid="tool-row-trigger"]');
  return trigger?.getAttribute("aria-expanded") === "true";
}

function toggleRow(root: HTMLElement = screen.getByTestId("tool-call-item")): void {
  fireEvent.click(root.querySelector('[data-testid="tool-row-trigger"]')!);
}
test.each([
  {
    name: "falls back to the default descriptor (raw output body) for an unregistered tool name",
    overrides: {
      toolName: "tci_unregistered",
      argumentsJSON: JSON.stringify({ kind: "mcp", id: 7 }),
      output: "raw bytes here",
    },
    summary: "Used tci unregistered",
    formattedArgs: JSON.stringify({ kind: "mcp", id: 7 }, null, 2),
    output: "raw bytes here",
    checkCodeBlocks: 2,
  },
  {
    name: "the default descriptor keeps both arguments and output visible for a settled unregistered tool",
    overrides: {
      toolName: "tci_default_coexist",
      argumentsJSON: '{"width":375,"options":{"mobile":true}}',
      output: "downloaded 128 bytes",
    },
    formattedArgs: `{\n  "width": 375,\n  "options": {\n    "mobile": true\n  }\n}`,
    output: "downloaded 128 bytes",
  },
  {
    name: "the default descriptor keeps both arguments and error text visible for a settled unregistered tool",
    overrides: {
      toolName: "tci_default_error",
      argumentsJSON: '{"width":375,"options":{"mobile":true}}',
      error: "permission denied by sandbox",
    },
    expectOpen: true,
    output: "permission denied by sandbox",
  },
])("$name", ({ overrides, summary, formattedArgs, output, checkCodeBlocks, expectOpen }) => {
  render(<ToolCallItem item={item(overrides)} turn={turn} live={false} />);
  if (summary) expect(screen.getByText(summary)).toBeTruthy();
  if (expectOpen) expect(rowIsOpen(screen.getByTestId("tool-call-item"))).toBe(true);
  // At activity level the body auto-expands (expandByDefault=true).
  const body = screen.getByTestId("tool-call-body");
  if (checkCodeBlocks !== undefined) {
    const blocks = body.querySelectorAll("pre > code");
    expect(blocks).toHaveLength(checkCodeBlocks);
    expect(blocks[0]?.textContent).toBe(formattedArgs);
    expect(blocks[1]?.textContent).toBe(output);
  } else {
    const argsBlock = within(body).getByRole("region", { name: "Tool call arguments" });
    expect(argsBlock).toBeTruthy();
    if (formattedArgs) expect(argsBlock.textContent).toBe(formattedArgs);
    expect(within(body).getByText(output)).toBeTruthy();
  }
});

test("renders no body element when the resolved descriptor has none", () => {
  registerToolRenderer({ match: "tci_no_body", summary: () => "no body here" });
  render(<ToolCallItem item={item({ toolName: "tci_no_body" })} turn={turn} live={false} />);
  // Only the shared row - nothing carrying body content, and no chevron
  // promising something to open.
  expect(screen.queryByTestId("tool-call-body")).toBe(null);
  expect(screen.queryByTestId("tool-row-chevron")).toBe(null);
});

test("passes live through to the descriptor's body component", () => {
  function LiveEcho({ live }: ToolRenderProps) {
    return <span data-testid="live-echo">{String(live)}</span>;
  }
  registerToolRenderer({ match: "tci_live_echo", summary: () => "s", body: LiveEcho });
  renderItem({ toolName: "tci_live_echo" }, { live: true });
  // At activity level the body auto-expands (expandByDefault=true).
  expect(screen.getByTestId("live-echo").textContent).toBe("true");
});

test("dedicated renderers do not get MCP argument blocks", () => {
  registerToolRenderer({
    match: "tci_no_mcp_args",
    summary: () => "s",
    body: ({ item }) => <div data-testid="dedicated-body">{item.output}</div>,
  });
  renderItem({ toolName: "tci_no_mcp_args", argumentsJSON: '{"width":375}', output: "body output" });
  // At activity level the body auto-expands (expandByDefault=true).
  const body = screen.getByTestId("tool-call-body");
  expect(within(body).queryByRole("region", { name: "Tool call arguments" })).toBeNull();
  expect(screen.getByTestId("dedicated-body").textContent).toBe("body output");
});

// A descriptor's body needs the enclosing session's ref to build a durable
// "return to parent" link; ToolCallItem must forward its own sessionRef prop
// straight through to Body, and leave it undefined when absent.
test.each([
  {
    name: "passes sessionRef through to the descriptor's body component",
    toolName: "tci_session_ref_echo",
    sessionRef: "ref_parent_1",
    expected: "ref_parent_1",
  },
  {
    name: "sessionRef is undefined at the descriptor's body when ToolCallItem itself has none",
    toolName: "tci_session_ref_echo_2",
    sessionRef: undefined,
    expected: "(none)",
  },
])("$name", ({ toolName, sessionRef, expected }) => {
  function SessionRefEcho({ sessionRef: echoed }: ToolRenderProps) {
    return <span data-testid="session-ref-echo">{echoed ?? "(none)"}</span>;
  }
  registerToolRenderer({ match: toolName, summary: () => "s", body: SessionRefEcho });
  render(<ToolCallItem item={item({ toolName })} turn={turn} live={false} sessionRef={sessionRef} />);
  // At activity level the body auto-expands (expandByDefault=true).
  expect(screen.getByTestId("session-ref-echo").textContent).toBe(expected);
});

test("tags the root with the tool name for styling/testing hooks", () => {
  const { container } = render(<ToolCallItem item={item({ toolName: "tci_tag_test" })} turn={turn} live={false} />);
  expect(container.querySelector('[data-tool-name="tci_tag_test"]')).toBeTruthy();
});

test("handles a missing toolName gracefully (falls back to the default descriptor, no crash)", () => {
  expect(() => render(<ToolCallItem item={item({ toolName: undefined })} turn={turn} live={false} />)).not.toThrow();
});

// --- suppress: a descriptor can remove its whole row (task_list view /
// malformed non-mutation) - ToolCallItem renders null ---------------------

test.each([
  {
    name: "a descriptor whose suppress returns true renders nothing at all",
    toolName: "tci_suppress",
    summary: "s",
    suppress: true,
  },
  {
    name: "suppress returning false renders the row normally",
    toolName: "tci_unsuppress",
    summary: "kept",
    suppress: false,
  },
])("$name", ({ toolName, summary, suppress }) => {
  registerToolRenderer({ match: toolName, summary: () => summary, body: () => <div>b</div>, suppress: () => suppress });
  render(<ToolCallItem item={item({ toolName })} turn={turn} live={false} />);
  if (suppress) {
    expect(screen.queryByTestId("tool-call-item")).toBe(null);
  } else {
    expect(screen.getByTestId("tool-call-item")).toBeTruthy();
    expect(screen.getByText(summary)).toBeTruthy();
  }
});

// --- expand/collapse: collapsed by default, descriptor.autoExpand can pop
// it open at settle (parity-m4-transcript.md's own Highlights: "every tool
// row, including diffs, starts collapsed" - the default-expanded states are
// an image read whose picture IS its output and a delegate card) ----------

test("a row with a body starts collapsed", () => {
  registerToolRenderer({ match: "tci_collapsed", summary: () => "s", body: () => <div>body text</div> });
  // At activity level the body auto-expands; use tools level (expandByDefault=false)
  // to verify the collapsed default.
  renderTools(<ToolCallItem item={item({ toolName: "tci_collapsed" })} turn={turn} live={false} />);
  const details = screen.getByTestId("tool-call-item");
  expect(rowIsOpen(details)).toBe(false);
});

test("the disclosure trigger controls the mounted body by its stable ID", () => {
  registerToolRenderer({ match: "tci_controls_body", summary: () => "s", body: () => <div>body</div> });
  // At activity level the body auto-expands; use tools level to test the
  // collapsed→expanded transition.
  renderTools(<ToolCallItem item={item({ toolName: "tci_controls_body" })} turn={turn} live={false} />);
  const trigger = screen.getByTestId("tool-row-trigger");
  expect(trigger.getAttribute("aria-controls")).toBeTruthy();
  expect(document.getElementById(trigger.getAttribute("aria-controls")!)).toBe(null);

  fireEvent.click(trigger);
  const body = screen.getByTestId("tool-call-body");
  expect(body.id).toBe(trigger.getAttribute("aria-controls"));
  expect(trigger.getAttribute("aria-expanded")).toBe("true");
});

test("Full establishes one open baseline, preserves a later manual close, and opens new eligible rows", () => {
  registerToolRenderer({ match: "tci_baseline", summary: () => "s", body: () => <div>body text</div> });
  // At activity level expandByDefault is now true, so use tools level
  // (expandByDefault=false) to verify the collapsed baseline.
  const tools = makeTranscriptDisplayConfig({ kind: "preset", level: "tools" });
  const full = makeTranscriptDisplayConfig({ kind: "preset", level: "full" });
  const first = item({ id: "baseline_first", toolName: "tci_baseline" });
  const second = item({ id: "baseline_second", toolName: "tci_baseline" });
  const renderBody = (config: typeof tools, items: ItemModel[]) => (
    <TranscriptRenderProvider
      config={config}
      surface="readOnly"
      disclosureScope="live:baseline"
      eligibleDisclosureIds={items.map((entry) => entry.id)}
    >
      {items.map((entry) => (
        <ToolCallItem key={entry.id} item={entry} turn={turn} live={false} />
      ))}
    </TranscriptRenderProvider>
  );

  const { rerender } = render(renderBody(tools, [first]));
  expect(rowIsOpen()).toBe(false);
  toggleRow();
  toggleRow();
  expect(rowIsOpen()).toBe(false);

  rerender(renderBody(full, [first]));
  expect(rowIsOpen()).toBe(true);
  toggleRow();
  expect(rowIsOpen()).toBe(false);

  rerender(renderBody(full, [first, second]));
  const rows = screen.getAllByTestId("tool-call-item");
  expect(rowIsOpen(rows[0]!)).toBe(false);
  expect(rowIsOpen(rows[1]!)).toBe(true);
});

test("omitted disclosure scopes remain isolated by live, readOnly, and preview surfaces", () => {
  const config = makeTranscriptDisplayConfig({ kind: "preset", level: "activity" });
  const live = createTranscriptRenderContext({ config, surface: "live" });
  const readOnly = createTranscriptRenderContext({ config, surface: "readOnly" });
  const preview = createTranscriptRenderContext({ config, surface: "preview" });

  expect(live.disclosureScope).toBe(defaultDisclosureScope("live"));
  expect(readOnly.disclosureScope).toBe(defaultDisclosureScope("readOnly"));
  expect(preview.disclosureScope).toBe(defaultDisclosureScope("preview"));
  expect(new Set([live.disclosureScope, readOnly.disclosureScope, preview.disclosureScope]).size).toBe(3);
  expect(createTranscriptRenderContext({ config, surface: "live", sessionRef: "session_a" }).disclosureScope).not.toBe(
    createTranscriptRenderContext({ config, surface: "live", sessionRef: "session_b" }).disclosureScope,
  );
});

test("clicking the summary manually expands a collapsed row", () => {
  registerToolRenderer({ match: "tci_manual_open", summary: () => "s", body: () => <div>body text</div> });
  // At activity level the body auto-expands; use tools level to test the
  // collapsed→expanded transition.
  renderTools(<ToolCallItem item={item({ toolName: "tci_manual_open" })} turn={turn} live={false} />);
  const details = screen.getByTestId("tool-call-item");
  expect(rowIsOpen(details)).toBe(false);
  toggleRow(details);
  expect(rowIsOpen(details)).toBe(true);
});

interface DisclosureTarget {
  prepare: () => void;
  renderSingle: () => ReturnType<typeof render>;
  renderSessions: () => ReturnType<typeof render>;
  rows: () => HTMLElement[];
  isOpen: (row: HTMLElement) => boolean;
  toggle: (row: HTMLElement) => void;
}

const toolCallDisclosureTarget: DisclosureTarget = {
  prepare: () => {
    registerToolRenderer({ match: "tci_remount", summary: () => "s", body: () => <div>body text</div> });
    registerToolRenderer({ match: "tci_session_isolation", summary: () => "s", body: () => <div>body text</div> });
  },
  renderSingle: () =>
    renderTools(
      <ToolCallItem item={item({ id: "item_remount_1", toolName: "tci_remount" })} turn={turn} live={false} />,
    ),
  renderSessions: () =>
    render(
      <TranscriptRenderProvider config={toolsConfig} surface="readOnly">
        <ToolCallItem
          item={item({ id: "same_item", toolName: "tci_session_isolation" })}
          turn={turn}
          live={false}
          sessionRef="session_a"
        />
        <ToolCallItem
          item={item({ id: "same_item", toolName: "tci_session_isolation" })}
          turn={turn}
          live={false}
          sessionRef="session_b"
        />
      </TranscriptRenderProvider>,
    ),
  rows: () => screen.getAllByTestId("tool-call-item"),
  isOpen: (row) => rowIsOpen(row),
  toggle: (row) => toggleRow(row),
};

const thinkItem = (id: string) => item({ id, type: "reasoning", reasoningSummaries: [["deep thoughts here"]] });

const thinkBlockDisclosureTarget: DisclosureTarget = {
  prepare: () => {},
  renderSingle: () =>
    renderAtLevel(
      toolsConfig,
      "tb:tools",
      <ThinkBlock item={thinkItem("item_think_remount")} turn={turn} live={false} />,
    ),
  renderSessions: () =>
    render(
      <TranscriptRenderProvider config={toolsConfig} surface="readOnly">
        <ThinkBlock item={thinkItem("same_item")} turn={turn} live={false} sessionRef="session_a" />
        <ThinkBlock item={thinkItem("same_item")} turn={turn} live={false} sessionRef="session_b" />
      </TranscriptRenderProvider>,
    ),
  rows: () => screen.getAllByRole("group"),
  isOpen: (row) => (row as HTMLDetailsElement).open,
  toggle: (row) => fireEvent.click(row.querySelector("summary")!),
};

// The open/closed state lives in the shared disclosureStore keyed by session
// plus item id, so an expanded disclosure survives a remount without leaking
// into the same item id in another session. Both components render at the
// tools level, where disclosures start closed, and without a custom
// disclosureScope so disclosureScopeForSession creates per-session scopes.
const disclosureRemountRows: [string, DisclosureTarget][] = [
  [
    "an expanded tool row stays expanded across an unmount+remount with the same item id (store-backed)",
    toolCallDisclosureTarget,
  ],
  [
    "an expanded settled think block stays open across an unmount+remount with the same item id (store-backed)",
    thinkBlockDisclosureTarget,
  ],
];

test.each(disclosureRemountRows)("%s", (_name, target) => {
  target.prepare();
  const { unmount } = target.renderSingle();
  const row = target.rows()[0]!;
  expect(target.isOpen(row)).toBe(false);
  target.toggle(row);
  expect(target.isOpen(row)).toBe(true);
  unmount();
  target.renderSingle();
  expect(target.isOpen(target.rows()[0]!)).toBe(true);
});

const disclosureSessionRows: [string, DisclosureTarget][] = [
  ["the same tool item id has independent disclosure state in different sessions", toolCallDisclosureTarget],
  ["the same settled think item id has independent disclosure state in different sessions", thinkBlockDisclosureTarget],
];

test.each(disclosureSessionRows)("%s", (_name, target) => {
  target.prepare();
  target.renderSessions();
  const rows = target.rows();
  expect(rows).toHaveLength(2);
  expect(target.isOpen(rows[0]!)).toBe(false);
  expect(target.isOpen(rows[1]!)).toBe(false);
  target.toggle(rows[0]!);
  expect(target.isOpen(rows[0]!)).toBe(true);
  expect(target.isOpen(rows[1]!)).toBe(false);
});

test.each([
  {
    name: "shell: a nonzero exit alone stays collapsed without an inline mark",
    command: "false",
    output: "stdout\n[exit 1]",
    checkNoFailureMark: true,
    toggleShows: "[exit 1]",
  },
  {
    // At activity level the body auto-expands; use tools level (expandByDefault=false)
    // to verify a clean exit does not auto-expand.
    name: "shell: a clean exit does not auto-expand",
    command: "true",
    output: "stdout\n[exit 0]",
    checkNoFailureMark: false,
  },
])("$name", ({ command, output, checkNoFailureMark, toggleShows }) => {
  renderTools(
    <ToolCallItem
      item={item({ toolName: "shell", argumentsJSON: JSON.stringify({ command }), output })}
      turn={turn}
      live={false}
    />,
  );
  const details = screen.getByTestId("tool-call-item");
  if (checkNoFailureMark) {
    expect(details.getAttribute("data-failed")).toBe(null);
    expect(screen.queryByTestId("failure-glyph")).toBe(null);
    expect(screen.queryByRole("img", { name: "exit 1" })).toBeNull();
  }
  expect(rowIsOpen(details)).toBe(false);
  if (toggleShows) {
    toggleRow(details);
    expect(details.textContent).toContain(toggleShows);
  }
});

test("manual collapse of a row opened by the level default sticks", () => {
  const output = "stdout\n[exit 1]";
  const failing = item({ toolName: "shell", argumentsJSON: JSON.stringify({ command: "false" }), output });
  render(<ToolCallItem item={failing} turn={turn} live={false} />);
  const details = screen.getByTestId("tool-call-item");
  expect(rowIsOpen(details)).toBe(true); // opened by the activity level default

  toggleRow(details);
  expect(rowIsOpen(details)).toBe(false); // the user's own collapse wins
});

// --- outputImages: rendered through ImageGallery -----------------------

test.each([
  {
    name: "a tool call's outputImages render as gallery thumbnails",
    descriptor: { match: "tci_images", summary: () => "s", body: () => <div>body</div> },
    overrides: { toolName: "tci_images", outputImages: [{ src: "a" }, { src: "b" }] },
    count: 2,
  },
  {
    // An image read auto-expands (the picture is the call's whole output), so
    // the large variant reserves no fixed 96px box (ImageGallery.test.tsx).
    name: "a read_file image read renders its output image at the large (up-to-600px) size, not a 96px thumbnail",
    overrides: {
      toolName: "read_file",
      argumentsJSON: JSON.stringify({ file_path: "shot.png" }),
      output: "[image: png, 3 bytes, base64 data follows]",
      outputImages: [{ src: "/doc/image?session=s&path=shot.png", name: "shot.png" }],
    },
    count: 1,
    width: null,
  },
  {
    name: "other tools' outputImages keep the default 96px thumbnail size",
    descriptor: { match: "tci_images_default_size", summary: () => "s", body: () => <div>body</div> },
    overrides: { toolName: "tci_images_default_size", outputImages: [{ src: "a" }] },
    count: 1,
    width: "96",
  },
  {
    name: "an empty outputImages array renders no gallery thumbnails",
    descriptor: { match: "tci_no_images", summary: () => "s", body: () => <div>body</div> },
    overrides: { toolName: "tci_no_images", outputImages: [] },
    count: 0,
  },
  {
    name: "outputImages render even for a body-less descriptor (the row still becomes expandable)",
    descriptor: { match: "tci_images_no_body", summary: () => "s" },
    overrides: { toolName: "tci_images_no_body", outputImages: [{ src: "a" }] },
    count: 1,
  },
])("$name", ({ descriptor, overrides, count, width }) => {
  if (descriptor) registerToolRenderer(descriptor);
  // At activity level the body auto-expands (expandByDefault=true).
  render(<ToolCallItem item={item(overrides)} turn={turn} live={false} />);
  const thumbs = screen.queryAllByTestId("image-gallery-thumb");
  expect(thumbs).toHaveLength(count);
  if (width !== undefined) {
    const img = thumbs[0]!.querySelector("img")!;
    expect(img.getAttribute("width")).toBe(width);
  }
});

// --- ItemModel.error rendering: a failed/denied tool call surfaces its
// error text and earns a failure marker (parity-m4 §11:261 "only failure
// earns the eye"). It does not force-expand; the reader opens the row to read
// the error. Keyed off item.error PRESENCE as primary (present on old-daemon
// reloads whose status is still "completed"), with the honest status:"failed"
// as corroboration (appwire_projection.go:438 SettledToolStatus). ----------

test.each([
  {
    name: "a settled tool call carrying item.error surfaces the error text",
    descriptor: { match: "tci_err_text", summary: () => "s" },
    overrides: { toolName: "tci_err_text", error: "permission denied by sandbox" },
    useTools: false,
    expectedError: "permission denied by sandbox",
  },
  {
    name: "an errored tool row at tools level stays collapsed, then opens on the reader's click (no failure auto-open)",
    descriptor: { match: "tci_err_expand", summary: () => "s", body: () => <div>body text</div> },
    overrides: { toolName: "tci_err_expand", error: "boom" },
    useTools: true,
    checkFailed: true,
    checkGlyph: true,
    toggleOpen: true,
  },
  {
    name: "a body-less errored row is still an expandable disclosure, collapsed until the reader opens it to read the error",
    descriptor: { match: "tci_err_no_body", summary: () => "s" },
    overrides: { toolName: "tci_err_no_body", error: "denied" },
    useTools: true,
    toggleOpen: true,
    errorHiddenUntilOpen: "denied",
  },
  {
    name: 'old-daemon reload: error present but status still "completed" is treated as failed (error presence is primary)',
    descriptor: { match: "tci_old_daemon", summary: () => "s" },
    overrides: { toolName: "tci_old_daemon", error: "old daemon denial", status: "completed" as const },
    useTools: false,
    checkFailed: true,
    expectedError: "old daemon denial",
  },
])(
  "$name",
  ({ descriptor, overrides, useTools, checkFailed, checkGlyph, toggleOpen, expectedError, errorHiddenUntilOpen }) => {
    registerToolRenderer(descriptor);
    const node = <ToolCallItem item={item(overrides)} turn={turn} live={false} />;
    if (useTools) renderTools(node);
    else render(node);
    const details = screen.getByTestId("tool-call-item");
    if (checkFailed) expect(details.getAttribute("data-failed")).toBe("true");
    if (checkGlyph) expect(screen.getByTestId("failure-glyph")).toBeTruthy();
    if (errorHiddenUntilOpen) {
      expect(rowIsOpen(details)).toBe(false);
      expect(screen.queryByText(errorHiddenUntilOpen)).toBeNull();
    }
    if (toggleOpen) {
      expect(rowIsOpen(details)).toBe(false);
      expandRow();
      expect(rowIsOpen(details)).toBe(true);
    }
    const text = expectedError ?? errorHiddenUntilOpen;
    if (text) expect(screen.getByText(text)).toBeTruthy();
  },
);

test("a descriptor's summary stays the row's only hover-visible text - no row-level native title", () => {
  registerToolRenderer({ match: "tci_detail", summary: () => "Ran false" });
  renderItem({ toolName: "tci_detail" });
  expect(screen.getByTestId("tool-row").getAttribute("title")).toBe(null);
  expect(screen.getByTestId("tool-row-summary").textContent).toBe("Ran false");
});

// An open shell row's summary is a placeholder: still there, but no longer
// repeating the command the body shows.
function expectPlaceholderSummary(command: string): void {
  const summary = screen.getByTestId("tool-row-summary").textContent ?? "";
  expect(summary).not.toBe("");
  expect(summary).not.toContain(command);
}

test("an expanded shell row swaps the one-line command for a placeholder - the body's block stays the single copy", () => {
  // At activity level the body opens through the config default, so an open
  // shell row swaps its summary for the placeholder.
  render(
    <ToolCallItem
      item={item({
        toolName: "shell",
        argumentsJSON: JSON.stringify({ command: "echo hi" }),
        output: "oops\n[exit 1]",
      })}
      turn={turn}
      live={false}
    />,
  );
  const details = screen.getByTestId("tool-call-item");
  expect(rowIsOpen(details)).toBe(true);
  // The summary line stays (it is the line the disclosure chevron rides), but
  // its text no longer duplicates the body's pretty-printed command.
  expectPlaceholderSummary("echo hi");
  // The command still appears exactly once: the body's pretty-printed block.
  expect(screen.getByTestId("tool-call-body").textContent).toContain("echo hi");
  // The row stays toggleable: the chevron rides the summary line.
  expect(screen.getByTestId("tool-row-chevron")).toBeTruthy();
});

test("a collapsed shell row keeps the one-line command summary; opening the row swaps it for the placeholder", () => {
  // At activity level the body auto-expands; use tools level to test the
  // collapsed→expanded transition.
  renderTools(
    <ToolCallItem
      item={item({
        toolName: "shell",
        argumentsJSON: JSON.stringify({ command: "echo hi" }),
        output: "hi\n[exit 0]",
      })}
      turn={turn}
      live={false}
    />,
  );
  expect(screen.getByTestId("tool-row-summary").textContent).toBe("Ran echo hi");
  expandRow();
  expectPlaceholderSummary("echo hi");
  // Collapsing the body again restores the real summary - the swap is a
  // display state, not a one-way replacement.
  expandRow();
  expect(screen.getByTestId("tool-row-summary").textContent).toBe("Ran echo hi");
});

test.each([
  {
    name: "an expanded row of a descriptor WITHOUT summaryWhenExpanded keeps its summary",
    toolName: "tci_keep_summary",
    expectedSummary: "did a thing",
  },
  {
    // The static string form serves fixed placeholders (shell's "Ran a shell
    // command"); the function form lets a card derive its swap text per item.
    name: "a function-form summaryWhenExpanded derives its swap text from the item",
    toolName: "tci_summary_fn",
    summaryWhenExpanded: (it: ItemModel) => `did a thing to ${it.id}`,
    expectedSummary: "did a thing to item_1",
  },
])("$name", ({ toolName, summaryWhenExpanded, expectedSummary }) => {
  registerToolRenderer({
    match: toolName,
    summary: () => "did a thing",
    summaryWhenExpanded,
    body: () => <div>body text</div>,
    autoExpand: () => true,
  });
  renderItem({ toolName });
  expect(rowIsOpen(screen.getByTestId("tool-call-item"))).toBe(true);
  expect(screen.getByTestId("tool-row-summary").textContent).toBe(expectedSummary);
});

// foldByDefault is the descriptor's posture claim ("the collapsed line
// carries the news"): it wins over activity auto-expand, autoExpand, errors,
// and the full preset's open baseline, while the reader's toggle still wins.
test.each([
  {
    name: "a foldByDefault descriptor settles folded even at activity level, and opens on click",
    toolName: "tci_fold_by_default",
    expectBodyAfterOpen: "body text",
  },
  {
    name: "foldByDefault still settles closed when the descriptor also sets autoExpand",
    toolName: "tci_fold_auto",
    autoExpand: true,
  },
  {
    name: "an errored tool row stays folded under a foldByDefault descriptor (the reader opens it to read the error)",
    toolName: "tci_fold_fail",
    error: "task 9 not found",
    expectBodyAfterOpen: "task 9 not found",
  },
  {
    name: "a foldByDefault descriptor stays folded under the full preset's open baseline, and still opens on click",
    toolName: "tci_fold_full",
    full: true,
    expectBodyAfterOpen: "body text",
  },
])("$name", ({ toolName, autoExpand, error, full, expectBodyAfterOpen }) => {
  registerToolRenderer({
    match: toolName,
    summary: () => "the news",
    foldByDefault: true,
    ...(autoExpand ? { autoExpand: () => true } : {}),
    body: () => <div>body text</div>,
  });
  const node = <ToolCallItem item={item({ toolName, error })} turn={turn} live={false} />;
  if (full) {
    renderAtLevel(makeTranscriptDisplayConfig({ kind: "preset", level: "full" }), "tci_fold_full_scope", node);
  } else {
    render(node);
  }
  const row = screen.getByTestId("tool-call-item");
  expect(rowIsOpen(row)).toBe(false);
  expect(screen.queryByTestId("tool-call-body")).toBeNull();
  if (error) expect(row.getAttribute("data-failed")).toBe("true");
  if (expectBodyAfterOpen) {
    expandRow();
    expect(rowIsOpen(row)).toBe(true);
    expect(screen.getByTestId("tool-call-body").textContent).toContain(expectBodyAfterOpen);
  }
});

test("a row whose failure is corroborated after it settled stays closed (a failure is not an auto-open)", () => {
  // `failed` is read reactively (like superseded), not only stashed at the
  // settle transition: a row that settled clean but later turns out to have
  // failed gains the glyph and data-attention the moment the failure is known -
  // but never an open body.
  registerToolRenderer({
    match: "tci_late_fail",
    summary: () => "the news",
    foldByDefault: true,
    body: () => <div>body text</div>,
  });
  const view = render(<ToolCallItem item={item({ toolName: "tci_late_fail" })} turn={turn} live={false} />);
  expect(rowIsOpen(screen.getByTestId("tool-call-item"))).toBe(false);
  view.rerender(
    <ToolCallItem item={item({ toolName: "tci_late_fail", error: "late boom" })} turn={turn} live={false} />,
  );
  const row = screen.getByTestId("tool-call-item");
  expect(rowIsOpen(row)).toBe(false);
  expect(row.getAttribute("data-failed")).toBe("true");
  expandRow();
  expect(screen.getByText("late boom")).toBeTruthy();
});

test("a whitespace-only error renders no error block at all", () => {
  registerToolRenderer({ match: "tci_blank_err_body", summary: () => "s", body: () => <div>b</div> });
  render(<ToolCallItem item={item({ toolName: "tci_blank_err_body", error: "  \n " })} turn={turn} live={false} />);
  const body = screen.getByTestId("tool-call-body");
  expect(body.querySelector(`.${itemStyles.error}`)).toBeNull();
});

type FailureRowCase = [
  name: string,
  descriptor: ToolRendererDescriptor,
  overrides: Partial<ItemModel>,
  renderRow: (node: ReactElement) => unknown,
  failed: "true" | null,
  failureGlyph: boolean,
  open: boolean,
];

const failureRows: FailureRowCase[] = [
  [
    "an errored tool row earns a failure marker in its summary",
    { match: "tci_err_glyph", summary: () => "did a thing" },
    { toolName: "tci_err_glyph", error: "nope" },
    render,
    "true",
    true,
    true,
  ],
  [
    "a clean tool call earns NO failure marker and stays collapsed (success recedes)",
    { match: "tci_ok_glyph", summary: () => "did a thing", body: () => <div>b</div> },
    { toolName: "tci_ok_glyph" },
    // At activity level the body auto-expands; use tools level to verify a
    // clean call stays collapsed.
    renderTools,
    null,
    false,
    false,
  ],
  [
    "a descriptor's own failed() predicate marks the row even with no wire error (nonzero shell exit)",
    {
      match: "tci_descriptor_failed",
      summary: () => "s",
      failed: (it) => it.exitCode === 1,
    },
    { toolName: "tci_descriptor_failed", exitCode: 1 },
    render,
    "true",
    true,
    true,
  ],
  [
    'honest status:"failed" corroborates a failure even with no error text',
    { match: "tci_status_failed", summary: () => "s", body: () => <div>b</div> },
    { toolName: "tci_status_failed", status: "failed" },
    // The honest status marks the row; it does not open it.
    renderTools,
    "true",
    true,
    false,
  ],
  [
    "an interrupted tool call is a failure, exactly as the transcript projector classifies it",
    { match: "tci_interrupted", summary: () => "s", body: () => <div>b</div> },
    { toolName: "tci_interrupted", status: "interrupted" },
    render,
    "true",
    true,
    true,
  ],
  [
    "a whitespace-only error is not a failure (the shared predicate trims before it decides)",
    { match: "tci_blank_err", summary: () => "s", body: () => <div>b</div> },
    { toolName: "tci_blank_err", error: "  \n " },
    renderTools,
    null,
    false,
    false,
  ],
  [
    "a nonzero exit code alone is not a failure even for a descriptor with no exitCode() hook",
    { match: "tci_exit_code", summary: () => "s", body: () => <div>b</div> },
    { toolName: "tci_exit_code", exitCode: 2 },
    render,
    null,
    false,
    true,
  ],
  [
    "an error text still fails a call with a nonzero exit, and the row shows no exit mark",
    { match: "tci_exit_err", summary: () => "s", body: () => <div>b</div> },
    { toolName: "tci_exit_err", error: "boom", exitCode: 3 },
    render,
    "true",
    true,
    true,
  ],
  [
    "a zero exit gets no exit mark",
    { match: "tci_exit_zero", summary: () => "s", body: () => <div>b</div> },
    { toolName: "tci_exit_zero", exitCode: 0 },
    render,
    null,
    false,
    true,
  ],
  [
    "an empty-string error is not a failure (the wire only stamps failed when error is non-empty)",
    { match: "tci_empty_err", summary: () => "s", body: () => <div>b</div> },
    { toolName: "tci_empty_err", error: "" },
    // At activity level the body auto-expands; use tools level to verify a
    // non-failed row stays collapsed.
    renderTools,
    null,
    false,
    false,
  ],
];

test.each(failureRows)("%s", (_name, descriptor, overrides, renderRow, failed, failureGlyph, open) => {
  registerToolRenderer(descriptor);
  renderRow(<ToolCallItem item={item(overrides)} turn={turn} live={false} />);
  const row = screen.getByTestId("tool-call-item");
  expect(row.getAttribute("data-failed")).toBe(failed);
  expect(screen.queryByTestId("failure-glyph") !== null).toBe(failureGlyph);
  expect(screen.queryByTestId("tool-row-exit")).toBeNull();
  expect(rowIsOpen(row)).toBe(open);
});

// --- failures settle collapsed, like any other row -------------------------
// A real execution failure/denial and a self-corrected preval-only bounce are
// alike: both are marked failed (glyph + data-failed) and reachable, and
// neither auto-opens. At a level whose expand-details default is off (tools),
// every one of them starts collapsed and opens only on the reader's toggle.

function threadWith(items: ItemModel[]): ThreadModel {
  return { turns: [{ id: "t1", status: "completed", items }] } as unknown as ThreadModel;
}

test("a failure corroborated after settle does not open a row already rendered", () => {
  registerToolRenderer({ match: "tci_preval_reactive", summary: () => "s" });
  const failedItem = item({
    id: "item_bad",
    toolName: "tci_preval_reactive",
    error: "missing required field",
    prevalOnly: true,
  });
  threadsStore.setState({ threads: new Map([["ref_a", threadWith([failedItem])]]) });

  renderTools(<ToolCallItem item={failedItem} turn={turn} live={false} sessionRef="ref_a" />);
  expect(rowIsOpen(screen.getByTestId("tool-call-item"))).toBe(false);

  const okItem: ItemModel = {
    id: "item_ok",
    turnId: "t1",
    type: "commandExecution",
    text: "",
    toolName: "tci_preval_reactive",
  };
  act(() => {
    threadsStore.setState({ threads: new Map([["ref_a", threadWith([failedItem, okItem])]]) });
  });

  expect(rowIsOpen(screen.getByTestId("tool-call-item"))).toBe(false);
});

test("a reader who opens a failed row keeps it open (explicit toggle wins)", () => {
  registerToolRenderer({ match: "tci_preval_manual_reopen", summary: () => "s" });
  const failedItem = item({
    id: "item_bad",
    toolName: "tci_preval_manual_reopen",
    error: "missing required field",
    prevalOnly: true,
  });
  const okItem: ItemModel = {
    id: "item_ok",
    turnId: "t1",
    type: "commandExecution",
    text: "",
    toolName: "tci_preval_manual_reopen",
  };
  threadsStore.setState({ threads: new Map([["ref_a", threadWith([failedItem, okItem])]]) });

  // At tools level the row starts collapsed; the reader's own toggle opens it.
  renderTools(<ToolCallItem item={failedItem} turn={turn} live={false} sessionRef="ref_a" />);
  const details = screen.getByTestId("tool-call-item");
  expect(rowIsOpen(details)).toBe(false);

  fireEvent.click(screen.getByTestId("tool-row-trigger"));
  expect(rowIsOpen(details)).toBe(true);
});

test("a reader's collapse of an errored row sticks (the explicit toggle beats the level default)", () => {
  registerToolRenderer({ match: "tci_err_toggle", summary: () => "s", body: () => <div>body text</div> });
  // At activity level the body opens through the config default, not failure;
  // the reader's own collapse still wins afterward.
  render(<ToolCallItem item={item({ toolName: "tci_err_toggle", error: "boom" })} turn={turn} live={false} />);
  const details = screen.getByTestId("tool-call-item");
  expect(rowIsOpen(details)).toBe(true);
  toggleRow(details);
  expect(rowIsOpen(details)).toBe(false);
});

test("live -> settled transition applies autoExpand exactly once", () => {
  const autoExpand = vi.fn((it: ItemModel) => it.output === "[exit 1]");
  registerToolRenderer({ match: "tci_once", summary: () => "s", body: () => <div>b</div>, autoExpand });

  const liveItem = item({ toolName: "tci_once", output: "" });
  const { rerender } = render(<ToolCallItem item={liveItem} turn={turn} live={true} />);
  expect(autoExpand).not.toHaveBeenCalled(); // not consulted while still live

  const settledItem = item({ toolName: "tci_once", output: "[exit 1]" });
  rerender(<ToolCallItem item={settledItem} turn={turn} live={false} />);
  expect(autoExpand).toHaveBeenCalledTimes(1);
  expect(rowIsOpen(screen.getByTestId("tool-call-item"))).toBe(true);

  // A further re-render at the SAME settled state must not re-invoke it.
  rerender(<ToolCallItem item={settledItem} turn={turn} live={false} />);
  expect(autoExpand).toHaveBeenCalledTimes(1);
});

// --- file "open beside" affordance: a file-referencing tool card exposes
// descriptor.openBesidePath, bound to cwd, retained artifacts, or scratch.
// Non-file tools opt out; unserved paths and a missing ref get no control. ---

function seedThreadCwd(
  ref: string,
  cwd: string,
  served: { artifactsDir?: string; scratchDir?: string } = {},
): ThreadModel {
  const thread = { ref, cwd, ...served, turns: [] } as unknown as ThreadModel;
  threadsStore.setState({ threads: new Map([[ref, thread]]) });
  return thread;
}

function seedSourceThread(
  ref: string,
  cwd: string,
  served: { artifactsDir?: string; scratchDir?: string } = {},
): SourceFixture {
  const thread = seedThreadCwd(ref, cwd, served);
  const sourcePaneId = workspaceStore.getState().openPane("transcript", { ref });
  return { thread, sourcePaneId };
}

function expectOpenedDocument(
  sourcePaneId: string,
  params: {
    session: string;
    path: string;
    kind: "file" | "image";
    root?: "artifacts" | "scratch";
    artifactTarget?: string;
    scratchTarget?: string;
  },
  reference: {
    path: string;
    cwd: string;
    readTarget: string;
    provenance: "absolute" | "relative";
    root?: "artifacts" | "scratch";
  },
): void {
  const panes = workspaceStore.getState().panes;
  const source = panes.find((pane) => pane.id === sourcePaneId);
  const documents = panes.filter((pane) => pane.type === "doc");
  expect(documents).toHaveLength(1);
  const document = documents[0];
  if (!source || !document) throw new Error("actual opening action did not create source and document panes");
  expect(document.params).toEqual(params);
  expect(documentPaneState(document)?.origin).toBe(source);
  expect(documentPaneState(document)?.reference).toEqual(reference);
}

const openBesideScratchDir = "/private/var/folders/evener-501/scratch/sess/sess";
const openBesideArtifactsDir = "/state/p/sessions/s1/artifacts";

type OpenedDocument = Parameters<typeof expectOpenedDocument>[1];
type OpenedDocumentReference = Parameters<typeof expectOpenedDocument>[2];

type OpenBesideOpeningRow = [
  name: string,
  cwd: string,
  served: { artifactsDir?: string; scratchDir?: string },
  level: "activity" | "full",
  scope: string,
  rowItem: ItemModel,
  params: OpenedDocument,
  reference: OpenedDocumentReference,
];

const openBesideOpeningRows: OpenBesideOpeningRow[] = [
  [
    "a read_file card in the session cwd shows an Open beside control that opens the doc pane",
    "/home/proj",
    {},
    "activity",
    "test:open-beside-file",
    item({ toolName: "read_file", argumentsJSON: JSON.stringify({ file_path: "/home/proj/src/a.ts" }) }),
    { session: "ref_a", path: "src/a.ts", kind: "file" },
    {
      path: "src/a.ts",
      cwd: "/home/proj",
      readTarget: "/home/proj/src/a.ts",
      provenance: "absolute",
    },
  ],
  [
    "an outlined write_file whose stripped path is the tool name opens that file",
    "/home/proj",
    {},
    "activity",
    "test:open-beside-outlined-tool-named-file",
    outlinedItem("write_file stripped named write_file"),
    { session: "ref_a", path: "write_file", kind: "file" },
    {
      path: "write_file",
      cwd: "/home/proj",
      readTarget: "/home/proj/write_file",
      provenance: "relative",
    },
  ],
  [
    "a write_file card outside the cwd opens its scratch file beside, not a workspace twin",
    "/home/proj",
    { scratchDir: openBesideScratchDir },
    "activity",
    "test:open-beside-write-scratch",
    item({
      toolName: "write_file",
      argumentsJSON: JSON.stringify({
        file_path: `${openBesideScratchDir}/report.md`,
        content: "# Written in scratch\n",
      }),
      output: `wrote 21 bytes to ${openBesideScratchDir}/report.md`,
      status: "completed",
    }),
    {
      session: "ref_a",
      path: "report.md",
      root: "scratch",
      scratchTarget: `${openBesideScratchDir}/report.md`,
      kind: "file",
    },
    {
      path: "report.md",
      cwd: openBesideScratchDir,
      readTarget: `${openBesideScratchDir}/report.md`,
      provenance: "absolute",
      root: "scratch",
    },
  ],
  [
    "a urls_add file link inside the session's artifacts opens beside",
    "/home/proj",
    { artifactsDir: openBesideArtifactsDir },
    "full",
    "test:urls-add-artifacts",
    item({
      toolName: "urls_add",
      argumentsJSON: JSON.stringify({ url: `file://${openBesideArtifactsDir}/reports/audit.md` }),
      status: "completed",
    }),
    {
      session: "ref_a",
      path: "reports/audit.md",
      root: "artifacts",
      artifactTarget: `${openBesideArtifactsDir}/reports/audit.md`,
      kind: "file",
    },
    {
      path: "reports/audit.md",
      cwd: openBesideArtifactsDir,
      readTarget: `${openBesideArtifactsDir}/reports/audit.md`,
      provenance: "absolute",
      root: "artifacts",
    },
  ],
  [
    "a read_file card on an image file opens beside as an image (DECISION C: kind:image)",
    "/home/proj",
    {},
    "activity",
    "test:open-beside-image",
    item({ toolName: "read_file", argumentsJSON: JSON.stringify({ file_path: "/home/proj/assets/logo.png" }) }),
    { session: "ref_a", path: "assets/logo.png", kind: "image" },
    {
      path: "assets/logo.png",
      cwd: "/home/proj",
      readTarget: "/home/proj/assets/logo.png",
      provenance: "absolute",
    },
  ],
];

test.each(openBesideOpeningRows)("%s", (_name, cwd, served, level, scope, rowItem, params, reference) => {
  const source = seedSourceThread("ref_a", cwd, served);
  renderAtLevel(
    makeTranscriptDisplayConfig({ kind: "preset", level }),
    scope,
    <ToolCallItem item={rowItem} turn={turn} live={false} sessionRef="ref_a" />,
    source,
  );
  fireEvent.click(screen.getByRole("button", { name: /open beside/i }));
  expectOpenedDocument(source.sourcePaneId, params, reference);
});

function mountOpenBesideRefusal(
  scope: string,
  rowItem: ItemModel,
  served?: { artifactsDir?: string; scratchDir?: string },
): void {
  const source = seedSourceThread("ref_a", "/home/proj", served);
  renderAtLevel(
    makeTranscriptDisplayConfig({ kind: "preset", level: "activity" }),
    scope,
    <ToolCallItem item={rowItem} turn={turn} live={false} sessionRef="ref_a" />,
    source,
  );
}

interface OpenBesideRefusalRow {
  name: string;
  scope: string;
  rowItem: ItemModel;
  served?: { artifactsDir?: string; scratchDir?: string };
  omitSessionRef?: boolean;
  omitSourcePane?: boolean;
  trailingWrapper?: boolean;
}

const openBesideRefusalRows: OpenBesideRefusalRow[] = [
  {
    name: "a read_file card outside the session cwd renders no Open beside control or trailing-anchor wrapper",
    scope: "test:open-beside-outside",
    rowItem: item({ toolName: "read_file", argumentsJSON: JSON.stringify({ file_path: "/etc/passwd" }) }),
  },
  {
    name: "an outlined write_file truncated arguments row whose arguments name no file shows no Open beside control",
    scope: "test:open-beside-outlined-no-path:write_file truncated arguments",
    rowItem: outlinedItem("write_file truncated arguments"),
  },
  {
    name: "an outlined write_file stripped truncated arguments row whose arguments name no file shows no Open beside control",
    scope: "test:open-beside-outlined-no-path:write_file stripped truncated arguments",
    rowItem: outlinedItem("write_file stripped truncated arguments"),
  },
  {
    name: "a write_file card outside every served root shows no Open beside control",
    scope: "test:open-beside-write-unserved",
    rowItem: item({
      toolName: "write_file",
      argumentsJSON: JSON.stringify({ file_path: "/etc/passwd", content: "no" }),
      output: "wrote 2 bytes to /etc/passwd",
      status: "completed",
    }),
    served: {
      artifactsDir: openBesideArtifactsDir,
      scratchDir: "/tmp/evener-1000/scratch/s1/s1",
    },
  },
  {
    name: "a read_file card with no session ref shows no Open beside control",
    scope: "test:open-beside-no-ref",
    rowItem: item({ toolName: "read_file", argumentsJSON: JSON.stringify({ file_path: "/home/proj/a.ts" }) }),
    omitSessionRef: true,
  },
  {
    name: "a read_file card with no owning source pane shows no Open beside control",
    scope: "test:open-beside-no-source-pane",
    rowItem: item({ toolName: "read_file", argumentsJSON: JSON.stringify({ file_path: "/home/proj/a.ts" }) }),
    omitSourcePane: true,
  },
  {
    name: "a grep card (a directory/pattern tool, not a single file) shows no Open beside control",
    scope: "test:open-beside-grep",
    rowItem: item({ toolName: "grep", argumentsJSON: JSON.stringify({ pattern: "foo", path: "/home/proj/src" }) }),
  },
];

test.each(openBesideRefusalRows)(
  "$name",
  ({ scope, rowItem, served, omitSessionRef, omitSourcePane, trailingWrapper = false }) => {
    if (omitSessionRef || omitSourcePane) {
      const source = omitSourcePane ? undefined : seedSourceThread("ref_a", "/home/proj", served);
      const thread = source?.thread ?? seedThreadCwd("ref_a", "/home/proj", served);
      const context = createTranscriptRenderContext({
        config: makeTranscriptDisplayConfig({ kind: "preset", level: "activity" }),
        surface: "readOnly",
        thread,
        sourcePaneId: source?.sourcePaneId,
      });
      render(
        <TranscriptRenderProvider value={context}>
          <ToolCallItem
            item={rowItem}
            turn={turn}
            live={false}
            sessionRef={omitSessionRef ? undefined : "ref_a"}
            thread={thread}
            renderContext={context}
          />
        </TranscriptRenderProvider>,
      );
    } else {
      mountOpenBesideRefusal(scope, rowItem, served);
    }
    expect(screen.queryByRole("button", { name: /open beside/i })).toBe(null);
    expect(screen.queryByTestId("tool-row-trailing") !== null).toBe(trailingWrapper);
  },
);

test("clicking Open beside does not toggle the row open (the summary's own toggle is not fired)", () => {
  const source = seedSourceThread("ref_a", "/home/proj");
  // At activity level the body auto-expands; use tools level to verify the
  // row starts collapsed and Open beside does not toggle it.
  renderTools(
    <ToolCallItem
      item={item({
        toolName: "read_file",
        argumentsJSON: JSON.stringify({ file_path: "/home/proj/a.ts" }),
        output: "x",
      })}
      turn={turn}
      live={false}
      sessionRef="ref_a"
    />,
    source,
  );
  const details = screen.getByTestId("tool-call-item");
  expect(rowIsOpen(details)).toBe(false);
  const open = screen.getByRole("button", { name: /open beside/i });
  // Keep the chevron beside Open in the wrapping label, outside the overlay button.
  const chevron = screen.getByTestId("tool-row-chevron");
  expect(chevron.parentElement?.contains(open)).toBe(true);
  expect(chevron.closest("button")).toBeNull();
  fireEvent.click(open);
  expect(rowIsOpen(details)).toBe(false); // still collapsed - the open-beside click did not toggle it
  expectOpenedDocument(
    source.sourcePaneId,
    { session: "ref_a", path: "a.ts", kind: "file" },
    { path: "a.ts", cwd: "/home/proj", readTarget: "/home/proj/a.ts", provenance: "absolute" },
  );
});

test("a read_file card places Open beside after the complete range", () => {
  const source = seedSourceThread("ref_a", "/home/proj");
  // At activity level the body auto-expands (no head/tail split); use tools
  // level to test the collapsed summary's trailingAfter placement.
  renderTools(
    <ToolCallItem
      item={item({
        toolName: "read_file",
        description: "Reviewing Sheet tests before adding size coverage",
        argumentsJSON: JSON.stringify({ file_path: "/home/proj/src/widgets/sheet/sheet.test.tsx" }),
        output: "a\nb\nc\n",
      })}
      turn={turn}
      live={false}
      sessionRef="ref_a"
    />,
    source,
  );
  const button = screen.getByRole("button", { name: /open beside/i });
  const tail = screen.getByTestId("tool-row-summary-tail");
  expect(tail.compareDocumentPosition(button) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  fireEvent.click(button);
  expectOpenedDocument(
    source.sourcePaneId,
    { session: "ref_a", path: "src/widgets/sheet/sheet.test.tsx", kind: "file" },
    {
      path: "src/widgets/sheet/sheet.test.tsx",
      cwd: "/home/proj",
      readTarget: "/home/proj/src/widgets/sheet/sheet.test.tsx",
      provenance: "absolute",
    },
  );
});

// The open affordance belongs to the tool-call summary line. When the row
// shows only its intent (summary line collapsed) there is no such line to
// carry it, so it is withheld - the control must never trail the rationale.
// One intent-bearing read_file row, rendered at both levels below.
const intentReadFileRow = item({
  toolName: "read_file",
  description: "Reading writeAndReload restore path",
  argumentsJSON: JSON.stringify({ file_path: "/home/proj/src/a.ts" }),
  output: "x",
});

test("a file read that just repeats the name needs only one disclosure", () => {
  const source = seedSourceThread("ref_a", "/home/proj");
  const row = { ...intentReadFileRow, description: "Reading a.ts" };
  renderIntentLevel(<ToolCallItem item={row} turn={turn} live={false} sessionRef="ref_a" />, source);
  expect(screen.queryByTestId("tool-row-intent")).toBeNull();
  expect(screen.getByTestId("tool-row-summary")).toBeTruthy();
  expect(screen.getByRole("button", { name: /open beside/i })).toBeTruthy();
  fireEvent.click(screen.getByTestId("tool-row-trigger"));
  expect(screen.getByTestId("tool-call-body")).toBeTruthy();
});

test("an intent-bearing read_file row at intent level withholds Open beside", () => {
  const source = seedSourceThread("ref_a", "/home/proj");
  renderIntentLevel(<ToolCallItem item={intentReadFileRow} turn={turn} live={false} sessionRef="ref_a" />, source);
  // Only the intent line survives at this level: no summary, no affordance.
  expect(screen.getByTestId("tool-row-intent").textContent).toBe("Reading writeAndReload restore path");
  expect(screen.queryByTestId("tool-row-summary")).toBe(null);
  expect(screen.queryByTestId("tool-row-intent-trailing")).toBe(null);
  expect(screen.queryByRole("button", { name: /open beside/i })).toBe(null);
});

// The contrast that makes the rule precise: the same row at tools level shows
// its summary line, so the affordance rides it as before.
test("the same read_file row at tools level still shows Open beside on its summary line", () => {
  const source = seedSourceThread("ref_a", "/home/proj");
  renderTools(<ToolCallItem item={intentReadFileRow} turn={turn} live={false} sessionRef="ref_a" />, source);
  expect(screen.getByTestId("tool-row-summary").textContent).toContain("Read /home/proj/src/a.ts");
  const button = screen.getByRole("button", { name: /open beside/i });
  expect(screen.getByTestId("tool-row-summary").contains(button)).toBe(true);
  fireEvent.click(button);
  expectOpenedDocument(
    source.sourcePaneId,
    { session: "ref_a", path: "src/a.ts", kind: "file" },
    {
      path: "src/a.ts",
      cwd: "/home/proj",
      readTarget: "/home/proj/src/a.ts",
      provenance: "absolute",
    },
  );
});

// A delegate card is intent-only by design - its descriptor deliberately puts
// the Open conversation control on the intent line ("visible folded or not"), so
// the intent-level gate must not swallow it (the phone editorial gate needs it).
test("a delegate card at intent level keeps its Open conversation control", () => {
  const card = item({
    toolName: "delegate",
    description: "Inspect the independent child",
    output: JSON.stringify({ delegate_id: "dlg_abc123", status: "running", transcript_ref: "local:child1" }),
  });
  renderIntentLevel(<ToolCallItem item={card} turn={turn} live={false} sessionRef="ref_a" />);
  expect(screen.getByTestId("tool-row-intent").textContent).toBe("Inspect the independent child");
  expect(screen.getByRole("button", { name: "Open conversation" })).toBeTruthy();
  // Collapsing the card's body leaves the intent line alone - the control is
  // there whether the card is folded or not, so it must survive.
  fireEvent.click(screen.getByTestId("tool-row-body-trigger"));
  expect(screen.queryByTestId("tool-call-body")).toBe(null);
  expect(screen.getByRole("button", { name: "Open conversation" })).toBeTruthy();
});

// An image read auto-expands its body, so the tool (its picture) is visible
// even with the summary line collapsed: the Open beside control stays.
test("an auto-expanded image read at intent level keeps Open beside", () => {
  const source = seedSourceThread("ref_a", "/home/proj");
  renderIntentLevel(
    <ToolCallItem
      item={item({
        toolName: "read_file",
        description: "Opening the captured logo",
        argumentsJSON: JSON.stringify({ file_path: "/home/proj/assets/logo.png" }),
        output: "[image: image/png, base64 data follows]\nabc",
      })}
      turn={turn}
      live={false}
      sessionRef="ref_a"
    />,
    source,
  );
  expect(screen.getByTestId("tool-call-body")).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: /open beside/i }));
  expectOpenedDocument(
    source.sourcePaneId,
    { session: "ref_a", path: "assets/logo.png", kind: "image" },
    {
      path: "assets/logo.png",
      cwd: "/home/proj",
      readTarget: "/home/proj/assets/logo.png",
      provenance: "absolute",
    },
  );
});

// A delegate_send row's Open conversation control rides INLINE between the
// delegate target and the running-state meta - next to the item it opens,
// not off after the status words.
test("a delegate_send card's Open conversation control rides inline between the delegate target and the status meta", () => {
  const delegateSendItem = item({
    toolName: "delegate_send",
    argumentsJSON: JSON.stringify({ to: "dlg_abc123", message: "status?" }),
    output: "on it\n[delegate_id dlg_abc123 · delivered · running]",
    raw: { action: "steered", running_in_background: true, transcript_ref: "local:child1" },
  });
  // Intent-less rows never clamp (the middle-truncation split is the
  // intent-bearing demoted line's), so the anchor split is the same
  // collapsed or expanded: assert the control's siblings in both states.
  renderTools(<ToolCallItem item={delegateSendItem} turn={turn} live={false} sessionRef="ref_a" />);
  const trailing = screen.getByTestId("tool-row-trailing");
  expect(trailing.contains(screen.getByRole("button", { name: "Open conversation" }))).toBe(true);
  const [before, after] = textAround(trailing);
  expect(before).toContain("dlg_abc123");
  expect(after).toContain("running");
  expect(screen.getByTestId("tool-row-summary").textContent).toBe(`${before}${after}`);
  cleanup();
  render(<ToolCallItem item={delegateSendItem} turn={turn} live={false} sessionRef="ref_a" />);
  const openTrailing = screen.getByTestId("tool-row-trailing");
  const [openBefore, openAfter] = textAround(openTrailing);
  expect(openBefore).toBe(before);
  expect(openAfter).toBe(after);
});

// delegate_send suppresses Open control for self and unreachable peer sessions
// while keeping reachable peers and delegates navigable.
test.each([
  { name: "same-hub peer via local", to: "local:peer", sessionRef: "hub_a:me", expectOpen: true },
  { name: "same-hub peer explicit", to: "hub_a:peer", sessionRef: "hub_a:me", expectOpen: true },
  { name: "self peer local", to: "local:me", sessionRef: "local:me", expectOpen: false },
  { name: "self peer qualified", to: "local:me", sessionRef: "hub_a:me", expectOpen: false },
  { name: "self peer explicit", to: "hub_a:me", sessionRef: "hub_a:me", expectOpen: false },
  { name: "foreign hub peer", to: "hub_b:peer", sessionRef: "hub_a:me", expectOpen: false },
  { name: "local session peer on an unlisted hub", to: "hub_b:peer", sessionRef: "local:me", expectOpen: false },
  {
    name: "local session peer on a listed host",
    to: "hub_b:peer",
    sessionRef: "local:me",
    sources: ["hub_b"],
    expectOpen: true,
  },
  {
    name: "delegate child target stays navigable",
    to: "dlg_abc123",
    raw: { action: "steered", running_in_background: true, transcript_ref: "local:child1" },
    sessionRef: "hub_a:me",
    expectOpen: true,
  },
])("delegate_send Open control: $name", ({ to, raw, sessionRef, sources = [], expectOpen }) => {
  seedSources(sources);
  renderTools(
    <ToolCallItem
      item={item({ toolName: "delegate_send", argumentsJSON: JSON.stringify({ to, message: "ping" }), raw })}
      turn={turn}
      live={false}
      sessionRef={sessionRef}
    />,
  );
  expect(screen.queryByTestId("tool-row-trailing") !== null).toBe(expectOpen);
});

// A host session's reply to a controller is recorded under the controller's
// hub ID. Read on the controller, that ID is its serving hub, so the reply
// opens the controller's own session; another hub's ID still opens nothing.
test("a reply to a controller session opens that controller's local session from the host's transcript", () => {
  connectionStore.setState({ serverInfo: { name: "evener-hub", version: "0", hubId: "hub-abc" } });
  cleanup();
  renderTools(
    <ToolCallItem
      item={item({
        toolName: "delegate_send",
        argumentsJSON: JSON.stringify({ to: "hub-abc:x", message: "No" }),
      })}
      turn={turn}
      live={false}
      sessionRef="alpha:host-session"
    />,
  );
  fireEvent.click(screen.getByRole("button", { name: "Open conversation" }));
  // The opener keeps the viewed transcript beside the reply as its way back.
  expect(openedSessionRefs()).toEqual(["alpha:host-session", "local:x"]);
  cleanup();
  renderTools(
    <ToolCallItem
      item={item({
        toolName: "delegate_send",
        argumentsJSON: JSON.stringify({ to: "other-hub:x", message: "No" }),
      })}
      turn={turn}
      live={false}
      sessionRef="alpha:host-session"
    />,
  );
  expect(screen.queryByTestId("tool-row-trailing")).toBeNull();
});

function openedSessionRefs(): string[] {
  return workspaceStore
    .getState()
    .panes.flatMap((pane) => (pane.type === "session" ? [(pane.params as { ref?: string }).ref] : []))
    .filter((ref): ref is string => ref !== undefined);
}

// --- summarySuffix (kata h70z): a descriptor may append text to the
// collapsed row's summary computed from the FULL thread model (ask_user's
// "— answered: ..." recap is the one real consumer, covered in
// tools/askUser.test.tsx; these tests exercise the generic plumbing here
// with a synthetic descriptor so ToolCallItem's own contract is verified
// independently of ask_user's parsing). ---------------------------------

test("appends descriptor.summarySuffix to the row's summary, reactively, off the live thread model", () => {
  resetThreadsStoreForTests();
  registerToolRenderer({
    match: "tci_suffix",
    summary: () => "base summary",
    summarySuffix: (_item, model) => (model?.name === "answered" ? " — answered" : undefined),
  });
  threadsStore.setState({ threads: new Map([["ref_a", { name: "", turns: [] } as unknown as ThreadModel]]) });
  render(<ToolCallItem item={item({ toolName: "tci_suffix" })} turn={turn} live={false} sessionRef="ref_a" />);
  expect(screen.getByTestId("tool-row-summary").textContent).toBe("base summary");

  act(() => {
    threadsStore.setState({
      threads: new Map([["ref_a", { name: "answered", turns: [] } as unknown as ThreadModel]]),
    });
  });
  expect(screen.getByTestId("tool-row-summary").textContent).toBe("base summary — answered");
});

test("summarySuffix is omitted (bare summary) when the descriptor doesn't define one", () => {
  resetThreadsStoreForTests();
  registerToolRenderer({ match: "tci_no_suffix", summary: () => "plain summary" });
  render(<ToolCallItem item={item({ toolName: "tci_no_suffix" })} turn={turn} live={false} sessionRef="ref_a" />);
  expect(screen.getByTestId("tool-row-summary").textContent).toBe("plain summary");
});

test("delegate tool rows keep the human description as intent and suppress the technical delegate summary", () => {
  render(
    <ToolCallItem
      item={item({
        toolName: "delegate",
        description: "Testing delegation",
        argumentsJSON: JSON.stringify({ prompt: "Run the linter" }),
      })}
      turn={turn}
      live={false}
    />,
  );
  expect(screen.getByTestId("tool-row-intent").textContent).toBe("Testing delegation");
  expect(screen.queryByTestId("tool-row-summary")).toBeNull();
});

test("task-only delegate intent previews preserve an emoji at the Unicode clipping boundary", () => {
  const emojiTask = `${"a".repeat(119)}😀 suffix`;
  const exactAsciiTask = "b".repeat(120);
  render(
    <>
      <ToolCallItem
        item={item({
          id: "unicode_delegate",
          toolName: "delegate",
          argumentsJSON: JSON.stringify({ prompt: emojiTask }),
          output: JSON.stringify({ status: "completed" }),
        })}
        turn={turn}
        live={false}
      />
      <ToolCallItem
        item={item({
          id: "ascii_boundary_delegate",
          toolName: "delegate",
          argumentsJSON: JSON.stringify({ prompt: exactAsciiTask }),
          output: JSON.stringify({ status: "completed" }),
        })}
        turn={turn}
        live={false}
      />
    </>,
  );

  const [unicodeTool, asciiTool] = screen.getAllByTestId("tool-call-item");
  expect(within(unicodeTool!).getByTestId("tool-row-intent").textContent).toBe(`${"a".repeat(119)}😀…`);
  expect(within(asciiTool!).getByTestId("tool-row-intent").textContent).toBe(exactAsciiTask);
});

test("delegate controls require stable delegate_id and reject activation-only job_id", () => {
  seedCurrentDelegate("ref_current", "dlg_stable", "running", undefined, {
    childSessionId: "sess_child",
    transcriptRef: "local:sess_child",
  });
  render(
    <>
      <ToolCallItem
        item={item({
          id: "stable_delegate",
          callId: "call_stable_delegate",
          toolName: "delegate",
          argumentsJSON: JSON.stringify({ prompt: "stable" }),
          output: JSON.stringify({
            delegate_id: "dlg_stable",
            status: "running",
            transcript_ref: "local:sess_child",
          }),
        })}
        turn={turn}
        sessionRef="ref_current"
        live={false}
      />
      <ToolCallItem
        item={item({
          id: "activation_only_delegate",
          callId: "call_activation_only_delegate",
          toolName: "delegate",
          argumentsJSON: JSON.stringify({ prompt: "legacy activation" }),
          output: JSON.stringify({ job_id: "job_legacy", status: "running", transcript_ref: "job:job_legacy" }),
        })}
        turn={turn}
        live={false}
      />
    </>,
  );

  const rows = screen.getAllByTestId("subagent-row");
  expect(rows).toHaveLength(1);
  // The stable call cards; the activation-only one does not. The card is
  // headless - assert the kind, and that exactly one row (the stable one)
  // earned the open control.
  expect(rows[0]?.getAttribute("data-kind")).toBe("running");
  expect(screen.getAllByRole("button", { name: "Open conversation" })).toHaveLength(1);
});

test.each([
  {
    name: "malformed delegate arguments keep status without inventing an intent",
    id: "malformed_delegate",
    argumentsJSON: "{not-json",
    checkNoDelegateText: true,
  },
  {
    name: "blank delegate task keeps status without inventing an intent",
    id: "blank_delegate",
    argumentsJSON: JSON.stringify({ prompt: " \n\t " }),
  },
  {
    name: "non-string delegate task keeps status without inventing an intent",
    id: "non_string_delegate",
    argumentsJSON: JSON.stringify({ prompt: ["not", "text"] }),
  },
])("$name", ({ id, argumentsJSON, checkNoDelegateText }) => {
  seedCurrentDelegate("ref_current", "dlg_current", "completed");
  render(
    <ToolCallItem
      item={item({
        id,
        toolName: "delegate",
        argumentsJSON,
        output: JSON.stringify({ delegate_id: "dlg_current", status: "completed" }),
      })}
      turn={turn}
      sessionRef="ref_current"
      live={false}
    />,
  );
  expect(screen.queryByTestId("tool-row-intent")).toBeNull();
  expect(screen.queryByTestId("tool-row-summary")).toBeNull();
  expect(screen.getByTestId("tool-row-status")).toBeTruthy();
  if (checkNoDelegateText) expect(screen.queryByText("delegate")).toBeNull();
});

test("delegate tool rows use a single top-level disclosure trigger owned by ToolCallItem", () => {
  const { container } = render(
    <ToolCallItem
      item={item({
        toolName: "delegate",
        description: "Testing disclosure boundaries",
        argumentsJSON: JSON.stringify({ prompt: "Run tests" }),
      })}
      turn={turn}
      live={false}
    />,
  );
  // The disclosure trigger is a real button[aria-expanded] (ToolRow),
  // not a native <details>/<summary> - exactly one per tool call. A
  // summary-less delegate row has no summary line to disclose, so its one
  // top-level control is the body trigger; a second intent trigger would be a
  // duplicate control and chevron for the same body (#1253 review).
  const triggers = container.querySelectorAll('[data-testid="tool-row-body-trigger"][aria-expanded]');
  expect(triggers).toHaveLength(1);
  expect(container.querySelectorAll('[data-testid="tool-row-trigger"][aria-expanded]')).toHaveLength(0);
});

test("a live, unsettled delegate call renders a running/working status dot (never unknown)", () => {
  render(
    <ToolCallItem
      item={item({
        toolName: "delegate",
        description: "Delegated task is still live",
        argumentsJSON: JSON.stringify({ prompt: "Keep going" }),
      })}
      turn={turn}
      live={true}
    />,
  );
  expect(screen.getByRole("img", { name: "Working" })).toBeTruthy();
  expect(screen.queryByText("unknown")).toBeNull();
});

// --- two-level disclosure: summaryOpen defaults by verbosity level --------
// Task 5: ToolCallItem computes summaryOpen from summaryOpenByDefault(config)
// (tools level → true, chat level → false) and passes it to ToolRow, whose
// intent button toggles the summary line independently of the body chevron.
// Intent-less rows force summaryOpen=true (their only line is the summary).

// A render helper that wraps ToolCallItem in a TranscriptRenderProvider so the
// verbosity level's content vector drives summaryOpenByDefault(config).
function renderWithConfig(config: ReturnType<typeof makeTranscriptDisplayConfig>, toolItem: ItemModel) {
  return render(
    <TranscriptRenderProvider config={config} surface="readOnly" disclosureScope="test:summary">
      <ToolCallItem item={toolItem} turn={turn} live={false} />
    </TranscriptRenderProvider>,
  );
}

test.each([
  {
    name: "at the tools level an intent-bearing row defaults to L1 (summary visible)",
    id: "summary_tools",
    toolName: "tci_summary_tools",
    config: makeTranscriptDisplayConfig({ kind: "preset", level: "tools" }),
    description: "Running the test suite",
    intentVisible: true,
    summaryVisible: true,
    triggerExpanded: "true",
    expandBody: true,
  },
  {
    name: "at the chat level an intent-bearing row defaults summaryOpen=false (only intent visible)",
    id: "summary_chat",
    toolName: "tci_summary_chat",
    config: makeTranscriptDisplayConfig({ kind: "preset", level: "chat" }),
    description: "Running the test suite",
    intentVisible: true,
    summaryVisible: false,
    triggerExpanded: "false",
    expandBody: false,
  },
  {
    name: "an intent-less row at the chat level forces summaryOpen=true (summary visible)",
    id: "summary_no_intent",
    toolName: "tci_summary_no_intent",
    config: makeTranscriptDisplayConfig({ kind: "preset", level: "chat" }),
    description: undefined,
    intentVisible: false,
    summaryVisible: true,
    expandBody: false,
  },
  {
    name: "Custom with only calls shows a usable summary without its intent",
    id: "calls_only",
    toolName: "calls_only",
    config: makeTranscriptDisplayConfig({
      kind: "custom",
      toolIntent: false,
      toolCalls: true,
      reasoning: false,
      expandByDefault: false,
      thinkingOpenByDefault: false,
    }),
    description: "Checking the change",
    intentVisible: false,
    summaryVisible: true,
    openSummaryForBody: "body",
  },
])(
  "$name",
  ({
    id,
    toolName,
    config,
    description,
    intentVisible,
    summaryVisible,
    triggerExpanded,
    expandBody,
    openSummaryForBody,
  }) => {
    registerToolRenderer({ match: toolName, summary: () => "Ran tests", body: () => <div>body</div> });
    renderWithConfig(config, item({ id, toolName, description }));
    if (intentVisible) {
      expect(screen.getByTestId("tool-row-intent").textContent).toBe(description);
    } else {
      expect(screen.queryByTestId("tool-row-intent")).toBeNull();
      if (description) expect(screen.queryByText(description)).toBeNull();
    }
    if (summaryVisible) {
      expect(screen.getByTestId("tool-row-summary").textContent).toBe("Ran tests");
    } else {
      expect(screen.queryByTestId("tool-row-summary")).toBeNull();
    }
    if (triggerExpanded !== undefined) {
      expect(screen.getByTestId("tool-row-trigger").getAttribute("aria-expanded")).toBe(triggerExpanded);
    }
    if (expandBody) {
      const bodyTrigger = screen.getByTestId("tool-row-body-trigger");
      expect(bodyTrigger.getAttribute("aria-expanded")).toBe("false");
      fireEvent.click(bodyTrigger);
      expect(bodyTrigger.getAttribute("aria-expanded")).toBe("true");
      expect(screen.getByTestId("tool-call-body")).toBeTruthy();
    }
    if (openSummaryForBody) {
      fireEvent.click(screen.getByTestId("tool-row-trigger"));
      expect(screen.getByText(openSummaryForBody)).toBeTruthy();
    }
  },
);

test("a shell row swaps the summary for the placeholder when the body opens (tools level)", () => {
  const toolsConfig = makeTranscriptDisplayConfig({ kind: "preset", level: "tools" });
  renderWithConfig(
    toolsConfig,
    item({
      id: "summary_shell_swap",
      toolName: "shell",
      description: "Running a command",
      argumentsJSON: JSON.stringify({ command: "echo hi" }),
      output: "hi\n[exit 0]",
    }),
  );
  // At tools level, summaryOpen defaults true (L1): the summary is visible.
  expect(screen.getByTestId("tool-row-summary").textContent).toBe("Ran echo hi");

  // Expand the body via the body trigger (the .bodyTrigger chevron).
  // The summary line stays, its text swapped for the placeholder - the body
  // chevron keeps riding the summary line instead of lifting onto the
  // intent line.
  const bodyTrigger = screen.getByTestId("tool-row-body-trigger");
  fireEvent.click(bodyTrigger);
  expectPlaceholderSummary("echo hi");
  // The intent line stays.
  expect(screen.getByTestId("tool-row-intent").textContent).toBe("Running a command");
  // data-body-trigger-intent marks the intent-line chevron placement; the
  // summary line has the chevron, so the row must not carry it.
  expect(screen.getByTestId("tool-row").getAttribute("data-body-trigger-intent")).toBe(null);
});

test("defaults apply at each level; an explicit summary choice persists across level changes", () => {
  registerToolRenderer({ match: "tci_summary_switch", summary: () => "Ran tests", body: () => <div>body</div> });
  const chatConfig = makeTranscriptDisplayConfig({ kind: "preset", level: "chat" });
  const toolsConfig = makeTranscriptDisplayConfig({ kind: "preset", level: "tools" });
  const toolItem = item({
    id: "summary_switch",
    toolName: "tci_summary_switch",
    description: "Running the test suite",
  });

  // At chat level, summary defaults closed (L0): only intent visible.
  const { rerender } = renderWithConfig(chatConfig, toolItem);
  const trigger = screen.getByTestId("tool-row-trigger");
  expect(trigger.getAttribute("aria-expanded")).toBe("false");
  expect(screen.queryByTestId("tool-row-summary")).toBeNull();

  // Switch to tools level — no explicit choice yet, so the default applies:
  // summaryOpen defaults true (L1).
  rerender(
    <TranscriptRenderProvider config={toolsConfig} surface="readOnly" disclosureScope="test:summary">
      <ToolCallItem item={toolItem} turn={turn} live={false} />
    </TranscriptRenderProvider>,
  );
  expect(screen.getByTestId("tool-row-summary").textContent).toBe("Ran tests");
  const toolsTrigger = screen.getByTestId("tool-row-trigger");
  expect(toolsTrigger.getAttribute("aria-expanded")).toBe("true");
  // A body trigger now exists (twoLevel is always enabled).
  expect(screen.queryByTestId("tool-row-body-trigger")).not.toBeNull();

  // Explicitly close the summary at tools level (persist a false choice).
  fireEvent.click(toolsTrigger);
  expect(toolsTrigger.getAttribute("aria-expanded")).toBe("false");
  expect(screen.queryByTestId("tool-row-summary")).toBeNull();

  // Switch back to chat — the explicit close persists; summary stays closed.
  rerender(
    <TranscriptRenderProvider config={chatConfig} surface="readOnly" disclosureScope="test:summary">
      <ToolCallItem item={toolItem} turn={turn} live={false} />
    </TranscriptRenderProvider>,
  );
  expect(screen.queryByTestId("tool-row-summary")).toBeNull();
});

// --- a failed row follows the level's own summary/body defaults -------------
// A failed row follows the level's own defaults exactly like a clean row: at
// chat/intent it stays intent-only (summary line and body both closed), and the
// reader opens them. A failure does not force anything open.

test.each(["chat", "intent"] as const)(
  "a failed row at the %s level stays intent-only until the reader opens it",
  (level) => {
    const config = makeTranscriptDisplayConfig({ kind: "preset", level });
    renderWithConfig(
      config,
      item({
        id: `summary_fail_${level}`,
        toolName: "shell",
        description: "Checking for stray process records",
        argumentsJSON: JSON.stringify({ command: "git ls-tree -r --name-only HEAD" }),
        // A real failure: error text (not the exit alone, which is now the
        // inline mark's job, not a failure).
        error: "fatal: not a git repository",
        output: "fatal: not a git repository\n[exit 128]",
      }),
    );
    // No force-open: the row reads as its stated intent alone.
    expect(screen.getByTestId("tool-row-intent").textContent).toBe("Checking for stray process records");
    expect(screen.queryByTestId("tool-row-summary")).toBeNull();
    expect(screen.queryByTestId("tool-call-body")).toBeNull();
    // The failure is still marked.
    const row = screen.getByTestId("tool-call-item");
    expect(row.getAttribute("data-failed")).toBe("true");
    expect(screen.getByTestId("failure-glyph")).toBeTruthy();
    // The reader opens the summary line, then reaches the body.
    fireEvent.click(screen.getByTestId("tool-row-trigger"));
    expect(screen.getByTestId("tool-row-summary")).toBeTruthy();
  },
);

test("a failed row's summary line obeys the reader's explicit choice (no failure auto-open)", () => {
  const config = makeTranscriptDisplayConfig({ kind: "preset", level: "chat" });
  renderWithConfig(
    config,
    item({
      id: "summary_fail_collapse",
      toolName: "shell",
      description: "Running a failing command",
      argumentsJSON: JSON.stringify({ command: "false" }),
      output: "stdout\n[exit 1]",
    }),
  );
  // Chat level leaves the summary line closed; a failure does not force it open.
  expect(screen.queryByTestId("tool-row-summary")).toBeNull();

  // The reader opens it...
  fireEvent.click(screen.getByTestId("tool-row-trigger"));
  expect(screen.getByTestId("tool-row-summary")).toBeTruthy();
  expect(screen.getByTestId("tool-row-trigger").getAttribute("aria-expanded")).toBe("true");

  // ...and can close it again; the explicit choice wins.
  fireEvent.click(screen.getByTestId("tool-row-trigger"));
  expect(screen.queryByTestId("tool-row-summary")).toBeNull();
  expect(screen.getByTestId("tool-row-trigger").getAttribute("aria-expanded")).toBe("false");
});

test("a non-failure auto-expand (image read) at the chat level leaves the summary line closed", () => {
  const config = makeTranscriptDisplayConfig({ kind: "preset", level: "chat" });
  renderWithConfig(
    config,
    item({
      id: "summary_image_chat",
      toolName: "read_file",
      description: "Reading the screenshot",
      argumentsJSON: JSON.stringify({ file_path: "shot.png" }),
      output: "[image: PNG, 123 bytes, base64 data follows]",
      outputImages: [{ src: "shot.png" }],
    }),
  );
  // The picture's own auto-expand still opens the body...
  expect(screen.getByTestId("tool-row-body-trigger").getAttribute("aria-expanded")).toBe("true");
  expect(screen.getByTestId("tool-call-body")).toBeTruthy();
  // ...but the summary line still follows its level's own default, so an image
  // read at chat keeps the intent line alone (L0).
  expect(screen.queryByTestId("tool-row-summary")).toBeNull();
});

test("delegate rows from transcripts recorded before the prompt rename still show the brief", () => {
  render(
    <ToolCallItem
      item={item({
        id: "legacy_delegate",
        toolName: "delegate",
        argumentsJSON: JSON.stringify({ task: "Legacy brief from an older transcript" }),
      })}
      turn={turn}
      live={false}
    />,
  );
  expect(screen.getByTestId("tool-row-intent").textContent).toContain("Legacy brief");
});

test("a summary-only job_watch clear renders a non-expandable row (hasBody predicate)", () => {
  render(
    <ToolCallItem
      item={item({
        toolName: "job_watch",
        argumentsJSON: JSON.stringify({ operation: "clear", watch_id: "watch_short" }),
        raw: { watch_id: "watch_short", source: "", watching: false },
        output: "[watch_id watch_short cleared]",
      })}
      turn={turn}
      live={false}
    />,
  );
  expect(screen.queryByTestId("tool-row-body-trigger")).toBeNull();
});

// A summary-less delegate row stays single-level at every verbosity level
// (whether failed, with stated intent, or with prompt fallback): no empty
// summary line renders, and the body trigger rides the intent line.
const delegateSummarylessRows = [
  ...(["chat", "intent"] as const).map((level) => ({
    name: `a failed delegate row at the ${level} level renders no empty summary line (body trigger on the intent line)`,
    level,
    id: `delegate_fail_${level}`,
    description: "Delegating the flaky suite",
    error: "delegate activation failed",
    expectedIntent: "Delegating the flaky suite",
    checkBodyExpanded: true,
  })),
  ...(["tools", "activity", "full"] as const).map((level) => ({
    name: `a delegate row at the ${level} level renders no empty summary line (body trigger on the intent line)`,
    level,
    id: `delegate_summaryless_${level}`,
    description: "Delegating the flaky suite",
    error: undefined,
    expectedIntent: undefined,
    checkBodyExpanded: false,
  })),
  ...(["tools", "activity", "full"] as const).map((level) => ({
    name: `a prompt-fallback delegate row at the ${level} level renders no empty summary line`,
    level,
    id: `delegate_promptonly_${level}`,
    description: undefined,
    error: undefined,
    expectedIntent: "Run the flaky suite",
    checkBodyExpanded: false,
  })),
];

test.each(delegateSummarylessRows)("$name", ({ level, id, description, error, expectedIntent, checkBodyExpanded }) => {
  const config = makeTranscriptDisplayConfig({ kind: "preset", level });
  const { container } = renderWithConfig(
    config,
    item({
      id,
      toolName: "delegate",
      description,
      argumentsJSON: JSON.stringify({ prompt: "Run the flaky suite" }),
      error,
    }),
  );
  if (checkBodyExpanded) {
    expect(screen.getByTestId("tool-row-body-trigger").getAttribute("aria-expanded")).toBe("true");
    expect(screen.getByTestId("tool-call-body")).toBeTruthy();
  }
  expect(screen.queryByTestId("tool-row-summary")).toBeNull();
  expect(container.querySelector('[data-body-trigger="true"]')).toBeNull();
  expect(screen.getByTestId("tool-row").getAttribute("data-body-trigger-intent")).toBe("true");
  if (expectedIntent !== undefined) {
    expect(screen.getByTestId("tool-row-intent").textContent).toBe(expectedIntent);
  }
});

// The delegate row's ONE control is its body trigger: clicking it mounts and
// unmounts the card (there is no second intent trigger to divide the role).
test.each(["activity", "full"] as const)(
  "the delegate row's single body control mounts and unmounts the card at the %s level",
  (level) => {
    const config = makeTranscriptDisplayConfig({ kind: "preset", level });
    renderWithConfig(
      config,
      item({
        id: `delegate_single_control_${level}`,
        toolName: "delegate",
        description: "Delegating the flaky suite",
        argumentsJSON: JSON.stringify({ prompt: "Run the flaky suite" }),
      }),
    );
    expect(screen.queryByTestId("tool-row-trigger")).toBeNull();
    const control = screen.getByTestId("tool-row-body-trigger");
    // The delegate descriptor auto-expands, so the card starts open.
    expect(control.getAttribute("aria-expanded")).toBe("true");
    expect(screen.getByTestId("tool-call-body")).toBeTruthy();

    fireEvent.click(control);
    expect(control.getAttribute("aria-expanded")).toBe("false");
    expect(screen.queryByTestId("tool-call-body")).toBeNull();

    fireEvent.click(control);
    expect(control.getAttribute("aria-expanded")).toBe("true");
    expect(screen.getByTestId("tool-call-body")).toBeTruthy();
  },
);

// --- #1253 review: the subscriber-delegate row's sole body control carries
//     the visible intent's accessible name and the status association the
//     suppressed intent trigger used to provide.
test("a summary-less delegate row names its sole body control from the intent and describes its status", () => {
  seedCurrentDelegate("ref_current", "dlg_named", "running", undefined, {
    childSessionId: "sess_child",
    transcriptRef: "local:sess_child",
  });
  render(
    <ToolCallItem
      item={item({
        id: "delegate_named_control",
        toolName: "delegate",
        description: "Delegating the flaky suite",
        argumentsJSON: JSON.stringify({ prompt: "Run the flaky suite" }),
        output: JSON.stringify({ delegate_id: "dlg_named", status: "running", transcript_ref: "local:sess_child" }),
      })}
      turn={turn}
      sessionRef="ref_current"
      live={false}
    />,
  );

  // One control, named from the visible intent rather than the blanked summary
  // (which would reduce it to the bare "Tool call" fallback).
  const control = screen.getByTestId("tool-row-body-trigger");
  expect(screen.queryByTestId("tool-row-trigger")).toBeNull();
  expect(screen.getByRole("button", { name: "Delegating the flaky suite" })).toBe(control);
  // The status the suppressed intent trigger used to describe stays associated
  // with that one control.
  const status = screen.getByTestId("tool-row-status");
  expect(control.getAttribute("aria-describedby")).toBe(status.id);
});

// --- #1253 review: a collapsed two-level row names its intent and body
//     controls DISTINCTLY. The intent fallback on the body trigger belongs only
//     to the summary-less row whose intent control is suppressed; a row that
//     still has an intent disclosure must not hand the body trigger the same
//     accessible name, or a screen reader sees two adjacent, identically named
//     buttons that do different things.
test("a collapsed two-level row keeps distinct accessible names for its intent and body controls", () => {
  registerToolRenderer({ match: "tci_two_level_names", summary: () => "Ran the suite", body: () => <div>body</div> });
  const chatConfig = makeTranscriptDisplayConfig({ kind: "preset", level: "chat" });
  renderWithConfig(
    chatConfig,
    item({ id: "two_level_names", toolName: "tci_two_level_names", description: "Running the test suite" }),
  );

  // Chat level: the summary line is collapsed, so no body trigger is in flow.
  expect(screen.queryByTestId("tool-row-body-trigger")).toBeNull();

  // Reach the state where the body is expanded while the summary is hidden:
  // open the summary, expand the body, then collapse the summary again. The
  // body trigger now rides the intent line beside the intent disclosure.
  fireEvent.click(screen.getByTestId("tool-row-trigger"));
  fireEvent.click(screen.getByTestId("tool-row-body-trigger"));
  fireEvent.click(screen.getByTestId("tool-row-trigger"));

  const intentTrigger = screen.getByTestId("tool-row-trigger");
  const bodyTrigger = screen.getByTestId("tool-row-body-trigger");
  // The intent disclosure is content-named from the intent; exactly one button
  // carries that name.
  expect(intentTrigger.getAttribute("aria-label")).toBeNull();
  expect(screen.getAllByRole("button", { name: "Running the test suite" })).toHaveLength(1);
  // The body trigger keeps the bare fallback rather than duplicating it.
  expect(bodyTrigger.getAttribute("aria-label")).not.toBeNull();
  expect(bodyTrigger.getAttribute("aria-label")).not.toBe("Running the test suite");
});

// --- entity cards on ids in non-content summary fields ---------------------
//
// A tool summary is a plain string, but a job_/dlg_/watch_ id inside it names a
// real entity: the row renders it as the transcript's shared card trigger and
// never clips it (a clipped id with an ellipsis in it is not detectable as an
// id at all, so no card could attach). These drive the REAL descriptors
// through the real consumer.

const SUMMARY_WATCH = "watch_034KEfjYFbfoUaPeHJcLXY";

function summaryEntities() {
  const watchItem = {
    id: "watch-item",
    turnId: "turn_1",
    position: { entry: 1, item: 1 },
    type: "commandExecution" as const,
    text: "",
    toolName: "job_watch",
    argumentsJSON: JSON.stringify({ operation: "inspect", watch_id: SUMMARY_WATCH }),
    output: "",
    raw: { watch_id: SUMMARY_WATCH, watching: true, source: "job_x", condition: "output_match: ready", deliveries: 2 },
    status: "completed" as const,
  };
  return summaryEntityView([{ id: "turn_1", status: "completed", items: [watchItem] }]);
}

function renderSummaryWithEntities(toolItem: ItemModel) {
  return render(
    <TranscriptRenderProvider
      config={makeTranscriptDisplayConfig({ kind: "preset", level: "tools" })}
      surface="readOnly"
      disclosureScope="test:summary-entities"
      sessionRef="local:s"
      entities={summaryEntities()}
    >
      <ToolCallItem item={toolItem} turn={turn} live={false} />
    </TranscriptRenderProvider>,
  );
}

test.each([
  {
    name: "the job_status row renders its target id whole and as an entity card",
    overrides: {
      toolName: "job_status",
      argumentsJSON: JSON.stringify({ target: SUMMARY_ENTITY_JOB }),
      output: JSON.stringify({ id: SUMMARY_ENTITY_JOB, type: "shell", status: "running" }),
    },
    expectedSummary: `Checked ${SUMMARY_ENTITY_JOB} · running`,
    expectedId: SUMMARY_ENTITY_JOB,
  },
  {
    name: "the job_watch clear row renders its cleared watch id whole and as an entity card",
    overrides: {
      toolName: "job_watch",
      argumentsJSON: JSON.stringify({ operation: "clear", watch_id: SUMMARY_WATCH }),
      raw: { watch_id: SUMMARY_WATCH, watching: false },
      output: "",
    },
    expectedSummary: `Cleared ${SUMMARY_WATCH}`,
    expectedId: SUMMARY_WATCH,
  },
])("$name", ({ overrides, expectedSummary, expectedId }) => {
  renderSummaryWithEntities(item(overrides));
  const summary = screen.getByTestId("tool-row-summary");
  expect(summary.textContent).toBe(expectedSummary);
  expect(summary.textContent).not.toContain("…");
  expect(within(summary).getByTestId("entity-trigger").textContent).toBe(expectedId);
});

const foldedEvidenceCases = [
  { name: "compact_context", fixture: callsFixture },
  { name: "use_skill", fixture: callsFixture, target: (args: Record<string, string>) => args.skill_name! },
  {
    name: "memory_read",
    fixture: memoryCalls,
    target: (args: Record<string, string>) => `${args.scope}/${args.file_path}`,
  },
];

// A durable outline row keeps only its folded label. The compaction row must
// still offer a disclosure for the omitted result, and the skill and memory
// rows must still name their target, on a fresh cache reopen - offline and
// with a connected hub confirming the unchanged cut. The body stays out of
// the cache until the reader opens the disclosure.
test.each(
  foldedEvidenceCases.flatMap((evidence) =>
    (["full", "outline"] as const).map((itemsView) => ({ ...evidence, itemsView })),
  ),
)(
  "a $itemsView read keeps folded evidence for $name across a cold cache reopen",
  async ({ name, fixture, target, itemsView }) => {
    onTestFinished(() => setTranscriptCachePortForTests(undefined));
    const ref = `local:folded-${itemsView}-${name}`;
    const rows = (JSON.parse(fixture) as { items: ThreadItem[] }).items.filter(
      (entry) => entry.callId === `call_${name}`,
    );
    expect(rows).toHaveLength(2);
    const output = rows[1]!.output ?? "";
    // The Go outline thresholds keep a result under outlineCommandOutputLimit
    // (512) inline; memory_read's larger result is dropped from its wire row,
    // which records the original size.
    const outputBytes = new TextEncoder().encode(output).length;
    const row: ThreadItem = {
      ...rows[0]!,
      ...rows[1]!,
      transcriptKey: name,
      position: { entry: 1, item: 0 },
      version: 1,
      ...(itemsView === "outline"
        ? {
            // The Go outline producer's fallback label for an unhandled tool.
            outlineMeta: { summaryTarget: name },
            ...(outputBytes > 512 ? { output: "", bodyOmitted: true, bodyBytes: outputBytes } : {}),
          }
        : {}),
    };
    const { options, socket, client, renderRow, response, bodyRequests, readBodies } = await outlineDisclosureFixture(
      { ref, key: name, row },
      itemsView,
    );
    expect((await readBodies()).size).toBe(0);
    closeOutlineSession(ref);
    for (const cachedClient of [undefined, client] as const) {
      setTranscriptCachePortForTests(new IndexedDBTranscriptCachePort(options));
      const cached = await openCachedOutline(cachedClient, ref);
      if (!cached?.model || !cached.session) throw new Error("missing cached outline");
      if (cachedClient) {
        const confirmed = await commitOutlineRead({
          client,
          ref,
          model: cached.model,
          fence: cached.fence,
          cachedKey: cached.session.cacheKey,
          heldSnapshotLength: cached.heldSnapshot!.length,
          response: {
            ...response,
            thread: wireThread(ref, { turns: [] }),
            deltaOnly: true,
            changes: { items: [], turns: [] },
          },
        });
        expect(confirmed?.outcome).toBe("applied");
      }
      const view = renderRow(cached.model, cached.session.hydrator);
      if (target) {
        const args = JSON.parse(rows[0]!.argumentsJson!) as Record<string, string>;
        expect(screen.getByTestId("tool-row-summary").textContent).toContain(target(args));
      } else {
        const trigger = view.container.querySelector<HTMLButtonElement>("button[aria-expanded]");
        expect(trigger).not.toBeNull();
        if (cachedClient) {
          expect(bodyRequests()).toHaveLength(0);
          fireEvent.click(trigger!);
          await waitFor(() => expect(bodyRequests()).toHaveLength(1));
          await act(async () =>
            socket.receive({
              id: bodyRequests()[0].id,
              result: { items: [{ ...row, bodyOmitted: false, argumentsJson: rows[0]!.argumentsJson, output }] },
            }),
          );
          await waitFor(() => expect(screen.getByTestId("tool-call-body").textContent).toContain(output));
          expect(bodyRequests()).toHaveLength(1);
        }
      }
      view.unmount();
      closeOutlineSession(ref);
    }
  },
);

test.each([
  ["write_file", "Write"],
  ["read_file", "Read"],
  ["edit_file", "Edit"],
])("a pending %s names the request without claiming a result or offering its file", (toolName, action) => {
  const source = seedSourceThread("ref_a", "/home/proj");
  const call = item({ toolName, status: "inProgress", argumentsJSON: JSON.stringify({ file_path: "review.md" }) });
  renderTools(<ToolCallItem item={call} turn={{ ...turn, items: [call] }} live sessionRef="ref_a" />, source);
  expect(screen.getByTestId("tool-row-summary").textContent).toBe(`${action} requested · review.md`);
  expect(screen.queryByRole("button", { name: /open beside/i })).toBeNull();
});

test("a structured denial is neutral and distinct from an ordinary failure and a successful retry", () => {
  const source = seedSourceThread("ref_a", "/home/proj");
  const call = item({
    toolName: "write_file",
    description: "Saving review notes",
    status: "failed",
    error: "blocked",
    position: { entry: 5, item: 1 },
    completedAtEntry: 7,
    argumentsJSON: JSON.stringify({ file_path: "review.md" }),
  });
  const decision = item({
    type: "systemMessage",
    id: "approval",
    position: { entry: 6, item: 0 },
    eventKind: "approval_decision",
    raw: { approvalDecision: { approved: false, tool: "write_file", deniedPath: "/home/proj/review.md" } },
  });
  const relative = { ...call, argumentsJSON: JSON.stringify({ file_path: "../proj//./review.md" }) };
  renderTools(
    <ToolCallItem item={relative} turn={{ ...turn, items: [relative, decision] }} live={false} sessionRef="ref_a" />,
    source,
  );
  expect(screen.getByRole("button", { name: "Denied Saving review notes" })).toBeTruthy();
  cleanup();
  const retry = {
    ...call,
    id: "retry",
    position: { entry: 8, item: 1 },
    completedAtEntry: 9,
    status: "completed",
    error: undefined,
  };
  const recorded = { ...turn, items: [call, decision, retry] };
  renderTools(<ToolCallItem item={call} turn={recorded} live={false} sessionRef="ref_a" />, source);
  const row = screen.getByTestId("tool-call-item");
  expect(row.hasAttribute("data-failed")).toBe(false);
  expect(row.hasAttribute("data-attention")).toBe(false);
  expect(screen.getByRole("button", { name: "Denied Saving review notes" })).toBeTruthy();
  expect(screen.getByRole("button", { name: "Write denied · review.md" })).toBeTruthy();
  expect(screen.queryByRole("button", { name: /open beside/i })).toBeNull();
  cleanup();
  renderTools(<ToolCallItem item={retry} turn={recorded} live={false} sessionRef="ref_a" />, source);
  expect(screen.getByTestId("tool-row-summary").textContent).toBe("Wrote review.md");
  expect(screen.getByRole("button", { name: /open beside/i })).toBeTruthy();
  cleanup();
  const other = { ...call, argumentsJSON: JSON.stringify({ file_path: "other.md" }) };
  renderTools(
    <ToolCallItem item={other} turn={{ ...turn, items: [other, decision] }} live={false} sessionRef="ref_a" />,
    source,
  );
  expect(screen.getByTestId("tool-call-item").getAttribute("data-failed")).toBe("true");
  expect(screen.getByTestId("tool-row-summary").textContent).not.toContain("Wrote");
  expect(screen.queryByRole("button", { name: /open beside/i })).toBeNull();
  cleanup();
  const edit = { ...call, toolName: "edit_file", error: "old_string not found in review.md" };
  renderTools(<ToolCallItem item={edit} turn={{ ...turn, items: [edit] }} live={false} sessionRef="ref_a" />, source);
  expect(screen.getByTestId("tool-call-item").getAttribute("data-failed")).toBe("true");
  expect(screen.getByTestId("tool-row-summary").textContent).toBe("Edit attempt · review.md");
  expect(screen.getByRole("button", { name: /open beside/i })).toBeTruthy();
});

test.each([
  ["inProgress", "Patch requested"],
  ["failed", "Patch attempt"],
])("a %s patch keeps its targets in the summary without opening a file", (status, label) => {
  const source = seedSourceThread("ref_a", "/home/proj");
  const patch = "*** Begin Patch\n*** Add File: a.md\n+one\n*** Delete File: b.md\n*** End Patch";
  const call = item({ toolName: "apply_patch", status, argumentsJSON: JSON.stringify({ patch }) });
  renderTools(
    <ToolCallItem item={call} turn={{ ...turn, items: [call] }} live={status === "inProgress"} sessionRef="ref_a" />,
    source,
  );
  expect(screen.getByTestId("tool-row-summary").textContent).toBe(`${label} · a.md, b.md`);
  expect(screen.queryByRole("button", { name: /open beside/i })).toBeNull();
});

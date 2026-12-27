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
import { ToolCallItem } from "./ToolCallItem";
import itemStyles from "./toolcallitem.module.css";
import { registerToolRenderer, type ToolRendererDescriptor, type ToolRenderProps } from "./toolRenderers";
import { ignoringTurn, itemRendererFor } from "./types";
import "./tools/shellTool"; // registers the real "shell" descriptor (its exitCode() feeds the inline exit mark)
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
import { resetThreadsStoreForTests, threadsStore } from "../../../stores/threads";
import { seedCurrentDelegate } from "./tools/currentDelegate.testFixture";
import { resetSubagentModuleStoreForTests } from "./tools/subagentModuleStore";
import { textAround } from "./transcriptTestUtils";

// The expand/collapse state now lives in the shared disclosureStore keyed by
// item.id (yt2q), so it MUST be reset between tests - every test's default
// item id is "item_1", so a prior test's toggle would otherwise leak in.
afterEach(() => {
  cleanup();
  resetDisclosureStoreForTests();
  resetSubagentModuleStoreForTests();
  resetThreadsStoreForTests();
  resetWorkspaceStoreForTests();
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

test('self-registers under the wire\'s tool-call item type ("commandExecution")', () => {
  expect(itemRendererFor("commandExecution")).toBe(ToolCallItem);
});

test("is memoized ignoring turn identity - a fresh turn object on every streaming delta must not re-render an unrelated settled tool call", () => {
  expect(ToolCallItem.$$typeof).toBe(Symbol.for("react.memo"));
  expect((ToolCallItem as unknown as { compare: unknown }).compare).toBe(ignoringTurn);
});

test("renders the resolved descriptor's summary", () => {
  registerToolRenderer({ match: "tci_tool_a", summary: () => "did a thing" });
  render(<ToolCallItem item={item({ toolName: "tci_tool_a" })} turn={turn} live={false} />);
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
test("falls back to the default descriptor (raw output body) for an unregistered tool name", () => {
  const args = JSON.stringify({ kind: "mcp", id: 7 });
  render(
    <ToolCallItem
      item={item({ toolName: "tci_unregistered", argumentsJSON: args, output: "raw bytes here" })}
      turn={turn}
      live={false}
    />,
  );
  expect(screen.getByText("Used tci unregistered")).toBeTruthy(); // the tool in words, never its raw name
  // At activity level the body auto-expands (expandByDefault=true).
  const body = screen.getByTestId("tool-call-body");
  const blocks = body.querySelectorAll("pre > code");
  expect(blocks).toHaveLength(2);
  expect(blocks[0]?.textContent).toBe(JSON.stringify(JSON.parse(args), null, 2));
  expect(blocks[1]?.textContent).toBe("raw bytes here");
});

test("the default descriptor keeps both arguments and output visible for a settled unregistered tool", () => {
  const args = '{"width":375,"options":{"mobile":true}}';
  render(
    <ToolCallItem
      item={item({ toolName: "tci_default_coexist", argumentsJSON: args, output: "downloaded 128 bytes" })}
      turn={turn}
      live={false}
    />,
  );
  // At activity level the body auto-expands (expandByDefault=true).

  const body = screen.getByTestId("tool-call-body");
  const argsBlock = within(body).getByRole("region", { name: "Tool call arguments" });
  expect(argsBlock).toBeTruthy();
  expect(argsBlock.textContent).toBe(`{\n  "width": 375,\n  "options": {\n    "mobile": true\n  }\n}`);
  expect(within(body).getByText("downloaded 128 bytes")).toBeTruthy();
});

test("the default descriptor keeps both arguments and error text visible for a settled unregistered tool", () => {
  const args = '{"width":375,"options":{"mobile":true}}';
  render(
    <ToolCallItem
      item={item({ toolName: "tci_default_error", argumentsJSON: args, error: "permission denied by sandbox" })}
      turn={turn}
      live={false}
    />,
  );

  const details = screen.getByTestId("tool-call-item");
  expect(rowIsOpen(details)).toBe(true);
  const body = screen.getByTestId("tool-call-body");
  expect(within(body).getByRole("region", { name: "Tool call arguments" })).toBeTruthy();
  expect(within(body).getByText("permission denied by sandbox")).toBeTruthy();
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
  render(<ToolCallItem item={item({ toolName: "tci_live_echo" })} turn={turn} live={true} />);
  // At activity level the body auto-expands (expandByDefault=true).
  expect(screen.getByTestId("live-echo").textContent).toBe("true");
});

test("dedicated renderers do not get MCP argument blocks", () => {
  registerToolRenderer({
    match: "tci_no_mcp_args",
    summary: () => "s",
    body: ({ item }) => <div data-testid="dedicated-body">{item.output}</div>,
  });
  render(
    <ToolCallItem
      item={item({ toolName: "tci_no_mcp_args", argumentsJSON: '{"width":375}', output: "body output" })}
      turn={turn}
      live={false}
    />,
  );
  // At activity level the body auto-expands (expandByDefault=true).
  const body = screen.getByTestId("tool-call-body");
  expect(within(body).queryByRole("region", { name: "Tool call arguments" })).toBeNull();
  expect(screen.getByTestId("dedicated-body").textContent).toBe("body output");
});

// kata 0pzz: a descriptor's body needs the enclosing session's ref to build
// a durable "return to parent" link (the subagent-transcript body is the
// first consumer - see subagentModule.tsx's openTranscript). Mirrors the
// live-echo test above: ToolCallItem must forward its own sessionRef prop
// straight through to Body, exactly like it already does for `item`/`live`.
test("passes sessionRef through to the descriptor's body component", () => {
  function SessionRefEcho({ sessionRef }: ToolRenderProps) {
    return <span data-testid="session-ref-echo">{sessionRef ?? "(none)"}</span>;
  }
  registerToolRenderer({ match: "tci_session_ref_echo", summary: () => "s", body: SessionRefEcho });
  render(
    <ToolCallItem
      item={item({ toolName: "tci_session_ref_echo" })}
      turn={turn}
      live={false}
      sessionRef="ref_parent_1"
    />,
  );
  // At activity level the body auto-expands (expandByDefault=true).
  expect(screen.getByTestId("session-ref-echo").textContent).toBe("ref_parent_1");
});

test("sessionRef is undefined at the descriptor's body when ToolCallItem itself has none", () => {
  function SessionRefEcho({ sessionRef }: ToolRenderProps) {
    return <span data-testid="session-ref-echo-2">{sessionRef ?? "(none)"}</span>;
  }
  registerToolRenderer({ match: "tci_session_ref_echo_2", summary: () => "s", body: SessionRefEcho });
  render(<ToolCallItem item={item({ toolName: "tci_session_ref_echo_2" })} turn={turn} live={false} />);
  // At activity level the body auto-expands (expandByDefault=true).
  expect(screen.getByTestId("session-ref-echo-2").textContent).toBe("(none)");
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

test("a descriptor whose suppress returns true renders nothing at all", () => {
  registerToolRenderer({ match: "tci_suppress", summary: () => "s", body: () => <div>b</div>, suppress: () => true });
  render(<ToolCallItem item={item({ toolName: "tci_suppress" })} turn={turn} live={false} />);
  expect(screen.queryByTestId("tool-call-item")).toBe(null);
});

test("suppress returning false renders the row normally", () => {
  registerToolRenderer({
    match: "tci_unsuppress",
    summary: () => "kept",
    body: () => <div>b</div>,
    suppress: () => false,
  });
  render(<ToolCallItem item={item({ toolName: "tci_unsuppress" })} turn={turn} live={false} />);
  expect(screen.getByTestId("tool-call-item")).toBeTruthy();
  expect(screen.getByText("kept")).toBeTruthy();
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

// yt2q: the open/closed state lives in the shared disclosureStore keyed by
// item.id, so an expanded tool row survives the VirtualList/dockview remount
// that would reset a component-local useState.
test("an expanded tool row stays expanded across an unmount+remount with the same item id (store-backed)", () => {
  registerToolRenderer({ match: "tci_remount", summary: () => "s", body: () => <div>body text</div> });
  const toolItem = item({ id: "item_remount_1", toolName: "tci_remount" });
  // At activity level the body auto-expands; use tools level to test the
  // store-backed expanded state.
  const { unmount } = renderTools(<ToolCallItem item={toolItem} turn={turn} live={false} />);
  toggleRow(screen.getByTestId("tool-call-item"));
  expect(rowIsOpen(screen.getByTestId("tool-call-item"))).toBe(true);

  unmount();
  renderTools(<ToolCallItem item={toolItem} turn={turn} live={false} />);
  // Still open after the remount - the state came from the store, not useState.
  expect(rowIsOpen(screen.getByTestId("tool-call-item"))).toBe(true);
});

test("the same tool item id has independent disclosure state in different sessions", () => {
  registerToolRenderer({ match: "tci_session_isolation", summary: () => "s", body: () => <div>body text</div> });
  const shared = item({ id: "same_item", toolName: "tci_session_isolation" });
  // At activity level the body auto-expands; use tools level (expandByDefault=false)
  // to test independent disclosure state (both start collapsed). Do NOT set a
  // custom disclosureScope so disclosureScopeForSession creates per-session scopes.
  const toolsConfigScoped = makeTranscriptDisplayConfig({ kind: "preset", level: "tools" });
  render(
    <TranscriptRenderProvider config={toolsConfigScoped} surface="readOnly">
      <ToolCallItem item={shared} turn={turn} live={false} sessionRef="session_a" />
      <ToolCallItem item={shared} turn={turn} live={false} sessionRef="session_b" />
    </TranscriptRenderProvider>,
  );

  const rows = screen.getAllByTestId("tool-call-item");
  expect(rows).toHaveLength(2);
  expect(rowIsOpen(rows[0]!)).toBe(false);
  expect(rowIsOpen(rows[1]!)).toBe(false);

  toggleRow(rows[0]!);
  expect(rowIsOpen(rows[0]!)).toBe(true);
  expect(rowIsOpen(rows[1]!)).toBe(false);
});

test("shell: a nonzero exit alone is NOT failed - it shows the inline exit mark and stays collapsed", () => {
  const output = "stdout\n[exit 1]";
  renderTools(
    <ToolCallItem
      item={item({ toolName: "shell", argumentsJSON: JSON.stringify({ command: "false" }), output })}
      turn={turn}
      live={false}
    />,
  );
  const details = screen.getByTestId("tool-call-item");
  expect(details.getAttribute("data-failed")).toBe(null);
  expect(screen.queryByTestId("failure-glyph")).toBe(null);
  // The mark is the small attention cross (data-tone), not a danger-toned or
  // oversized failure glyph.
  const mark = screen.getByTestId("tool-row-exit");
  const icon = mark.querySelector("svg");
  expect(icon?.getAttribute("data-tone")).toBe("attention");
  expect(icon?.getAttribute("width")).toBe("11");
  expect(rowIsOpen(details)).toBe(false);
});

test("shell: a clean exit does not auto-expand", () => {
  const output = "stdout\n[exit 0]";
  // At activity level the body auto-expands; use tools level (expandByDefault=false)
  // to verify a clean exit does not auto-expand.
  renderTools(
    <ToolCallItem
      item={item({ toolName: "shell", argumentsJSON: JSON.stringify({ command: "true" }), output })}
      turn={turn}
      live={false}
    />,
  );
  const details = screen.getByTestId("tool-call-item");
  expect(rowIsOpen(details)).toBe(false);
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

test("a tool call's outputImages render as gallery thumbnails", () => {
  registerToolRenderer({ match: "tci_images", summary: () => "s", body: () => <div>body</div> });
  render(
    <ToolCallItem
      item={item({ toolName: "tci_images", outputImages: [{ src: "a" }, { src: "b" }] })}
      turn={turn}
      live={false}
    />,
  );
  // At activity level the body auto-expands (expandByDefault=true).
  expect(screen.getAllByTestId("image-gallery-thumb")).toHaveLength(2);
});

test("a read_file image read renders its output image at the large (up-to-600px) size, not a 96px thumbnail", () => {
  render(
    <ToolCallItem
      item={item({
        toolName: "read_file",
        argumentsJSON: JSON.stringify({ file_path: "shot.png" }),
        output: "[image: png, 3 bytes, base64 data follows]",
        outputImages: [{ src: "/doc/image?session=s&path=shot.png", name: "shot.png" }],
      })}
      turn={turn}
      live={false}
    />,
  );
  // An image read auto-expands (the picture is the call's whole output), so
  // the gallery is already mounted - no expandRow() toggle needed.
  // The large variant reserves no fixed 96px box (ImageGallery.test.tsx).
  const img = screen.getByTestId("image-gallery-thumb").querySelector("img")!;
  expect(img.hasAttribute("width")).toBe(false);
});

test("other tools' outputImages keep the default 96px thumbnail size", () => {
  registerToolRenderer({ match: "tci_images_default_size", summary: () => "s", body: () => <div>body</div> });
  render(
    <ToolCallItem
      item={item({ toolName: "tci_images_default_size", outputImages: [{ src: "a" }] })}
      turn={turn}
      live={false}
    />,
  );
  // At activity level the body auto-expands (expandByDefault=true).
  const img = screen.getByTestId("image-gallery-thumb").querySelector("img")!;
  expect(img.getAttribute("width")).toBe("96");
});

test("an empty outputImages array renders no gallery thumbnails", () => {
  registerToolRenderer({ match: "tci_no_images", summary: () => "s", body: () => <div>body</div> });
  render(<ToolCallItem item={item({ toolName: "tci_no_images", outputImages: [] })} turn={turn} live={false} />);
  expect(screen.queryAllByTestId("image-gallery-thumb")).toHaveLength(0);
});

test("outputImages render even for a body-less descriptor (the row still becomes expandable)", () => {
  registerToolRenderer({ match: "tci_images_no_body", summary: () => "s" });
  render(
    <ToolCallItem
      item={item({ toolName: "tci_images_no_body", outputImages: [{ src: "a" }] })}
      turn={turn}
      live={false}
    />,
  );
  // At activity level the body auto-expands (expandByDefault=true).
  expect(screen.getAllByTestId("image-gallery-thumb")).toHaveLength(1);
});

// --- ItemModel.error rendering: a failed/denied tool call surfaces its
// error text and earns a failure marker (parity-m4 §11:261 "only failure
// earns the eye"). It does not force-expand; the reader opens the row to read
// the error. Keyed off item.error PRESENCE as primary (present on old-daemon
// reloads whose status is still "completed"), with the honest status:"failed"
// as corroboration (appwire_projection.go:438 SettledToolStatus). ----------

test("a settled tool call carrying item.error surfaces the error text", () => {
  registerToolRenderer({ match: "tci_err_text", summary: () => "s" });
  render(
    <ToolCallItem
      item={item({ toolName: "tci_err_text", error: "permission denied by sandbox" })}
      turn={turn}
      live={false}
    />,
  );
  expect(screen.getByText("permission denied by sandbox")).toBeTruthy();
});

test("an errored tool row at tools level stays collapsed, then opens on the reader's click (no failure auto-open)", () => {
  registerToolRenderer({ match: "tci_err_expand", summary: () => "s", body: () => <div>body text</div> });
  renderTools(<ToolCallItem item={item({ toolName: "tci_err_expand", error: "boom" })} turn={turn} live={false} />);
  const details = screen.getByTestId("tool-call-item");
  expect(details.getAttribute("data-failed")).toBe("true");
  expect(screen.getByTestId("failure-glyph")).toBeTruthy();
  expect(rowIsOpen(details)).toBe(false);
  expandRow();
  expect(rowIsOpen(details)).toBe(true);
});

test("a descriptor's summary stays the row's only hover-visible text - no row-level native title", () => {
  registerToolRenderer({ match: "tci_detail", summary: () => "Ran false" });
  render(<ToolCallItem item={item({ toolName: "tci_detail" })} turn={turn} live={false} />);
  expect(screen.getByTestId("tool-row").getAttribute("title")).toBe(null);
  expect(screen.getByTestId("tool-row-summary").textContent).toBe("Ran false");
});

test("a body-less errored row is still an expandable disclosure, collapsed until the reader opens it to read the error", () => {
  registerToolRenderer({ match: "tci_err_no_body", summary: () => "s" });
  renderTools(<ToolCallItem item={item({ toolName: "tci_err_no_body", error: "denied" })} turn={turn} live={false} />);
  const details = screen.getByTestId("tool-call-item");
  expect(rowIsOpen(details)).toBe(false);
  expect(screen.queryByText("denied")).toBeNull();
  expandRow();
  expect(rowIsOpen(details)).toBe(true);
  expect(screen.getByText("denied")).toBeTruthy();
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

test("an expanded row of a descriptor WITHOUT summaryWhenExpanded keeps its summary", () => {
  registerToolRenderer({
    match: "tci_keep_summary",
    summary: () => "did a thing",
    body: () => <div>body text</div>,
    autoExpand: () => true,
  });
  render(<ToolCallItem item={item({ toolName: "tci_keep_summary" })} turn={turn} live={false} />);
  expect(rowIsOpen(screen.getByTestId("tool-call-item"))).toBe(true);
  expect(screen.getByTestId("tool-row-summary").textContent).toBe("did a thing");
});

test("a function-form summaryWhenExpanded derives its swap text from the item", () => {
  // The task card's expanded line recaps THIS call's change, so the swap
  // text must be derivable per item, the way summary() itself is - the
  // static string form still serves a descriptor whose placeholder is fixed
  // (shell's "Ran a shell command").
  registerToolRenderer({
    match: "tci_summary_fn",
    summary: () => "did a thing",
    summaryWhenExpanded: (item) => `did a thing to ${item.id}`,
    body: () => <div>body text</div>,
    autoExpand: () => true,
  });
  render(<ToolCallItem item={item({ toolName: "tci_summary_fn" })} turn={turn} live={false} />);
  expect(rowIsOpen(screen.getByTestId("tool-call-item"))).toBe(true);
  expect(screen.getByTestId("tool-row-summary").textContent).toBe("did a thing to item_1");
});

test("a foldByDefault descriptor settles folded even at activity level, and opens on click", () => {
  // Activity (the app's default level) force-expands every body through the
  // config default, so a card whose collapsed line already carries the news -
  // the task card - needs a per-descriptor opt-out to land as one quiet
  // line. The reader's own toggle still opens it, and it still wins afterward
  // (the shared disclosure store), exactly like any other row.
  registerToolRenderer({
    match: "tci_fold_by_default",
    summary: () => "the news",
    foldByDefault: true,
    body: () => <div>body text</div>,
  });
  render(<ToolCallItem item={item({ toolName: "tci_fold_by_default" })} turn={turn} live={false} />);
  expect(rowIsOpen(screen.getByTestId("tool-call-item"))).toBe(false);
  expect(screen.queryByTestId("tool-call-body")).toBeNull();
  expandRow();
  expect(screen.getByTestId("tool-call-body").textContent).toBe("body text");
  expect(rowIsOpen(screen.getByTestId("tool-call-item"))).toBe(true);
});

test("foldByDefault still settles closed when the descriptor also sets autoExpand", () => {
  // The two flags answer different questions: foldByDefault is the posture
  // claim ("the collapsed line carries the news"), autoExpand the
  // settle-moment nudge. The posture claim wins - a descriptor setting
  // both must land folded, or "the fallback stays closed at every level"
  // has an exception and the quiet-line contract is half-true.
  registerToolRenderer({
    match: "tci_fold_auto",
    summary: () => "the news",
    foldByDefault: true,
    autoExpand: () => true,
    body: () => <div>body text</div>,
  });
  render(<ToolCallItem item={item({ toolName: "tci_fold_auto" })} turn={turn} live={false} />);
  expect(rowIsOpen(screen.getByTestId("tool-call-item"))).toBe(false);
  expect(screen.queryByTestId("tool-call-body")).toBeNull();
});

test("an errored tool row stays folded under a foldByDefault descriptor (the reader opens it to read the error)", () => {
  // foldByDefault's quiet-line posture holds for a failure too: the glyph and
  // data-attention carry the news, and the body opens only on the reader's own
  // toggle - a failure is attribution, not an auto-open.
  registerToolRenderer({
    match: "tci_fold_fail",
    summary: () => "the news",
    foldByDefault: true,
    body: () => <div>body text</div>,
  });
  render(
    <ToolCallItem item={item({ toolName: "tci_fold_fail", error: "task 9 not found" })} turn={turn} live={false} />,
  );
  const row = screen.getByTestId("tool-call-item");
  expect(rowIsOpen(row)).toBe(false);
  expect(row.getAttribute("data-failed")).toBe("true");
  expandRow();
  expect(screen.getByText("task 9 not found")).toBeTruthy();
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

test("a foldByDefault descriptor stays folded under the full preset's open baseline, and still opens on click", () => {
  // Full is the strongest force-open the app has: entering the level
  // establishes an open disclosure baseline for the whole scope, and only an
  // explicit store entry outranks a baseline. foldByDefault is the
  // descriptor's claim that its collapsed line already carries the news, so
  // its posture must hold there too - settled folded, with the reader's own
  // click still winning (the explicit entry beats everything).
  registerToolRenderer({
    match: "tci_fold_full",
    summary: () => "the news",
    foldByDefault: true,
    body: () => <div>body text</div>,
  });
  renderAtLevel(
    makeTranscriptDisplayConfig({ kind: "preset", level: "full" }),
    "tci_fold_full_scope",
    <ToolCallItem item={item({ toolName: "tci_fold_full" })} turn={turn} live={false} />,
  );
  expect(rowIsOpen(screen.getByTestId("tool-call-item"))).toBe(false);
  expect(screen.queryByTestId("tool-call-body")).toBeNull();
  expandRow();
  expect(screen.getByTestId("tool-call-body").textContent).toBe("body text");
  expect(rowIsOpen(screen.getByTestId("tool-call-item"))).toBe(true);
});

test('old-daemon reload: error present but status still "completed" is treated as failed (error presence is primary)', () => {
  registerToolRenderer({ match: "tci_old_daemon", summary: () => "s" });
  render(
    <ToolCallItem
      item={item({ toolName: "tci_old_daemon", error: "old daemon denial", status: "completed" })}
      turn={turn}
      live={false}
    />,
  );
  expect(screen.getByTestId("tool-call-item").getAttribute("data-failed")).toBe("true");
  expect(screen.getByText("old daemon denial")).toBeTruthy();
});

test("a whitespace-only error renders no error block at all", () => {
  registerToolRenderer({ match: "tci_blank_err_body", summary: () => "s", body: () => <div>b</div> });
  render(<ToolCallItem item={item({ toolName: "tci_blank_err_body", error: "  \n " })} turn={turn} live={false} />);
  const body = screen.getByTestId("tool-call-body");
  expect(body.querySelector(`.${itemStyles.error}`)).toBeNull();
});

type FailureExitMarkRow = [
  name: string,
  descriptor: ToolRendererDescriptor,
  overrides: Partial<ItemModel>,
  renderRow: (node: ReactElement) => unknown,
  failed: "true" | null,
  failureGlyph: boolean,
  exitMark: boolean,
  exitTone: "attention" | null,
  open: boolean,
];

const failureExitMarkRows: FailureExitMarkRow[] = [
  [
    "an errored tool row earns a failure marker in its summary",
    { match: "tci_err_glyph", summary: () => "did a thing" },
    { toolName: "tci_err_glyph", error: "nope" },
    render,
    "true",
    true,
    false,
    null,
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
    null,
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
    false,
    null,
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
    null,
    false,
  ],
  [
    "an interrupted tool call is a failure, exactly as the transcript projector classifies it",
    { match: "tci_interrupted", summary: () => "s", body: () => <div>b</div> },
    { toolName: "tci_interrupted", status: "interrupted" },
    render,
    "true",
    true,
    false,
    null,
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
    null,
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
    "attention",
    true,
  ],
  [
    "an error text still fails a call with a nonzero exit, and the row shows no exit mark",
    { match: "tci_exit_err", summary: () => "s", body: () => <div>b</div> },
    { toolName: "tci_exit_err", error: "boom", exitCode: 3 },
    render,
    "true",
    true,
    false,
    null,
    true,
  ],
  [
    "a zero exit gets no exit mark",
    { match: "tci_exit_zero", summary: () => "s", body: () => <div>b</div> },
    { toolName: "tci_exit_zero", exitCode: 0 },
    render,
    null,
    false,
    false,
    null,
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
    null,
    false,
  ],
];

test.each(failureExitMarkRows)(
  "%s",
  (_name, descriptor, overrides, renderRow, failed, failureGlyph, exitMark, exitTone, open) => {
    registerToolRenderer(descriptor);
    renderRow(<ToolCallItem item={item(overrides)} turn={turn} live={false} />);
    const row = screen.getByTestId("tool-call-item");
    expect(row.getAttribute("data-failed")).toBe(failed);
    expect(screen.queryByTestId("failure-glyph") !== null).toBe(failureGlyph);
    expect(screen.queryByTestId("tool-row-exit") !== null).toBe(exitMark);
    expect(screen.queryByTestId("tool-row-exit")?.querySelector("svg")?.getAttribute("data-tone") ?? null).toBe(
      exitTone,
    );
    expect(rowIsOpen(row)).toBe(open);
  },
);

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

type OpenBesideRefusalRow = [name: string, mount: () => void, trailingWrapper: boolean];

const openBesideRefusalRows: OpenBesideRefusalRow[] = [
  [
    "a read_file card outside the session cwd renders no Open beside control or trailing-anchor wrapper",
    () =>
      mountOpenBesideRefusal(
        "test:open-beside-outside",
        item({ toolName: "read_file", argumentsJSON: JSON.stringify({ file_path: "/etc/passwd" }) }),
      ),
    false,
  ],
  [
    "an outlined write_file truncated arguments row whose arguments name no file shows no Open beside control",
    () =>
      mountOpenBesideRefusal(
        "test:open-beside-outlined-no-path:write_file truncated arguments",
        outlinedItem("write_file truncated arguments"),
      ),
    false,
  ],
  [
    "an outlined write_file stripped truncated arguments row whose arguments name no file shows no Open beside control",
    () =>
      mountOpenBesideRefusal(
        "test:open-beside-outlined-no-path:write_file stripped truncated arguments",
        outlinedItem("write_file stripped truncated arguments"),
      ),
    false,
  ],
  [
    "a write_file card outside every served root shows no Open beside control",
    () =>
      mountOpenBesideRefusal(
        "test:open-beside-write-unserved",
        item({
          toolName: "write_file",
          argumentsJSON: JSON.stringify({ file_path: "/etc/passwd", content: "no" }),
          output: "wrote 2 bytes to /etc/passwd",
          status: "completed",
        }),
        {
          artifactsDir: openBesideArtifactsDir,
          scratchDir: "/tmp/evener-1000/scratch/s1/s1",
        },
      ),
    false,
  ],
  [
    "a read_file card with no session ref shows no Open beside control",
    () => {
      const source = seedSourceThread("ref_a", "/home/proj");
      const context = createTranscriptRenderContext({
        config: makeTranscriptDisplayConfig({ kind: "preset", level: "activity" }),
        surface: "readOnly",
        thread: source.thread,
        sourcePaneId: source.sourcePaneId,
      });
      render(
        <TranscriptRenderProvider value={context}>
          <ToolCallItem
            item={item({ toolName: "read_file", argumentsJSON: JSON.stringify({ file_path: "/home/proj/a.ts" }) })}
            turn={turn}
            live={false}
            thread={source.thread}
            renderContext={context}
          />
        </TranscriptRenderProvider>,
      );
    },
    false,
  ],
  [
    "a read_file card with no owning source pane shows no Open beside control",
    () => {
      const thread = seedThreadCwd("ref_a", "/home/proj");
      const context = createTranscriptRenderContext({
        config: makeTranscriptDisplayConfig({ kind: "preset", level: "activity" }),
        surface: "readOnly",
        thread,
      });
      render(
        <TranscriptRenderProvider value={context}>
          <ToolCallItem
            item={item({ toolName: "read_file", argumentsJSON: JSON.stringify({ file_path: "/home/proj/a.ts" }) })}
            turn={turn}
            live={false}
            sessionRef="ref_a"
            thread={thread}
            renderContext={context}
          />
        </TranscriptRenderProvider>,
      );
    },
    true,
  ],
  [
    "a grep card (a directory/pattern tool, not a single file) shows no Open beside control",
    () =>
      mountOpenBesideRefusal(
        "test:open-beside-grep",
        item({ toolName: "grep", argumentsJSON: JSON.stringify({ pattern: "foo", path: "/home/proj/src" }) }),
      ),
    false,
  ],
];

test.each(openBesideRefusalRows)("%s", (_name, mount, trailingWrapper) => {
  mount();
  expect(screen.queryByRole("button", { name: /open beside/i })).toBe(null);
  expect(screen.queryByTestId("tool-row-trailing") !== null).toBe(trailingWrapper);
});

test("a read_file card in the session cwd shows an Open beside control that opens the doc pane", () => {
  resetThreadsStoreForTests();
  const source = seedSourceThread("ref_a", "/home/proj");
  renderAtLevel(
    makeTranscriptDisplayConfig({ kind: "preset", level: "activity" }),
    "test:open-beside-file",
    <ToolCallItem
      item={item({ toolName: "read_file", argumentsJSON: JSON.stringify({ file_path: "/home/proj/src/a.ts" }) })}
      turn={turn}
      live={false}
      sessionRef="ref_a"
    />,
    source,
  );
  fireEvent.click(screen.getByRole("button", { name: /open beside/i }));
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

test("a read_file card OUTSIDE the session cwd shows no Open beside control", () => {
  resetThreadsStoreForTests();
  const source = seedSourceThread("ref_a", "/home/proj");
  renderAtLevel(
    makeTranscriptDisplayConfig({ kind: "preset", level: "activity" }),
    "test:open-beside-outside",
    <ToolCallItem
      item={item({ toolName: "read_file", argumentsJSON: JSON.stringify({ file_path: "/etc/passwd" }) })}
      turn={turn}
      live={false}
      sessionRef="ref_a"
    />,
    source,
  );
  expect(screen.queryByRole("button", { name: /open beside/i })).toBe(null);
});

test.each(["write_file truncated arguments", "write_file stripped truncated arguments"])(
  "an outlined %s row whose arguments name no file shows no Open beside control",
  (prefix) => {
    resetThreadsStoreForTests();
    const source = seedSourceThread("ref_a", "/home/proj");
    renderAtLevel(
      makeTranscriptDisplayConfig({ kind: "preset", level: "activity" }),
      `test:open-beside-outlined-no-path:${prefix}`,
      <ToolCallItem item={outlinedItem(prefix)} turn={turn} live={false} sessionRef="ref_a" />,
      source,
    );
    expect(screen.queryByRole("button", { name: /open beside/i })).toBe(null);
    expect(screen.queryByTestId("tool-row-trailing")).toBe(null);
  },
);

test("an outlined write_file whose stripped path is the tool name opens that file", () => {
  resetThreadsStoreForTests();
  const source = seedSourceThread("ref_a", "/home/proj");
  renderAtLevel(
    makeTranscriptDisplayConfig({ kind: "preset", level: "activity" }),
    "test:open-beside-outlined-tool-named-file",
    <ToolCallItem
      item={outlinedItem("write_file stripped named write_file")}
      turn={turn}
      live={false}
      sessionRef="ref_a"
    />,
    source,
  );
  fireEvent.click(screen.getByRole("button", { name: /open beside/i }));
  expectOpenedDocument(
    source.sourcePaneId,
    { session: "ref_a", path: "write_file", kind: "file" },
    {
      path: "write_file",
      cwd: "/home/proj",
      readTarget: "/home/proj/write_file",
      provenance: "relative",
    },
  );
});

test("a write_file card outside the cwd opens its scratch file beside, not a workspace twin", () => {
  resetThreadsStoreForTests();
  const scratchDir = "/private/var/folders/evener-501/scratch/sess/sess";
  const source = seedSourceThread("ref_a", "/home/proj", { scratchDir });
  renderAtLevel(
    makeTranscriptDisplayConfig({ kind: "preset", level: "activity" }),
    "test:open-beside-write-scratch",
    <ToolCallItem
      item={item({
        toolName: "write_file",
        argumentsJSON: JSON.stringify({
          file_path: `${scratchDir}/report.md`,
          content: "# Written in scratch\n",
        }),
        output: `wrote 21 bytes to ${scratchDir}/report.md`,
        status: "completed",
      })}
      turn={turn}
      live={false}
      sessionRef="ref_a"
    />,
    source,
  );
  fireEvent.click(screen.getByRole("button", { name: /open beside/i }));
  expectOpenedDocument(
    source.sourcePaneId,
    {
      session: "ref_a",
      path: "report.md",
      root: "scratch",
      scratchTarget: `${scratchDir}/report.md`,
      kind: "file",
    },
    {
      path: "report.md",
      cwd: scratchDir,
      readTarget: `${scratchDir}/report.md`,
      provenance: "absolute",
      root: "scratch",
    },
  );
});

test("a write_file card outside every served root shows no Open beside control", () => {
  resetThreadsStoreForTests();
  const source = seedSourceThread("ref_a", "/home/proj", {
    artifactsDir: "/state/p/sessions/s1/artifacts",
    scratchDir: "/tmp/evener-1000/scratch/s1/s1",
  });
  renderAtLevel(
    makeTranscriptDisplayConfig({ kind: "preset", level: "activity" }),
    "test:open-beside-write-unserved",
    <ToolCallItem
      item={item({
        toolName: "write_file",
        argumentsJSON: JSON.stringify({ file_path: "/etc/passwd", content: "no" }),
        output: "wrote 2 bytes to /etc/passwd",
        status: "completed",
      })}
      turn={turn}
      live={false}
      sessionRef="ref_a"
    />,
    source,
  );
  expect(screen.queryByRole("button", { name: /open beside/i })).toBe(null);
  expect(screen.queryByTestId("tool-row-trailing")).toBe(null);
});

test("a read_file card outside the session cwd renders no trailing-anchor wrapper", () => {
  resetThreadsStoreForTests();
  const source = seedSourceThread("ref_a", "/home/proj");
  renderAtLevel(
    makeTranscriptDisplayConfig({ kind: "preset", level: "activity" }),
    "test:open-beside-outside-wrapper",
    <ToolCallItem
      item={item({ toolName: "read_file", argumentsJSON: JSON.stringify({ file_path: "/etc/passwd" }) })}
      turn={turn}
      live={false}
      sessionRef="ref_a"
    />,
    source,
  );
  expect(screen.queryByTestId("tool-row-trailing")).toBe(null);
});

test("a read_file card with no session ref shows no Open beside control", () => {
  resetThreadsStoreForTests();
  const source = seedSourceThread("ref_a", "/home/proj");
  const context = createTranscriptRenderContext({
    config: makeTranscriptDisplayConfig({ kind: "preset", level: "activity" }),
    surface: "readOnly",
    thread: source.thread,
    sourcePaneId: source.sourcePaneId,
  });
  render(
    <TranscriptRenderProvider value={context}>
      <ToolCallItem
        item={item({ toolName: "read_file", argumentsJSON: JSON.stringify({ file_path: "/home/proj/a.ts" }) })}
        turn={turn}
        live={false}
        thread={source.thread}
        renderContext={context}
      />
    </TranscriptRenderProvider>,
  );
  expect(screen.queryByRole("button", { name: /open beside/i })).toBe(null);
});

test("a urls_add file link inside the session's artifacts opens beside", () => {
  resetThreadsStoreForTests();
  const artifactsDir = "/state/p/sessions/s1/artifacts";
  const source = seedSourceThread("ref_a", "/home/proj", { artifactsDir });
  renderAtLevel(
    makeTranscriptDisplayConfig({ kind: "preset", level: "full" }),
    "test:urls-add-artifacts",
    <ToolCallItem
      item={item({
        toolName: "urls_add",
        argumentsJSON: JSON.stringify({ url: `file://${artifactsDir}/reports/audit.md` }),
        status: "completed",
      })}
      turn={turn}
      live={false}
      sessionRef="ref_a"
    />,
    source,
  );
  fireEvent.click(screen.getByRole("button", { name: /open beside/i }));
  expectOpenedDocument(
    source.sourcePaneId,
    {
      session: "ref_a",
      path: "reports/audit.md",
      root: "artifacts",
      artifactTarget: `${artifactsDir}/reports/audit.md`,
      kind: "file",
    },
    {
      path: "reports/audit.md",
      cwd: artifactsDir,
      readTarget: `${artifactsDir}/reports/audit.md`,
      provenance: "absolute",
      root: "artifacts",
    },
  );
});

test("a read_file card with no owning source pane shows no Open beside control", () => {
  resetThreadsStoreForTests();
  const thread = seedThreadCwd("ref_a", "/home/proj");
  const context = createTranscriptRenderContext({
    config: makeTranscriptDisplayConfig({ kind: "preset", level: "activity" }),
    surface: "readOnly",
    thread,
  });
  render(
    <TranscriptRenderProvider value={context}>
      <ToolCallItem
        item={item({ toolName: "read_file", argumentsJSON: JSON.stringify({ file_path: "/home/proj/a.ts" }) })}
        turn={turn}
        live={false}
        sessionRef="ref_a"
        thread={thread}
        renderContext={context}
      />
    </TranscriptRenderProvider>,
  );
  expect(screen.queryByRole("button", { name: /open beside/i })).toBe(null);
});

test("a grep card (a directory/pattern tool, not a single file) shows no Open beside control", () => {
  resetThreadsStoreForTests();
  const source = seedSourceThread("ref_a", "/home/proj");
  renderAtLevel(
    makeTranscriptDisplayConfig({ kind: "preset", level: "activity" }),
    "test:open-beside-grep",
    <ToolCallItem
      item={item({ toolName: "grep", argumentsJSON: JSON.stringify({ pattern: "foo", path: "/home/proj/src" }) })}
      turn={turn}
      live={false}
      sessionRef="ref_a"
    />,
    source,
  );
  expect(screen.queryByRole("button", { name: /open beside/i })).toBe(null);
});

test("clicking Open beside does not toggle the row open (the summary's own toggle is not fired)", () => {
  resetThreadsStoreForTests();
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
  fireEvent.click(screen.getByRole("button", { name: /open beside/i }));
  expect(rowIsOpen(details)).toBe(false); // still collapsed - the open-beside click did not toggle it
  expectOpenedDocument(
    source.sourcePaneId,
    { session: "ref_a", path: "a.ts", kind: "file" },
    { path: "a.ts", cwd: "/home/proj", readTarget: "/home/proj/a.ts", provenance: "absolute" },
  );
});

test("a read_file card on an image file opens beside as an image (DECISION C: kind:image)", () => {
  resetThreadsStoreForTests();
  const source = seedSourceThread("ref_a", "/home/proj");
  renderAtLevel(
    makeTranscriptDisplayConfig({ kind: "preset", level: "activity" }),
    "test:open-beside-image",
    <ToolCallItem
      item={item({ toolName: "read_file", argumentsJSON: JSON.stringify({ file_path: "/home/proj/assets/logo.png" }) })}
      turn={turn}
      live={false}
      sessionRef="ref_a"
    />,
    source,
  );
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

// read_file's openBesideInline: the summary quotes the path verbatim between
// the verb and the line range, so the control rides INLINE between the file
// name and the range it opens - not off at the end of the line.
test("a read_file card's Open beside control rides inline between the file name and the line range", () => {
  resetThreadsStoreForTests();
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
  const meta = screen.getByTestId("tool-row-summary-meta");
  expect(meta.textContent).toBe(" · lines 1-3");
  // The control precedes the line-range meta and follows the path text.
  expect(button.compareDocumentPosition(meta) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  const head = screen.getByTestId("tool-row-summary-head");
  const tail = screen.getByTestId("tool-row-summary-tail");
  // The truncation cut may land inside the path, so the path's visible text
  // is head+tail together - and the control sits right after it.
  expect((head.textContent ?? "") + (tail.textContent ?? "")).toBe("Read /home/proj/src/widgets/sheet/sheet.test.tsx");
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

test("an intent-bearing read_file row at intent level withholds Open beside", () => {
  resetThreadsStoreForTests();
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
  resetThreadsStoreForTests();
  const source = seedSourceThread("ref_a", "/home/proj");
  renderTools(<ToolCallItem item={intentReadFileRow} turn={turn} live={false} sessionRef="ref_a" />, source);
  expect(screen.getByTestId("tool-row-summary").textContent).toContain("Read /home/proj/src/a.ts");
  const trailing = screen.getByTestId("tool-row-trailing");
  const button = screen.getByRole("button", { name: /open beside/i });
  expect(trailing.contains(button)).toBe(true);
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
  resetThreadsStoreForTests();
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
  resetThreadsStoreForTests();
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

test("delegate_send suppresses Open control for self and foreign-hub peer sessions while keeping same-hub peers and delegates", () => {
  const cases: { name: string; to: string; raw?: Record<string, unknown>; sessionRef: string; expectOpen: boolean }[] =
    [
      { name: "same-hub peer via local", to: "local:peer", sessionRef: "hub_a:me", expectOpen: true },
      { name: "same-hub peer explicit", to: "hub_a:peer", sessionRef: "hub_a:me", expectOpen: true },
      { name: "self peer local", to: "local:me", sessionRef: "local:me", expectOpen: false },
      { name: "self peer qualified", to: "local:me", sessionRef: "hub_a:me", expectOpen: false },
      { name: "self peer explicit", to: "hub_a:me", sessionRef: "hub_a:me", expectOpen: false },
      { name: "foreign hub peer", to: "hub_b:peer", sessionRef: "hub_a:me", expectOpen: false },
      { name: "local session foreign peer", to: "hub_b:peer", sessionRef: "local:me", expectOpen: true },
      {
        name: "delegate child target stays navigable",
        to: "dlg_abc123",
        raw: { action: "steered", running_in_background: true, transcript_ref: "local:child1" },
        sessionRef: "hub_a:me",
        expectOpen: true,
      },
    ];
  for (const tc of cases) {
    renderTools(
      <ToolCallItem
        item={item({
          toolName: "delegate_send",
          argumentsJSON: JSON.stringify({ to: tc.to, message: "ping" }),
          raw: tc.raw,
        })}
        turn={turn}
        live={false}
        sessionRef={tc.sessionRef}
      />,
    );
    const trailing = screen.queryByTestId("tool-row-trailing");
    expect(trailing !== null, tc.name).toBe(tc.expectOpen);
    cleanup();
  }
});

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

test("malformed delegate arguments keep status without inventing an intent", () => {
  seedCurrentDelegate("ref_current", "dlg_current", "completed");
  render(
    <ToolCallItem
      item={item({
        id: "malformed_delegate",
        toolName: "delegate",
        argumentsJSON: "{not-json",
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
  expect(screen.queryByText("delegate")).toBeNull();
});

test("blank and non-string delegate tasks keep status without inventing an intent", () => {
  seedCurrentDelegate("ref_current", "dlg_current", "completed");
  const blank = item({
    id: "blank_delegate",
    toolName: "delegate",
    argumentsJSON: JSON.stringify({ prompt: " \n\t " }),
    output: JSON.stringify({ delegate_id: "dlg_current", status: "completed" }),
  });
  const nonString = item({
    id: "non_string_delegate",
    toolName: "delegate",
    argumentsJSON: JSON.stringify({ prompt: ["not", "text"] }),
    output: JSON.stringify({ delegate_id: "dlg_current", status: "completed" }),
  });
  render(
    <>
      <ToolCallItem item={blank} sessionRef="ref_current" turn={turn} live={false} />
      <ToolCallItem item={nonString} sessionRef="ref_current" turn={turn} live={false} />
    </>,
  );

  expect(screen.queryAllByTestId("tool-row-intent")).toHaveLength(0);
  expect(screen.queryAllByTestId("tool-row-summary")).toHaveLength(0);
  expect(screen.getAllByTestId("tool-row-status")).toHaveLength(2);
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

test("at the tools level an intent-bearing row defaults to L1 (summary visible)", () => {
  registerToolRenderer({ match: "tci_summary_tools", summary: () => "Ran tests", body: () => <div>body</div> });
  const toolsConfig = makeTranscriptDisplayConfig({ kind: "preset", level: "tools" });
  renderWithConfig(
    toolsConfig,
    item({ id: "summary_tools", toolName: "tci_summary_tools", description: "Running the test suite" }),
  );
  // At tools level, summaryOpen defaults true (L1): intent + summary visible.
  expect(screen.getByTestId("tool-row-intent").textContent).toBe("Running the test suite");
  expect(screen.getByTestId("tool-row-summary").textContent).toBe("Ran tests");
  // The intent trigger controls the summary: aria-expanded=true (open).
  const trigger = screen.getByTestId("tool-row-trigger");
  expect(trigger.getAttribute("aria-expanded")).toBe("true");
  // A separate body trigger controls the body (expanded), collapsed by default.
  const bodyTrigger = screen.getByTestId("tool-row-body-trigger");
  expect(bodyTrigger.getAttribute("aria-expanded")).toBe("false");
  // Clicking the body trigger opens the body (L2).
  fireEvent.click(bodyTrigger);
  expect(bodyTrigger.getAttribute("aria-expanded")).toBe("true");
  expect(screen.getByTestId("tool-call-body")).toBeTruthy();
});

test("at the chat level an intent-bearing row defaults summaryOpen=false (only intent visible)", () => {
  registerToolRenderer({ match: "tci_summary_chat", summary: () => "Ran tests", body: () => <div>body</div> });
  const chatConfig = makeTranscriptDisplayConfig({ kind: "preset", level: "chat" });
  renderWithConfig(
    chatConfig,
    item({ id: "summary_chat", toolName: "tci_summary_chat", description: "Running the test suite" }),
  );
  // summaryOpen=false → only the intent line is visible, summary hidden.
  expect(screen.getByTestId("tool-row-intent").textContent).toBe("Running the test suite");
  expect(screen.queryByTestId("tool-row-summary")).toBeNull();
  const trigger = screen.getByTestId("tool-row-trigger");
  expect(trigger.getAttribute("aria-expanded")).toBe("false");
});

test("an intent-less row at the chat level forces summaryOpen=true (summary visible)", () => {
  registerToolRenderer({ match: "tci_summary_no_intent", summary: () => "Ran tests", body: () => <div>body</div> });
  const chatConfig = makeTranscriptDisplayConfig({ kind: "preset", level: "chat" });
  renderWithConfig(chatConfig, item({ id: "summary_no_intent", toolName: "tci_summary_no_intent" }));
  // No description → no intent line; the summary is the row's only line and
  // must be visible regardless of the verbosity level.
  expect(screen.queryByTestId("tool-row-intent")).toBeNull();
  expect(screen.getByTestId("tool-row-summary").textContent).toBe("Ran tests");
});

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

// --- #1173: a summary-less intent-bearing row stays single-level on failure ---
// A delegate row deliberately renders no summary text (subagentModule owns its
// presentation), so the disclosure must never carry an empty summary line open.
// The body disclosure chevron stays on the intent line
// (data-body-trigger-intent), exactly as it does for a clean delegate row.
test.each(["chat", "intent"] as const)(
  "a failed delegate row at the %s level renders no empty summary line (body trigger on the intent line)",
  (level) => {
    const config = makeTranscriptDisplayConfig({ kind: "preset", level });
    const { container } = renderWithConfig(
      config,
      item({
        id: `delegate_fail_${level}`,
        toolName: "delegate",
        description: "Delegating the flaky suite",
        argumentsJSON: JSON.stringify({ prompt: "Run the flaky suite" }),
        error: "delegate activation failed",
      }),
    );
    // The body opens through the delegate descriptor's own autoExpand.
    expect(screen.getByTestId("tool-row-body-trigger").getAttribute("aria-expanded")).toBe("true");
    expect(screen.getByTestId("tool-call-body")).toBeTruthy();
    // No summary text exists for a delegate row, so no summary line (empty or
    // otherwise) renders and no summary-open region is forced.
    expect(screen.queryByTestId("tool-row-summary")).toBeNull();
    expect(container.querySelector('[data-body-trigger="true"]')).toBeNull();
    // The body trigger rides the intent line instead.
    expect(screen.getByTestId("tool-row").getAttribute("data-body-trigger-intent")).toBe("true");
    expect(screen.getByTestId("tool-row-intent").textContent).toBe("Delegating the flaky suite");
  },
);

// --- #1253: the same summary-less delegate row stays single-level at every
//     level whose content vector defaults the summary line open (tools and up),
//     whether its intent is stated or derived from the prompt/task fallback.
test.each(["tools", "activity", "full"] as const)(
  "a delegate row at the %s level renders no empty summary line (body trigger on the intent line)",
  (level) => {
    const config = makeTranscriptDisplayConfig({ kind: "preset", level });
    const { container } = renderWithConfig(
      config,
      item({
        id: `delegate_summaryless_${level}`,
        toolName: "delegate",
        description: "Delegating the flaky suite",
        argumentsJSON: JSON.stringify({ prompt: "Run the flaky suite" }),
      }),
    );
    // A delegate row renders no summary text, so no summary-open region (empty
    // or otherwise) may be mounted at any verbosity level.
    expect(screen.queryByTestId("tool-row-summary")).toBeNull();
    expect(container.querySelector('[data-body-trigger="true"]')).toBeNull();
    // The body trigger rides the intent line instead.
    expect(screen.getByTestId("tool-row").getAttribute("data-body-trigger-intent")).toBe("true");
  },
);

test.each(["tools", "activity", "full"] as const)(
  "a prompt-fallback delegate row at the %s level renders no empty summary line",
  (level) => {
    const config = makeTranscriptDisplayConfig({ kind: "preset", level });
    const { container } = renderWithConfig(
      config,
      item({
        id: `delegate_promptonly_${level}`,
        toolName: "delegate",
        // No description: the intent is derived from the prompt fallback, so
        // the raw statedIntent is absent while the row still has an intent.
        argumentsJSON: JSON.stringify({ prompt: "Run the flaky suite" }),
      }),
    );
    expect(screen.getByTestId("tool-row-intent").textContent).toBe("Run the flaky suite");
    expect(screen.queryByTestId("tool-row-summary")).toBeNull();
    expect(container.querySelector('[data-body-trigger="true"]')).toBeNull();
    expect(screen.getByTestId("tool-row").getAttribute("data-body-trigger-intent")).toBe("true");
  },
);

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

test("the job_status row renders its target id whole and as an entity card", () => {
  const output = JSON.stringify({ id: SUMMARY_ENTITY_JOB, type: "shell", status: "running" });
  renderSummaryWithEntities(
    item({ toolName: "job_status", argumentsJSON: JSON.stringify({ target: SUMMARY_ENTITY_JOB }), output }),
  );
  const summary = screen.getByTestId("tool-row-summary");
  expect(summary.textContent).toBe(`Checked ${SUMMARY_ENTITY_JOB} · running`);
  expect(summary.textContent).not.toContain("…");
  expect(within(summary).getByTestId("entity-trigger").textContent).toBe(SUMMARY_ENTITY_JOB);
});

test("the job_watch clear row renders its cleared watch id whole and as an entity card", () => {
  renderSummaryWithEntities(
    item({
      toolName: "job_watch",
      argumentsJSON: JSON.stringify({ operation: "clear", watch_id: SUMMARY_WATCH }),
      raw: { watch_id: SUMMARY_WATCH, watching: false },
      output: "",
    }),
  );
  const summary = screen.getByTestId("tool-row-summary");
  expect(summary.textContent).toBe(`Cleared ${SUMMARY_WATCH}`);
  expect(summary.textContent).not.toContain("…");
  expect(within(summary).getByTestId("entity-trigger").textContent).toBe(SUMMARY_WATCH);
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

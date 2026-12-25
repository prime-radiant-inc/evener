import type { ItemModel, ThreadItem, ThreadModel, TranscriptDisplayConfigV1 } from "@evener/appwire-client";
import { makeTranscriptDisplayConfig, markItemTextOmitted } from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { createRef } from "react";
import { afterEach, expect, test, vi } from "vitest";
import { BODY_HYDRATOR_RETRY_MAX_MS, BodyHydrator } from "../../../stores/bodyHydrator";
import type { VirtualListHandle } from "../../../widgets";
import { resetDisclosureStoreForTests } from "../../../widgets/disclosure/disclosureStore";
import { TranscriptBody } from "./TranscriptBody";
import { installTranscriptGeometry } from "./transcriptReadingGeometryTestUtils";

function preset(level: "chat" | "intent" | "tools" | "activity" | "full"): TranscriptDisplayConfigV1 {
  return makeTranscriptDisplayConfig({ kind: "preset", level });
}

function outlinedItem(overrides: Partial<ItemModel> = {}): ItemModel {
  return {
    id: "item_1",
    turnId: "turn_1",
    type: "agentMessage",
    text: "",
    transcriptKey: "tk_1",
    position: { entry: 1, item: 0 },
    version: 2,
    bodyOmitted: true,
    ...overrides,
  } as ItemModel;
}

function threadOf(items: ItemModel[]): ThreadModel {
  return {
    ref: "preview:hydration",
    threadId: "thread_hydration",
    name: "Hydration",
    status: { type: "idle" },
    modelProvider: "anthropic",
    model: "claude",
    askPending: false,
    pendingEscalations: [],
    turns: [{ id: "turn_1", status: "completed", items }],
  } as unknown as ThreadModel;
}

function wireBody(item: ItemModel, text: string): ThreadItem {
  return {
    id: item.id,
    turnId: item.turnId,
    type: item.type,
    toolName: item.toolName,
    argumentsJson: '{"command":"echo hydrated"}',
    output: text,
    text,
    transcriptKey: item.transcriptKey,
    position: item.position,
    version: item.version,
    status: "completed",
  } as ThreadItem;
}

afterEach(() => {
  cleanup();
  resetDisclosureStoreForTests();
});

test("a resident body update refreshes the message without scanning the list", async ({ onTestFinished }) => {
  const geometry = installTranscriptGeometry(() => ({ width: 500, viewportHeight: 300, rowHeights: [100, 0] }));
  const hydrator = new BodyHydrator({
    client: new FakeClient("ready"),
    incarnation: "inc_1",
    threadId: "thread_hydration",
  });
  onTestFinished(() => {
    hydrator.close();
    geometry.restore();
  });
  const item = outlinedItem();
  const body = { ...item, text: "BODY_1", bodyOmitted: false };
  hydrator.remember([body]);
  const listRef = createRef<VirtualListHandle>();
  render(
    <TranscriptBody
      model={threadOf([item])}
      config={preset("tools")}
      surface="live"
      disclosureScope="scope"
      listRef={listRef}
      hydrator={hydrator}
    />,
  );
  await act(async () => geometry.notify());
  const sizer = listRef.current?.getScrollElement()?.firstElementChild;
  if (!sizer) throw new Error("Expected a mounted transcript");
  expect(sizer.textContent).toContain(body.text);
  const scans = vi.spyOn(sizer, "getBoundingClientRect");
  onTestFinished(() => scans.mockRestore());
  act(() => hydrator.remember([{ ...body, id: "other", transcriptKey: "tk_other" }]));
  expect.soft(scans.mock.calls.length, "outside the reader").toBe(0);
  scans.mockClear();
  const replacement = { ...body, text: "BODY_2", version: 3 };
  act(() => hydrator.remember([replacement]));
  expect(sizer.textContent).toContain(replacement.text);
  expect(scans.mock.calls.length).toBe(0);
});

test("hydrates oversized disclosure-less messages inside the visible window and skips collapsed tool rows", async () => {
  const external = installTranscriptGeometry(() => ({ width: 500, viewportHeight: 300, rowHeights: [800, 120] }));
  try {
    const fake = new FakeClient("ready");
    const positions: unknown[] = [];
    fake.on("evener/thread/history/items/fetch", (params) => {
      positions.push(...params.positions);
      return { items: params.positions.map((position) => wireBody(outlinedItem({ position }), "HYDRATED")) };
    });
    const hydrator = new BodyHydrator({
      client: fake,
      incarnation: "inc_1",
      threadId: "thread_hydration",
      ref: "preview:hydration",
    });
    const message = outlinedItem({ text: "PREVIEW" });
    const collapsedTool = outlinedItem({
      id: "tool_1",
      transcriptKey: "tk_tool",
      position: { entry: 2, item: 0 },
      type: "commandExecution",
      toolName: "shell",
      argumentsJSON: undefined,
      output: "",
    });
    const listRef = createRef<VirtualListHandle>();
    render(
      <TranscriptBody
        model={threadOf([message, collapsedTool])}
        config={preset("tools")}
        surface="live"
        disclosureScope="scope"
        listRef={listRef}
        hydrator={hydrator}
      />,
    );
    await act(async () => external.notify());
    await waitFor(() => expect(positions).toEqual([{ entry: 1, item: 0 }]));
    expect(await screen.findByText("HYDRATED")).toBeTruthy();
  } finally {
    external.restore();
  }
});

test("hydrates a layout-restored message that records its omitted text client-side", async () => {
  const external = installTranscriptGeometry(() => ({ width: 500, viewportHeight: 300, rowHeights: [800] }));
  try {
    const fake = new FakeClient("ready");
    const positions: unknown[] = [];
    fake.on("evener/thread/history/items/fetch", (params) => {
      positions.push(...params.positions);
      return { items: params.positions.map((position) => wireBody(outlinedItem({ position }), "HYDRATED")) };
    });
    const hydrator = new BodyHydrator({
      client: fake,
      incarnation: "inc_1",
      threadId: "thread_hydration",
      ref: "preview:hydration",
    });
    const message = markItemTextOmitted(outlinedItem({ type: "userMessage", text: "" }));
    delete (message as { bodyOmitted?: boolean }).bodyOmitted;
    const listRef = createRef<VirtualListHandle>();
    render(
      <TranscriptBody
        model={threadOf([message])}
        config={preset("tools")}
        surface="live"
        disclosureScope="scope"
        listRef={listRef}
        hydrator={hydrator}
      />,
    );
    await act(async () => external.notify());
    await waitFor(() => expect(positions).toEqual([{ entry: 1, item: 0 }]));
    expect(await screen.findByText("HYDRATED")).toBeTruthy();
  } finally {
    external.restore();
  }
});

test("opening an omitted disclosure hydrates immediately and shows the house skeleton until the body arrives", async () => {
  const user = userEvent.setup();
  let resolveFetch: ((value: { items: ThreadItem[] }) => void) | undefined;
  const fake = new FakeClient("ready");
  fake.on(
    "evener/thread/history/items/fetch",
    () =>
      new Promise((resolve) => {
        resolveFetch = resolve as (value: { items: ThreadItem[] }) => void;
      }),
  );
  const hydrator = new BodyHydrator({ client: fake, incarnation: "inc_1", threadId: "thread_hydration" });
  const tool = outlinedItem({
    id: "tool_1",
    transcriptKey: "tk_tool",
    position: { entry: 1, item: 0 },
    type: "commandExecution",
    toolName: "shell",
    argumentsJSON: undefined,
    output: "",
  });

  render(
    <TranscriptBody
      model={threadOf([tool])}
      config={preset("tools")}
      surface="preview"
      disclosureScope="scope"
      hydrator={hydrator}
    />,
  );

  await user.click(screen.getByTestId("tool-row-trigger"));
  expect(screen.getByTestId("tool-body-hydrating")).toBeTruthy();

  await act(async () => {
    resolveFetch?.({ items: [wireBody(tool, "HYDRATED OUTPUT")] });
  });
  expect(await screen.findByText("HYDRATED OUTPUT")).toBeTruthy();
  expect(screen.queryByTestId("tool-body-hydrating")).toBeNull();
});

test("an open row in a resting conversation shows its body once the hub answers again", async ({ onTestFinished }) => {
  vi.useFakeTimers();
  let failing = 3;
  let reads = 0;
  const fake = new FakeClient("ready");
  const tool = outlinedItem({ id: "tool_1", type: "commandExecution", toolName: "shell", output: "" });
  fake.on("evener/thread/history/items/fetch", () => {
    reads += 1;
    if (failing-- > 0) throw new Error("hub away");
    return { items: [wireBody(tool, "HYDRATED OUTPUT")] };
  });
  const hydrator = new BodyHydrator({ client: fake, incarnation: "inc_1", threadId: "thread_hydration" });
  onTestFinished(() => {
    hydrator.close();
    vi.useRealTimers();
  });
  render(
    <TranscriptBody
      model={threadOf([tool])}
      config={preset("tools")}
      surface="preview"
      disclosureScope="scope"
      hydrator={hydrator}
    />,
  );
  fireEvent.click(screen.getByTestId("tool-row-trigger"));
  await act(() => vi.advanceTimersByTimeAsync(0));
  expect(screen.getByTestId("tool-body-hydrating")).toBeTruthy();

  await act(() => vi.advanceTimersByTimeAsync(BODY_HYDRATOR_RETRY_MAX_MS));
  expect(screen.queryByTestId("tool-body-hydrating")).toBeNull();
  expect(screen.getByText("HYDRATED OUTPUT")).toBeTruthy();
  const settled = reads;
  await act(() => vi.advanceTimersByTimeAsync(10 * BODY_HYDRATOR_RETRY_MAX_MS));
  expect(reads).toBe(settled);
});

test("pins an expanded disclosure for its whole open lifetime, not only while its body is omitted", async () => {
  const user = userEvent.setup();
  const fake = new FakeClient("ready");
  const hydrator = new BodyHydrator({ client: fake, incarnation: "inc_1", threadId: "thread_hydration" });
  const tool = outlinedItem({
    id: "tool_1",
    transcriptKey: "tk_tool",
    position: { entry: 1, item: 0 },
    type: "commandExecution",
    toolName: "shell",
    output: "small output",
    bodyOmitted: false,
  });

  render(
    <TranscriptBody
      model={threadOf([tool])}
      config={preset("tools")}
      surface="preview"
      disclosureScope="scope"
      hydrator={hydrator}
    />,
  );

  expect(hydrator.isPinned("disclosure", "tk_tool")).toBe(false);
  await user.click(screen.getByTestId("tool-row-trigger"));
  await waitFor(() => expect(hydrator.isPinned("disclosure", "tk_tool")).toBe(true));
  await user.click(screen.getByTestId("tool-row-trigger"));
  await waitFor(() => expect(hydrator.isPinned("disclosure", "tk_tool")).toBe(false));
});

test("keeps an outlined settled thought's row and hydrates it when its disclosure opens", async () => {
  const user = userEvent.setup();
  const fake = new FakeClient("ready");
  const thought = outlinedItem({
    id: "thought_1",
    transcriptKey: "tk_thought",
    position: { entry: 1, item: 0 },
    type: "reasoning",
    text: "",
    reasoningSummaries: [],
    outlineMeta: { thoughtPreview: "Pondered the seam" },
  });
  const positions: unknown[] = [];
  fake.on("evener/thread/history/items/fetch", (params) => {
    positions.push(...params.positions);
    return {
      items: params.positions.map((position) => ({
        ...wireBody(thought, "HYDRATED THOUGHT"),
        type: "reasoning",
        position,
      })),
    };
  });
  const hydrator = new BodyHydrator({ client: fake, incarnation: "inc_1", threadId: "thread_hydration" });

  render(
    <TranscriptBody
      model={threadOf([thought])}
      config={preset("tools")}
      surface="preview"
      disclosureScope="scope"
      hydrator={hydrator}
    />,
  );

  const block = await screen.findByTestId("think-block");
  expect(block.querySelector('[data-slot="preview"]')?.textContent).toBe("Pondered the seam");
  await user.click(block.querySelector("summary")!);
  await waitFor(() => expect(positions).toEqual([{ entry: 1, item: 0 }]));
  expect(await screen.findByText("HYDRATED THOUGHT")).toBeTruthy();
});

test("hydrates an outlined scaffold disclosure when it opens", async () => {
  const user = userEvent.setup();
  const fake = new FakeClient("ready");
  const notes = outlinedItem({
    id: "notes_1",
    transcriptKey: "tk_notes",
    position: { entry: 1, item: 0 },
    type: "systemMessage",
    eventKind: "notes-context",
    text: "",
    bodyBytes: 3000,
  });
  const notesConfig = makeTranscriptDisplayConfig({ kind: "preset", level: "tools" }, { systemEvents: true });
  const positions: unknown[] = [];
  fake.on("evener/thread/history/items/fetch", (params) => {
    positions.push(...params.positions);
    return {
      items: params.positions.map((position) => ({
        ...wireBody(notes, "HYDRATED NOTES"),
        type: "systemMessage",
        eventKind: "notes-context",
        position,
      })),
    };
  });
  const hydrator = new BodyHydrator({ client: fake, incarnation: "inc_1", threadId: "thread_hydration" });

  render(
    <TranscriptBody
      model={threadOf([notes])}
      config={notesConfig}
      surface="preview"
      disclosureScope="scope"
      hydrator={hydrator}
    />,
  );

  const scaffold = await screen.findByTestId("system-notice-scaffold");
  await user.click(scaffold.querySelector("summary")!);
  await waitFor(() => expect(positions).toEqual([{ entry: 1, item: 0 }]));
  expect(await screen.findByText("HYDRATED NOTES")).toBeTruthy();
});

test("hydrates an outlined memory refresh when its disclosure opens", async () => {
  const user = userEvent.setup();
  const fake = new FakeClient("ready");
  const memory = outlinedItem({
    id: "memory_1",
    transcriptKey: "tk_memory",
    position: { entry: 1, item: 0 },
    type: "systemMessage",
    eventKind: "memory-context",
    text: "",
    bodyBytes: 3000,
    raw: { memoryContext: { scope: "project", state: "current", truncated: false, content: "" } },
  });
  const positions: unknown[] = [];
  fake.on("evener/thread/history/items/fetch", (params) => {
    positions.push(...params.positions);
    return {
      items: params.positions.map((position) => ({
        ...wireBody(memory, "MEMORY SOURCE"),
        type: "systemMessage",
        eventKind: "memory-context",
        position,
        raw: { memoryContext: { scope: "project", state: "current", truncated: false, content: "HYDRATED INDEX" } },
      })),
    };
  });
  const hydrator = new BodyHydrator({ client: fake, incarnation: "inc_1", threadId: "thread_hydration" });

  render(
    <TranscriptBody
      model={threadOf([memory])}
      config={preset("tools")}
      surface="preview"
      disclosureScope="scope"
      hydrator={hydrator}
    />,
  );

  const row = await screen.findByTestId("memory-context-item");
  await user.click(row.querySelector("summary")!);
  await waitFor(() => expect(positions).toEqual([{ entry: 1, item: 0 }]));
  expect(await screen.findByText("HYDRATED INDEX")).toBeTruthy();
  expect(await screen.findByText("MEMORY SOURCE")).toBeTruthy();
});

test("mounts an outlined delegate card before its receipt hydrates", async () => {
  const fake = new FakeClient("ready");
  let resolveFetch: ((value: { items: ThreadItem[] }) => void) | undefined;
  fake.on(
    "evener/thread/history/items/fetch",
    () =>
      new Promise((resolve) => {
        resolveFetch = resolve as (value: { items: ThreadItem[] }) => void;
      }),
  );
  const delegate = outlinedItem({
    id: "delegate_1",
    transcriptKey: "tk_delegate",
    position: { entry: 1, item: 0 },
    type: "commandExecution",
    toolName: "delegate",
    output: "",
    argumentsJSON: undefined,
    outlineMeta: {
      delegate: { delegateId: "dlg_child", transcriptRef: "local:child", status: "running" },
    },
  });
  const hydrator = new BodyHydrator({ client: fake, incarnation: "inc_1", threadId: "thread_hydration" });

  render(
    <TranscriptBody
      model={threadOf([delegate])}
      config={preset("tools")}
      surface="preview"
      disclosureScope="scope"
      hydrator={hydrator}
    />,
  );

  expect(await screen.findByTestId("subagent-row")).toBeTruthy();
  expect(screen.queryByTestId("tool-body-hydrating")).toBeNull();
  await act(async () => {
    resolveFetch?.({ items: [] });
  });
});

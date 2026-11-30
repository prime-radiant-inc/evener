import type { ItemModel, ThreadItem, ThreadModel, TranscriptDisplayConfigV1 } from "@evener/appwire-client";
import { makeTranscriptDisplayConfig } from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { createRef } from "react";
import { afterEach, expect, test } from "vitest";
import { BodyHydrator } from "../../../stores/bodyHydrator";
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

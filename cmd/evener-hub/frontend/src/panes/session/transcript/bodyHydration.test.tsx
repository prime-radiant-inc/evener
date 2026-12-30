import {
  type ItemModel,
  makeTranscriptDisplayConfig,
  type ThreadHistoryItemsFetchResponse,
  type TurnModel,
} from "@evener/appwire-client";
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { Profiler } from "react";
import { afterEach, expect, test } from "vitest";
import { BodyHydrator } from "../../../stores/bodyHydrator";
import { TranscriptRenderProvider } from "../../../transcriptDisplay/renderContext";
import { resetDisclosureStoreForTests } from "../../../widgets/disclosure/disclosureStore";
import { BodyHydrationProvider } from "./bodyHydration";
import { SystemNoticeItem } from "./messages/SystemNoticeItem";
import { ThinkBlock } from "./messages/ThinkBlock";
import { ToolCallItem } from "./ToolCallItem";

afterEach(() => {
  cleanup();
  resetDisclosureStoreForTests();
});

const config = makeTranscriptDisplayConfig({ kind: "preset", level: "tools" });

const ROWS = [
  { id: "tool", Row: ToolCallItem, fields: { type: "commandExecution", toolName: "mcp:query" } },
  { id: "thought", Row: ThinkBlock, fields: { type: "reasoning" } },
  { id: "scaffold", Row: SystemNoticeItem, fields: { type: "systemMessage", eventKind: "notes-context" } },
  { id: "memory", Row: SystemNoticeItem, fields: { type: "systemMessage", eventKind: "memory-context" } },
] as const;

test.each(ROWS)(
  "an unrelated body neither commits the mounted $id nor promotes it in the LRU",
  ({ id, Row, fields }) => {
    const item: ItemModel = { id, turnId: "t", transcriptKey: id, version: 1, text: "", bodyOmitted: true, ...fields };
    const turn: TurnModel = { id: "t", status: "completed", items: [item] };
    const body = { ...item, bodyOmitted: false, text: "PAYLOAD_1" };
    const other = { ...body, id: "other", transcriptKey: "other" };
    const hydrator = new BodyHydrator({ incarnation: "inc", maxItems: 2 });
    hydrator.remember([body, other]);
    let commits = 0;
    render(
      <TranscriptRenderProvider config={config} surface="readOnly" disclosureScope="test">
        <BodyHydrationProvider hydrator={hydrator}>
          <Profiler id={id} onRender={() => commits++}>
            <Row item={item} turn={turn} live={false} />
          </Profiler>
        </BodyHydrationProvider>
      </TranscriptRenderProvider>,
    );
    const mounted = commits;
    // The render promotes this row past `other`. Only an actual render should do so.
    act(() => hydrator.remember([{ ...other, id: "next", transcriptKey: "next" }]));
    expect(hydrator.residentCovers(id, 1)).toBe(true);
    expect(commits).toBe(mounted);
    act(() => hydrator.remember([other]));
    expect(hydrator.residentCovers(id, 1)).toBe(false);
    expect(commits).toBeGreaterThan(mounted);
  },
);

test("an open tool follows its versioned body while preserving its live output and disclosure pin", () => {
  const hydrator = new BodyHydrator({ incarnation: "inc" });
  const tool: ItemModel = {
    id: "call",
    turnId: "t",
    transcriptKey: "key",
    version: 1,
    type: "commandExecution",
    toolName: "mcp:query",
    text: "",
  };
  const outline = { ...tool, overlayKey: "tool:call", output: "LIVE_1", bodyOmitted: true };
  const body = { ...tool, argumentsJSON: '{"q":"ARG_1"}', output: "RECORDED_1" };
  let commits = 0;
  const row = (item: ItemModel, store?: BodyHydrator) => (
    <TranscriptRenderProvider config={config} surface="readOnly" disclosureScope="test">
      <BodyHydrationProvider hydrator={store}>
        <Profiler id="tool" onRender={() => commits++}>
          <ToolCallItem item={item} turn={{ id: "t", status: "inProgress", items: [item] }} live />
        </Profiler>
      </BodyHydrationProvider>
    </TranscriptRenderProvider>
  );
  const view = render(row(outline));
  fireEvent.click(screen.getByTestId("tool-row-trigger"));
  expect(screen.getByTestId("tool-body-hydrating")).toBeTruthy();
  view.rerender(row(outline, hydrator));
  expect(hydrator.isPinned("disclosure", "key")).toBe(true);
  act(() => hydrator.remember([body]));
  const content = () => screen.getByTestId("tool-call-body").textContent;
  expect(content()).toContain("ARG_1");
  expect(content()).toContain(outline.output);
  view.rerender(row(hydrator.layerItem(outline), hydrator));
  const layered = commits;
  act(() => hydrator.remember([{ ...body, id: "other", transcriptKey: "other" }]));
  expect(commits).toBe(layered);
  act(() => hydrator.remember([{ ...body, argumentsJSON: '{"q":"ARG_2"}' }]));
  expect(content()).toContain("ARG_2");
  expect(content()).toContain(outline.output);
  const next = { ...outline, version: 2, output: "LIVE_2" };
  view.rerender(row(next, hydrator));
  expect(screen.getByTestId("tool-body-hydrating")).toBeTruthy();
  act(() => hydrator.remember([{ ...body, version: 2 }]));
  expect(content()).toContain(next.output);
  expect(hydrator.isPinned("disclosure", "key")).toBe(true);
  fireEvent.click(screen.getByTestId("tool-row-trigger"));
  expect(hydrator.isPinned("disclosure", "key")).toBe(false);
  act(() => hydrator.evictUnpinned());
  fireEvent.click(screen.getByTestId("tool-row-trigger"));
  expect(screen.getByTestId("tool-body-hydrating")).toBeTruthy();
});

// Every shape a disclosure takes: a thought has a full, a compact and a
// redacted row.
test.each([
  ...ROWS.map((row) => ({ ...row, props: {} })),
  { ...ROWS[1], id: "compact thought", props: { contentFree: true } },
  { ...ROWS[1], id: "redacted thought", props: { redacted: true } },
])(
  "an open $id says its body is gone only once the hub does, until a body arrives",
  async ({ id, Row, fields, props }) => {
    const position = { entry: 1, item: 0 };
    const item: ItemModel = {
      id,
      turnId: "t",
      transcriptKey: id,
      position,
      version: 1,
      text: "",
      bodyOmitted: true,
      ...fields,
    };
    const reads: { answer: (response: ThreadHistoryItemsFetchResponse) => void; fail: (error: Error) => void }[] = [];
    let reconnected = () => {};
    const hydrator = new BodyHydrator({
      incarnation: "inc",
      client: {
        threadHistoryItemsFetch: () => new Promise((answer, fail) => reads.push({ answer, fail })),
        onReady: (listener) => {
          reconnected = listener as () => void;
          return () => {};
        },
      },
    });
    const row = (shown: ItemModel) => (
      <TranscriptRenderProvider config={config} surface="readOnly" disclosureScope="test">
        <BodyHydrationProvider hydrator={hydrator}>
          <Row item={shown} turn={{ id: "t", status: "completed", items: [shown] }} live={false} {...props} />
        </BodyHydrationProvider>
      </TranscriptRenderProvider>
    );
    const view = render(row(item));
    const gone = () => view.container.querySelector('[data-testid="empty-state"][data-reason="unavailable"]');
    const trigger = view.container.querySelector('[aria-expanded="false"], summary');
    if (trigger === null) throw new Error("the row has no disclosure");
    fireEvent.click(trigger);
    expect(reads).toHaveLength(1);
    expect(gone()).toBeNull();

    await act(async () => reads[0]?.fail(new Error("closed")));
    expect(gone()).toBeNull();
    await act(async () => reconnected());
    expect(reads).toHaveLength(2);

    await act(async () => reads[1]?.answer({ items: [], missingPositions: [position] } as never));
    expect(gone()).not.toBeNull();
    expect(screen.queryByTestId("tool-body-hydrating")).toBeNull();
    expect(screen.queryByTestId("think-block-hydrating")).toBeNull();

    // Only the version the hub was asked for is gone.
    const newer = { ...item, version: 2 };
    view.rerender(row(newer));
    expect(gone()).toBeNull();
    expect(reads).toHaveLength(3);
    await act(async () => reads[2]?.answer({ items: [], missingPositions: [position] } as never));
    expect(gone()).not.toBeNull();

    act(() =>
      hydrator.remember([
        { ...newer, bodyOmitted: false, text: "PAYLOAD", output: "PAYLOAD", reasoningSummaries: [["PAYLOAD"]] },
      ]),
    );
    expect(gone()).toBeNull();
    expect(view.container.textContent).toContain("PAYLOAD");
  },
);

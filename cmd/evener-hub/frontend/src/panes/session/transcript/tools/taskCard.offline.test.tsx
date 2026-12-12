import "fake-indexeddb/auto";
import {
  applyNotification,
  hydrateThread,
  makeTranscriptDisplayConfig,
  parseTaskListData,
  type ThreadItemPosition,
} from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { wireThread } from "@evener/appwire-client/testing/notifications";
import { toolWireItems } from "@evener/appwire-client/testing/toolWireFixtures";
import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { IDBFactory } from "fake-indexeddb";
import { afterEach, expect, test } from "vitest";
import { IndexedDBTranscriptCachePort } from "../../../../stores/indexedDBTranscriptCache";
import {
  captureOutlineHistory,
  closeOutlineSession,
  commitOutlineRead,
  flushLiveWrite,
  openCachedOutline,
  setTranscriptCachePortForTests,
} from "../../../../stores/outlineTranscriptSync";
import { resetDisclosureStoreForTests } from "../../../../widgets/disclosure/disclosureStore";
import { TranscriptBody } from "../TranscriptBody";

const ref = "local:task-cache";
const displayProps = {
  config: makeTranscriptDisplayConfig({ kind: "preset", level: "tools" }),
  surface: "preview" as const,
  disclosureScope: ref,
};

afterEach(() => {
  cleanup();
  closeOutlineSession(ref);
  setTranscriptCachePortForTests(undefined);
  resetDisclosureStoreForTests();
});

async function connectLiveCache() {
  const client = new FakeClient("idle");
  const init = await client.connect();
  client.emitReady({ ...init, features: { ...init.features, historyOutlineV1: true } });
  const indexedDB = new IDBFactory();
  setTranscriptCachePortForTests(new IndexedDBTranscriptCachePort({ indexedDB }));
  return { client, indexedDB };
}

async function openCold(indexedDB: IDBFactory, keys: string[]) {
  closeOutlineSession(ref);
  const disk = new IndexedDBTranscriptCachePort({ indexedDB });
  setTranscriptCachePortForTests(disk);
  const cached = await openCachedOutline(undefined, ref);
  if (!cached?.model || !cached.session) throw new Error("missing offline session");
  const { hubScope, cacheKey } = cached.session;
  const bodies = () => disk.getBodies(hubScope, cacheKey, keys);
  expect((await bodies()).size).toBe(0);
  return { model: cached.model, session: cached.session, bodies };
}

test("a short task start reopens folded offline and fetches its full task window only on disclosure", async () => {
  const [call, result] = toolWireItems().filter((item) => item.callId === "call_task_list_start");
  if (!call?.turnId || !result) throw new Error("missing recorded task start");
  const position = { entry: 1, item: 0 };
  const full = { ...call, ...result, id: call.id, position, transcriptKey: call.id, version: 1 };
  const tasks = parseTaskListData(full.raw);
  const active = tasks?.find((task) => task.status === "in_progress");
  const next = tasks?.find((task) => task.status === "open");
  if (!active || !next) throw new Error("missing recorded task window");
  const response = {
    thread: wireThread(ref, { turns: [{ id: call.turnId, itemsView: "full", status: "completed", items: [full] }] }),
    snapshot: { incarnation: "inc_1", length: 2 },
    bootGeneration: "1",
    epoch: 1,
  };
  const { client, indexedDB } = await connectLiveCache();
  const positions: ThreadItemPosition[] = [];
  client.on("evener/thread/history/items/fetch", (params) => {
    positions.push(...params.positions);
    return { items: [full] };
  });
  const model = hydrateThread(response, ref, 0);
  const online = render(<TranscriptBody {...displayProps} model={model} />);
  const summary = screen.getByTestId("tool-row-summary").textContent;
  expect(summary).toContain(active.description);
  online.unmount();
  const write = await commitOutlineRead({
    client,
    ref,
    response,
    model,
    pendingOpen: openCachedOutline(client, ref),
  });
  expect(write?.outcome).toBe("applied");

  const { model: coldModel, session, bodies } = await openCold(indexedDB, [full.transcriptKey]);
  const item = coldModel.turns.flatMap((turn) => turn.items).find((row) => row.transcriptKey === full.transcriptKey);
  expect(item).toMatchObject({ bodyOmitted: true, argumentsJSON: "", output: "" });
  expect(item?.raw).toBeUndefined();
  const pane = render(<TranscriptBody {...displayProps} model={coldModel} hydrator={session.hydrator} />);
  expect(screen.getByTestId("tool-row-summary").textContent).toBe(summary);
  expect(screen.queryByTestId("task-card")).toBeNull();
  expect(screen.queryByText(next.description)).toBeNull();

  const reconnected = await openCachedOutline(client, ref);
  pane.rerender(<TranscriptBody {...displayProps} model={coldModel} hydrator={reconnected?.session?.hydrator} />);
  expect(positions).toEqual([]);
  fireEvent.click(screen.getByTestId("tool-row-trigger"));
  expect(within(await screen.findByTestId("task-card")).getByText(next.description)).toBeTruthy();
  expect(positions).toEqual([position]);
  await expect.poll(async () => (await bodies()).get(full.transcriptKey)?.item.raw).toEqual(full.raw);
});

type LargeTaskShape = {
  label: string;
  argumentsJSON: string;
  withStarted: (row: Record<string, unknown>, started: boolean) => Record<string, unknown>;
};

const taskUpdate = { update: [{ id: 1, status: "in_progress" }] };
const largeTaskShapes: LargeTaskShape[] = [
  {
    label: "long rows",
    argumentsJSON: JSON.stringify(taskUpdate),
    withStarted: (row, started) => ({
      ...row,
      prompt: `Run go test -race ./agent until the settle race shows. ${"x".repeat(2400)}`,
      started,
    }),
  },
  {
    label: "long request",
    argumentsJSON: JSON.stringify({ ...taskUpdate, pad: "x".repeat(2400) }),
    withStarted: (row, started) => ({ ...row, started }),
  },
];

async function reopenLargeTask(shape: LargeTaskShape) {
  const [call, result] = toolWireItems().filter((item) => item.callId === "call_task_list_start");
  const rows = result?.raw as Record<string, unknown>[] | undefined;
  if (!call?.turnId || !Array.isArray(rows)) throw new Error("missing recorded task start");
  const raws = [false, true].map((started) =>
    rows.map((row) => (row.id === 1 ? shape.withStarted(row, started) : row)),
  );
  const description = rows.find((row) => row.id === 1)?.description;
  if (!description) throw new Error("missing recorded task");
  const seedTurn = { id: call.turnId, status: "completed", itemsView: "full" as const, items: [], version: 1 };
  const response = {
    thread: wireThread(ref, { turns: [seedTurn] }),
    snapshot: { incarnation: "inc_1", length: 1 },
    bootGeneration: "1",
    epoch: 1,
  };
  const { client, indexedDB } = await connectLiveCache();
  const previous = hydrateThread(response, ref, 0);
  const seed = await commitOutlineRead({ client, ref, response, model: previous, readFreshFence: true });
  if (seed?.outcome !== "applied" || !seed.session) throw new Error("seed not applied");
  const items = raws.map((raw, index) => ({
    ...call,
    ...result,
    id: `${call.id}-${index}`,
    transcriptKey: `${call.id}-${index}`,
    callId: `${call.id}-${index}`,
    argumentsJson: shape.argumentsJSON,
    raw,
    position: { entry: 1, item: index },
    version: 2,
    outlineMeta: {
      taskMutation: true,
      taskSummary: `${description} · in_progress`,
      summaryDetail: "stale previous version",
    },
  }));
  const params = {
    threadId: response.thread.id,
    ref,
    epoch: 1,
    bootGeneration: "1",
    snapshot: { incarnation: "inc_1", length: 2 },
    turns: [{ ...seedTurn, version: 2 }],
    items,
  };
  const model = applyNotification(previous, { method: "history/updated", params }, 1);
  const display = captureOutlineHistory(ref, model, previous, true);
  const live = render(<TranscriptBody {...displayProps} model={display} hydrator={seed.session.hydrator} />);
  const summaries = () => screen.queryAllByTestId("tool-row-summary").map((row) => row.textContent);
  const liveSummaries = summaries();
  expect(liveSummaries).toHaveLength(1);
  expect(liveSummaries[0]).toContain(description);
  live.unmount();
  expect(await flushLiveWrite(seed.session)).toBe("applied");
  seed.session.hydrator.evictUnpinned();
  const evicted = render(<TranscriptBody {...displayProps} model={display} hydrator={seed.session.hydrator} />);
  expect(summaries()).toEqual(liveSummaries);
  fireEvent.click(screen.getByTestId("tool-row-trigger"));
  expect(screen.getByTestId("tool-row-summary").textContent).toBe(liveSummaries[0]);
  expect(screen.queryByTestId("task-card")).toBeNull();
  evicted.unmount();

  const keys = items.map((item) => item.transcriptKey);
  expect(keys).toHaveLength(2);
  const { model: coldModel, session } = await openCold(indexedDB, keys);
  const coldItems = coldModel.history?.turns[0]?.items ?? [];
  expect(coldItems.map((item) => item.transcriptKey)).toEqual(expect.arrayContaining(keys));
  expect(coldItems.every((item) => item.bodyOmitted === true && item.raw === undefined)).toBe(true);
  render(<TranscriptBody {...displayProps} model={coldModel} hydrator={session.hydrator} />);
  expect(summaries()).toEqual(liveSummaries);
}

test.each(largeTaskShapes)(
  "a large $label task reassertion stays quiet and a real start keeps its name after a cold reopen",
  reopenLargeTask,
);

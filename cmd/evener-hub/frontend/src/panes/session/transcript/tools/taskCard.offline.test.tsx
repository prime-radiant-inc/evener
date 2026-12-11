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

afterEach(() => {
  cleanup();
  closeOutlineSession(ref);
  setTranscriptCachePortForTests(undefined);
  resetDisclosureStoreForTests();
});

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
  const client = new FakeClient("idle");
  const init = await client.connect();
  client.emitReady({ ...init, features: { ...init.features, historyOutlineV1: true } });
  const positions: ThreadItemPosition[] = [];
  client.on("evener/thread/history/items/fetch", (params) => {
    positions.push(...params.positions);
    return { items: [full] };
  });
  const indexedDB = new IDBFactory();
  setTranscriptCachePortForTests(new IndexedDBTranscriptCachePort({ indexedDB }));
  const model = hydrateThread(response, ref, 0);
  const props = {
    config: makeTranscriptDisplayConfig({ kind: "preset", level: "tools" }),
    surface: "preview" as const,
    disclosureScope: ref,
  };
  const online = render(<TranscriptBody {...props} model={model} />);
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

  closeOutlineSession(ref);
  const disk = new IndexedDBTranscriptCachePort({ indexedDB });
  setTranscriptCachePortForTests(disk);
  const offline = await openCachedOutline(undefined, ref);
  if (!offline?.model || !offline.session) throw new Error("missing offline session");
  const { cacheKey, hubScope } = offline.session;
  const bodies = () => disk.getBodies(hubScope, cacheKey, [full.transcriptKey]);
  expect((await bodies()).size).toBe(0);
  const item = offline.model.turns.flatMap((turn) => turn.items).find((row) => row.id === full.id);
  expect(item).toMatchObject({ bodyOmitted: true, argumentsJSON: "", output: "" });
  expect(item?.raw).toBeUndefined();
  const pane = render(<TranscriptBody {...props} model={offline.model} hydrator={offline.session.hydrator} />);
  expect(screen.getByTestId("tool-row-summary").textContent).toBe(summary);
  expect(screen.queryByTestId("task-card")).toBeNull();
  expect(screen.queryByText(next.description)).toBeNull();

  const reconnected = await openCachedOutline(client, ref);
  pane.rerender(<TranscriptBody {...props} model={offline.model} hydrator={reconnected?.session?.hydrator} />);
  expect(positions).toEqual([]);
  fireEvent.click(screen.getByTestId("tool-row-trigger"));
  expect(within(await screen.findByTestId("task-card")).getByText(next.description)).toBeTruthy();
  expect(positions).toEqual([position]);
  await expect.poll(async () => (await bodies()).get(full.transcriptKey)?.item.raw).toEqual(full.raw);
});

test("a large task reassertion stays quiet and a real start keeps its name after a cold reopen", async () => {
  const [call, result] = toolWireItems().filter((item) => item.callId === "call_task_list_start");
  const rows = result?.raw as Record<string, unknown>[] | undefined;
  if (!call?.turnId || !Array.isArray(rows)) throw new Error("missing recorded task start");
  const raws = [false, true].map((started) =>
    rows.map((row) =>
      row.id === 1
        ? { ...row, prompt: `Run go test -race ./agent until the settle race shows. ${"x".repeat(2400)}`, started }
        : row,
    ),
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
  const client = new FakeClient("idle");
  const init = await client.connect();
  client.emitReady({ ...init, features: { ...init.features, historyOutlineV1: true } });
  const indexedDB = new IDBFactory();
  setTranscriptCachePortForTests(new IndexedDBTranscriptCachePort({ indexedDB }));
  const previous = hydrateThread(response, ref, 0);
  const seed = await commitOutlineRead({ client, ref, response, model: previous, readFreshFence: true });
  if (seed?.outcome !== "applied" || !seed.session) throw new Error("seed not applied");
  const items = raws.map((raw, index) => ({
    ...call,
    ...result,
    id: `${call.id}-${index}`,
    transcriptKey: `${call.id}-${index}`,
    callId: `${call.id}-${index}`,
    argumentsJson: JSON.stringify({ update: [{ id: 1, status: "in_progress" }] }),
    raw,
    position: { entry: 1, item: index },
    version: 2,
    outlineMeta: { taskMutation: true, taskSummary: `${description} · in_progress` },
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
  const props = {
    config: makeTranscriptDisplayConfig({ kind: "preset", level: "tools" }),
    surface: "preview" as const,
    disclosureScope: ref,
  };
  const live = render(<TranscriptBody {...props} model={display} hydrator={seed.session.hydrator} />);
  const liveSummaries = screen.queryAllByTestId("tool-row-summary");
  expect(liveSummaries).toHaveLength(1);
  expect(liveSummaries[0]?.textContent).toContain(description);
  live.unmount();
  expect(await flushLiveWrite(seed.session)).toBe("applied");
  closeOutlineSession(ref);

  const disk = new IndexedDBTranscriptCachePort({ indexedDB });
  setTranscriptCachePortForTests(disk);
  const offline = await openCachedOutline(undefined, ref);
  if (!offline?.model || !offline.session) throw new Error("missing offline session");
  const keys = items.map((item) => item.transcriptKey);
  expect((await disk.getBodies(offline.session.hubScope, offline.session.cacheKey, keys)).size).toBe(0);
  const coldItems = offline.model.history?.turns[0]?.items ?? [];
  expect(coldItems.every((item) => item.bodyOmitted === true && item.raw === undefined)).toBe(true);
  render(<TranscriptBody {...props} model={offline.model} hydrator={offline.session.hydrator} />);
  const coldSummaries = screen.queryAllByTestId("tool-row-summary");
  expect(coldSummaries).toHaveLength(1);
  expect(coldSummaries[0]?.textContent).toBe(liveSummaries[0]?.textContent);
});

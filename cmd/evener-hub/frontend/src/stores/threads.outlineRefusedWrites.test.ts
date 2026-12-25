// A browser that refuses a transcript write keeps every recorded row
// reachable: rows that left memory for the disk copy come from the hub until
// the copy catches up again.
import "fake-indexeddb/auto";
import type { ThreadItem, ThreadReadResponse, Turn } from "@evener/appwire-client";
import type { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import { IDBFactory, IDBObjectStore } from "fake-indexeddb";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { useTranscript } from "../panes/session/transcript/useTranscript";
import { connectReadyFakeClient } from "../testing/connectionTestUtils";
import { testThread } from "../threadTestUtils";
import { resetConnectionStoreForTests } from "./connection";
import { IndexedDBTranscriptCachePort } from "./indexedDBTranscriptCache";
import {
  flushLiveWrite,
  outlineSessionForTests,
  setTranscriptCachePortForTests,
  settleOutlineWritesForTests,
  transcriptCacheHubScope,
} from "./outlineTranscriptSync";
import { acquireBackgroundThread, resetThreadsStoreForTests, threadsStore } from "./threads";

const HUB = transcriptCacheHubScope();
// Lets the settle loop yield while a test drives the client's own timers.
const realSetTimeout = globalThis.setTimeout;
let sequence = 0;
let REF = "";

function row(entry: number): ThreadItem {
  return {
    id: `row_${entry}`,
    transcriptKey: `row_${entry}`,
    turnId: "turn",
    type: "agentMessage",
    text: `text ${entry}`,
    position: { entry, item: 0 },
    version: 1,
  } as ThreadItem;
}

const ids = (from: number, to: number) => Array.from({ length: to - from }, (_, index) => `row_${from + index}`);

/** A hub that records rows, answers held snapshots with deltas and pages older rows. */
class ScriptedHub {
  length: number;
  bootGeneration = "1";
  reads = 0;
  readonly pages: unknown[] = [];
  client!: FakeClient;

  constructor(
    length: number,
    private readonly windowSize = 1000,
    private readonly pageSize = 1000,
  ) {
    this.length = length;
  }

  private turns(from: number, to: number): Turn[] {
    const items = Array.from({ length: to - from }, (_, index) => row(from + index));
    return [{ id: "turn", status: "completed", itemsView: "full", version: 1, items } as Turn];
  }

  private facts() {
    return { bootGeneration: this.bootGeneration, epoch: 1, snapshot: { incarnation: "inc", length: this.length } };
  }

  connect(): FakeClient {
    this.client = connectReadyFakeClient((fake) => {
      fake.scriptHandshake({
        serverInfo: { name: "outline-fake", version: "0.0.0" },
        protocolVersion: 1,
        sourceId: "outline-test",
        features: { threadTurnsList: true, historyOutlineV1: true },
      } as never);
      fake.on("thread/read", (params) => {
        this.reads += 1;
        const held = params.heldSnapshot?.length;
        const start = held ?? Math.max(0, this.length - this.windowSize);
        const thread = testThread(REF, held === undefined ? { turns: this.turns(start, this.length) } : {});
        thread.evener.capabilities = { ...thread.evener.capabilities, pageBefore: true };
        return {
          thread,
          ...this.facts(),
          requestGeneration: params.requestGeneration,
          ...(held === undefined
            ? start > 0 && { olderCursor: `before_${start}` }
            : {
                deltaOnly: true,
                ...(held < this.length && { changes: { items: this.turns(held, this.length)[0]?.items } }),
              }),
        } as ThreadReadResponse;
      });
      fake.on("thread/turns/list", ({ before, cursor }) => {
        this.pages.push({ before: before?.entry, cursor });
        const end = before?.entry ?? Number(cursor?.split("_")[1]);
        const start = Math.max(0, end - this.pageSize);
        return {
          data: this.turns(start, end),
          ...this.facts(),
          ...(start > 0 && { nextCursor: `before_${start}` }),
        };
      });
    });
    return this.client;
  }

  /** Records the next row and tells the browser. */
  append(): void {
    const next = row(this.length);
    this.length += 1;
    this.client.emitNotification({
      method: "history/updated",
      params: { threadId: `thr_${REF}`, ref: REF, ...this.facts(), items: [next] },
    });
  }
}

let indexedDB: IDBFactory;
let disk: IndexedDBTranscriptCachePort;
let refusing: boolean;
let attempts: number;

function openDisk(): void {
  disk = new IndexedDBTranscriptCachePort({ indexedDB });
  const put = disk.putOutline.bind(disk);
  vi.spyOn(disk, "putOutline").mockImplementation(async (write) => {
    attempts += 1;
    return refusing ? "skipped" : put(write);
  });
  setTranscriptCachePortForTests(disk);
}

beforeEach(() => {
  sequence += 1;
  REF = `local:refused-writes-${sequence}`;
  refusing = false;
  attempts = 0;
  indexedDB = new IDBFactory();
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  openDisk();
});

afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
  cleanup();
  resetThreadsStoreForTests();
  resetConnectionStoreForTests();
});

function session() {
  const current = outlineSessionForTests(REF);
  if (!current) throw new Error("missing outline session");
  return current;
}

/** Appends a row and drives its write, and any repair that write starts, to an outcome. */
async function appendAndWrite(hub: ScriptedHub): Promise<void> {
  hub.append();
  await flushLiveWrite(session());
  await settleHub();
}

/** Lets already issued reads publish and their writes finish. */
async function settleHub(): Promise<void> {
  for (let turn = 0; turn < 3; turn += 1) {
    await new Promise((resolve) => realSetTimeout(resolve, 0));
    await settleOutlineWritesForTests();
  }
}

async function open(hub: ScriptedHub): Promise<void> {
  hub.connect();
  await threadsStore.getState().ensureThread(REF);
  await settleOutlineWritesForTests();
}

function mount() {
  const { result } = renderHook(() => useTranscript(REF, "reader"));
  return {
    result,
    shown: () => result.current.model?.turns.flatMap((turn) => turn.items.map((item) => item.id)),
  };
}

const storedLength = async () => (await disk.getSessionByRef(HUB, REF)).session?.meta.snapshotLength;

/** Fires one timer at a time, so a write settles before its own deadline can. */
async function runTimersUntilStored(length: number): Promise<void> {
  for (let timer = 0; timer < 50 && (await storedLength()) !== length; timer += 1) {
    await vi.advanceTimersToNextTimerAsync();
    await settleHub();
  }
}

it("loads rows from the hub after the browser refuses a write", async () => {
  const hub = new ScriptedHub(85);
  await open(hub);
  const { result, shown } = mount();
  expect(shown()).toEqual(ids(45, 85));
  refusing = true;
  await act(() => appendAndWrite(hub));
  expect(result.current.hasOlder).toBe(true);
  await act(() => result.current.loadOlder());
  expect(shown()).toEqual(ids(0, 86));
  expect(result.current.hasOlder).toBe(false);
  expect(hub.pages).toEqual([{ before: 45, cursor: undefined }]);
});

it.each(["1", "2"])("loads rows from the hub after a reload that cannot save (boot %s)", async (boot) => {
  const hub = new ScriptedHub(85);
  await open(hub);
  resetThreadsStoreForTests();
  resetConnectionStoreForTests();
  openDisk();
  refusing = true;
  hub.length = 87;
  hub.bootGeneration = boot;
  await open(hub);
  await settleHub();
  const { result, shown } = mount();
  expect(shown()?.at(-1)).toBe("row_86");
  expect(shown()?.[0]).not.toBe("row_0");
  expect(result.current.hasOlder).toBe(true);
  await act(() => result.current.loadOlder());
  expect(shown()).toEqual(ids(0, 87));
  expect(result.current.hasOlder).toBe(false);
});

it("keeps demand made without a connection until the hub is back", async () => {
  const hub = new ScriptedHub(85);
  await open(hub);
  const { result, shown } = mount();
  refusing = true;
  await act(async () => {
    hub.append();
    hub.client.emitStateChange("reconnecting");
    await flushLiveWrite(session());
    await settleHub();
  });
  expect(result.current.hasOlder).toBe(true);
  await act(() => result.current.loadOlder());
  expect(hub.pages).toEqual([]);
  expect(shown()).toEqual(ids(45, 86));
  expect(result.current.hasOlder).toBe(true);
  await act(async () => hub.client.emitReady());
  await waitFor(() => expect(shown()).toEqual(ids(0, 86)), { timeout: 4000 });
  expect(result.current.hasOlder).toBe(false);
});

it("loads rows of a session whose write was refused in the background", async () => {
  const hub = new ScriptedHub(85);
  hub.connect();
  const lease = acquireBackgroundThread(REF);
  await lease.ready;
  await settleOutlineWritesForTests();
  refusing = true;
  await appendAndWrite(hub);
  const reads = hub.reads;
  await threadsStore.getState().ensureThread(REF);
  expect(hub.reads).toBe(reads);
  const { result, shown } = mount();
  expect(shown()).toEqual(ids(45, 86));
  expect(result.current.hasOlder).toBe(true);
  await act(() => result.current.loadOlder());
  expect(shown()).toEqual(ids(0, 86));
  await lease.release();
});

it("replaces a disk copy that quota cleanup removed under a background session", async () => {
  const hub = new ScriptedHub(85);
  hub.connect();
  const lease = acquireBackgroundThread(REF);
  await lease.ready;
  await settleOutlineWritesForTests();
  // The reader is in another session when its refused write sheds this copy.
  await disk.readOutlineWindow(HUB, "local:elsewhere", 1, undefined, true);
  const stored = (await disk.getSessionByRef(HUB, REF)).session;
  if (!stored) throw new Error("missing stored outline");
  vi.spyOn(IDBObjectStore.prototype, "put").mockImplementationOnce(() => {
    throw Object.assign(new Error("full"), { name: "QuotaExceededError" });
  });
  const refs = ["local:elsewhere"];
  await disk.putOutline({
    hubScope: HUB,
    cacheKey: "elsewhere",
    mode: "replace",
    fence: await disk.readFence(HUB, refs),
    sourceAuthority: { bootGeneration: "1", epoch: 1, incarnation: "other", snapshotLength: 1 },
    meta: { ...stored.meta, cacheKey: "elsewhere", sessionId: "local:elsewhere", requestedRefs: refs },
    items: stored.items.slice(0, 1),
    turns: [],
  });
  expect(await storedLength()).toBeUndefined();

  await threadsStore.getState().ensureThread(REF);
  const { result, shown } = mount();
  await waitFor(async () => {
    if (result.current.hasOlder) await act(() => result.current.loadOlder());
    expect(shown()).toEqual(ids(0, 85));
  });
  await waitFor(async () => expect(await storedLength()).toBe(85));
  await lease.release();
});

it("saves again once storage recovers, without an attempt per live row", async () => {
  const hub = new ScriptedHub(85);
  await open(hub);
  const { result, shown } = mount();
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
  const advance = (ms: number) =>
    act(async () => {
      await vi.advanceTimersByTimeAsync(ms);
      await settleHub();
    });
  refusing = true;
  attempts = 0;
  for (let index = 0; index < 120; index += 1) {
    act(() => hub.append());
    await advance(500);
  }
  expect(attempts).toBeLessThan(10);
  expect(await storedLength()).toBe(85);
  expect(shown()?.at(-1)).toBe("row_204");

  refusing = false;
  const reads = hub.reads;
  await act(() => runTimersUntilStored(hub.length));
  expect(await storedLength()).toBe(205);
  expect(hub.reads).toBe(reads + 1);
  attempts = 0;
  await act(() => appendAndWrite(hub));
  expect(await storedLength()).toBe(206);
  await advance(600_000);
  expect(attempts).toBe(1);
  expect(hub.reads).toBe(reads + 1);
  await act(() => result.current.loadOlder());
  expect(shown()?.[0]).toBe("row_0");
  expect(shown()?.at(-1)).toBe("row_205");
  expect(hub.pages).toEqual([]);
});

it("keeps rows reachable that only memory held when the disk copy catches up", async () => {
  // The disk copy starts at row 60; the hub's page reaches further back.
  const hub = new ScriptedHub(160, 100, 70);
  await open(hub);
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
  refusing = true;
  await appendAndWrite(hub);
  await threadsStore.getState().loadOlderTurns(REF);
  expect(threadsStore.getState().threads.get(REF)?.turns[0]?.items[0]?.id).toBe("row_50");
  refusing = false;
  await runTimersUntilStored(161);
  vi.useRealTimers();
  expect(await storedLength()).toBe(161);
  const { result, shown } = mount();
  for (let page = 0; page < 6 && result.current.hasOlder; page += 1) {
    await act(async () => {
      await result.current.loadOlder();
      await settleHub();
    });
  }
  expect(shown()).toEqual(ids(0, 161));
});

it("extends a reader's own page with the hub's rows and keeps it when saving resumes", async () => {
  const hub = new ScriptedHub(145);
  await open(hub);
  session().readerPageSize = 60;
  const { result, shown } = mount();
  await act(() => result.current.loadOlder());
  expect(shown()).toEqual(ids(45, 145));
  refusing = true;
  await act(() => appendAndWrite(hub));
  expect(shown()).toEqual(ids(45, 146));
  await act(() => result.current.loadOlder());
  expect(shown()).toEqual(ids(0, 146));
  expect(result.current.hasOlder).toBe(false);
  refusing = false;
  await act(async () => {
    await threadsStore.getState().refreshThread(REF);
    await settleHub();
  });
  expect(await storedLength()).toBe(146);
  expect(shown()?.[0]).toBe("row_0");
});

import "fake-indexeddb/auto";
import type {
  HistoryState,
  ItemModel,
  ThreadItem,
  ThreadModel,
  ThreadReadResponse,
  TurnModel,
} from "@evener/appwire-client";
import { hydrateThread, markItemIdentityOnly, markItemTextOmitted, wireItemToModel } from "@evener/appwire-client";
import type { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { IDBFactory, IDBIndex, IDBObjectStore } from "fake-indexeddb";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { testThread } from "../threadTestUtils";
import { BodyHydrator } from "./bodyHydrator";
import { connectionStore } from "./connection";
import { IndexedDBTranscriptCachePort } from "./indexedDBTranscriptCache";
import {
  captureOutlineHistory,
  captureOutlineOverlay,
  closeOutlineSession,
  commitOutlineRead,
  flushLiveWrite,
  hydrateOmittedAskUser,
  markOutlineCacheArchived,
  openCachedOutline,
  outlineCacheKey,
  outlineDeltaDiscarded,
  outlineReadParams,
  outlineSessionForTests,
  prefetchOlderOutlineAtMidpoint,
  prefetchOlderOutlineChunk,
  setOutlineArchivedReader,
  setTranscriptCachePortForTests,
  settleOutlineWritesForTests,
  shouldPrefetchOlderOutline,
} from "./outlineTranscriptSync";
import { threadsStore } from "./threads";
import {
  connectOutlineClient,
  emitHistory,
  FailingArchivePort,
  featureClient,
  flushUntil,
  HUB,
  heldHistory,
  INCARNATION,
  itemFixture,
  liveSession,
  type RecordingPort,
  resetOutlineTestEnv,
  responseFixture,
  seedCachedOutline,
  teardownOutlineTestEnv,
  turnFixture,
  turnsFromRows,
} from "./threads.outlineCacheTestUtils";

let REF = "";
let _THREAD_ID = "";
let port: RecordingPort;

beforeEach(() => {
  ({ ref: REF, threadId: _THREAD_ID, port } = resetOutlineTestEnv());
});

afterEach(() => {
  teardownOutlineTestEnv();
});

describe("change-only outline capture", () => {
  interface VisitCounter {
    visits: number;
    epoch: number;
    seen: WeakMap<object, number>;
  }

  function historyModel(count: number): { model: ThreadModel; response: ThreadReadResponse; lastKey: string } {
    const items = Array.from({ length: count }, (_, index) =>
      itemFixture({
        id: `msg_${index}`,
        turnId: `turn_${Math.floor(index / 16)}`,
        position: { entry: index + 1, item: 0 },
        transcriptKey: `key_${index}`,
        text: `message ${index}`,
      }),
    );
    const turns = turnsFromRows(items);
    const response = responseFixture({ turns, snapshot: { incarnation: INCARNATION, length: 40 } });
    return { model: hydrateThread(response, REF, 0), response, lastKey: `key_${count - 1}` };
  }

  function withTurns(model: ThreadModel, turns: TurnModel[]): ThreadModel {
    if (model.history === undefined) throw new Error("missing history");
    return { ...model, turns, history: { ...model.history, turns } };
  }

  function watch(model: ThreadModel, watched: (turnId: string) => boolean, counter: VisitCounter): ThreadModel {
    const turns = (model.history?.turns ?? []).map((turn) =>
      watched(turn.id)
        ? {
            ...turn,
            items: turn.items.map(
              (item) =>
                new Proxy(item, {
                  get(target, prop, receiver) {
                    if (typeof prop === "string" && counter.seen.get(target) !== counter.epoch) {
                      counter.seen.set(target, counter.epoch);
                      counter.visits += 1;
                    }
                    return Reflect.get(target, prop, receiver);
                  },
                }),
            ),
          }
        : turn,
    );
    return withTurns(model, turns);
  }

  function spyRemember() {
    const original = BodyHydrator.prototype.remember;
    const admitted: string[] = [];
    const spy = vi.spyOn(BodyHydrator.prototype, "remember").mockImplementation(function (
      this: BodyHydrator,
      items,
      options,
    ) {
      for (const item of items) if (item.transcriptKey !== undefined) admitted.push(item.transcriptKey);
      return original.call(this, items, options);
    });
    return { admitted, restore: () => spy.mockRestore() };
  }

  async function seedHistory(count: number) {
    const { model, response, lastKey } = historyModel(count);
    const committed = await commitOutlineRead({
      client: featureClient(),
      ref: REF,
      response,
      model,
      readFreshFence: true,
    });
    if (committed?.outcome !== "applied") throw new Error("failed to seed outline session");
    return { model, lastKey, session: liveSession() };
  }

  it.each([199, 200, 201, 2829, 9000])(
    "captures only changed rows with %i inline messages",
    async (count) => {
      const { model, lastKey, session } = await seedHistory(count);
      const warm = captureOutlineHistory(REF, model);
      const last = warm.history!.turns.at(-1)!;
      const plainLast = last.items.at(-1)!;
      const remember = spyRemember();
      const counter: VisitCounter = { visits: 0, epoch: 0, seen: new WeakMap() };
      const steps: Record<string, { untouched: number; unchanged: number }> = {};
      const record = async (name: string, run: () => ThreadModel, changed: ReadonlySet<string>) => {
        counter.epoch += 1;
        counter.visits = 0;
        remember.admitted.length = 0;
        const next = run();
        steps[name] = {
          untouched: counter.visits,
          unchanged: remember.admitted.filter((key) => !changed.has(key)).length,
        };
        await flushLiveWrite(session);
        await settleOutlineWritesForTests();
        return next;
      };
      const withLast = (previous: ThreadModel, update: (turn: TurnModel, items: ItemModel[]) => TurnModel) => {
        const turns = previous.history!.turns;
        return withTurns(previous, [...turns.slice(0, -1), update(turns.at(-1)!, turns.at(-1)!.items)]);
      };
      try {
        const previous1 = watch(warm, (turnId) => turnId !== last.id, counter);
        const replacement: ItemModel = { ...plainLast, text: "replaced text", version: 2 };
        const afterReplace = await record(
          "replace",
          () =>
            captureOutlineHistory(
              REF,
              withLast(previous1, (turn, items) => ({
                ...turn,
                items: [...items.slice(0, -1), replacement],
              })),
              previous1,
              true,
            ),
          new Set([lastKey]),
        );
        const previous2 = watch(afterReplace, (turnId) => turnId !== last.id, counter);
        const appended: ItemModel = {
          ...plainLast,
          id: `msg_${count}`,
          turnId: last.id,
          position: { entry: count + 1, item: 0 },
          transcriptKey: `key_${count}`,
          text: "appended text",
        };
        const afterAppend = await record(
          "append",
          () =>
            captureOutlineHistory(
              REF,
              withLast(previous2, (turn, items) => ({
                ...turn,
                version: (turn.version ?? 0) + 1,
                items: [...items, appended],
              })),
              previous2,
              true,
            ),
          new Set([`key_${count}`]),
        );
        const replay = watch(afterAppend, () => true, counter);
        await record("replay", () => captureOutlineHistory(REF, replay, replay, true), new Set());
        expect.soft(steps).toEqual({
          replace: { untouched: 0, unchanged: 0 },
          append: { untouched: 0, unchanged: 0 },
          replay: { untouched: 0, unchanged: 0 },
        });
      } finally {
        remember.restore();
      }
      closeOutlineSession(REF);
      const rows = (await openCachedOutline(undefined, REF))?.model?.history?.turns.flatMap((turn) => turn.items) ?? [];
      const replaced = rows.find((item) => item.transcriptKey === lastKey);
      const appended = rows.find((item) => item.transcriptKey === `key_${count}`);
      expect({ replaced: replaced?.text, version: replaced?.version, appended: appended?.text }).toEqual({
        replaced: "replaced text",
        version: 2,
        appended: "appended text",
      });
    },
    15_000,
  );

  it("writes a same-version fill and keeps the complete text after reopen", async () => {
    const fullText = "recorded fill ".repeat(2000);
    const preview = itemFixture({
      id: "item_fill",
      turnId: "turn_1",
      position: { entry: 2, item: 0 },
      transcriptKey: "key_fill",
      text: fullText.slice(0, 200),
      bodyOmitted: true,
      version: 1,
    });
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          turns: [
            turnFixture("turn_0", [itemFixture({ id: "item_0", turnId: "turn_0" })]),
            turnFixture("turn_1", [preview]),
          ],
        }),
      );
    });
    await threadsStore.getState().ensureThread(REF);
    await settleOutlineWritesForTests();
    const session = liveSession();
    emitHistory(fake, { length: 41, items: [{ ...preview, text: fullText, bodyOmitted: false }] });
    await flushUntil(() => threadsStore.getState().threads.get(REF)?.history?.length === 41, "fill applied");
    expect(session.pending.items.has("key_fill")).toBe(true);
    await flushLiveWrite(session);
    await settleOutlineWritesForTests();
    const stored = (await port.getSessionByRef(HUB, REF)).session?.items.find(
      (row) => row.transcriptKey === "key_fill",
    );
    expect({ text: stored?.item.text, omitted: stored?.item.bodyOmitted }).toEqual({ text: fullText, omitted: false });
    closeOutlineSession(REF);
    const restored = (await openCachedOutline(undefined, REF))?.model?.history?.turns
      .flatMap((turn) => turn.items)
      .find((item) => item.transcriptKey === "key_fill");
    expect({ text: restored?.text, version: restored?.version }).toEqual({ text: fullText, version: 1 });
  });

  it("queues a scalar-only turn change without walking a shared item array", async () => {
    const { model, session } = await seedHistory(5);
    const warm = captureOutlineHistory(REF, model);
    const turn = warm.history!.turns[0]!;
    session.hydrator.evictUnpinned();
    const remember = spyRemember();
    try {
      captureOutlineHistory(REF, withTurns(warm, [{ ...turn, version: 2, status: "inProgress" }]), warm, true);
      expect({
        admitted: remember.admitted,
        items: [...session.pending.items.keys()],
        turns: [...session.pending.turns.keys()],
      }).toEqual({ admitted: [], items: [], turns: [turn.id] });
      await flushLiveWrite(session);
      await settleOutlineWritesForTests();
    } finally {
      remember.restore();
    }
  });

  it.each([10, 100])(
    "touches only changed IndexedDB records for streams, deltas, body reads and replays with %i rows",
    async (count) => {
      const disk = new IndexedDBTranscriptCachePort({ indexedDB: new IDBFactory() });
      setTranscriptCachePortForTests(disk);
      const { model, response } = historyModel(count);
      const committed = await commitOutlineRead({
        client: featureClient(),
        ref: REF,
        response,
        model,
        readFreshFence: true,
      });
      if (committed?.outcome !== "applied") throw new Error("failed to seed outline session");
      const session = liveSession();
      const warm = captureOutlineHistory(REF, model);
      const rows = warm.history!.turns.flatMap((turn) => turn.items);
      const target = rows.find((item) => item.transcriptKey === `key_${count - 1}`)!;
      const first = rows.find((item) => item.transcriptKey === "key_0")!;
      const get = vi.spyOn(IDBObjectStore.prototype, "get");
      const put = vi.spyOn(IDBObjectStore.prototype, "put");
      const del = vi.spyOn(IDBObjectStore.prototype, "delete");
      const scans = [
        vi.spyOn(IDBObjectStore.prototype, "getAll"),
        vi.spyOn(IDBIndex.prototype, "getAll"),
        vi.spyOn(IDBIndex.prototype, "getAllKeys"),
      ];
      const clear = () => {
        for (const spy of [get, put, del, ...scans]) spy.mockClear();
      };
      const stored = (spy: typeof get) => spy.mock.contexts.map((context) => (context as IDBObjectStore).name);
      try {
        clear();
        const stream = { key: "stream:1:agentMessage", kind: "stream" as const, turnId: "turn_0", streamId: "1" };
        captureOutlineOverlay(REF, {
          ...warm,
          overlay: {
            [stream.key]: { ...stream, item: itemFixture({ id: "stream_1", turnId: "turn_0", text: "Hello" }) },
          },
        });
        expect([get, put, del, ...scans].every((spy) => spy.mock.calls.length === 0)).toBe(true);

        clear();
        const turns = warm.history!.turns;
        const last = turns.at(-1)!;
        const changed = { ...target, text: "delta text", version: (target.version ?? 0) + 1 };
        const accepted = captureOutlineHistory(
          REF,
          withTurns(warm, [...turns.slice(0, -1), { ...last, items: [...last.items.slice(0, -1), changed] }]),
          warm,
          true,
        );
        await flushLiveWrite(session);
        await settleOutlineWritesForTests();
        expect(
          put.mock.calls
            .filter((_, index) => stored(put)[index] === "outlineItems")
            .map(([value]) => (value as { transcriptKey: string }).transcriptKey),
        ).toEqual([`key_${count - 1}`]);
        expect(stored(get).filter((name) => name === "outlineItems")).toHaveLength(1);
        expect(stored(get)).not.toContain("itemBodies");
        expect([del, ...scans].every((spy) => spy.mock.calls.length === 0)).toBe(true);

        clear();
        session.hydrator.evictUnpinned();
        expect((await session.hydrator.ensureBody(first))?.text).toBe("message 0");
        expect([put, del, ...scans].every((spy) => spy.mock.calls.length === 0)).toBe(true);
        expect(stored(get)).not.toContain("outlineItems");

        clear();
        captureOutlineHistory(REF, accepted, accepted, true);
        expect(session.pending.items.size).toBe(0);
        await flushLiveWrite(session);
        await settleOutlineWritesForTests();
        expect([put, del].every((spy) => spy.mock.calls.length === 0)).toBe(true);
      } finally {
        vi.restoreAllMocks();
        disk.close();
      }
    },
    15_000,
  );
});

describe("outline read commits", () => {
  beforeEach(async () => {
    await seedCachedOutline(port);
    await openCachedOutline(featureClient(), REF);
    const opened = await portsSession();
    expect(opened).toBeDefined();
  });

  async function portsSession() {
    return (await port.getSessionByRef(HUB, REF)).session;
  }

  async function commitResponse(response: ThreadReadResponse, model: ReturnType<typeof testThread>): Promise<void> {
    const fence = await port.readFence(HUB, [REF]);
    await commitOutlineRead({
      client: featureClient(),
      ref: REF,
      model: model as never,
      response,
      heldSnapshotLength: response.deltaOnly ? outlineSessionForTests(REF)?.held.length : undefined,
      fence,
      cachedKey: outlineCacheKey(HUB, REF, INCARNATION),
    });
  }

  /** Commits a delta read whose rows arrive only as flat `changes.items`. */
  async function commitDelta(
    items: ThreadItem[],
    length: number,
    model: ReturnType<typeof testThread> = testThread(REF),
  ): Promise<void> {
    await commitResponse(
      responseFixture({
        response: { deltaOnly: true, changes: { turns: [], items } },
        snapshot: { incarnation: INCARNATION, length },
      }),
      model as never,
    );
  }

  it("confirms an empty delta with no rewrite", async () => {
    const before = port.writes.length;
    const model = testThread(REF);
    await commitResponse(
      responseFixture({
        response: { deltaOnly: true, changes: { turns: [], items: [] } },
      }),
      model,
    );
    expect(port.writes.length).toBe(before);
  });

  it("clears a stale archive flag when an empty delta confirms the held snapshot", async () => {
    await port.setSessionArchived(HUB, [REF], true);
    const before = await portsSession();
    expect(before?.meta.archived).toBe(true);

    setOutlineArchivedReader(() => false);
    await commitResponse(
      responseFixture({
        response: { deltaOnly: true, changes: { turns: [], items: [] } },
      }),
      testThread(REF) as never,
    );

    const after = await portsSession();
    expect(after?.meta.archived).toBe(false);
    expect(after?.items).toEqual(before?.items);
    expect(after?.turns).toEqual(before?.turns);
  });

  it("keeps a stored archive flag when an empty delta has no navigation answer", async () => {
    await port.setSessionArchived(HUB, [REF], true);
    setOutlineArchivedReader(() => undefined);
    await commitResponse(
      responseFixture({
        response: { deltaOnly: true, changes: { turns: [], items: [] } },
      }),
      testThread(REF) as never,
    );

    expect((await portsSession())?.meta.archived).toBe(true);
  });

  it("refuses to commit a read whose model still holds identity-only rows", async () => {
    const identity = markItemIdentityOnly(
      markItemTextOmitted({ id: "row", turnId: "turn_1", type: "agentMessage", text: "" }),
    );
    const model = testThread(REF) as unknown as ThreadModel;
    heldHistory(model, 41, [{ id: "turn_1", items: [identity] }]);
    const writesBefore = port.writes.length;
    const result = await commitOutlineRead({
      client: featureClient(),
      ref: REF,
      model: model as never,
      heldSnapshotLength: 40,
      response: responseFixture({
        response: {
          deltaOnly: true,
          changes: {
            turns: [
              {
                id: "turn_1",
                status: "completed",
                itemsView: "outline",
                items: [itemFixture({ id: "item_live", turnId: "turn_1", position: { entry: 2, item: 0 } })],
              },
            ],
          },
        },
        snapshot: { incarnation: INCARNATION, length: 41 },
      }),
      fence: await port.readFence(HUB, [REF]),
      cachedKey: outlineCacheKey(HUB, REF, INCARNATION),
    });
    expect(result).toBeUndefined();
    expect(port.writes.length).toBe(writesBefore);
    expect((await portsSession())?.meta.snapshotLength).toBe(40);
  });

  it("writes a delta whose only rows are flat changes.items", async () => {
    const item = {
      ...wireItemToModel(itemFixture({ id: "item_flat", turnId: "turn_1", position: { entry: 2, item: 0 } })),
      transcriptKey: "key_flat",
    };
    const model = testThread(REF) as unknown as ThreadModel;
    heldHistory(model, 41, [{ id: "turn_1", items: [item] }]);
    await commitDelta(
      [itemFixture({ id: "item_flat", turnId: "turn_1", position: { entry: 2, item: 0 } })],
      41,
      model as never,
    );
    expect(port.writes.at(-1)).toBe("delta");
  });

  it("persists the navigation archive flag, keeps a stored decision, and clears it on an explicit unarchive", async () => {
    setOutlineArchivedReader((ref) => (ref === REF ? true : undefined));
    await commitDelta([itemFixture({ id: "item_archived", turnId: "turn_1", position: { entry: 2, item: 0 } })], 41);
    expect((await port.getSessionByRef(HUB, REF)).session?.meta.archived).toBe(true);

    // A later write whose navigation answer omits the flag keeps the stored decision.
    setOutlineArchivedReader(() => undefined);
    await commitDelta([itemFixture({ id: "item_archived_2", turnId: "turn_1", position: { entry: 3, item: 0 } })], 42);
    expect((await port.getSessionByRef(HUB, REF)).session?.meta.archived).toBe(true);

    // An explicit unarchive from another client clears the stored decision.
    setOutlineArchivedReader(() => false);
    await commitDelta([itemFixture({ id: "item_archived_3", turnId: "turn_1", position: { entry: 4, item: 0 } })], 43);
    expect((await port.getSessionByRef(HUB, REF)).session?.meta.archived).toBe(false);
  });

  it("keeps a truncated outline incomplete when a delta read confirms the held snapshot", async () => {
    await seedCachedOutline(port, 40, {}, undefined, false);
    await openCachedOutline(featureClient(), REF);
    expect(outlineSessionForTests(REF)?.outlineComplete).toBe(false);
    const fence = await port.readFence(HUB, [REF]);
    await commitOutlineRead({
      client: featureClient(),
      ref: REF,
      model: testThread(REF) as never,
      heldSnapshotLength: 40,
      response: responseFixture({
        response: { deltaOnly: true, changes: { turns: [], items: [] } },
      }),
      fence,
      cachedKey: outlineCacheKey(HUB, REF, INCARNATION),
    });
    expect(outlineSessionForTests(REF)?.outlineComplete).toBe(false);
    const stored = await port.getSessionByRef(HUB, REF);
    expect(stored.session?.meta.outlineComplete).toBe(false);
  });

  it("merges a non-empty delta from the requested snapshot length", async () => {
    const item = {
      ...wireItemToModel(itemFixture({ id: "item_new", turnId: "turn_1", position: { entry: 2, item: 0 } })),
      transcriptKey: "key_new",
    };
    const cached = {
      ...wireItemToModel(itemFixture({ id: "item_cached", turnId: "turn_0", text: "cached hello" })),
      transcriptKey: "key_cached",
    };
    const model = heldHistory(testThread(REF) as unknown as ThreadModel, 41, [
      { id: "turn_0", items: [cached] },
      { id: "turn_1", items: [item] },
    ]);
    const response = responseFixture({
      response: {
        deltaOnly: true,
        changes: {
          turns: [
            {
              id: "turn_1",
              status: "completed",
              itemsView: "outline",
              items: [itemFixture({ id: "item_new", turnId: "turn_1", position: { entry: 2, item: 0 } })],
            },
          ],
        },
      },
      snapshot: { incarnation: INCARNATION, length: 41 },
    });
    const fence = await port.readFence(HUB, [REF]);
    const result = await commitOutlineRead({
      client: featureClient(),
      ref: REF,
      model: model as never,
      response,
      heldSnapshotLength: 40,
      fence,
      cachedKey: outlineCacheKey(HUB, REF, INCARNATION),
    });
    expect(result?.outcome).toBe("applied");
    expect(port.writes.at(-1)).toBe("delta");
    expect((await portsSession())?.meta.snapshotLength).toBe(41);
    expect((await portsSession())?.items).toHaveLength(2);
  });

  it("writes only the rows a non-empty delta names", async () => {
    const cached = {
      ...wireItemToModel(
        itemFixture({ id: "item_cached", turnId: "turn_0", position: { entry: 1, item: 0 }, text: "cached hello" }),
      ),
      transcriptKey: "key_cached",
    };
    const changed = {
      ...wireItemToModel(itemFixture({ id: "item_new", turnId: "turn_1", position: { entry: 2, item: 0 } })),
      transcriptKey: "key_new",
    };
    const model = heldHistory(testThread(REF) as unknown as ThreadModel, 41, [
      { id: "turn_0", items: [cached] },
      { id: "turn_1", items: [changed] },
    ]);
    await commitResponse(
      responseFixture({
        response: {
          deltaOnly: true,
          changes: {
            turns: [
              turnFixture("turn_1", [
                itemFixture({
                  id: "item_new",
                  turnId: "turn_1",
                  position: { entry: 2, item: 0 },
                  transcriptKey: "key_new",
                }),
              ]),
            ],
          },
        },
        snapshot: { incarnation: INCARNATION, length: 41 },
      }),
      model as never,
    );
    const write = port.outlines.at(-1);
    expect(write?.mode).toBe("delta");
    expect(write?.items.map((row) => row.transcriptKey)).toEqual(["key_new"]);
    expect(write?.turns.map((row) => row.turnId)).toEqual(["turn_1"]);
  });

  it("replaces held history while keeping resident bodies addressable", async () => {
    const session = liveSession();
    const body = wireItemToModel(itemFixture({ id: "item_body", turnId: "turn_0", text: "resident body" }));
    session?.hydrator.remember([{ ...body, transcriptKey: "key_cached", position: { entry: 1, item: 0 }, version: 1 }]);
    const replacementItem = itemFixture({ id: "item_replaced", turnId: "turn_9", position: { entry: 9, item: 0 } });
    const model = testThread(REF, { turns: [turnFixture("turn_9", [replacementItem])] });
    await commitResponse(
      responseFixture({
        response: { replacedHeldHistory: true },
        turns: [turnFixture("turn_9", [replacementItem])],
        snapshot: { incarnation: INCARNATION, length: 50 },
      }),
      model as never,
    );
    expect(port.writes.at(-1)).toBe("replace");
    expect(session?.hydrator.bodyFor({ transcriptKey: "key_cached", version: 1 })?.text).toBe("resident body");
    expect((await portsSession())?.meta.snapshotLength).toBe(50);
  });

  it("flags a delta that answers a different incarnation and a full read repairs", async () => {
    const held: HistoryState = {
      bootGeneration: "1",
      epoch: 1,
      incarnation: INCARNATION,
      length: 40,
      appliedGeneration: 0,
      issuedGeneration: 0,
      deferredPages: [],
      turns: [],
    };
    expect(
      outlineDeltaDiscarded(
        held,
        responseFixture({ response: { deltaOnly: true }, snapshot: { incarnation: "inc-2", length: 41 } }),
      ),
    ).toBe(true);
    expect(outlineDeltaDiscarded(held, responseFixture())).toBe(false);
  });

  it("reads an outline page without full bodies and a legacy peer keeps full reads", () => {
    expect(outlineReadParams(REF, true, 3, { incarnation: INCARNATION, length: 40 })).toEqual({
      ref: REF,
      includeTurns: true,
      itemsView: "outline",
      itemLimit: 1000,
      requestGeneration: 3,
      heldSnapshot: { incarnation: INCARNATION, length: 40 },
    });
  });
});

describe("archive state", () => {
  it("marks a cached session archived by ref", async () => {
    await seedCachedOutline(port);
    await markOutlineCacheArchived([REF], true);
    expect((await port.getSessionByRef(HUB, REF)).session?.meta.archived).toBe(true);
  });

  it("never rejects when the cache port cannot store the flag", async () => {
    setTranscriptCachePortForTests(new FailingArchivePort());
    await expect(markOutlineCacheArchived([REF], true)).resolves.toBeUndefined();
  });
});

describe("outline older pages and ask_user", () => {
  it("prefetches the next older chunk when the outline is incomplete", async () => {
    connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          turns: [
            turnFixture("turn_5", [
              itemFixture({ id: "item_5", turnId: "turn_5", position: { entry: 5, item: 0 }, transcriptKey: "key_5" }),
              itemFixture({ id: "item_9", turnId: "turn_5", position: { entry: 9, item: 0 }, transcriptKey: "key_9" }),
              itemFixture({
                id: "item_15",
                turnId: "turn_5",
                position: { entry: 15, item: 0 },
                transcriptKey: "key_15",
              }),
            ]),
          ],
          response: { olderCursor: "cursor-1" },
        }),
      );
    });
    await threadsStore.getState().ensureThread(REF);
    expect(
      shouldPrefetchOlderOutline({
        outlineComplete: false,
        oldest: { entry: 5, item: 0 },
        newest: { entry: 15, item: 0 },
        firstVisible: { entry: 9, item: 0 },
      }),
    ).toBe(true);
    const fake = connectionStore.getState().client as FakeClient;
    const pageRequests: { cursor?: string; itemsView?: string; itemLimit?: number }[] = [];
    fake.on("thread/turns/list", (params) => {
      pageRequests.push(params);
      const first = pageRequests.length === 1;
      return {
        data: [
          turnFixture("turn_page", [
            itemFixture({
              id: first ? "item_3" : "item_1",
              turnId: "turn_page",
              position: { entry: first ? 3 : 1, item: 0 },
              transcriptKey: first ? "key_3" : "key_1",
            }),
          ]),
        ],
        ...(first ? { nextCursor: "cursor-2" } : {}),
        bootGeneration: "1",
        epoch: 1,
        snapshot: { incarnation: INCARNATION, length: first ? 41 : 42 },
      } as never;
    });
    const outcome = await prefetchOlderOutlineChunk(REF, "cursor-1");
    expect(outcome).toBe("applied");
    expect(pageRequests[0]).toMatchObject({ cursor: "cursor-1", itemsView: "outline" });
    expect(pageRequests[0]).not.toHaveProperty("fetchCursor");
    expect(pageRequests[0]).not.toHaveProperty("includeTurns");
    expect(port.writes.at(-1)).toBe("prepend");
    expect(outlineSessionForTests(REF)?.olderCursor).toBe("cursor-2");
    const afterFirst = await port.getSessionByRef(HUB, REF);
    expect(afterFirst.session?.items).toHaveLength(4);
    expect(afterFirst.session?.meta.oldestOutlinePosition).toEqual({ entry: 3, item: 0 });
    expect(afterFirst.session?.meta.outlineComplete).toBe(false);

    // The next midpoint crossing pages from the returned cursor instead of
    // asking for the chunk it already stored.
    const model = threadsStore.getState().threads.get(REF);
    if (model === undefined) throw new Error("thread model missing");
    prefetchOlderOutlineAtMidpoint(REF, model, { entry: 9, item: 0 });
    await settleOutlineWritesForTests();
    expect(pageRequests.map((request) => request.cursor)).toEqual(["cursor-1", "cursor-2"]);
    const stored = await port.getSessionByRef(HUB, REF);
    expect(stored.session?.items).toHaveLength(5);
    expect(stored.session?.meta.oldestOutlinePosition).toEqual({ entry: 1, item: 0 });
    expect(stored.session?.meta.outlineComplete).toBe(true);
  });

  it("auto-hydrates an omitted pending ask_user body", async () => {
    const askItem = itemFixture({
      id: "item_ask",
      turnId: "turn_0",
      type: "commandExecution",
      toolName: "ask_user",
      callId: "call_ask",
      status: "completed",
      argumentsJson: "{}",
    } as never);
    const outlineItem = { ...wireItemToModel(askItem), bodyOmitted: true, transcriptKey: "key_ask" };
    let requested: readonly { entry: number; item: number }[] = [];
    connectOutlineClient((client) => {
      client.on("evener/thread/history/items/fetch", (params) => {
        requested = params.positions;
        return {
          items: [
            { ...itemFixture({ id: "item_ask", turnId: "turn_0", type: "ask_user", text: "Which one?" } as never) },
          ],
          snapshot: { incarnation: INCARNATION, length: 40 },
        } as never;
      });
      client.on("thread/read", () => responseFixture());
    });
    await threadsStore.getState().ensureThread(REF);
    liveSession();
    const model = testThread(REF) as unknown as ThreadModel;
    model.askPending = true;
    heldHistory(model, 40, [{ id: "turn_0", items: [outlineItem] }]);
    hydrateOmittedAskUser(REF, model);
    await flushUntil(() => requested.length > 0, "ask_user body request");
    expect(requested[0]).toEqual({ entry: 1, item: 0 });
  });
});

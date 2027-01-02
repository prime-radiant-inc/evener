import "fake-indexeddb/auto";
import type { ThreadItem } from "@evener/appwire-client";
import { wireItemToModel, withDisplay } from "@evener/appwire-client";
import { deferred } from "@evener/appwire-client/testing/deferred";
import { nextMacrotask } from "@evener/appwire-client/testing/macrotask";
import { renderHook } from "@testing-library/react";
import { IDBFactory } from "fake-indexeddb";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { useTranscript } from "../panes/session/transcript/useTranscript";
import { IndexedDBTranscriptCachePort } from "./indexedDBTranscriptCache";
import {
  captureOutlineHistory,
  captureOutlineOverlay,
  clearOutlineCache,
  closeOutlineSession,
  flushLiveWrite,
  openCachedOutline,
  outlineSessionForTests,
  setOutlineRepairRequester,
  setOutlineWriteSuppressionReader,
  setTranscriptCachePortForTests,
  settleOutlineWritesForTests,
} from "./outlineTranscriptSync";
import { acquireBackgroundThread, putThreadModel, resetThreadsStoreForTests, threadsStore } from "./threads";
import {
  AbortOncePort,
  connectOutlineClient,
  connectSingleTurnOutlineClient,
  emitHistory,
  emitOverlayDelta,
  emitOverlayUpsert,
  flushUntil,
  GapOncePort,
  GatedOpenPort,
  GatedWritePort,
  HUB,
  INCARNATION,
  itemFixture,
  liveSession,
  RecordingPort,
  resetOutlineTestEnv,
  responseFixture,
  seedCachedOutline,
  servedOutline,
  teardownOutlineTestEnv,
  turnFixture,
  turnsFromRows,
} from "./threads.outlineCacheTestUtils";

let REF = "";
let THREAD_ID = "";
let port: RecordingPort;

beforeEach(() => {
  ({ ref: REF, threadId: THREAD_ID, port } = resetOutlineTestEnv());
});

afterEach(() => {
  teardownOutlineTestEnv();
});

describe("outline live history", () => {
  it.each([1, 128, 199])("keeps inline rows readable with %i retained messages", async (count) => {
    const disk = new IndexedDBTranscriptCachePort({ indexedDB: new IDBFactory() });
    setTranscriptCachePortForTests(disk);
    const turnId = "turn_0";
    const retained = Array.from({ length: count }, (_, index) =>
      itemFixture({
        id: `retained_${index}`,
        turnId,
        position: { entry: 1, item: index },
        text: `RESIDENT_SENTINEL_${index}`,
      }),
    );
    const target = itemFixture({ id: "target", turnId, position: { entry: 2, item: 0 } });
    // With 199 retained rows and the target, this oldest row falls outside the 200-body cache.
    const oldest =
      count === 199
        ? itemFixture({ id: "oldest", turnId, position: { entry: 0, item: 0 }, text: "COLD_SENTINEL" })
        : undefined;
    const items = [...retained, target];
    if (oldest) items.unshift(oldest);
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", () => responseFixture({ turns: [turnFixture(turnId, items)] }));
    });
    await threadsStore.getState().ensureThread(REF);
    await settleOutlineWritesForTests();
    const session = liveSession();
    const { hydrator } = session;
    const shown = (key: string) =>
      threadsStore
        .getState()
        .threads.get(REF)
        ?.history?.turns.flatMap((turn) => turn.items)
        .find((item) => item.transcriptKey === key);
    if (oldest) expect(hydrator.bodyFor(oldest)).toBeUndefined();
    const residents = retained.map((item) => hydrator.bodyFor(item));
    expect(residents.every((body) => body === undefined)).toBe(true);
    expect({ text: shown("target")?.text, version: shown("target")?.version }).toEqual({
      text: "hello",
      version: 1,
    });

    const deliver = async (item: ThreadItem, length: number) => {
      const before = hydrator.revision;
      emitHistory(fake, { length, items: [item] });
      await flushUntil(() => threadsStore.getState().threads.get(REF)?.history?.length === length, "history applied");
      return hydrator.revision - before;
    };
    const changed = { ...target, version: 2, text: "CHANGED_SENTINEL" };
    const full = { ...target, version: 3, text: "FILLED_SENTINEL" };
    const encode = vi.spyOn(TextEncoder.prototype, "encode");
    const repeated = () => encode.mock.calls.filter(([text]) => text?.includes("RESIDENT_SENTINEL_")).length;
    try {
      expect.soft(await deliver(changed, 41)).toBe(0);
      expect(hydrator.bodyFor(changed)).toBeUndefined();
      expect(shown("target")?.text).toBe(changed.text);
      await flushLiveWrite(session);
      await settleOutlineWritesForTests();
      const stored = (await disk.getSessionByRef(HUB, REF)).session;
      expect(stored?.items.find((row) => row.transcriptKey === target.id)?.item.text).toBe(changed.text);
      if (oldest) {
        expect.soft(repeated()).toBe(0);
        expect(hydrator.bodyFor(oldest)).toBeUndefined();
        expect(shown("oldest")?.text).toBe(oldest.text);
        hydrator.evictUnpinned();
        expect(hydrator.bodyFor(oldest)).toBeUndefined();
        encode.mockClear();
        expect(await deliver(full, 42)).toBe(0);
        expect(shown("target")?.text).toBe(full.text);
        expect(hydrator.bodyFor(full)).toBeUndefined();
        expect(encode.mock.calls.filter(([text]) => text?.includes("COLD_SENTINEL"))).toHaveLength(0);
        return;
      }
      expect.soft(await deliver({ ...full, bodyOmitted: true, text: "" }, 42)).toBe(0);
      expect(hydrator.bodyFor(full)).toBeUndefined();
      expect.soft(await deliver(full, 43)).toBe(0);
      expect(hydrator.bodyFor(full)).toBeUndefined();
      expect(shown("target")?.text).toBe(full.text);
      const observation = { ref: REF, causalKnown: true, resolvedAskLegacyCount: 2 };
      expect.soft(await deliver({ ...full, observation }, 44)).toBe(0);
      expect(hydrator.bodyFor(full)).toBeUndefined();
      expect(shown("target")?.resolvedAskLegacyCount).toBe(2);
      expect(repeated()).toBe(0);
    } finally {
      encode.mockRestore();
    }
    for (const [index, item] of retained.entries()) expect(hydrator.bodyFor(item)).toBe(residents[index]);
    hydrator.evictUnpinned();
    expect(hydrator.bodyFor(full)).toBeUndefined();
    await deliver(full, 45);
    expect(hydrator.bodyFor(full)).toBeUndefined();
    expect(shown("target")?.resolvedAskLegacyCount).toBe(2);
    expect(shown("target")?.text).toBe(full.text);
    await flushLiveWrite(session);
    await settleOutlineWritesForTests();
  });

  it.each(["agentMessage", "steering"] as const)(
    "caches confirmed %s as conversation and writes no optional body",
    async (type) => {
      let readParams: { itemsView?: string; heldSnapshot?: unknown } | undefined;
      const fake = connectOutlineClient((client) => {
        client.on("thread/read", (params) => {
          readParams = params;
          return responseFixture({
            turns: [turnFixture("turn_0", [itemFixture({ id: "item_0", turnId: "turn_0" })])],
          });
        });
      });
      await threadsStore.getState().ensureThread(REF);
      expect(readParams?.itemsView).toBe("outline");
      await settleOutlineWritesForTests();
      const session = liveSession();
      const bigText = "spilled body ".repeat(2000);
      const liveItem = itemFixture({
        id: "item_live",
        turnId: "turn_1",
        type,
        ...(type === "steering" ? { source: "user" } : {}),
        text: bigText,
        position: { entry: 2, item: 0 },
        transcriptKey: "key_live",
        version: 1,
      });
      emitHistory(fake, { length: 41, items: [liveItem] });
      await flushUntil(
        () =>
          threadsStore
            .getState()
            .threads.get(REF)
            ?.history?.turns.some((turn) => turn.items.some((item) => item.id === "item_live")) === true,
        "live row applied",
      );
      await flushLiveWrite(session);
      await settleOutlineWritesForTests();
      const liveModel = threadsStore.getState().threads.get(REF);
      const storedItem = liveModel?.history?.turns
        .flatMap((turn) => turn.items)
        .find((item) => item.id === "item_live");
      expect(storedItem?.bodyOmitted).toBe(true);
      expect(storedItem?.text.length).toBeLessThan(bigText.length);
      expect(
        session.hydrator.bodyFor({ transcriptKey: storedItem?.transcriptKey, version: storedItem?.version })?.text,
      ).toBe(bigText);
      expect(port.writes).toContain("delta");
      expect(port.bodies).toHaveLength(0);
      const cachedRow = (await port.getSessionByRef(HUB, REF)).session?.items.find(
        (row) => row.transcriptKey === "key_live",
      );
      expect(cachedRow?.item.text).toBe(bigText);
      expect(cachedRow?.textOmitted).toBeUndefined();

      closeOutlineSession(REF);
      const reopened = await openCachedOutline(undefined, REF);
      const restored = reopened?.model?.history?.turns
        .flatMap((turn) => turn.items)
        .find((item) => item.transcriptKey === "key_live");
      expect(restored?.text).toBe(bigText);
      expect(restored?.bodyOmitted).not.toBe(true);
    },
  );

  it("streams in the background without revisiting notices before the reader opens", async () => {
    const olderCursor = "cursor-1";
    const fake = connectSingleTurnOutlineClient({ olderCursor });
    const lease = acquireBackgroundThread(REF);
    const notice = itemFixture({ id: "notice:1", turnId: "turn_0", type: "systemMessage" });
    const stream = itemFixture({ id: "stream:1", turnId: "turn_0", text: "0", status: "inProgress" });
    try {
      await lease.ready;
      await settleOutlineWritesForTests();
      let noticeReads = 0;
      emitOverlayUpsert(fake, {
        key: notice.id,
        get kind() {
          noticeReads++;
          return "notice" as const;
        },
        turnId: notice.turnId,
        item: notice,
      });
      emitOverlayUpsert(fake, { key: stream.id, kind: "stream", turnId: stream.turnId, item: stream });
      expect(noticeReads).toBeGreaterThan(0);
      noticeReads = 0;
      const name = "session-2";
      fake.emitNotification({ method: "evener/thread/name/changed", params: { ref: REF, threadId: THREAD_ID, name } });
      vi.useFakeTimers({ toFake: ["Date"] });
      vi.setSystemTime(Date.now() + 1000);
      const fragments = Array.from({ length: 20 }, (_, i) => `:${i}`);
      for (const fragment of fragments) emitOverlayDelta(fake, stream.id, fragment);
      expect(noticeReads).toBe(0);

      const { result, unmount } = renderHook(() => useTranscript(REF));
      try {
        const items = result.current.model?.turns.flatMap((turn) => turn.items);
        expect(items?.find((item) => item.overlayKey === stream.id)?.pendingText?.join("")).toBe(
          stream.text + fragments.join(""),
        );
        expect(items?.find((item) => item.overlayKey === notice.id)?.id).toBe(notice.id);
      } finally {
        unmount();
      }
      await flushLiveWrite(liveSession());
      expect(port.outlines.at(-1)?.meta.cachedHeader).toMatchObject({ name, olderCursor, savedAt: Date.now() });
    } finally {
      vi.useRealTimers();
      await lease.release();
    }
    const reopened = await openCachedOutline(undefined, REF);
    expect(Object.keys(reopened?.model?.overlay ?? {})).toEqual([notice.id]);
  });

  it("reconciles the live notices after a cache restore, another holder's write or an overlay replacement", async () => {
    const fake = connectSingleTurnOutlineClient();
    await threadsStore.getState().ensureThread(REF);
    await settleOutlineWritesForTests();
    const stream = itemFixture({ id: "stream:1", turnId: "turn_0" });
    const notice = itemFixture({ id: "notice:1", turnId: "turn_0", type: "systemMessage", text: "1" });
    emitOverlayUpsert(fake, { key: stream.id, kind: "stream", turnId: stream.turnId, item: stream });
    emitOverlayUpsert(fake, { key: notice.id, kind: "notice", turnId: notice.turnId, item: notice });
    await flushLiveWrite(liveSession());
    emitOverlayDelta(fake, notice.id, "2");
    await flushLiveWrite(liveSession());
    expect(port.outlines.at(-1)?.meta.cachedHeader?.overlay?.[notice.id]?.item.text).toBe("12");

    emitOverlayDelta(fake, notice.id, "3");
    const cached = await openCachedOutline(undefined, REF);
    expect(cached?.model?.overlay?.[notice.id]?.item.text).toBe("12");
    emitOverlayDelta(fake, stream.id, "4");
    await flushLiveWrite(liveSession());
    expect(port.outlines.at(-1)?.meta.cachedHeader?.overlay?.[notice.id]?.item.text).toBe("123");

    const model = threadsStore.getState().threads.get(REF)!;
    captureOutlineOverlay(REF, {
      ...model,
      overlay: { [notice.id]: { key: notice.id, kind: "notice", turnId: notice.turnId, item: notice } },
    });
    await flushLiveWrite(liveSession());
    expect(port.outlines.at(-1)?.meta.cachedHeader?.overlay?.[notice.id]?.item.text).toBe(notice.text);
    emitOverlayDelta(fake, stream.id, "5");
    await flushLiveWrite(liveSession());
    expect(port.outlines.at(-1)?.meta.cachedHeader?.overlay?.[notice.id]?.item.text).toBe("123");

    putThreadModel(REF, withDisplay(model, model.history!, { [stream.id]: model.overlay![stream.id]! }));
    emitOverlayDelta(fake, stream.id, "6");
    await flushLiveWrite(liveSession());
    closeOutlineSession(REF);
    const reopened = await openCachedOutline(undefined, REF);
    expect(reopened?.model?.overlay).toEqual({});
  });

  it("keeps streamed overlay deltas out of durable storage and off the fence read", async () => {
    const fake = connectSingleTurnOutlineClient();
    await threadsStore.getState().ensureThread(REF);
    await settleOutlineWritesForTests();
    const session = liveSession();
    const writesBefore = port.writes.length;
    const fencesBefore = port.readFences.length;
    emitOverlayUpsert(fake, {
      key: "stream:1:agentMessage",
      kind: "stream",
      turnId: "turn_0",
      streamId: "1",
      item: itemFixture({ id: "stream_1", turnId: "turn_0", text: "Hello" }),
    });
    await flushUntil(
      () => threadsStore.getState().threads.get(REF)?.overlay?.["stream:1:agentMessage"] !== undefined,
      "stream overlay applied",
    );
    emitOverlayDelta(fake, "stream:1:agentMessage", " world");
    await flushUntil(
      () => threadsStore.getState().threads.get(REF)?.overlay?.["stream:1:agentMessage"]?.item.text === "Hello world",
      "stream delta applied",
    );
    expect(session.pending.headerDirty).toBe(false);
    expect(session.pending.items.size).toBe(0);
    expect(session.pending.turns.size).toBe(0);
    await flushLiveWrite(session);
    await settleOutlineWritesForTests();
    expect(port.writes.length).toBe(writesBefore);
    expect(port.readFences.length).toBe(fencesBefore);
    expect(
      (await port.getSessionByRef(HUB, REF)).session?.meta.cachedHeader?.overlay?.["stream:1:agentMessage"],
    ).toBeUndefined();
  });

  it("does not replace stored chat text when a same-version preview replays", async () => {
    const fake = connectSingleTurnOutlineClient();
    await threadsStore.getState().ensureThread(REF);
    await settleOutlineWritesForTests();
    const session = liveSession();
    const fullText = "recorded reply ".repeat(2000);
    const liveItem = itemFixture({
      id: "item_replay",
      turnId: "turn_1",
      text: fullText,
      position: { entry: 2, item: 0 },
      transcriptKey: "key_replay",
      version: 1,
    });
    emitHistory(fake, { length: 41, items: [liveItem] });
    await flushUntil(
      () =>
        threadsStore
          .getState()
          .threads.get(REF)
          ?.history?.turns.some((turn) => turn.items.some((item) => item.id === "item_replay")) === true,
      "full row applied",
    );
    await flushLiveWrite(session);
    await settleOutlineWritesForTests();
    const fullModel = threadsStore.getState().threads.get(REF);
    if (fullModel?.history === undefined) throw new Error("missing live history");
    const preview = {
      ...fullModel,
      history: {
        ...fullModel.history,
        turns: fullModel.history.turns.map((turn) => ({
          ...turn,
          items: turn.items.map((item) =>
            item.id === "item_replay"
              ? { ...item, text: "recorded reply", bodyOmitted: true as const, bodyBytes: fullText.length }
              : item,
          ),
        })),
      },
    };
    captureOutlineHistory(REF, preview, fullModel, true);
    await flushLiveWrite(session);
    await settleOutlineWritesForTests();
    const cachedRow = (await port.getSessionByRef(HUB, REF)).session?.items.find(
      (row) => row.transcriptKey === "key_replay",
    );
    expect(cachedRow?.item.text).toBe(fullText);
  });

  it.each(["large live", "short live", "short read"])("caches %s tool detail only on disclosure", async (source) => {
    const indexedDB = new IDBFactory();
    const disk = new IndexedDBTranscriptCachePort({ indexedDB });
    setTranscriptCachePortForTests(disk);
    const fullOutput = "tool output line\n".repeat(source === "large live" ? 200 : 1);
    const args = JSON.stringify({ command: `echo ${"x".repeat(source === "large live" ? 3000 : 1)}` });
    const toolItem = itemFixture({
      id: "cmd_live",
      turnId: "turn_1",
      type: "commandExecution",
      toolName: "run_shell_command",
      callId: "call_live",
      argumentsJson: args,
      output: fullOutput,
      raw: { detail: "timing data" },
      description: "Read build metadata",
      exitCode: 3,
      outlineMeta: { summaryTarget: "build.json" },
      status: "completed",
      position: { entry: 2, item: 0 },
      transcriptKey: "key_tool",
      version: 1,
    });
    const fake = connectSingleTurnOutlineClient();
    if (source === "short read") {
      fake.on("thread/read", () => responseFixture({ turns: [turnFixture("turn_1", [toolItem])] }));
    }
    await threadsStore.getState().ensureThread(REF);
    await settleOutlineWritesForTests();
    const session = liveSession();
    if (source !== "short read") {
      emitHistory(fake, { length: 41, items: [toolItem] });
    }
    await flushUntil(
      () =>
        threadsStore
          .getState()
          .threads.get(REF)
          ?.history?.turns.some((turn) => turn.items.some((item) => item.id === "cmd_live")) === true,
      "live tool row applied",
    );
    await flushLiveWrite(session);
    await settleOutlineWritesForTests();
    const stored = (await disk.getSessionByRef(HUB, REF)).session;
    expect(stored?.meta.bodyBytes).toBe(0);
    const readDetail = async () => (await disk.getBodies(HUB, session.cacheKey, ["key_tool"])).get("key_tool")?.item;
    expect(await readDetail()).toBeUndefined();
    const cachedRow = stored?.items.find((row) => row.transcriptKey === "key_tool");
    expect(cachedRow?.item.argumentsJSON).toBe("");
    expect(cachedRow?.item.output).toBe("");
    expect(cachedRow?.item.raw).toBeUndefined();
    expect(cachedRow?.item.bodyOmitted).toBe(true);
    expect(cachedRow?.item.bodyBytes).toBeGreaterThanOrEqual(Math.max(args.length, fullOutput.length));
    expect(cachedRow?.item.description).toBe(toolItem.description);
    expect(cachedRow?.item.exitCode).toBe(toolItem.exitCode);
    expect(cachedRow?.item.outlineMeta).toEqual(toolItem.outlineMeta);
    const demand = { position: { entry: 2, item: 0 }, transcriptKey: "key_tool", version: 1 };
    expect(session.hydrator.bodyFor(demand)?.output).toBe(fullOutput);
    session.hydrator.requestItems([demand], "disclosure", true);
    await expect.poll(readDetail).toMatchObject({ output: fullOutput, argumentsJSON: args, raw: toolItem.raw });

    closeOutlineSession(REF);
    setTranscriptCachePortForTests(new IndexedDBTranscriptCachePort({ indexedDB }));
    const reopened = await openCachedOutline(undefined, REF);
    const reopenedRow = reopened?.model?.history?.turns
      .flatMap((turn) => turn.items)
      .find((item) => item.transcriptKey === "key_tool");
    expect(reopenedRow?.bodyOmitted).toBe(true);
    const body = await reopened?.session?.hydrator.ensureBody(demand);
    expect(body?.output).toBe(fullOutput);
  });

  it("pauses live delta commits on a predecessor gap until a repair resumes them", async () => {
    const gapPort = new GapOncePort();
    setTranscriptCachePortForTests(gapPort);
    await seedCachedOutline(gapPort);
    connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          turns: [turnFixture("turn_0", [itemFixture({ id: "item_0", turnId: "turn_0" })])],
        }),
      );
    });
    await threadsStore.getState().ensureThread(REF);
    const session = liveSession();
    let repairs = 0;
    setOutlineRepairRequester(() => {
      repairs += 1;
    });
    const item = wireItemToModel(
      itemFixture({ id: "item_gap", turnId: "turn_1", position: { entry: 2, item: 0 }, text: "gap body" }),
    );
    if (session !== undefined) {
      session.pending.items.set("key_gap", { ...item, transcriptKey: "key_gap" });
      session.pending.authority = {
        bootGeneration: "1",
        epoch: 1,
        incarnation: INCARNATION,
        snapshotLength: 41,
      };
    }
    gapPort.gapNext = true;
    const outcome = await flushLiveWrite(session as never);
    expect(outcome).toBe("predecessor-gap");
    expect(session?.paused).toBe(true);
    expect(repairs).toBe(1);
    const pausedWrites = gapPort.writes.length;
    if (session !== undefined) {
      session.pending.items.set("key_gap_2", { ...item, transcriptKey: "key_gap_2" });
    }
    await flushLiveWrite(session as never);
    expect(gapPort.writes.length).toBe(pausedWrites);
    // An applied authoritative read is what resumes writes in production;
    // its commit clears the pause this test drove the session into.
    if (session !== undefined) session.paused = false;
    if (session !== undefined) {
      session.pending.items.set("key_gap_3", { ...item, transcriptKey: "key_gap_3" });
    }
    await flushLiveWrite(session as never);
    expect(session?.paused).toBe(false);
  });

  it("pauses and reconciles from the last committed cache snapshot after an aborted live write", async () => {
    resetThreadsStoreForTests();
    const abortPort = new GatedOpenPort();
    setTranscriptCachePortForTests(abortPort);
    await seedCachedOutline(abortPort, 40);

    const itemAborted = itemFixture({
      id: "item_aborted",
      turnId: "turn_1",
      position: { entry: 2, item: 0 },
      transcriptKey: "key_aborted",
      text: "aborted batch row",
      version: 1,
    });
    const itemLater = itemFixture({
      id: "item_later",
      turnId: "turn_1",
      position: { entry: 3, item: 0 },
      transcriptKey: "key_later",
      text: "later batch row",
      version: 1,
    });
    const itemResumed = itemFixture({
      id: "item_resumed",
      turnId: "turn_1",
      position: { entry: 4, item: 0 },
      transcriptKey: "key_resumed",
      text: "post-repair batch row",
      version: 1,
    });
    const serverLog: Array<{ readonly length: number; readonly item: ThreadItem }> = [];
    const readHeldLengths: Array<number | undefined> = [];
    let holdRepair = false;
    const repairStarted = deferred<void>();
    const repairGate = deferred<void>();

    const fake = connectOutlineClient((client) => {
      client.on("thread/read", async (params) => {
        const heldLen = params.heldSnapshot?.length;
        readHeldLengths.push(heldLen);
        if (heldLen === undefined) return servedOutline(abortPort);
        if (holdRepair) {
          holdRepair = false;
          repairStarted.resolve();
          await repairGate.promise;
        }
        const currentLength = serverLog.at(-1)?.length ?? 40;
        const changedItems = serverLog.filter((entry) => entry.length > heldLen).map((entry) => entry.item);
        return responseFixture({
          turns: [],
          response: {
            deltaOnly: true,
            snapshot: { incarnation: INCARNATION, length: currentLength },
            ...(changedItems.length > 0 ? { changes: { items: changedItems } } : {}),
          },
        });
      });
    });

    await threadsStore.getState().ensureThread(REF);
    expect(readHeldLengths).toEqual([40]);
    const session = liveSession();

    // Batch 1 arrives live at length 41, stays visible in memory, and aborts its durable write.
    serverLog.push({ length: 41, item: itemAborted });
    abortPort.abortNext = true;
    abortPort.holdGate();
    holdRepair = true;
    emitHistory(fake, { length: 41, items: [itemAborted] });
    const abortedOutcome = await flushLiveWrite(session as never);
    expect(abortedOutcome).toBe("skipped");
    try {
      await nextMacrotask();
      expect(readHeldLengths).toEqual([40, 40]);
      expect(abortPort.gateReached).toBe(false);
    } finally {
      abortPort.releaseGate();
    }
    expect(
      (threadsStore.getState().threads.get(REF)?.turns ?? []).flatMap((turn) => turn.items.map((item) => item.id)),
    ).toContain("item_aborted");

    // While cache recovery is still pending, another live batch at length 42
    // must not advance durable storage past 40 without key_aborted.
    serverLog.push({ length: 42, item: itemLater });
    if (session !== undefined) {
      const laterModel = wireItemToModel(itemLater);
      session.pending.items.set("key_later", { ...laterModel, transcriptKey: "key_later" });
      session.pending.authority = {
        bootGeneration: "1",
        epoch: 1,
        incarnation: INCARNATION,
        snapshotLength: 42,
      };
    }
    emitHistory(fake, { length: 42, items: [itemLater] });
    await flushLiveWrite(session as never);
    const midStored = await abortPort.getSessionByRef(HUB, REF);
    expect(midStored.session?.meta.snapshotLength).toBe(40);
    expect(midStored.session?.items.map((row) => row.transcriptKey)).not.toContain("key_later");

    // The cache repair read must reconcile from the last committed cache snapshot (40), not 41/42.
    await repairStarted.promise;
    expect(readHeldLengths.at(-1)).toBe(40);
    repairGate.resolve();
    await flushUntil(
      () => outlineSessionForTests(REF)?.paused === false && outlineSessionForTests(REF)?.cacheSnapshotLength === 42,
      "outline cache repair to finish",
    );
    await settleOutlineWritesForTests();

    const repaired = await abortPort.getSessionByRef(HUB, REF);
    expect(repaired.session?.meta.snapshotLength).toBe(42);
    expect(repaired.session?.items.map((row) => row.transcriptKey)).toEqual(["key_cached", "key_aborted", "key_later"]);

    // Live writes resume normally once repair commits.
    serverLog.push({ length: 43, item: itemResumed });
    emitHistory(fake, { length: 43, items: [itemResumed] });
    await flushLiveWrite(session as never);
    const afterResume = await abortPort.getSessionByRef(HUB, REF);
    expect(afterResume.session?.meta.snapshotLength).toBe(43);
    expect(afterResume.session?.items.map((row) => row.transcriptKey)).toContain("key_resumed");

    // Closing and reopening advertises 43 and retains every row across all batches.
    threadsStore.getState().releaseThread(REF);
    await settleOutlineWritesForTests();
    await threadsStore.getState().ensureThread(REF);
    const reopenedIds = (threadsStore.getState().threads.get(REF)?.turns ?? []).flatMap((turn) =>
      turn.items.map((item) => item.id),
    );
    expect(readHeldLengths).toEqual([40, 40, 43]);
    expect(reopenedIds).toContain("item_aborted");
    expect(reopenedIds).toContain("item_later");
    expect(reopenedIds).toContain("item_resumed");
  });

  it("records a newer boot generation on empty-delta confirmation so subsequent live batches persist", async () => {
    resetThreadsStoreForTests();
    const bootPort = new RecordingPort();
    setTranscriptCachePortForTests(bootPort);
    await seedCachedOutline(bootPort, 40);

    const itemAfterBoot = itemFixture({
      id: "item_after_boot",
      turnId: "turn_1",
      position: { entry: 2, item: 0 },
      transcriptKey: "key_after_boot",
      text: "sent on newer boot",
      version: 1,
    });

    const fake = connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          turns: [],
          response: {
            deltaOnly: true,
            bootGeneration: "2",
            epoch: 1,
            snapshot: { incarnation: INCARNATION, length: 40 },
          },
        }),
      );
    });

    await threadsStore.getState().ensureThread(REF);
    await settleOutlineWritesForTests();
    const session = liveSession();

    emitHistory(fake, { length: 41, items: [itemAfterBoot], bootGeneration: "2" });
    expect(await flushLiveWrite(session as never)).toBe("applied");
    const stored = await bootPort.getSessionByRef(HUB, REF);
    expect(stored.session?.meta.bootGeneration).toBe("2");
    expect(stored.session?.meta.snapshotLength).toBe(41);
    expect(stored.session?.items.map((row) => row.transcriptKey)).toEqual(["key_cached", "key_after_boot"]);
  });

  it("repairs and resumes live caching after a catch-up delta read write transiently aborts", async () => {
    resetThreadsStoreForTests();
    const abortPort = new AbortOncePort();
    setTranscriptCachePortForTests(abortPort);
    await seedCachedOutline(abortPort, 40);

    const itemCatchup = itemFixture({
      id: "item_catchup",
      turnId: "turn_1",
      position: { entry: 2, item: 0 },
      transcriptKey: "key_catchup",
      text: "recovered delta row",
      version: 1,
    });
    const itemLive = itemFixture({
      id: "item_after_catchup",
      turnId: "turn_1",
      position: { entry: 3, item: 0 },
      transcriptKey: "key_after_catchup",
      text: "live after recovery",
      version: 1,
    });
    const readHeldLengths: Array<number | undefined> = [];

    const fake = connectOutlineClient((client) => {
      client.on("thread/read", async (params) => {
        readHeldLengths.push(params.heldSnapshot?.length);
        if (params.heldSnapshot === undefined) return servedOutline(abortPort);
        return responseFixture({
          turns: [],
          response: {
            deltaOnly: true,
            snapshot: { incarnation: INCARNATION, length: 41 },
            changes: { items: [itemCatchup] },
          },
        });
      });
    });

    abortPort.abortAnyNext = true;
    await threadsStore.getState().ensureThread(REF);
    await flushUntil(
      () => outlineSessionForTests(REF)?.paused === false && outlineSessionForTests(REF)?.cacheSnapshotLength === 41,
      "catch-up read abort repair to finish",
    );
    await settleOutlineWritesForTests();
    expect(readHeldLengths).toEqual([40, 40]);

    emitHistory(fake, { length: 42, items: [itemLive] });
    expect(await flushLiveWrite(outlineSessionForTests(REF) as never)).toBe("applied");
    const stored = await abortPort.getSessionByRef(HUB, REF);
    expect(stored.session?.meta.snapshotLength).toBe(42);
    expect(stored.session?.items.map((row) => row.transcriptKey)).toEqual([
      "key_cached",
      "key_catchup",
      "key_after_catchup",
    ]);
  });

  it("repairs a watch-only include-turns outline session after an aborted live write and resumes caching", async () => {
    resetThreadsStoreForTests();
    const abortPort = new AbortOncePort();
    setTranscriptCachePortForTests(abortPort);
    await seedCachedOutline(abortPort, 40);

    const itemAborted = itemFixture({
      id: "item_watch_aborted",
      turnId: "turn_1",
      position: { entry: 2, item: 0 },
      transcriptKey: "key_watch_aborted",
      text: "watched aborted row",
      version: 1,
    });
    const itemResumed = itemFixture({
      id: "item_watch_resumed",
      turnId: "turn_1",
      position: { entry: 3, item: 0 },
      transcriptKey: "key_watch_resumed",
      text: "watched resumed row",
      version: 1,
    });
    const serverLog: Array<{ readonly length: number; readonly item: ThreadItem }> = [];
    const readHeldLengths: Array<number | undefined> = [];

    const fake = connectOutlineClient((client) => {
      client.on("thread/read", async (params) => {
        const heldLen = params.heldSnapshot?.length;
        readHeldLengths.push(heldLen);
        if (heldLen === undefined) return servedOutline(abortPort);
        const currentLength = serverLog.at(-1)?.length ?? 40;
        const changedItems = serverLog.filter((entry) => entry.length > heldLen).map((entry) => entry.item);
        return responseFixture({
          turns: [],
          response: {
            deltaOnly: true,
            snapshot: { incarnation: INCARNATION, length: currentLength },
            ...(changedItems.length > 0 ? { changes: { items: changedItems } } : {}),
          },
        });
      });
    });

    await threadsStore.getState().watchThread(REF, { includeTurns: true });
    expect(readHeldLengths).toEqual([40]);
    const session = liveSession();

    serverLog.push({ length: 41, item: itemAborted });
    abortPort.abortNext = true;
    emitHistory(fake, { length: 41, items: [itemAborted] });
    expect(await flushLiveWrite(session as never)).toBe("skipped");
    expect(
      (threadsStore.getState().watchedThreads.get(REF)?.turns ?? []).flatMap((turn) =>
        turn.items.map((item) => item.id),
      ),
    ).toContain("item_watch_aborted");

    await flushUntil(
      () => outlineSessionForTests(REF)?.paused === false && outlineSessionForTests(REF)?.cacheSnapshotLength === 41,
      "watched outline cache repair to finish",
    );
    await settleOutlineWritesForTests();
    expect(readHeldLengths).toEqual([40, 40]);

    serverLog.push({ length: 42, item: itemResumed });
    emitHistory(fake, { length: 42, items: [itemResumed] });
    await flushLiveWrite(session as never);
    const stored = await abortPort.getSessionByRef(HUB, REF);
    expect(stored.session?.meta.snapshotLength).toBe(42);
    expect(stored.session?.items.map((row) => row.transcriptKey)).toEqual([
      "key_cached",
      "key_watch_aborted",
      "key_watch_resumed",
    ]);
  });

  it("commits an accepted refresh read queued behind an in-flight write before a later live batch advances the durable snapshot", async () => {
    resetThreadsStoreForTests();
    const gatedPort = new GatedWritePort();
    setTranscriptCachePortForTests(gatedPort);
    await seedCachedOutline(gatedPort, 40);

    const itemFirst = itemFixture({
      id: "item_first",
      turnId: "turn_1",
      position: { entry: 2, item: 0 },
      transcriptKey: "key_first",
      text: "in-flight live row",
      version: 1,
    });
    const itemWaiting = itemFixture({
      id: "item_waiting",
      turnId: "turn_1",
      position: { entry: 3, item: 0 },
      transcriptKey: "key_waiting",
      text: "waiting live row",
      version: 1,
    });
    const itemQueued = itemFixture({
      id: "item_queued",
      turnId: "turn_1",
      position: { entry: 4, item: 0 },
      transcriptKey: "key_queued",
      text: "follow-up from refresh",
      version: 1,
    });
    const itemLater = itemFixture({
      id: "item_later",
      turnId: "turn_1",
      position: { entry: 5, item: 0 },
      transcriptKey: "key_later",
      text: "later live row",
      version: 1,
    });
    const serverLog: Array<{ readonly length: number; readonly item: ThreadItem }> = [];

    const fake = connectOutlineClient((client) => {
      client.on("thread/read", async (params) => {
        const currentLength = serverLog.at(-1)?.length ?? 40;
        if (params.heldSnapshot === undefined) {
          const stored = (await gatedPort.getSessionByRef(HUB, REF)).session;
          const rows = new Map<string, ThreadItem>();
          for (const row of stored?.items ?? []) {
            rows.set(row.item.transcriptKey ?? row.item.id, row.item as unknown as ThreadItem);
          }
          for (const entry of serverLog) rows.set(entry.item.transcriptKey ?? entry.item.id, entry.item);
          return responseFixture({
            turns: turnsFromRows([...rows.values()]),
            response: { snapshot: { incarnation: INCARNATION, length: currentLength } },
          });
        }
        const heldLen = params.heldSnapshot.length;
        const changedItems = serverLog.filter((entry) => entry.length > heldLen).map((entry) => entry.item);
        return responseFixture({
          turns: [],
          response: {
            deltaOnly: true,
            snapshot: { incarnation: INCARNATION, length: currentLength },
            ...(changedItems.length > 0 ? { changes: { items: changedItems } } : {}),
          },
        });
      });
    });

    await threadsStore.getState().ensureThread(REF);
    const session = liveSession();

    // Start a live write at length 41 and hold it inside putOutline.
    serverLog.push({ length: 41, item: itemFirst });
    gatedPort.holdGate();
    emitHistory(fake, { length: 41, items: [itemFirst] });
    const firstFlush = flushLiveWrite(session as never);
    await flushUntil(() => gatedPort.gateReached, "first live delta write to enter putOutline");

    // Queue a second live flush at length 42 ahead of the refresh while length 41
    // is still blocked in putOutline.
    serverLog.push({ length: 42, item: itemWaiting });
    emitHistory(fake, { length: 42, items: [itemWaiting] });
    const waitingFlush = flushLiveWrite(session as never);

    // While length 41 is still in flight and length 42 is waiting in the queue,
    // a refresh reads length 43 (item_queued), publishes it to threadsStore, and
    // retires its pending hydration.
    serverLog.push({ length: 43, item: itemQueued });
    await threadsStore.getState().refreshThread(REF);
    expect(
      (threadsStore.getState().threads.get(REF)?.turns ?? []).flatMap((turn) => turn.items.map((item) => item.id)),
    ).toContain("item_queued");

    // A later live frame at length 44 arrives after publication while length 42's
    // flush is still waiting; the waiting flush must not scoop up item_later/44
    // ahead of the refresh's cache write.
    serverLog.push({ length: 44, item: itemLater });
    emitHistory(fake, { length: 44, items: [itemLater] });
    const laterFlush = flushLiveWrite(session as never);

    gatedPort.releaseGate();
    await Promise.all([firstFlush, waitingFlush, laterFlush]);
    await settleOutlineWritesForTests();

    const stored = await gatedPort.getSessionByRef(HUB, REF);
    expect(stored.session?.meta.snapshotLength).toBe(44);
    expect(stored.session?.items.map((row) => row.transcriptKey)).toEqual([
      "key_cached",
      "key_first",
      "key_waiting",
      "key_queued",
      "key_later",
    ]);

    // Reopening advertises 44 (server answers empty delta) and retains item_queued.
    threadsStore.getState().releaseThread(REF);
    await settleOutlineWritesForTests();
    await threadsStore.getState().ensureThread(REF);
    const reopenedIds = (threadsStore.getState().threads.get(REF)?.turns ?? []).flatMap((turn) =>
      turn.items.map((item) => item.id),
    );
    expect(reopenedIds).toContain("item_waiting");
    expect(reopenedIds).toContain("item_queued");
    expect(reopenedIds).toContain("item_later");
  });

  it("installs a replacement incarnation session at authorization so intervening live rows commit after the replacement baseline", async () => {
    resetThreadsStoreForTests();
    const gatedPort = new GatedWritePort();
    setTranscriptCachePortForTests(gatedPort);
    await seedCachedOutline(gatedPort, 40);

    const INC_REBUILT = "inc-rebuilt";
    const itemOldLive = itemFixture({
      id: "item_old_live",
      turnId: "turn_1",
      position: { entry: 2, item: 0 },
      transcriptKey: "key_old_live",
      text: "old incarnation live row",
      version: 1,
    });
    const itemRebuilt = itemFixture({
      id: "item_rebuilt",
      turnId: "turn_rebuilt",
      position: { entry: 1, item: 0 },
      transcriptKey: "key_rebuilt",
      text: "rebuilt baseline row",
      version: 1,
    });
    const itemIntervening = itemFixture({
      id: "item_intervening",
      turnId: "turn_rebuilt",
      position: { entry: 2, item: 0 },
      transcriptKey: "key_intervening",
      text: "intervening rebuilt live row",
      version: 1,
    });
    const itemPostReplace = itemFixture({
      id: "item_post_replace",
      turnId: "turn_rebuilt",
      position: { entry: 3, item: 0 },
      transcriptKey: "key_post_replace",
      text: "post-replace live row",
      version: 1,
    });
    let rebuilt = false;
    const rebuiltLog: Array<{ readonly length: number; readonly item: ThreadItem }> = [];

    const fake = connectOutlineClient((client) => {
      client.on("thread/read", (params) => {
        if (!rebuilt) {
          return responseFixture({
            turns: [],
            response: { deltaOnly: true, snapshot: { incarnation: INCARNATION, length: 40 } },
          });
        }
        const held = params.heldSnapshot;
        const currentLength = rebuiltLog.at(-1)?.length ?? 10;
        if (held?.incarnation === INC_REBUILT) {
          const changed = rebuiltLog.filter((entry) => entry.length > held.length).map((entry) => entry.item);
          return responseFixture({
            turns: [],
            response: {
              deltaOnly: true,
              snapshot: { incarnation: INC_REBUILT, length: currentLength },
              ...(changed.length > 0 ? { changes: { items: changed } } : {}),
            },
          });
        }
        return responseFixture({
          turns: [turnFixture("turn_rebuilt", [itemRebuilt, ...rebuiltLog.map((entry) => entry.item)])],
          response: {
            replacedHeldHistory: true,
            snapshot: { incarnation: INC_REBUILT, length: currentLength },
          },
        });
      });
    });

    await threadsStore.getState().ensureThread(REF);
    const oldSession = outlineSessionForTests(REF);
    expect(oldSession?.incarnation).toBe(INCARNATION);

    // Hold an old-incarnation live write in flight.
    gatedPort.holdGate();
    emitHistory(fake, { length: 41, items: [itemOldLive] });
    const oldFlush = flushLiveWrite(oldSession as never);
    await flushUntil(() => gatedPort.gateReached, "old incarnation write to enter putOutline");

    // Index rebuilds to INC_REBUILT; resync read publishes while its durable replace waits behind oldFlush.
    rebuilt = true;
    await threadsStore.getState().refreshThread(REF);

    // An intervening live frame for INC_REBUILT arrives before the queued replace runs.
    rebuiltLog.push({ length: 11, item: itemIntervening });
    emitHistory(fake, { length: 11, incarnation: INC_REBUILT, items: [itemIntervening] });
    const interveningSession = outlineSessionForTests(REF);
    const interveningFlush = flushLiveWrite(interveningSession as never);

    gatedPort.releaseGate();
    await Promise.all([oldFlush, interveningFlush]);
    await settleOutlineWritesForTests();

    // A later live frame advances INC_REBUILT to 12; reopening must still contain item_intervening.
    rebuiltLog.push({ length: 12, item: itemPostReplace });
    emitHistory(fake, { length: 12, incarnation: INC_REBUILT, items: [itemPostReplace] });
    await flushLiveWrite(outlineSessionForTests(REF) as never);
    await settleOutlineWritesForTests();

    const stored = await gatedPort.getSessionByRef(HUB, REF);
    expect(stored.session?.meta.incarnation).toBe(INC_REBUILT);
    expect(stored.session?.meta.snapshotLength).toBe(12);
    expect(stored.session?.items.map((row) => row.transcriptKey)).toEqual([
      "key_rebuilt",
      "key_intervening",
      "key_post_replace",
    ]);

    threadsStore.getState().releaseThread(REF);
    await settleOutlineWritesForTests();
    await threadsStore.getState().ensureThread(REF);
    const reopenedIds = (threadsStore.getState().threads.get(REF)?.turns ?? []).flatMap((turn) =>
      turn.items.map((item) => item.id),
    );
    expect(reopenedIds).toContain("item_intervening");
    expect(reopenedIds).toContain("item_post_replace");
  });

  it("suppresses writes while keeping the hydrator readable and resumes later", async () => {
    connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          turns: [turnFixture("turn_0", [itemFixture({ id: "item_0", turnId: "turn_0" })])],
        }),
      );
    });
    await threadsStore.getState().ensureThread(REF);
    const session = liveSession();
    const item = wireItemToModel(
      itemFixture({ id: "item_suppressed", turnId: "turn_1", position: { entry: 2, item: 0 }, text: "kept body" }),
    );
    const withKey = { ...item, transcriptKey: "key_suppressed", version: 1 };
    setOutlineWriteSuppressionReader(() => true);
    session?.hydrator.remember([withKey]);
    session?.pending.items.set("key_suppressed", withKey);
    const writes = port.writes.length;
    await flushLiveWrite(session as never);
    expect(port.writes.length).toBe(writes);
    expect(session?.hydrator.bodyFor({ transcriptKey: "key_suppressed", version: 1 })?.text).toBe("kept body");
    setOutlineWriteSuppressionReader(() => false);
    session?.pending.items.set("key_suppressed", withKey);
    await flushLiveWrite(session as never);
    expect(port.writes.length).toBeGreaterThan(writes);
  });

  it("clears the durable outline cache through the port", async () => {
    connectOutlineClient((client) => {
      client.on("thread/read", () => responseFixture());
    });
    await threadsStore.getState().ensureThread(REF);
    const cleared = await clearOutlineCache();
    expect(cleared.epoch).toBeGreaterThan(0);
    expect((await port.getSessionByRef(HUB, REF)).session).toBeUndefined();
  });
});

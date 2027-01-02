import "fake-indexeddb/auto";
import type {
  ThreadItem,
  ThreadModel,
  ThreadReadParams,
  ThreadReadResponse,
  ThreadTurnsListResponse,
} from "@evener/appwire-client";
import { makeTranscriptDisplayConfig, projectThread, wireItemToModel } from "@evener/appwire-client";
import { deferred } from "@evener/appwire-client/testing/deferred";
import { callsTo } from "@evener/appwire-client/testing/fakeClient";
import { nextMacrotask } from "@evener/appwire-client/testing/macrotask";
import { act, renderHook, waitFor } from "@testing-library/react";
import { IDBFactory } from "fake-indexeddb";
import { useMemo } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { useFindInSession } from "../panes/session/find/useFindInSession";
import { retainedTranscriptReadView } from "../panes/session/transcript/transcriptReadView";
import { transcriptRowsForProjection } from "../panes/session/transcript/transcriptRows";
import { useTranscript } from "../panes/session/transcript/useTranscript";
import { conversationPaneLifetime } from "../shell/paneLifetime";
import type { OpenPaneRecord } from "../shell/workspace";
import { connectFakeClient } from "../testing/connectionTestUtils";
import { resetConnectionStoreForTests } from "./connection";
import { IndexedDBTranscriptCachePort } from "./indexedDBTranscriptCache";
import {
  currentTranscriptCachePort,
  flushLiveWrite,
  openCachedOutline,
  outlineCacheKey,
  outlineSessionForTests,
  prefetchOlderOutlineAtMidpoint,
  prefetchOlderOutlineChunk,
  setTranscriptCachePortForTests,
  settleOutlineWritesForTests,
} from "./outlineTranscriptSync";
import {
  acquireBackgroundThread,
  clearCachedSessions,
  previewCachedThread,
  releaseCachedThreadPreview,
  resetThreadsStoreForTests,
  threadsStore,
} from "./threads";
import {
  abortSettingsClear,
  connectOutlineClient,
  emitHistory,
  flushUntil,
  GatedOpenPort,
  HUB,
  INCARNATION,
  itemFixture,
  liveSession,
  metaFor,
  openPagedReader,
  outlineFeatureInitialize,
  outlineRow,
  previewResponse,
  type RecordingPort,
  resetOutlineTestEnv,
  responseFixture,
  savedPage,
  seedCachedOutline,
  seedLocalPages,
  teardownOutlineTestEnv,
  turnFixture,
  turnsFromRows,
  versionedRow,
} from "./threads.outlineCacheTestUtils";
import { useThreadClaim } from "./useThreadModel";

let REF = "";
let THREAD_ID = "";
let port: RecordingPort;

beforeEach(() => {
  ({ ref: REF, threadId: THREAD_ID, port } = resetOutlineTestEnv());
});

afterEach(() => {
  teardownOutlineTestEnv();
});

describe("cached outline open: find, backfill, and offline preview", () => {
  it("keeps reader demand when Find cancels a concurrent local step", async () => {
    const keys = await seedLocalPages(60);
    await previewCachedThread(REF);
    const { result, unmount } = renderHook(() => useTranscript(REF, "scrollback"));
    try {
      await act(async () => {
        result.current.findWindow?.step("older");
        const reading = result.current.loadOlder();
        result.current.cancelFindOlder();
        await reading;
      });
      expect(result.current.model?.turns.flatMap((turn) => turn.items.map((item) => item.id))).toEqual(keys);
      expect(result.current.findWindow?.model).toBeUndefined();
    } finally {
      unmount();
      releaseCachedThreadPreview(REF);
    }
  });

  it.each(["miss", "round trip", "failed read", "scroll past", "newer only"])("local Find: %s", async (mode) => {
    const keys = await openPagedReader(101, [0, 100]);
    const config = makeTranscriptDisplayConfig({ kind: "preset", level: "tools" });
    const { result, unmount } = renderHook(() => {
      const reader = useTranscript(REF, "scrollback");
      const model = reader.model;
      const rows = useMemo(() => (model ? transcriptRowsForProjection(projectThread(model, config)) : []), [model]);
      const find = useFindInSession({
        ...reader,
        ref: REF,
        paneId: "scrollback",
        disclosureScope: "scrollback",
        rows,
        config,
        listRef: { current: null },
        ownerDocument: document,
        jumpToRow() {},
        holdPosition() {},
        releaseHold() {},
        markGesture() {},
        olderLoading: reader.loadingOlder,
        ownsKeyboard: () => true,
        itemLoaded: (id) => model?.turns.some((turn) => turn.items.some((item) => item.id === id)) ?? false,
        transcriptMounted: true,
        cachePort: currentTranscriptCachePort(),
        hubScope: HUB,
        cacheKey: outlineCacheKey(HUB, REF, INCARNATION),
      });
      return { reader, find };
    });
    try {
      act(() => result.current.find.open());
      const shown = () => result.current.reader.model?.turns.flatMap((turn) => turn.items.map((item) => item.id));
      act(() => result.current.find.view?.setQuery(mode === "miss" ? "absent" : "needle"));
      expect(shown()).toEqual(keys.slice(-40));
      if (mode === "failed read") {
        const disk = currentTranscriptCachePort();
        if (!(disk instanceof IndexedDBTranscriptCachePort)) throw new Error("missing IndexedDB port");
        const reads = vi.spyOn(disk, "readOutlineWindow").mockRejectedValueOnce(new Error("storage unavailable"));
        act(() => result.current.find.view?.step(-1));
        await waitFor(() => expect(result.current.find.view?.status).toBe("incomplete"));
        expect(result.current.find.view).toMatchObject({ position: 1, count: 1, canStepOlder: true });
        expect(shown()).toEqual(keys.slice(-40));
        expect(reads).toHaveBeenCalledTimes(1);
      }
      act(() => result.current.find.view?.step(-1));
      if (mode === "miss") {
        await waitFor(() => expect(result.current.find.view?.status).toBe("none"));
        expect(shown()).toEqual(keys.slice(-40));
      } else {
        await waitFor(() => expect(result.current.find.view?.status).toBe("matches"));
        expect(shown()).toEqual(keys.slice(0, 100));
        if (mode === "scroll past") {
          act(() => result.current.reader.onVisiblePosition?.({ entry: 90, item: 0 }, { entry: 99, item: 0 }));
          await waitFor(() => expect(result.current.reader.hasNewer).toBe(false));
          expect(shown()).toEqual(keys.slice(1));
          expect(result.current.find.view).toMatchObject({ query: "needle", position: 0, canStepOlder: true });
          return;
        }
        if (mode === "newer only") {
          act(() => result.current.find.view?.setQuery("absent"));
          act(() => result.current.find.view?.step(1));
          expect(result.current.find.view?.status).toBe("searching");
          await waitFor(() => expect(result.current.find.view?.status).toBe("none"));
          expect(shown()).toEqual(keys.slice(0, 100));
          act(() => result.current.find.view?.setQuery("needle 100"));
          expect(result.current.find.view?.count).toBe(0);
        }
        expect(result.current.find.view?.canStepNewer).toBe(true);
        act(() => result.current.find.view?.step(1));
        await waitFor(() => expect(result.current.find.view?.status).toBe("matches"));
        expect(shown()?.at(-1)).toBe(keys.at(-1));
        expect(result.current.find.view?.position).toBe(1);
      }
    } finally {
      unmount();
      releaseCachedThreadPreview(REF);
    }
  });

  it("keeps the first live batch reachable when the opening cut had no rows", async () => {
    resetThreadsStoreForTests();
    const disk = new IndexedDBTranscriptCachePort({ indexedDB: new IDBFactory() });
    setTranscriptCachePortForTests(disk);
    const client = connectOutlineClient((fake) =>
      fake.on("thread/read", () =>
        responseFixture({
          snapshot: { incarnation: INCARNATION, length: 0 },
        }),
      ),
    );
    await threadsStore.getState().ensureThread(REF);
    await settleOutlineWritesForTests();
    const items = Array.from({ length: 42 }, (_, entry) =>
      itemFixture({
        id: `first_${entry}`,
        turnId: "turn",
        position: { entry, item: 0 },
      }),
    );
    emitHistory(client, { length: items.length, items });
    await flushLiveWrite(liveSession());
    const { result, unmount } = renderHook(() => useTranscript(REF));
    try {
      expect(result.current.model?.turns[0]?.items).toHaveLength(40);
      expect(result.current.hasOlder).toBe(true);
      await act(() => result.current.loadOlder());
      expect(result.current.model?.turns[0]?.items).toHaveLength(42);
      expect((await disk.readOutlineWindow(HUB, REF, 1)).window?.meta.oldestOutlinePosition).toEqual(
        items[0]?.position,
      );
    } finally {
      unmount();
      threadsStore.getState().releaseThread(REF);
    }
  });

  it("keeps a joined reader's row when another tab saved it first and the tail trims past it", async () => {
    resetThreadsStoreForTests();
    const indexedDB = new IDBFactory();
    setTranscriptCachePortForTests(new IndexedDBTranscriptCachePort({ indexedDB }));
    const rows = Array.from({ length: 90 }, (_, entry) => outlineRow(entry));
    const later = [outlineRow(90), outlineRow(91)];
    const opened = 45;
    const client = connectOutlineClient((fake) =>
      fake.on("thread/read", () =>
        responseFixture({
          snapshot: { incarnation: INCARNATION, length: opened },
          turns: turnsFromRows(rows.slice(0, opened)),
        }),
      ),
    );
    await threadsStore.getState().ensureThread(REF);
    await settleOutlineWritesForTests();
    const { result, unmount } = renderHook(() => useTranscript(REF));
    const shown = () => result.current.model?.turns.flatMap((turn) => turn.items.map((item) => item.id));
    const otherTab = new IndexedDBTranscriptCachePort({ indexedDB });
    try {
      await act(() => result.current.loadOlder());
      const session = liveSession();
      const saved = await otherTab.putOutline({
        hubScope: HUB,
        cacheKey: session.cacheKey,
        mode: "delta",
        fence: session.fence,
        sourceAuthority: { ...session.storedAuthority, snapshotLength: rows.length },
        baseSnapshotLength: opened,
        meta: metaFor(session.cacheKey, rows.length),
        items: rows.slice(opened).map((row) => ({
          transcriptKey: row.id,
          position: row.position as NonNullable<ThreadItem["position"]>,
          version: 1,
          item: wireItemToModel(row),
        })),
        turns: [],
      });
      expect(saved).toBe("applied");
      const readDelta = (length: number, items: ThreadItem[]) =>
        act(async () => {
          client.on("thread/read", () =>
            responseFixture({
              snapshot: { incarnation: INCARNATION, length },
              response: { deltaOnly: true, changes: { items, turns: [] } },
            }),
          );
          await threadsStore.getState().refreshThread(REF);
          await settleOutlineWritesForTests();
        });
      await readDelta(opened + 1, rows.slice(opened, opened + 1));
      expect(session.cacheSnapshotLength).toBe(opened);
      expect(shown()?.at(-1)).toBe(rows[opened]?.id);
      await act(async () => {
        emitHistory(client, { length: rows.length, items: rows.slice(opened + 1) });
        expect(await flushLiveWrite(session)).toBe("applied");
      });
      expect(threadsStore.getState().threads.get(REF)?.turns[0]?.items[0]?.id).toBe(rows[50]?.id);
      expect(shown()).toEqual(rows.map((row) => row.id));
      // The tail still owns a temporary row that is present when it trims.
      const preview = itemFixture({
        id: "preview",
        turnId: "turn",
        position: { entry: 90, item: 0xffffffff },
        ephemeralFlush: true,
      });
      await readDelta(91, [...later.slice(0, 1), preview]);
      expect(shown()?.at(-1)).toBe(preview.id);
      await act(async () => {
        emitHistory(client, { length: 92, items: later.slice(1) });
        expect(await flushLiveWrite(session)).toBe("applied");
      });
      expect(shown()).toEqual([...rows, ...later].map((row) => row.id));
    } finally {
      otherTab.close();
      unmount();
      threadsStore.getState().releaseThread(REF);
    }
  });

  it("retires a temporary communicate preview from pinned and paged readers and Find", async () => {
    resetThreadsStoreForTests();
    setTranscriptCachePortForTests(new IndexedDBTranscriptCachePort({ indexedDB: new IDBFactory() }));
    const rows = Array.from({ length: 41 }, (_, entry) =>
      itemFixture({ id: `row_${entry}`, turnId: "turn", position: { entry, item: 0 } }),
    );
    const preview = itemFixture({
      id: "preview",
      turnId: "turn",
      position: { entry: 40, item: 0xffffffff },
      ephemeralFlush: true,
    });
    const client = connectOutlineClient((fake) =>
      fake.on("thread/read", () =>
        responseFixture({
          snapshot: { incarnation: INCARNATION, length: rows.length },
          turns: turnsFromRows([...rows, preview]),
        }),
      ),
    );
    await threadsStore.getState().ensureThread(REF);
    await settleOutlineWritesForTests();
    const { result, unmount } = renderHook(() => [useTranscript(REF, "pinned"), useTranscript(REF, "paged")] as const);
    const ids = (model?: ThreadModel) => model?.turns[0]?.items.map((item) => item.id);
    try {
      act(() => result.current[0].onVisiblePosition?.(rows[10]?.position, rows[20]?.position));
      await act(async () => {
        result.current[0].findWindow?.step("older");
        await result.current[1].loadOlder();
      });
      await waitFor(() => expect(ids(result.current[0].findWindow?.model)?.[0]).toBe(rows[0]?.id));
      for (const reader of result.current) expect(ids(reader.model)?.at(-1)).toBe(preview.id);
      const recorded = itemFixture({ id: "recorded", turnId: "turn", position: { entry: 41, item: 0 } });
      await act(async () => {
        emitHistory(client, { length: 42, items: [recorded] });
        await flushLiveWrite(liveSession());
      });
      for (const model of [
        threadsStore.getState().threads.get(REF),
        ...result.current.map((r) => r.model),
        result.current[0].findWindow?.model,
      ]) {
        expect(ids(model)?.slice(-2)).toEqual([rows.at(-1)?.id, recorded.id]);
      }
    } finally {
      unmount();
      threadsStore.getState().releaseThread(REF);
    }
  });

  it.each(["delta", "full"])("keeps the updates that overtake an older %s answer, also on disk", async (mode) => {
    const rows = Array.from({ length: 5 }, (_, entry) => outlineRow(entry, entry + 1));
    const snapshot = (length: number) => ({ incarnation: INCARNATION, length });
    const client = connectOutlineClient((fake) =>
      fake.on("thread/read", () => responseFixture({ snapshot: snapshot(2), turns: turnsFromRows(rows.slice(0, 2)) })),
    );
    const shown = () =>
      threadsStore
        .getState()
        .threads.get(REF)
        ?.turns.flatMap((turn) => turn.items.map((item) => item.id));
    try {
      await threadsStore.getState().ensureThread(REF);
      await settleOutlineWritesForTests();
      const answer = deferred<ThreadReadResponse>();
      let asked: ThreadReadParams | undefined;
      client.on("thread/read", (params) => {
        asked = params;
        return answer.promise;
      });
      const refreshed = threadsStore.getState().refreshThread(REF);
      await flushUntil(() => asked !== undefined, "the read");
      // The source answered at 3 and recorded one more row, which arrives first.
      emitHistory(client, { length: 3, items: rows.slice(2, 3) });
      client.emitNotification({
        method: "thread/status/changed",
        params: { ref: REF, threadId: THREAD_ID, status: { type: "active" } },
      });
      emitHistory(client, { length: 4, items: rows.slice(3, 4) });
      answer.resolve(
        mode === "delta"
          ? responseFixture({
              snapshot: snapshot(3),
              response: { deltaOnly: true, changes: { items: rows.slice(2, 3), turns: [] } },
            })
          : responseFixture({
              snapshot: snapshot(3),
              turns: turnsFromRows(rows.slice(0, 3)),
            }),
      );
      await refreshed;
      expect(shown()).toEqual(rows.slice(0, 4).map((row) => row.id));
      expect(threadsStore.getState().threads.get(REF)?.status.type).toBe("active");
      emitHistory(client, { length: 5, items: rows.slice(4) });
      expect(shown()).toEqual(rows.map((row) => row.id));
      await settleOutlineWritesForTests();
      await flushLiveWrite(liveSession());
      const saved = (await port.getSessionByRef(HUB, REF)).session;
      expect(saved?.meta.snapshotLength).toBe(5);
      expect(saved?.items.map((row) => row.transcriptKey).sort()).toEqual(rows.map((row) => row.id));
    } finally {
      threadsStore.getState().releaseThread(REF);
    }
  });

  it.each([undefined, "earlier", "saved"])("pages trimmed rows after Settings Clear (%s)", async (olderCursor) => {
    resetThreadsStoreForTests();
    const disk = new IndexedDBTranscriptCachePort({ indexedDB: new IDBFactory() });
    setTranscriptCachePortForTests(disk);
    const saved = olderCursor === "saved";
    const rows = Array.from({ length: 85 }, (_, entry) => outlineRow(entry));
    const snapshot = { incarnation: INCARNATION, length: rows.length };
    const initial = responseFixture({
      snapshot,
      turns: turnsFromRows(olderCursor ? rows.slice(1) : rows),
      response: olderCursor ? { olderCursor } : {},
    });
    initial.thread.evener.capabilities = { ...initial.thread.evener.capabilities, pageBefore: true };
    const requests: unknown[] = [];
    const client = connectOutlineClient((fake) => {
      fake.on("thread/read", () => initial);
      fake.on("thread/turns/list", ({ before, cursor }) => {
        requests.push({ before, cursor });
        const end = before?.entry ?? 1;
        if (saved) return savedPage(rows, end);
        return { data: turnsFromRows(rows.slice(0, end)), bootGeneration: "1", epoch: 1, snapshot };
      });
    });
    await threadsStore.getState().ensureThread(REF);
    await settleOutlineWritesForTests();
    const { result, unmount } = renderHook(() => useTranscript(REF, "live"));
    const shown = () => result.current.model?.turns.flatMap((turn) => turn.items.map((item) => item.id));
    try {
      expect(shown()).toEqual(rows.slice(45).map((row) => row.id));
      if (saved) {
        await act(() => result.current.loadOlder());
        await act(() => result.current.loadOlder());
        await act(async () => {
          emitHistory(client, { length: 86, items: [outlineRow(80, 2)] });
          await flushLiveWrite(liveSession());
        });
        await abortSettingsClear();
        expect(shown()).toEqual(rows.map((row) => row.id));
        expect(result.current.hasOlder).toBe(false);
        expect(requests.splice(0)).toEqual([{ cursor: "saved" }]);
      }
      await act(async () => expect((await clearCachedSessions()).committed).toBe(true));
      for (const entry of saved ? [45, 5] : [45]) {
        expect(result.current.hasOlder).toBe(true);
        expect(shown()).toEqual(rows.slice(entry).map((row) => row.id));
        await act(() => result.current.loadOlder());
        expect(requests.splice(0)).toEqual([{ before: { entry, item: 0 }, cursor: saved ? undefined : olderCursor }]);
      }
      expect(shown()).toEqual(rows.map((row) => row.id));
      await act(async () => {
        emitHistory(client, { length: 87, items: [outlineRow(84, 2)] });
        await settleOutlineWritesForTests();
      });
      expect(result.current.model?.turns[0]?.items.at(-1)?.version).toBe(2);
      expect(result.current.hasOlder).toBe(false);
      expect(threadsStore.getState().cacheLifetimes.get(REF)?.suppressed).toBe(true);
      expect((await disk.getSessionByRef(HUB, REF)).session).toBeUndefined();
    } finally {
      unmount();
      threadsStore.getState().releaseThread(REF);
    }
  });

  it.each([
    ["background", 0, false],
    ["background", 45, false],
    ["background", 45, true],
    ["closed", 0, true],
    ["replaced", 0, false],
    ["replaced", 45, false],
  ] as const)(
    "restores a %s reader on remount after edits and %i appends (saved prefix: %s)",
    async (owner, count, saved) => {
      resetThreadsStoreForTests();
      const disk = new IndexedDBTranscriptCachePort({ indexedDB: new IDBFactory() });
      setTranscriptCachePortForTests(disk);
      const row = versionedRow;
      const rows = Array.from({ length: 85 }, (_, index) => row(index));
      const snapshot = { incarnation: INCARNATION, length: rows.length };
      const client = connectOutlineClient((fake) => {
        fake.on("thread/read", () =>
          responseFixture({
            turns: turnsFromRows(saved ? rows.slice(1) : rows),
            response: saved ? { olderCursor: "earlier" } : {},
            snapshot,
          }),
        );
        fake.on("thread/turns/list", () => savedPage(rows, 1));
      });
      const pane: OpenPaneRecord = { id: "background-return", type: "session", params: { ref: REF }, slot: "main" };
      const view = retainedTranscriptReadView(conversationPaneLifetime(pane), REF, "session");
      await threadsStore.getState().ensureThread(REF);
      const lease = owner === "closed" ? undefined : acquireBackgroundThread(REF);
      await lease?.ready;
      await settleOutlineWritesForTests();
      const session = liveSession();
      const first = renderHook(() => useTranscript(REF, view));
      try {
        await act(() => first.result.current.loadOlder());
        if (saved) await act(() => first.result.current.loadOlder());
        expect(first.result.current.model?.turns[0]?.items[2]).toMatchObject({ id: "row_2", version: 1 });
        view.setCapture({ anchorId: "row_2", anchorOffset: -120, normalizedOffset: 0, followingBottom: false });
      } finally {
        first.unmount();
        threadsStore.getState().releaseThread(REF);
      }
      expect(session.readers.size).toBe(0);
      const appended = Array.from({ length: count }, (_, i) => row(85 + i));
      const replacement = [...rows, ...appended].slice(-40);
      if (owner === "replaced") {
        client.on("thread/read", () =>
          responseFixture({
            turns: turnsFromRows(replacement),
            response: {
              replacedHeldHistory: true,
              olderCursor: "earlier",
            },
            snapshot: { ...snapshot, length: 86 + count },
          }),
        );
        await threadsStore.getState().refreshThread(REF);
      } else if (lease) {
        emitHistory(client, { length: 86 + count, items: [row(2, 2), row(84, 2), ...appended] });
        await flushLiveWrite(session);
      } else {
        expect(outlineSessionForTests(REF)).toBeUndefined();
        rows[2] = row(2, 2);
        rows[84] = row(84, 2);
        await threadsStore.getState().ensureThread(REF);
        expect(liveSession()).not.toBe(session);
      }
      await settleOutlineWritesForTests();
      const stored = await disk.readOutlineWindow(HUB, REF, 1, { after: { entry: 1, item: 0 } });
      if (owner === "replaced") expect(stored.window?.items[0]?.transcriptKey).toBe(replacement[0]?.id);
      else expect(stored.window?.items[0]).toMatchObject({ transcriptKey: "row_2", version: 2 });
      if (lease) {
        await threadsStore.getState().ensureThread(REF);
        expect(liveSession()).toBe(session);
      }
      const returned = renderHook(() => useTranscript(REF, view));
      try {
        const shown = () => returned.result.current.model?.turns[0]?.items;
        await waitFor(() => expect(shown()).toBeDefined());
        if (owner === "replaced") {
          expect(shown()?.map((item) => item.id)).toEqual(replacement.map((item) => item.id));
          expect(returned.result.current.hasOlder).toBe(true);
          return;
        }
        if (count) {
          act(() => returned.result.current.onVisiblePosition?.(rows[80]?.position, rows[84]?.position, true));
          await waitFor(() => expect(shown()?.at(-1)?.id).toBe(appended.at(-1)?.id));
        }
        expect(shown()?.map((item) => item.id)).toEqual([...rows, ...appended].map((item) => item.id));
        for (const entry of [2, 84]) {
          expect(shown()?.[entry]).toMatchObject({ id: `row_${entry}`, version: 2, text: row(entry, 2).text });
        }
      } finally {
        returned.unmount();
        view.dispose();
        threadsStore.getState().releaseThread(REF);
        await lease?.release();
      }
    },
  );

  it("finishes a local older step during a live edit and keeps later edits and appends current", async () => {
    resetThreadsStoreForTests();
    const disk = new IndexedDBTranscriptCachePort({ indexedDB: new IDBFactory() });
    setTranscriptCachePortForTests(disk);
    const row = versionedRow;
    const client = connectOutlineClient((fake) =>
      fake.on("thread/read", () =>
        responseFixture({
          turns: [
            turnFixture(
              "turn",
              Array.from({ length: 85 }, (_, i) => row(i)),
            ),
          ],
          snapshot: { incarnation: INCARNATION, length: 85 },
        }),
      ),
    );
    await threadsStore.getState().ensureThread(REF);
    await settleOutlineWritesForTests();
    const { result, unmount } = renderHook(
      () => [useTranscript(REF, "scrollback"), useTranscript(REF, "live")] as const,
    );
    const rows = (pane: 0 | 1) => result.current[pane].model?.turns.flatMap((turn) => turn.items);
    try {
      expect(rows(1)).toHaveLength(40);
      await act(async () => {
        emitHistory(client, { length: 86, items: [row(2, 2)] });
        await Promise.all([result.current[0].loadOlder(), flushLiveWrite(liveSession())]);
      });
      expect(rows(0)).toHaveLength(85);
      expect(rows(0)?.[2]).toMatchObject({ id: "row_2", version: 2 });
      await act(async () => {
        emitHistory(client, { length: 87, items: [{ ...row(1, 2), text: "a".repeat(20_000) }, row(86)] });
        await flushLiveWrite(liveSession());
        await settleOutlineWritesForTests();
      });
      expect(rows(1)).toHaveLength(40);
      expect(rows(1)?.at(-1)?.id).toBe("row_86");
      expect(rows(0)?.[1]?.version).toBe(2);
      expect(rows(0)?.[1]?.bodyOmitted).toBe(true);
      expect(rows(0)).toHaveLength(86);
      const cached = await disk.readOutlineWindow(HUB, REF, 1, { after: { entry: 0, item: 0 } });
      expect(cached.window?.items[0]).toMatchObject({ transcriptKey: "row_1", version: 2 });
      const anchor = rows(1)?.[5];
      act(() => result.current[1].onVisiblePosition?.(anchor?.position, rows(1)?.[8]?.position));
      const appended = Array.from({ length: 45 }, (_, i) => row(87 + i));
      await act(async () => {
        emitHistory(client, { length: 132, items: appended });
        await flushLiveWrite(liveSession());
      });
      expect(
        rows(0)
          ?.slice(85)
          .map((item) => item.id),
      ).toEqual([row(86), ...appended].map((item) => item.id));
      expect(rows(1)?.[5]?.id).toBe(anchor?.id);
      // The anchored row is outside the shared tail, but still held by both panes.
      expect(anchor).toMatchObject({ id: "row_51", version: 1 });
      await act(async () => {
        emitHistory(client, { length: 133, items: [row(51, 2)] });
        result.current[1].findWindow?.step("older");
        await Promise.all([result.current[1].loadOlder(), flushLiveWrite(liveSession())]);
      });
      await waitFor(() => expect(result.current[1].findWindow?.model?.turns[0]?.items[0]?.id).toBe("row_0"));
      const stored = await disk.readOutlineWindow(HUB, REF, 1, { after: { entry: 50, item: 0 } });
      expect(stored.window?.items[0]).toMatchObject({ transcriptKey: anchor?.id, version: 2 });
      expect(rows(0)?.[51]?.version).toBe(2);
      expect(rows(1)?.[0]?.id).toBe("row_0");
      expect(rows(1)?.[51]).toMatchObject({ id: anchor?.id, version: 2 });
      act(() => result.current[1].findWindow?.land());
      expect(rows(1)?.[51]).toMatchObject({ id: anchor?.id, version: 2 });
      act(() => result.current[1].returnToLive?.());
      expect(rows(1)).toHaveLength(40);
      const burst = Array.from({ length: 1900 }, (_, i) => row(133 + i));
      await act(async () => {
        emitHistory(client, { length: 2033, items: burst });
        await flushLiveWrite(liveSession());
      });
      expect(rows(0)).toHaveLength(2000);
      expect(rows(0)?.[1]?.id).toBe("row_1");
      expect(result.current[0].hasNewer).toBe(true);
      expect(rows(1)?.at(-1)?.id).toBe(burst.at(-1)?.id);
      unmount();
      emitHistory(client, { length: 2034, items: [row(1, 3)] });
      await flushLiveWrite(liveSession());
      expect(liveSession().readers.size).toBe(0);
      expect(threadsStore.getState().threads.get(REF)?.turns[0]?.items).toHaveLength(40);
      expect(
        (await disk.readOutlineWindow(HUB, REF, 2, { before: { entry: 2, item: 0 } })).window?.items.at(-1)?.version,
      ).toBe(3);
    } finally {
      unmount();
      threadsStore.getState().releaseThread(REF);
    }
  });

  it("shares an outstanding older outline page with the reader", async () => {
    resetThreadsStoreForTests();
    const disk = new IndexedDBTranscriptCachePort({ indexedDB: new IDBFactory() });
    setTranscriptCachePortForTests(disk);
    const writes = vi.spyOn(disk, "putOutline");
    const page = { bootGeneration: "1", epoch: 1, snapshot: { incarnation: INCARNATION, length: 40 } };
    const pending = deferred<void>();
    const requestsForCursor: string[] = [];
    const client = connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({ response: { olderCursor: "earlier" }, turns: turnsFromRows([outlineRow(2)]) }),
      );
      client.on("thread/turns/list", async ({ cursor }) => {
        if (cursor === "earlier") return { ...page, data: turnsFromRows([outlineRow(1)]), nextCursor: "first" };
        requestsForCursor.push(String(cursor));
        await pending.promise;
        return { ...page, data: turnsFromRows([outlineRow(0)]) };
      });
    });
    await threadsStore.getState().ensureThread(REF);
    await settleOutlineWritesForTests();
    await threadsStore.getState().loadOlderTurns(REF);
    expect(requestsForCursor).toEqual(["first"]);
    await prefetchOlderOutlineChunk(REF, "earlier");
    expect(callsTo(client, "thread/turns/list")).toBe(2);
    const reader = threadsStore.getState().loadOlderTurns(REF);
    await nextMacrotask();
    pending.resolve();
    await reader;
    await settleOutlineWritesForTests();
    expect(requestsForCursor).toHaveLength(1);
    expect(writes.mock.calls.filter(([write]) => write.mode === "prepend")).toHaveLength(2);
    expect((await disk.readOutlineWindow(HUB, REF, 3)).window?.items.map((row) => row.position.entry)).toEqual([
      0, 1, 2,
    ]);
    expect(threadsStore.getState().threads.get(REF)?.olderCursor).toBeUndefined();
    expect(liveSession().outlineComplete).toBe(true);
  });

  it("retries an outstanding older page after a reader and midpoint prefetch share a rejection", async () => {
    const pending = deferred<ThreadTurnsListResponse>();
    const client = connectOutlineClient((fake) => {
      fake.on("thread/read", () =>
        responseFixture({ response: { olderCursor: "first" }, turns: turnsFromRows([outlineRow(1)]) }),
      );
      fake.on("thread/turns/list", () => pending.promise);
    });
    await threadsStore.getState().ensureThread(REF);
    await settleOutlineWritesForTests();
    const reader = threadsStore.getState().loadOlderTurns(REF);
    await nextMacrotask();
    expect(callsTo(client, "thread/turns/list")).toBe(1);
    prefetchOlderOutlineAtMidpoint(REF, threadsStore.getState().threads.get(REF)!, { entry: 1, item: 0 });
    const failure = new Error("read failed");
    pending.reject(failure);
    await expect(reader).rejects.toBe(failure);
    await settleOutlineWritesForTests();
    expect(callsTo(client, "thread/turns/list")).toBe(1);
    expect(threadsStore.getState().threads.get(REF)?.olderCursor).toBe("first");
    const retry = deferred<ThreadTurnsListResponse>();
    client.on("thread/turns/list", () => retry.promise);
    const retrying = threadsStore.getState().loadOlderTurns(REF);
    await nextMacrotask();
    const prefetch = prefetchOlderOutlineChunk(REF, "first");
    retry.resolve({
      data: turnsFromRows([outlineRow(0)]),
      bootGeneration: "1",
      epoch: 1,
      snapshot: { incarnation: INCARNATION, length: 40 },
    });
    await retrying;
    expect(await prefetch).toBe("applied");
    expect(callsTo(client, "thread/turns/list")).toBe(2);
    expect(
      threadsStore
        .getState()
        .threads.get(REF)
        ?.turns[0]?.items.map((item) => item.id),
    ).toEqual(["row_0", "row_1"]);
  });

  it("retires an outstanding older page when a refresh keeps the same cursor", async () => {
    const late = deferred<ThreadTurnsListResponse>();
    const client = connectOutlineClient((fake) => {
      fake.on("thread/read", () =>
        responseFixture({
          response: { olderCursor: "first" },
          turns: turnsFromRows([outlineRow(2)]),
        }),
      );
      fake.on("thread/turns/list", () => late.promise);
    });
    await threadsStore.getState().ensureThread(REF);
    await settleOutlineWritesForTests();
    const old = prefetchOlderOutlineChunk(REF, "first");
    await threadsStore.getState().refreshThread(REF);
    await settleOutlineWritesForTests();
    const page = { bootGeneration: "1", epoch: 1, snapshot: { incarnation: INCARNATION, length: 40 } };
    const fresh = deferred<ThreadTurnsListResponse>();
    client.on("thread/turns/list", () => fresh.promise);
    const reader = threadsStore.getState().loadOlderTurns(REF);
    await nextMacrotask();
    late.resolve({ ...page, data: turnsFromRows([outlineRow(0)]) });
    const retired = await old;
    fresh.resolve({ ...page, data: turnsFromRows([outlineRow(1)]) });
    await reader;
    await settleOutlineWritesForTests();
    expect(retired).toBeUndefined();
    expect(callsTo(client, "thread/turns/list")).toBe(2);
    expect(liveSession().oldest?.entry).toBe(1);
  });

  it("advances the prefetched cursor while a live append is still waiting to commit", async () => {
    resetThreadsStoreForTests();
    setTranscriptCachePortForTests(new IndexedDBTranscriptCachePort({ indexedDB: new IDBFactory() }));
    const rows = Array.from({ length: 43 }, (_, entry) =>
      itemFixture({ id: `row_${entry}`, turnId: "turn", position: { entry, item: 0 } }),
    );
    const snapshot = { incarnation: INCARNATION, length: 42 };
    const cursors: unknown[] = [];
    const client = connectOutlineClient((fake) => {
      fake.on("thread/read", () =>
        responseFixture({ response: { olderCursor: "earlier" }, turns: turnsFromRows(rows.slice(2, 42)), snapshot }),
      );
      fake.on("thread/turns/list", ({ cursor }) => {
        cursors.push(cursor);
        const page = { bootGeneration: "1", epoch: 1, snapshot };
        if (cursor === "earlier") return { ...page, data: turnsFromRows(rows.slice(1, 2)), nextCursor: "first" };
        return { ...page, data: turnsFromRows(rows.slice(0, 1)), snapshot: { ...snapshot, length: 43 } };
      });
    });
    await threadsStore.getState().ensureThread(REF);
    await settleOutlineWritesForTests();
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    try {
      const prefetch = prefetchOlderOutlineChunk(REF, "earlier");
      emitHistory(client, { length: 43, items: rows.slice(42) });
      expect(await prefetch).toBe("applied");
      expect(liveSession().olderCursor).toBe("first");
      expect(threadsStore.getState().threads.get(REF)?.turns[0]?.items).toHaveLength(41);
      await flushLiveWrite(liveSession());
      expect(threadsStore.getState().threads.get(REF)?.turns[0]?.items).toHaveLength(40);
      await threadsStore.getState().loadOlderTurns(REF);
      expect(cursors).toEqual(["earlier", "first"]);
      expect(liveSession().oldest?.entry).toBe(0);
    } finally {
      vi.useRealTimers();
      threadsStore.getState().releaseThread(REF);
    }
  });

  it("scrolls both ways across a full reader of saved and cached pages", async () => {
    resetThreadsStoreForTests();
    setTranscriptCachePortForTests(new IndexedDBTranscriptCachePort({ indexedDB: new IDBFactory() }));
    const rows = Array.from({ length: 210 }, (_, entry) =>
      itemFixture({ id: `row_${entry}`, turnId: "turn", position: { entry, item: 0 } }),
    );
    const snapshot = { incarnation: INCARNATION, length: rows.length };
    const requests: number[] = [];
    connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({ response: { olderCursor: "earlier" }, turns: turnsFromRows(rows.slice(125)), snapshot }),
      );
      client.on("thread/turns/list", ({ before }) => {
        const end = before?.entry ?? 125;
        requests.push(end);
        return savedPage(rows, end);
      });
    });
    await threadsStore.getState().ensureThread(REF);
    await settleOutlineWritesForTests();
    liveSession().readerPageSize = 43;
    const { result, unmount } = renderHook(
      () => [useTranscript(REF, "first"), useTranscript(REF, "second"), useTranscript(REF, "pinned")] as const,
    );
    const shown = (pane = 0) => result.current[pane]?.model?.turns.flatMap((turn) => turn.items.map((item) => item.id));
    const ids = rows.map((row) => row.id);
    try {
      await act(() => result.current[2].loadOlder());
      await act(() => result.current[2].loadOlder());
      act(() => result.current[2].onVisiblePosition?.(rows[160]?.position, rows[170]?.position));
      for (const start of [127, 125, 85, 45, 5, 0]) {
        await act(() => result.current[0].loadOlder());
        expect(shown()).toEqual(ids.slice(start, start + 86));
      }
      expect(result.current[0].hasOlder).toBe(false);
      expect(shown(2)).toContain(ids[160]);
      for (const [end, next] of [
        [86, 125],
        [125, 168],
        [168, 210],
      ] as const) {
        await act(async () => {
          result.current[0].onVisiblePosition?.(rows[end - 6]?.position, rows[end - 1]?.position, true);
        });
        await waitFor(() => expect(shown()).toEqual(ids.slice(next - 86, next)));
      }
      expect(result.current[0].hasNewer).toBe(false);
      expect(result.current[0].hasOlder).toBe(true);
      await act(() => result.current[0].loadOlder());
      expect(shown()).toEqual(ids.slice(81, 167));
      for (const start of [127, 125, 82, 39, 0]) {
        await act(() => result.current[1].loadOlder());
        expect(shown(1)).toEqual(ids.slice(start, start + 86));
      }
      expect(requests).toEqual([125, 85, 45, 5]);
    } finally {
      unmount();
      threadsStore.getState().releaseThread(REF);
    }
  });

  const quotaCases = ["quota", "prefetch-quota", "find-quota", "fill-quota"];
  it.each(["direct", "prefetch", ...quotaCases, "direct-saved", "prefetch-saved", "fill-saved"])(
    "keeps hub backfill out of another pane's live tail (%s)",
    async (mode) => {
      resetThreadsStoreForTests();
      const disk = new IndexedDBTranscriptCachePort({ indexedDB: new IDBFactory() });
      setTranscriptCachePortForTests(disk);
      const rows = Array.from({ length: 90 }, (_, entry) =>
        itemFixture({
          id: `row_${entry}`,
          turnId: "turn",
          position: { entry, item: 0 },
        }),
      );
      const snapshot = { incarnation: INCARNATION, length: rows.length };
      const cursors: unknown[] = [];
      const client = connectOutlineClient((client) => {
        client.on("thread/read", () =>
          responseFixture({
            response: { olderCursor: "earlier" },
            turns: turnsFromRows(rows.slice(5)),
            snapshot,
          }),
        );
        client.on("thread/turns/list", ({ cursor }) => {
          cursors.push(cursor);
          const page = { data: turnsFromRows(rows.slice(0, 5)), snapshot };
          return mode.endsWith("saved")
            ? {
                ...page,
                bootGeneration: "daemonless",
                epoch: 0,
                servedFrom: "saved-index",
                fallbackReason: "live-read-failed",
              }
            : { ...page, bootGeneration: "1", epoch: 1 };
        });
      });
      await threadsStore.getState().ensureThread(REF);
      await settleOutlineWritesForTests();
      if (mode.endsWith("saved")) liveSession().readerPageSize = 46;
      const { result, unmount } = renderHook(
        () => [useTranscript(REF, "scrollback"), useTranscript(REF, "live")] as const,
      );
      const shown = (pane: 0 | 1) =>
        result.current[pane].model?.turns.flatMap((turn) => turn.items.map((item) => item.id));
      try {
        await act(() => result.current[0].loadOlder());
        expect(shown(0)).toEqual(rows.slice(5).map((row) => row.id));
        expect(cursors).toEqual([]);
        const pinLivePane = () => result.current[1].onVisiblePosition?.(rows[51]?.position, rows[70]?.position);
        if (mode === "prefetch-saved") act(pinLivePane);
        if (mode === "fill-quota") {
          vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
          vi.spyOn(disk, "putOutline").mockResolvedValue("skipped");
        } else if (mode.endsWith("quota")) vi.spyOn(disk, "putOutline").mockResolvedValueOnce("skipped");
        if (mode.startsWith("fill")) {
          // Only one of the five rows fits without losing the live ending.
          liveSession().readerPageSize = 43;
          await act(() => result.current[0].loadOlder("fill"));
          expect(shown(0)).toEqual(rows.slice(4).map((row) => row.id));
          expect(result.current[0].hasNewer).toBe(false);
          expect(result.current[0].hasOlder).toBe(true);
          if (mode === "fill-quota") {
            const retryWrite = () =>
              act(async () => {
                await vi.advanceTimersToNextTimerAsync();
                await settleOutlineWritesForTests();
              });
            await retryWrite();
            expect(shown(0)).toEqual(rows.slice(4).map((row) => row.id));
            expect(result.current[0].hasNewer).toBe(false);
            // An explicit request can trade the ending for the older rows.
            await act(() => result.current[0].loadOlder());
            await retryWrite();
            expect(shown(0)).toEqual(rows.slice(0, 86).map((row) => row.id));
            expect(result.current[0].hasNewer).toBe(true);
            expect(liveSession().oldest?.entry).toBe(5);
            expect(cursors).toEqual(["earlier"]);
          }
          expect(shown(1)).toEqual(rows.slice(-40).map((row) => row.id));
          act(() => result.current[0].cancelOlder());
          return;
        }
        if (mode === "quota") vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
        await act(async () => {
          if (mode.startsWith("prefetch")) await prefetchOlderOutlineChunk(REF, "earlier");
          else if (mode === "find-quota") result.current[0].findWindow?.step("older");
          else await result.current[0].loadOlder();
          await settleOutlineWritesForTests();
        });
        if (mode === "find-quota") {
          await waitFor(() => expect(result.current[0].findWindow?.model?.turns[0]?.items[0]?.id).toBe(rows[0]?.id));
          act(() => result.current[0].cancelFindOlder());
        }
        if (mode.endsWith("saved")) {
          if (mode === "prefetch-saved") await act(() => result.current[0].loadOlder());
          const cached = (await disk.getSessionByRef(HUB, REF)).session;
          expect(cached?.meta).toMatchObject({
            bootGeneration: "1",
            epoch: 1,
            cachedHeader: { olderCursor: "earlier" },
          });
          expect(liveSession().oldest?.entry).toBe(5);
          expect(liveSession().olderCursor).toBe("earlier");
          expect(shown(0)).toEqual(rows.map((row) => row.id));
          expect(shown(1)).toEqual(rows.slice(-40).map((row) => row.id));
          expect(result.current[0].hasOlder).toBe(false);
          expect(result.current[1].hasOlder).toBe(true);
          act(pinLivePane);
          const next = itemFixture({ id: "row_90", turnId: "turn", position: { entry: 90, item: 0 } });
          await act(async () => {
            emitHistory(client, { length: 91, items: [{ ...rows[89]!, version: 2 }, next] });
            await flushLiveWrite(liveSession());
            await settleOutlineWritesForTests();
          });
          const ids = [...rows, next].map((row) => row.id);
          expect(result.current[0].model?.turns.at(-1)?.items.at(-2)?.version).toBe(2);
          expect(shown(0)).toEqual(ids);
          expect(shown(1)).toEqual(ids.slice(50));
          expect(result.current[0].tail?.turns.flatMap((turn) => turn.items.map((item) => item.id))).toEqual([
            ...ids.slice(0, 5),
            ...ids.slice(-40),
          ]);
          await act(() => result.current[1].loadOlder());
          expect(shown(1)).toEqual(ids);
          expect(result.current[1].hasOlder).toBe(false);
          act(() => result.current[1].onVisiblePosition?.(rows[0]?.position, rows[10]?.position));
          await act(async () => {
            emitHistory(client, { length: 93, items: [versionedRow(91), versionedRow(92)] });
            await flushLiveWrite(liveSession());
          });
          expect(shown(1)).toEqual([...ids, "row_91"]);
          expect(result.current[1].hasNewer).toBe(true);
          expect(cursors).toEqual(["earlier"]);
          return;
        }
        if (mode.endsWith("quota")) {
          expect(shown(1)).toEqual(rows.slice(-40).map((row) => row.id));
          expect(shown(0)).toEqual(rows.slice(mode === "quota" ? 0 : 5).map((row) => row.id));
          expect(liveSession().oldest?.entry).toBe(5);
          expect(liveSession().olderCursor).toBe("earlier");
          expect(result.current[0].hasOlder).toBe(true);
          await act(async () => {
            if (mode === "quota") await vi.advanceTimersByTimeAsync(1000);
            else await result.current[0].loadOlder();
            await settleOutlineWritesForTests();
          });
          vi.useRealTimers();
        }
        expect(shown(1)).toEqual(rows.slice(-40).map((row) => row.id));
        expect(liveSession().prefetchedOlder.size).toBe(0);
        expect(liveSession().oldest?.entry).toBe(0);
        expect(result.current[0].hasOlder).toBe(mode !== "quota");
        if (mode !== "quota") act(() => result.current[0].findOlder());
        await waitFor(() => expect(shown(0)).toEqual(rows.map((row) => row.id)));
        expect(result.current[0].hasOlder).toBe(false);
        expect(cursors).toEqual(["earlier"]);
      } finally {
        vi.useRealTimers();
        unmount();
        threadsStore.getState().releaseThread(REF);
      }
    },
  );

  it.each([300, 150])("reopens the live predecessor offline after a %i ms reconnect", async (delay) => {
    // Install the store's automatic outline repair requester after the suite's isolated-port reset.
    resetThreadsStoreForTests();
    const indexedDB = new IDBFactory();
    const disk = new IndexedDBTranscriptCachePort({ indexedDB });
    setTranscriptCachePortForTests(disk);
    const rows = [39, 40, 41].map((entry) => ({
      ...itemFixture({ id: `row_${entry}`, turnId: "turn_1", version: entry + 1 }),
      position: { entry, item: 0 },
    }));
    const expectedIds = rows.map((row) => row.id);
    const starts: Array<number | undefined> = [];
    const repairResponse = deferred<void>();
    let length = 40;
    const client = connectOutlineClient((fake) => {
      fake.on("thread/read", async (params) => {
        const start = params.heldSnapshot?.length;
        starts.push(start);
        if (start === 40) await repairResponse.promise;
        const snapshot = { incarnation: INCARNATION, length };
        const items = rows.filter((row) => row.position.entry >= (start ?? 0) && row.position.entry < length);
        const turn = { ...turnFixture("turn_1", []), version: length, status: "inProgress" };
        const response = { overlay: [] };
        return start === undefined
          ? responseFixture({ snapshot, response, turns: [{ ...turn, items }] })
          : responseFixture({
              snapshot,
              thread: { turns: undefined },
              response: { ...response, deltaOnly: true, changes: { turns: [turn], items } },
            });
      });
    });
    await threadsStore.getState().ensureThread(REF);
    await settleOutlineWritesForTests();
    expect((await disk.getSessionByRef(HUB, REF)).session?.meta.snapshotLength).toBe(40);
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    try {
      emitHistory(client, {
        length: 41,
        turns: [{ ...turnFixture("turn_1", []), version: 41, status: "inProgress" }],
        items: rows.slice(1, 2),
      });
      expect(threadsStore.getState().threads.get(REF)?.history?.length).toBe(41);
      client.emitStateChange("reconnecting");
      await vi.advanceTimersByTimeAsync(delay);
      await settleOutlineWritesForTests();
      expect((await disk.getSessionByRef(HUB, REF)).session?.meta.snapshotLength).toBe(delay === 300 ? 41 : 40);
      length = 42;
      client.emitReady();
      for (let i = 0; i < 100 && !starts.includes(40) && outlineSessionForTests(REF)?.cacheSnapshotLength !== 42; i++)
        await disk.getSessionByRef(HUB, REF);
      if (starts.includes(40)) {
        expect(delay).toBe(150);
        expect(starts).toEqual([undefined, 41, 40]);
      } else {
        expect(outlineSessionForTests(REF)?.cacheSnapshotLength).toBe(42);
        expect(starts).toEqual([undefined, 41]);
      }
      const history = threadsStore.getState().threads.get(REF)?.history;
      expect(history?.length).toBe(42);
      expect(history?.turns.flatMap((turn) => turn.items.map((item) => item.id))).toEqual(expectedIds);
      repairResponse.resolve();
      for (let i = 0; i < 100 && outlineSessionForTests(REF)?.cacheSnapshotLength !== 42; i++)
        await disk.getSessionByRef(HUB, REF);
      await vi.advanceTimersByTimeAsync(250);
      await settleOutlineWritesForTests();
    } finally {
      repairResponse.resolve();
      vi.useRealTimers();
    }
    resetThreadsStoreForTests();
    resetConnectionStoreForTests();
    setTranscriptCachePortForTests(new IndexedDBTranscriptCachePort({ indexedDB }));
    const offline = await openCachedOutline(undefined, REF);
    expect(offline?.model?.history?.length).toBe(42);
    expect(offline?.model?.history?.turns.flatMap((turn) => turn.items.map((item) => item.id))).toEqual(expectedIds);
  });

  it.each([true, false])("joins the offline preview on readiness, pending: %s", async (pending) => {
    const gated = new GatedOpenPort();
    setTranscriptCachePortForTests(gated);
    await seedCachedOutline(gated);
    const lookups = vi.spyOn(gated, "getSessionByRef");
    if (pending) gated.holdGate();
    const preview = previewCachedThread(REF);
    if (!pending) await preview;
    const cut = deferred<void>();
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", (params) => ({
        ...responseFixture({ response: { requestGeneration: params.requestGeneration, deltaOnly: true } }),
        get olderCursor() {
          cut.resolve();
          return undefined;
        },
      }));
    });
    const ready = threadsStore.getState().ensureThread(REF);
    releaseCachedThreadPreview(REF);
    gated.releaseGate();
    await cut.promise;
    expect(threadsStore.getState().threads.get(REF)?.status.type).toBe("");
    const newer = itemFixture({ id: "newer", turnId: "turn_0", position: { entry: 9, item: 0 }, text: `text-${REF}` });
    emitHistory(fake, { length: 53, items: [newer] });
    await Promise.all([preview, ready]);
    expect(lookups).toHaveBeenCalledTimes(1);
    expect(fake.calls.filter((call) => call.method === "thread/read").map((call) => call.params)).toMatchObject([
      { heldSnapshot: { incarnation: INCARNATION, length: 40 } },
    ]);
    expect(threadsStore.getState().threads.get(REF)?.turns[0]?.items[0]?.id).toBe("item_cached");
    expect(threadsStore.getState().threads.get(REF)?.turns[0]?.items[1]?.text).toBe(newer.text);
  });

  it.each([
    ["ready", "disconnect", ["item_cached"]],
    ["ready", "fallback", ["item_cached", "newer"]],
    ["connecting", "disconnect", ["item_cached"]],
    ["connecting", "fallback", ["item_cached", "newer"]],
    ["connecting", "authoritative", ["newer"]],
    ["connecting", "other-incarnation", ["newer"]],
  ] as const)("retains a late cold preview until superseded: %s, %s", async (state, answer, expected) => {
    const gated = new GatedOpenPort();
    setTranscriptCachePortForTests(gated);
    await seedCachedOutline(gated);
    const lookups = vi.spyOn(gated, "getSessionByRef");
    const wire = deferred<void>();
    const client = connectFakeClient(state, (fake) => {
      fake.scriptHandshake(outlineFeatureInitialize() as never);
      fake.on("thread/read", async () => {
        await wire.promise;
        const newer = itemFixture({ id: "newer", turnId: "turn_1", position: { entry: 9, item: 0 } });
        return previewResponse(answer, newer);
      });
    });
    gated.holdGate();
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    const pane = renderHook(() => useThreadClaim(REF));
    try {
      if (state === "connecting") {
        expect(gated.gateReached).toBe(true);
        client.emitReady(outlineFeatureInitialize() as never);
      }
      await vi.advanceTimersByTimeAsync(50);
      const reads = () => client.calls.filter((call) => call.method === "thread/read");
      expect(reads()).toHaveLength(1);
      expect(reads()[0]?.params).not.toHaveProperty("heldSnapshot");
      expect(threadsStore.getState().threads.has(REF)).toBe(false);
      gated.releaseGate();
      await vi.advanceTimersByTimeAsync(1);
      const preview = threadsStore.getState().threads.get(REF);
      if (answer === "disconnect") {
        client.emitStateChange("reconnecting");
        wire.reject(new Error("disconnected"));
      } else wire.resolve();
      await vi.advanceTimersByTimeAsync(0);
      expect(lookups).toHaveBeenCalledTimes(1);
      expect(reads()).toHaveLength(1);
      const ids = threadsStore
        .getState()
        .threads.get(REF)
        ?.turns.flatMap((turn) => turn.items.map((item) => item.id));
      expect(ids).toEqual(expected);
      expect(preview?.status.type).toBe("");
      expect(preview?.turns[0]?.items[0]?.id).toBe("item_cached");
    } finally {
      gated.releaseGate();
      pane.unmount();
      vi.useRealTimers();
    }
  });
});

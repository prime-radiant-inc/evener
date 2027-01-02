import "fake-indexeddb/auto";
import type { OverlayItem, ThreadModel, ThreadReadResponse } from "@evener/appwire-client";
import {
  acquireThreadSubscription,
  makeTranscriptDisplayConfig,
  projectThread,
  withDisplay,
} from "@evener/appwire-client";
import { deferred } from "@evener/appwire-client/testing/deferred";
import type { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { nextMacrotask } from "@evener/appwire-client/testing/macrotask";
import { act, cleanup, fireEvent, render, renderHook, waitFor } from "@testing-library/react";
import { IDBFactory } from "fake-indexeddb";
import { createElement, createRef, useLayoutEffect } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { useTranscriptScroll } from "../panes/session/transcript/flow/useTranscriptScroll";
import { anchorFromCapture, captureElementView, restoreTopAnchor } from "../panes/session/transcript/flow/viewAnchor";
import { TranscriptBody } from "../panes/session/transcript/TranscriptBody";
import {
  holdReaderFrames,
  installTranscriptGeometry,
} from "../panes/session/transcript/transcriptReadingGeometryTestUtils";
import { retainedTranscriptReadView } from "../panes/session/transcript/transcriptReadView";
import {
  transcriptAnchorEntriesForRows,
  transcriptRowsForProjection,
} from "../panes/session/transcript/transcriptRows";
import { useTranscript } from "../panes/session/transcript/useTranscript";
import { conversationPaneLifetime } from "../shell/paneLifetime";
import { type OpenPaneRecord, workspaceStore } from "../shell/workspace";
import type { VirtualListHandle } from "../widgets";
import { IndexedDBTranscriptCachePort } from "./indexedDBTranscriptCache";
import {
  clearOutlineCache,
  currentTranscriptCachePort,
  flushLiveWrite,
  openCachedOutline,
  outlineCacheKey,
  outlineSessionForTests,
  setTranscriptCachePortForTests,
  settleOutlineWritesForTests,
} from "./outlineTranscriptSync";
import { SESSION_CACHE_DATABASE_NAME } from "./sessionCacheSchema";
import { holdCachedOpenDeadline } from "./testing/cachedOpenDeadline";
import { holdNextTranscriptWrite } from "./testing/stalledIndexedDB";
import {
  clearCachedSessions,
  markCacheSessionsDeleted,
  previewCachedThread,
  putThreadModel,
  releaseCachedThreadPreview,
  resetThreadsStoreForTests,
  settleEntryTranscriptForTests,
  threadsStore,
} from "./threads";
import {
  abortSettingsClear,
  connectOutlineClient,
  emitHistory,
  emitOverlayUpsert,
  featureClient,
  flushUntil,
  HUB,
  INCARNATION,
  itemFixture,
  liveSession,
  mountPagingReader,
  openPagedReader,
  outlineRow,
  type RecordingPort,
  resetOutlineTestEnv,
  responseFixture,
  seedLocalPages,
  teardownOutlineTestEnv,
  turnFixture,
  turnsFromRows,
  versionedRow,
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

describe("cached outline open: reader paging and restoration", () => {
  it.each(["cold", "cached", "cached delta", "cached with live append"])(
    "keeps the mounted window when the %s opening write trims the shared tail",
    async (open) => {
      holdCachedOpenDeadline();
      resetThreadsStoreForTests();
      const rows = Array.from({ length: 65 }, (_, entry) => outlineRow(entry));
      if (open !== "cold") {
        await seedLocalPages(open === "cached delta" ? 40 : rows.length);
        await previewCachedThread(REF);
      } else setTranscriptCachePortForTests(new IndexedDBTranscriptCachePort({ indexedDB: new IDBFactory() }));
      const client = connectOutlineClient((fake) => {
        fake.on("thread/read", (params) => {
          const snapshot = { incarnation: INCARNATION, length: rows.length };
          if (open !== "cached delta") return responseFixture({ turns: turnsFromRows(rows), snapshot });
          expect(params.heldSnapshot?.length).toBe(40);
          return responseFixture({
            snapshot,
            response: {
              deltaOnly: true,
              changes: { items: rows.slice(40) },
            },
          });
        });
      });
      const write = holdNextTranscriptWrite();
      const starts: (string | undefined)[] = [];
      const record: OpenPaneRecord = { id: "live-remount", type: "session", params: { ref: REF }, slot: "main" };
      const view = retainedTranscriptReadView(conversationPaneLifetime(record), REF, "session");
      const other = renderHook(() => useTranscript(REF, view));
      const pane = renderHook(() => {
        const reader = useTranscript(REF);
        useLayoutEffect(() => {
          starts.push(reader.model?.turns[0]?.items[0]?.id);
        }, [reader.model]);
        return reader;
      });
      const shown = () => pane.result.current.model?.turns.flatMap((turn) => turn.items.map((item) => item.id));
      const ids = rows.map((row) => row.id);
      try {
        await act(async () => {
          await threadsStore.getState().ensureThread(REF);
          await write.reached;
        });
        expect(shown()).toEqual(ids);
        starts.length = 0;
        if (open === "cached with live append") {
          const next = outlineRow(ids.length);
          ids.push(next.id);
          act(() => emitHistory(client, { length: ids.length, items: [next] }));
        }
        await act(async () => {
          write.release();
          await settleOutlineWritesForTests();
          if (open === "cached with live append") await flushLiveWrite(liveSession());
        });
        expect(pane.result.current.tail?.turns[0]?.items).toHaveLength(40);
        expect(shown()).toEqual(ids);
        expect(starts.every((start) => start === ids[0])).toBe(true);
        expect(pane.result.current.hasOlder).toBe(false);
        expect(other.result.current.model?.turns[0]?.items).toHaveLength(ids.length);
        other.unmount();
        const next = outlineRow(ids.length);
        act(() => emitHistory(client, { length: ids.length + 1, items: [next] }));
        expect(shown()).toEqual([...ids, next.id]);
        await act(() => flushLiveWrite(liveSession()));
        const remounted = renderHook(() => useTranscript(REF, view));
        try {
          expect(remounted.result.current.tail?.turns[0]?.items.at(-1)?.id).toBe(next.id);
          expect(remounted.result.current.model?.turns[0]?.items.at(-1)?.id).toBe(next.id);
        } finally {
          remounted.unmount();
        }
        act(() => pane.result.current.returnToLive?.());
        expect(shown()).toEqual([...ids, next.id].slice(-40));
      } finally {
        write.release();
        pane.unmount();
        other.unmount();
        view.dispose();
        threadsStore.getState().releaseThread(REF);
        if (open !== "cold") releaseCachedThreadPreview(REF);
      }
    },
  );

  it("commits only the current opening read when a resync overtakes its reply", async () => {
    const first = deferred<ThreadReadResponse>();
    const fresh = deferred<ThreadReadResponse>();
    const client = connectOutlineClient((fake) => fake.on("thread/read", () => responseFixture()));
    const owner = acquireThreadSubscription(client, REF);
    try {
      await owner.ensure();
      let calls = 0;
      client.on("thread/read", () => (++calls === 1 ? first.promise : fresh.promise));
      const opening = threadsStore.getState().ensureThread(REF);
      await flushUntil(() => calls === 1, "the first opening read");
      client.emitNotification({ method: "evener/thread/resync", params: { ref: REF, threadId: THREAD_ID } });
      await flushUntil(() => calls === 2, "the resync read");
      first.resolve(responseFixture({ turns: turnsFromRows([versionedRow(0)]) }));
      fresh.resolve(responseFixture({ turns: turnsFromRows([versionedRow(0, 2)]) }));
      await opening;
      await settleEntryTranscriptForTests(REF);
      expect(threadsStore.getState().threads.get(REF)?.turns[0]?.items[0]?.version).toBe(2);
      expect(port.outlines.map((write) => write.items[0]?.version)).toEqual([2]);
    } finally {
      threadsStore.getState().releaseThread(REF);
      owner.release();
    }
  });

  it.each(["delta", "replace", "repair"])("reconciles a scrolled offline reader on reconnect: %s", async (mode) => {
    holdCachedOpenDeadline();
    resetThreadsStoreForTests();
    const keys = await seedLocalPages(125);
    await previewCachedThread(REF);
    const { result, unmount } = renderHook(
      () => [useTranscript(REF, "scrollback"), useTranscript(REF, "live")] as const,
    );
    const shown = (pane: 0 | 1) =>
      result.current[pane].model?.turns.flatMap((turn) => turn.items.map((item) => item.transcriptKey));
    try {
      expect(shown(0)).toEqual(keys.slice(-40));
      expect(result.current[0].readerActive).toBe(true);
      expect(result.current[0].hasOlder).toBe(true);
      await act(() => result.current[0].loadOlder());
      expect(shown(0)).toEqual(keys);
      expect(result.current[0].hasOlder).toBe(false);
      expect(shown(1)).toEqual(keys.slice(-40));
      expect(result.current[1].hasOlder).toBe(true);
      let client!: FakeClient;
      await act(async () => {
        client = connectOutlineClient((fake) => {
          fake.on("thread/read", () =>
            mode === "replace"
              ? responseFixture({
                  snapshot: { incarnation: INCARNATION, length: keys.length },
                  response: { replacedHeldHistory: true },
                  turns: [turnFixture("turn", [itemFixture({ id: "replacement", turnId: "turn" })])],
                })
              : responseFixture({
                  snapshot: { incarnation: INCARNATION, length: keys.length },
                  response: { deltaOnly: true, changes: { items: [] } },
                }),
          );
        });
        await threadsStore.getState().ensureThread(REF);
        await settleOutlineWritesForTests();
      });
      // The page is open, and the cache repair below waits on a timer.
      vi.useRealTimers();
      if (mode === "replace") {
        expect(shown(1)).toEqual(["replacement"]);
        expect(shown(0)).toEqual(["replacement"]);
        return;
      }
      expect(shown(1)).toEqual(keys.slice(-40));
      expect(shown(0)).toEqual(keys);
      const edited = itemFixture({ id: "row_2", turnId: "turn", position: { entry: 2, item: 0 }, version: 2 });
      const repair = deferred<void>();
      if (mode === "repair") {
        vi.spyOn(currentTranscriptCachePort(), "putOutline").mockResolvedValueOnce("predecessor-gap");
        client.on("thread/read", async (params) => {
          await repair.promise;
          return responseFixture({
            snapshot: { incarnation: INCARNATION, length: keys.length + 1 },
            ...(params.heldSnapshot
              ? {
                  response: {
                    deltaOnly: true,
                    changes: { items: [edited] },
                  },
                }
              : {
                  response: {},
                  turns: turnsFromRows(keys.map((_, entry) => (entry === 2 ? edited : outlineRow(entry)))),
                }),
          });
        });
      }
      await act(async () => {
        emitHistory(client, { length: keys.length + 1, items: [edited] });
        await flushLiveWrite(liveSession());
      });
      if (mode === "repair") {
        expect(liveSession().paused).toBe(true);
        expect(shown(0)).toEqual(keys);
        const disk = currentTranscriptCachePort();
        if (!(disk instanceof IndexedDBTranscriptCachePort)) throw new Error("missing IndexedDB port");
        const reads = vi.spyOn(disk, "readOutlineWindow");
        await act(() => result.current[1].loadOlder());
        expect(reads).not.toHaveBeenCalled();
        await act(async () => {
          repair.resolve();
          await flushUntil(() => !liveSession().paused, "outline cache repair");
          await settleOutlineWritesForTests();
        });
      }
      expect(shown(0)).toEqual(keys);
      expect(result.current[0].model?.turns[0]?.items[2]).toMatchObject({ id: edited.id, version: 2 });
    } finally {
      unmount();
      threadsStore.getState().releaseThread(REF);
      releaseCachedThreadPreview(REF);
    }
  });

  it("reopens a retired session reader at its saved entry before the warm tail", async () => {
    const keys = await seedLocalPages(85);
    await previewCachedThread(REF);
    const pane: OpenPaneRecord = { id: "reopen", type: "session", params: { ref: REF }, slot: "main" };
    const lifetime = conversationPaneLifetime(pane);
    const view = retainedTranscriptReadView(lifetime, REF, "session");
    const anchorId = keys[12];
    const shown = (reader: ReturnType<typeof useTranscript>) =>
      reader.model?.turns.flatMap((turn) => turn.items.map((item) => item.transcriptKey));
    try {
      const first = renderHook(() => useTranscript(REF, view));
      try {
        expect(shown(first.result.current)).toEqual(keys.slice(-40));
        await act(() => first.result.current.loadOlder());
        expect(shown(first.result.current)).toContain(anchorId);
        view.setCapture({ anchorId, anchorOffset: -12, normalizedOffset: 0.3, followingBottom: false });
      } finally {
        first.unmount();
        view.dispose();
      }
      const reopened = retainedTranscriptReadView(lifetime, REF, "session");
      expect(reopened.getReaderPage()).toBeUndefined();
      const reader = renderHook(() => useTranscript(REF, reopened));
      try {
        // Never offer a tail-only plan to the scroll restorer while the cache read is pending.
        expect(reader.result.current.model).toBeUndefined();
        await waitFor(() => expect(shown(reader.result.current)).toContain(anchorId));
        const model = reader.result.current.model;
        const capture = reopened.getCapture();
        if (!model || !capture) throw new Error("missing restored reader");
        const config = makeTranscriptDisplayConfig({ kind: "preset", level: "tools" });
        const rows = transcriptRowsForProjection(projectThread(model, config));
        const candidates = transcriptAnchorEntriesForRows(rows).map((entry) => ({ ...entry, offset: 0 }));
        const anchor = anchorFromCapture(capture, candidates);
        expect(anchor && restoreTopAnchor(anchor, candidates)).toMatchObject({ id: anchorId, offset: -12 });
      } finally {
        reader.unmount();
        reopened.dispose();
      }
    } finally {
      releaseCachedThreadPreview(REF);
    }
  });

  it.each(["warm", "closed", "edited", "cleared"])("restores a retained reader on remount: %s", async (state) => {
    const disk = new IDBFactory();
    const keys = await seedLocalPages(85, false, disk, [], state === "edited" ? { from: 2, to: 3 } : undefined);
    await previewCachedThread(REF);
    const pane: OpenPaneRecord = { id: "host-remount", type: "session", params: { ref: REF }, slot: "main" };
    const view = retainedTranscriptReadView(conversationPaneLifetime(pane), REF, "session");
    const shown = (transcript: ReturnType<typeof useTranscript>) =>
      transcript.model?.turns.flatMap((turn) => turn.items.map((item) => item.transcriptKey));
    try {
      const first = renderHook(() => useTranscript(REF, view));
      try {
        expect(shown(first.result.current)).toEqual(keys.slice(-40));
        await act(() => first.result.current.loadOlder());
        expect(shown(first.result.current)).toEqual(keys);
        view.setCapture({ anchorId: keys[0], anchorOffset: -120, normalizedOffset: 0, followingBottom: false });
      } finally {
        first.unmount();
      }
      if (state !== "warm") {
        releaseCachedThreadPreview(REF);
        expect(outlineSessionForTests(REF)).toBeUndefined();
      }
      if (state === "cleared") await clearOutlineCache();
      if (state === "edited" || state === "cleared") await seedLocalPages(85, false, disk);
      const remounted = renderHook(() => useTranscript(REF, view));
      try {
        if (state !== "warm") {
          await act(() => previewCachedThread(REF));
          await waitFor(() => expect(remounted.result.current.model).toBeDefined());
        }
        expect(shown(remounted.result.current)).toEqual(state === "cleared" ? keys.slice(-40) : keys);
        if (state === "edited") expect(remounted.result.current.model?.turns[0]?.items[2]?.type).toBe("agentMessage");
        act(() => {
          remounted.result.current.returnToLive?.();
        });
        expect(shown(remounted.result.current)).toEqual(keys.slice(-40));
      } finally {
        remounted.unmount();
      }
      const returned = renderHook(() => useTranscript(REF, view));
      try {
        expect(shown(returned.result.current)).toEqual(keys.slice(-40));
      } finally {
        returned.unmount();
      }
      view.dispose();
      const fresh = retainedTranscriptReadView(conversationPaneLifetime(pane), REF, "session");
      const freshTranscript = renderHook(() => useTranscript(REF, fresh));
      try {
        expect(shown(freshTranscript.result.current)).toEqual(keys.slice(-40));
      } finally {
        freshTranscript.unmount();
        fresh.dispose();
      }
    } finally {
      view.dispose();
      releaseCachedThreadPreview(REF);
    }
  });

  it.each(["switch", "clear", "delete"])("drops a retained reader's bounded page on %s", async (action) => {
    const keys = await seedLocalPages(85);
    await previewCachedThread(REF);
    const pane: OpenPaneRecord = { id: "session-change", type: "session", params: { ref: REF }, slot: "main" };
    const view = retainedTranscriptReadView(conversationPaneLifetime(pane), REF, "session");
    const shown = (transcript: ReturnType<typeof useTranscript>) =>
      transcript.model?.turns.flatMap((turn) => turn.items.map((item) => item.transcriptKey));
    const { result, rerender, unmount } = renderHook(({ target }) => useTranscript(target, view), {
      initialProps: { target: REF },
    });
    try {
      await act(() => result.current.loadOlder());
      expect(shown(result.current)).toEqual(keys);
      expect(view.getReaderPage()).toBeDefined();
      if (action === "clear") await clearOutlineCache();
      if (action === "delete") act(() => markCacheSessionsDeleted([REF]));
      rerender({ target: action === "switch" ? "local:other-session" : REF });
      expect(view.getReaderPage()).toBeUndefined();
      rerender({ target: REF });
      expect(shown(result.current)).toEqual(action === "delete" ? undefined : keys.slice(-40));
    } finally {
      unmount();
      view.dispose();
      releaseCachedThreadPreview(REF);
    }
  });

  it("cannot certify a tail when an older cached row has identity only", async () => {
    await seedLocalPages(41, true);
    const open = await openCachedOutline(featureClient(), REF);
    expect(open?.heldSnapshot).toBeUndefined();
    expect(open?.model?.turns[0]?.items).toHaveLength(40);
  });

  it("withholds the predecessor when the stored tail is missing", async () => {
    const factory = new IDBFactory();
    await seedLocalPages(42, false, factory);
    await new Promise<void>((resolve, reject) => {
      const request = factory.open(SESSION_CACHE_DATABASE_NAME);
      request.onsuccess = () => {
        const tx = request.result.transaction("outlineItems", "readwrite");
        tx.objectStore("outlineItems").delete([outlineCacheKey(HUB, REF, INCARNATION), 41, 0, 0]);
        tx.oncomplete = () => {
          request.result.close();
          resolve();
        };
        tx.onabort = () => reject(tx.error);
      };
      request.onerror = () => reject(request.error);
    });
    const open = await openCachedOutline(featureClient(), REF);
    expect(open?.model?.turns[0]?.items.at(-1)?.position?.entry).toBe(40);
    expect(open?.heldSnapshot).toBeUndefined();
  });

  it.each([false, true])(
    "keeps offline scrollback usable after an aborted Settings Clear (rerender: %s)",
    async (rerenders) => {
      resetThreadsStoreForTests();
      const keys = await openPagedReader(145);
      const { result, rerender, unmount } = renderHook(() => useTranscript(REF, "scrollback"));
      const shown = () => result.current.model?.turns.flatMap((turn) => turn.items.map((item) => item.transcriptKey));
      try {
        await act(() => result.current.loadOlder());
        expect(shown()).toEqual(keys.slice(55));
        await abortSettingsClear(rerenders ? rerender : undefined);
        if (rerenders) rerender();
        expect(shown()).toEqual(keys.slice(55));
        expect(result.current.hasOlder).toBe(true);
        await act(() => result.current.loadOlder());
        expect(shown()).toEqual(keys.slice(5, 105));

        await act(async () => expect(await clearCachedSessions()).toEqual({ committed: true }));
        expect(result.current.model).toBeUndefined();
        expect((await currentTranscriptCachePort().getSessionByRef(HUB, REF)).session).toBeUndefined();
      } finally {
        unmount();
        releaseCachedThreadPreview(REF);
      }
    },
  );

  it.each(["before", "during"])("pages through an edit queued %s an aborted Settings Clear", async (when) => {
    resetThreadsStoreForTests();
    const disk = new IndexedDBTranscriptCachePort({ indexedDB: new IDBFactory() });
    setTranscriptCachePortForTests(disk);
    const rows = Array.from({ length: 125 }, (_, entry) => outlineRow(entry));
    const client = connectOutlineClient((fake) =>
      fake.on("thread/read", () =>
        responseFixture({ turns: turnsFromRows(rows), snapshot: { incarnation: INCARNATION, length: rows.length } }),
      ),
    );
    await threadsStore.getState().ensureThread(REF);
    await settleOutlineWritesForTests();
    liveSession().readerPageSize = 50;
    const { result, rerender, unmount } = renderHook(() => useTranscript(REF, "scrollback"));
    const shown = () => result.current.model?.turns.flatMap((turn) => turn.items);
    const edit = () =>
      act(() => {
        emitHistory(client, { length: 126, items: [outlineRow(2, 2)] });
        client.emitStateChange("reconnecting");
      });
    try {
      await act(() => result.current.loadOlder());
      expect(shown()?.[0]?.id).toBe(rows[35]?.id);
      if (when === "before") edit();
      await abortSettingsClear(() => {
        if (when === "during") {
          edit();
          void flushLiveWrite(liveSession());
        }
      });
      rerender();
      expect(result.current.hasOlder).toBe(true);
      await act(() => result.current.loadOlder());
      expect(shown()?.map((item) => item.id)).toEqual(rows.slice(0, 100).map((item) => item.id));
      expect(result.current.hasOlder).toBe(false);
      await act(async () => {
        await flushLiveWrite(liveSession());
      });
      expect(shown()?.[2]?.version).toBe(2);
      expect((await disk.getSessionByRef(HUB, REF)).session?.meta.snapshotLength).toBe(126);
    } finally {
      unmount();
      threadsStore.getState().releaseThread(REF);
      disk.close();
    }
  });

  it.each(["midpoint", "end", "hidden", "retry"])("keeps the reading line on forward paging: %s", async (trigger) => {
    const hidden = trigger !== "midpoint" ? { from: 19, to: trigger === "hidden" ? 59 : 40 } : undefined;
    const keys = await seedLocalPages(60, false, new IDBFactory(), [], hidden);
    await previewCachedThread(REF);
    liveSession().readerPageSize = 20;
    const { result } = renderHook(() => useTranscript(REF, "scrollback"));
    const listRef = createRef<VirtualListHandle>();
    const geometry = installTranscriptGeometry(() => ({
      width: 480,
      viewportHeight: 350,
      rowHeights: Array(41).fill(100),
    }));
    const body = () => {
      const { model, onVisiblePosition } = result.current;
      if (!model) throw new Error("the cached transcript did not load");
      return createElement(TranscriptBody, {
        model,
        config: makeTranscriptDisplayConfig({ kind: "preset", level: "chat" }),
        surface: "live",
        disclosureScope: REF,
        listRef,
        followingBottom: () => false,
        onVisiblePosition,
      });
    };
    try {
      await act(() => result.current.loadOlder());
      const view = render(body());
      await act(async () => geometry.notify());
      const port = listRef.current?.getScrollElement();
      if (!port) throw new Error("the transcript did not mount");
      const scrollTo = async (top: number) => {
        await act(async () => {
          port.scrollTop = top;
          fireEvent.scroll(port);
        });
        await act(async () => geometry.notify());
      };
      await scrollTo(950);
      if (trigger === "retry") {
        const disk = currentTranscriptCachePort();
        if (!(disk instanceof IndexedDBTranscriptCachePort)) throw new Error("missing IndexedDB port");
        const reads = vi.spyOn(disk, "readOutlineWindow").mockRejectedValueOnce(new Error("storage unavailable"));
        const end = port.scrollHeight - port.clientHeight;
        await scrollTo(end);
        const { anchorId, anchorOffset } = captureElementView(port);
        view.rerender(body());
        await scrollTo(end);
        expect(reads).toHaveBeenCalledTimes(1);
        expect(result.current.hasOlder).toBe(false);
        expect(result.current.olderError).toBeNull();
        expect(result.current.newerFailure).toBeDefined();
        act(() => result.current.newerFailure?.retry());
        expect(result.current.model?.turns[0]?.items.map((item) => item.id)).toEqual(keys.slice(0, 40));
        expect(captureElementView(port)).toMatchObject({ anchorId, anchorOffset });
        expect(reads).toHaveBeenCalledTimes(2);
        expect(reads.mock.calls[1]).toEqual(reads.mock.calls[0]);
      } else {
        await scrollTo(hidden ? port.scrollHeight - port.clientHeight : 1750);
      }
      const { anchorId, anchorOffset } = captureElementView(port);
      const start = keys.indexOf(anchorId ?? "");
      expect(start).toBeGreaterThan(0);
      expect(start).toBeLessThan(20);
      expect(anchorOffset).toBeLessThan(0);
      await waitFor(() => expect(result.current.hasOlder).toBe(true));
      expect(result.current.newerFailure).toBeUndefined();
      expect(result.current.hasNewer).toBe(true);
      expect(result.current.model?.turns[0]?.items.map((item) => item.id)).toEqual(keys.slice(start, start + 40));
      view.rerender(body());
      await act(async () => geometry.notify());
      expect(captureElementView(port)).toMatchObject({ anchorId, anchorOffset });
      if (trigger === "hidden") {
        // The page did not add any visible rows. Reach the last message without another scroll.
        await waitFor(() => expect(result.current.hasNewer).toBe(false));
        expect(result.current.model?.turns[0]?.items.at(-1)?.id).toBe(keys[59]);
      }
    } finally {
      cleanup();
      geometry.restore();
      releaseCachedThreadPreview(REF);
    }
  });

  it("keeps the live ending on underfill and lets the reader scroll back past hidden rows", async () => {
    const reader = await mountPagingReader(25, { from: 2, to: 79 });
    const { keys, geometry, shown } = reader;
    try {
      const disk = currentTranscriptCachePort();
      if (!(disk instanceof IndexedDBTranscriptCachePort)) throw new Error("missing IndexedDB port");
      const reads = vi.spyOn(disk, "readOutlineWindow");
      // Forty cached rows leave room for ten, less than one older page.
      expect(shown()).toEqual(keys.slice(40));
      const port = await reader.mount();
      await waitFor(() => expect(shown()[0]).not.toBe(keys[40]));
      await act(async () => geometry.notify());
      await waitFor(() => expect(reader.transcript.loadingOlder).toBe(false));
      expect(reads.mock.calls.map((call) => call[3])).toEqual([{ before: { entry: 40, item: 0 } }]);
      expect(shown()).toEqual(keys.slice(30));
      expect(reader.transcript.hasNewer).toBe(false);
      // A notice can lead the live display even though its anchor predates
      // the entire window. It disappears when the reader leaves the tail.
      const tail = threadsStore.getState().threads.get(REF);
      if (!tail?.history) throw new Error("missing recorded history");
      const notice: OverlayItem = {
        key: "notice",
        kind: "notice",
        turnId: "turn",
        anchor: { entry: 0, item: 0 },
        item: itemFixture({ id: "notice", turnId: "turn", type: "systemMessage" }),
      };
      const live = withDisplay(tail, tail.history, { notice });
      act(() => putThreadModel(REF, live));
      expect(shown()).toEqual([notice.key, ...keys.slice(30)]);
      await act(async () => {
        fireEvent.wheel(port, { deltaY: -100 });
      });
      await waitFor(() => expect(shown()).toContain(keys[1]));
      expect(reads.mock.calls.slice(1).map((call) => call[3])).toEqual([
        { before: { entry: 30, item: 0 } },
        { before: { entry: 5, item: 0 } },
      ]);
      expect(reader.transcript.hasNewer).toBe(true);
      expect(reader.flow.isFollowingBottom()).toBe(false);
      expect(reader.flow.pillVisible).toBe(true);
      expect(port.scrollHeight).toBeLessThanOrEqual(port.clientHeight);
      await act(async () => {
        fireEvent.wheel(port, { deltaY: 100 });
      });
      await waitFor(() => expect(reader.transcript.hasNewer).toBe(false));
      await act(async () => geometry.notify());
      await waitFor(() => expect(reader.transcript.loadingOlder).toBe(false));
      expect(shown().at(-1)).toBe(keys[79]);
      expect(reader.flow.isFollowingBottom()).toBe(true);
      expect(reader.flow.pillVisible).toBe(false);
    } finally {
      cleanup();
      geometry.restore();
      releaseCachedThreadPreview(REF);
    }
  });

  it("resumes live follow after paging through hidden Chat rows without a resize", async () => {
    const reader = await mountPagingReader(20, { from: 0, to: 80 });
    try {
      const port = await reader.mount();
      fireEvent.wheel(port, { deltaY: -100 });
      await waitFor(() => expect(reader.shown()).toEqual(reader.keys.slice(0, 40)));
      await waitFor(() => expect(reader.transcript.loadingOlder).toBe(false));
      expect(reader.flow.isFollowingBottom()).toBe(false);
      expect(reader.flow.pillVisible).toBe(true);
      fireEvent.wheel(port, { deltaY: 100 });
      await waitFor(() => expect(reader.transcript.hasNewer).toBe(false));
      expect(reader.shown().at(-1)).toBe(reader.keys[79]);
      expect(reader.flow.isFollowingBottom()).toBe(true);
      expect(reader.flow.pillVisible).toBe(false);
    } finally {
      cleanup();
      reader.geometry.restore();
      releaseCachedThreadPreview(REF);
    }
  });

  it.each([
    { from: 21, to: 79, failedTurnEnd: undefined },
    { from: 2, to: 79, failedTurnEnd: 40 },
  ])("stops at the first readable older page until the reader scrolls up again: %o", async (hidden) => {
    const reader = await mountPagingReader(20, hidden);
    const { keys, geometry, shown } = reader;
    try {
      const port = await reader.mount();
      expect(shown()).toEqual(keys.slice(40));
      fireEvent.wheel(port, { deltaY: -100 });
      // The only new content is row 20 or the failure on the otherwise hidden turn.
      await waitFor(() => expect(shown()).toContain(keys[20]));
      await act(async () => geometry.notify());
      await waitFor(() => expect(reader.transcript.loadingOlder).toBe(false));
      if (hidden.failedTurnEnd) expect(port.querySelector('[data-testid="turn-failure"]')).not.toBeNull();
      expect(shown()).toEqual(keys.slice(20, 60));
      expect(port.scrollHeight).toBeLessThanOrEqual(port.clientHeight);
      fireEvent.wheel(port, { deltaY: -100 });
      await waitFor(() => expect(shown()).toEqual(keys.slice(0, 40)));
    } finally {
      cleanup();
      geometry.restore();
      releaseCachedThreadPreview(REF);
    }
  });

  it.each(["wheel", "shortcut", "scroll"])(
    "holds an older prepend that makes a short page overflow until the reader scrolls down: %s",
    async (input) => {
      const reader = await mountPagingReader(20, { from: 41, to: 79 }, 300);
      const { keys, geometry, shown } = reader;
      const frames = holdReaderFrames();
      const { focusedPaneId } = workspaceStore.getState();
      try {
        workspaceStore.setState({ focusedPaneId: "scrollback" });
        const disk = currentTranscriptCachePort();
        if (!(disk instanceof IndexedDBTranscriptCachePort)) throw new Error("missing IndexedDB port");
        const reads = vi.spyOn(disk, "readOutlineWindow");
        const port = await reader.mount();
        await act(async () => geometry.notify());
        expect(port.scrollHeight).toBe(port.clientHeight);
        fireEvent.wheel(port, { deltaY: -100 });
        await waitFor(() => expect(shown()[0]).toBe(keys[20]));
        await act(async () => geometry.notify());
        // Let the measurement's anchor write and its scroll event land before
        // asking for a forward page from the measured end.
        await act(async () => frames.release());
        await act(async () => frames.release());
        await waitFor(() => expect(reader.transcript.loadingOlder).toBe(false));
        expect(reads.mock.calls.map((call) => call[3])).toEqual([{ before: { entry: 40, item: 0 } }]);
        expect(shown()).toEqual(keys.slice(20, 60));
        expect(port.scrollTop).toBeGreaterThan(0);
        expect(port.scrollTop).toBe(port.scrollHeight - port.clientHeight);
        if (input === "scroll") {
          port.scrollTop -= 100;
          await act(async () => geometry.notify());
          expect(shown()).toEqual(keys.slice(20, 60));
          port.scrollTop += 100;
          await act(async () => geometry.notify());
        } else if (input === "shortcut") fireEvent.keyDown(port, { key: "ArrowDown", altKey: true });
        else fireEvent.wheel(port, { deltaY: 100 });
        await waitFor(() => expect(shown().at(-1)).toBe(keys[79]));
      } finally {
        cleanup();
        workspaceStore.setState({ focusedPaneId });
        frames.restore();
        geometry.restore();
        releaseCachedThreadPreview(REF);
      }
    },
  );

  it.each([false, true])("returns from a short page with the focused down shortcut (shift: %s)", async (shiftKey) => {
    const reader = await mountPagingReader(20, { from: 21, to: 79 });
    const { keys, geometry, shown } = reader;
    const { focusedPaneId } = workspaceStore.getState();
    try {
      workspaceStore.setState({ focusedPaneId: "scrollback" });
      const port = await reader.mount();
      fireEvent.keyDown(port, { key: "ArrowUp", altKey: true });
      await waitFor(() => expect(shown()).toEqual(keys.slice(20, 60)));
      await act(async () => geometry.notify());
      expect(port.scrollHeight).toBeLessThanOrEqual(port.clientHeight);
      fireEvent.keyDown(port, { key: "ArrowDown", altKey: true, shiftKey });
      await waitFor(() => expect(reader.transcript.hasNewer).toBe(false));
      expect(shown().at(-1)).toBe(keys[79]);
    } finally {
      cleanup();
      workspaceStore.setState({ focusedPaneId });
      geometry.restore();
      releaseCachedThreadPreview(REF);
    }
  });

  it.each([
    { from: 21, viewportHeight: 350, initialOffset: 0, scrollable: false },
    { from: 46, viewportHeight: 800, initialOffset: 0, scrollable: true },
    { from: 46, viewportHeight: 800, initialOffset: 0, scrollable: true, nativeTakeover: true },
    { from: 46, viewportHeight: 700, initialOffset: 100, scrollable: true },
  ])(
    "keeps a single touch drag on its first readable page until the next drag: %o",
    async ({ from, viewportHeight, initialOffset, scrollable, nativeTakeover }) => {
      const reader = await mountPagingReader(20, { from, to: 79 }, viewportHeight);
      const { keys, geometry, shown } = reader;
      // Keep the virtualizer's scroll-end timer on the same clock as the
      // held frames. A slow IndexedDB read does not end the simulated drag.
      vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
      const frames = holdReaderFrames();
      try {
        const disk = currentTranscriptCachePort();
        if (!(disk instanceof IndexedDBTranscriptCachePort)) throw new Error("missing IndexedDB port");
        const reads = vi.spyOn(disk, "readOutlineWindow");
        const port = await reader.mount();
        await act(async () => geometry.notify());
        expect(port.scrollTop).toBe(initialOffset);
        let y = 10;
        const move = async (distance: number) => {
          y += distance;
          fireEvent.touchMove(port, { touches: [{ clientY: y }] });
          port.scrollTop -= distance;
          await act(async () => {
            frames.release();
            await reader.olderRead;
          });
        };
        fireEvent.touchStart(port, { touches: [{ clientY: y }] });
        if (initialOffset) {
          // A small first move is still inside the live bottom tolerance.
          await move(2);
          expect(port.scrollTop).toBe(initialOffset - 2);
          expect(reads).not.toHaveBeenCalled();
        }
        await move(50);
        expect(shown()).toEqual(keys.slice(20, 60));
        await act(async () => geometry.notify());
        await act(async () => geometry.notify());
        expect(port.scrollHeight > port.clientHeight).toBe(scrollable);
        const top = port.scrollTop;
        if (scrollable) expect(top).toBeGreaterThan(100);
        if (nativeTakeover) {
          // WebKit cancels the pointer stream when native scrolling takes over.
          fireEvent.pointerCancel(port, { pointerType: "touch" });
          fireEvent.pointerLeave(port, { pointerType: "touch" });
          await move(10);
        }
        await move(50);
        expect(reader.transcript.loadingOlder).toBe(false);
        expect(reads.mock.calls.map((call) => call[3])).toEqual([{ before: { entry: 40, item: 0 } }]);
        expect(shown()).toEqual(keys.slice(20, 60));
        if (scrollable) expect(port.scrollTop).toBeLessThan(top);
        fireEvent.touchEnd(port);
        fireEvent.touchStart(port, { touches: [{ clientY: y }] });
        await move(50);
        expect(shown()).toEqual(keys.slice(0, 40));
      } finally {
        cleanup();
        frames.restore();
        vi.useRealTimers();
        geometry.restore();
        releaseCachedThreadPreview(REF);
      }
    },
  );

  it("stays at the live end when underfill grows into a scrollable transcript", async () => {
    const reader = await mountPagingReader(25, { from: 36, to: 79 });
    const { keys, geometry, shown } = reader;
    try {
      const port = await reader.mount();
      await waitFor(() => expect(shown()).toContain(keys[35]));
      await act(async () => geometry.notify());
      expect(shown().at(-1)).toBe(keys[79]);
      expect(reader.transcript.hasNewer).toBe(false);
      expect(port.scrollHeight).toBeGreaterThan(port.clientHeight);
      expect(port.scrollTop).toBe(port.scrollHeight - port.clientHeight);
    } finally {
      cleanup();
      geometry.restore();
      releaseCachedThreadPreview(REF);
    }
  });

  it("does not reverse a page when restoring the reading line in either direction", async () => {
    const reader = await mountPagingReader(20);
    const { keys, geometry, shown } = reader;
    try {
      // The cached tail is rows 40..79. Loading one older page leaves a full
      // two-chunk window, rows 20..59, with cached history on both sides.
      await act(() => reader.transcript.loadOlder());
      expect(shown()).toEqual(keys.slice(20, 60));
      const port = await reader.mount();
      expect(shown()).toEqual(keys.slice(20, 60));
      const scroll = async (deltaY: number, top: number) => {
        await act(async () => {
          fireEvent.wheel(port, { deltaY });
          port.scrollTop = top;
          fireEvent.scroll(port);
        });
        await act(async () => geometry.notify());
      };
      await scroll(-100, 1600);
      expect(reader.olderLoads).toBe(0);
      // Scroll forward past the window midpoint (entry 39) while the top still
      // sits in the older chunk, triggering the forward page that trims rows.
      await scroll(100, 1750);
      await waitFor(() => expect(shown()[0]).not.toBe(keys[20]));
      await act(nextMacrotask);
      await act(async () => geometry.notify());
      expect(reader.olderLoads).toBe(0);
      const { anchorId, anchorOffset } = captureElementView(port);
      const start = keys.indexOf(anchorId ?? "");
      expect(start).toBeGreaterThan(20);
      expect(start).toBeLessThan(40);
      expect(anchorOffset).toBeLessThan(0);
      expect(shown()).toEqual(keys.slice(start, start + 40));
      // Restoring the reading line after an upward scroll must leave the
      // requested page available, even with the midpoint now behind it.
      const disk = currentTranscriptCachePort();
      if (!(disk instanceof IndexedDBTranscriptCachePort)) throw new Error("missing IndexedDB port");
      const reads = vi.spyOn(disk, "readOutlineWindow");
      await scroll(-100, Math.max(0, port.scrollTop - 100));
      await waitFor(() => expect(shown()[0]).toBe(keys[start - 20]));
      expect(reader.olderLoads).toBeGreaterThan(0);
      await act(async () => geometry.notify());
      await waitFor(() => expect(reader.transcript.loadingOlder).toBe(false));
      expect(shown()).toEqual(keys.slice(start - 20, start + 20));
      expect(captureElementView(port).anchorId).toBe(keys[start]);
      await scroll(-100, port.scrollTop - 100);
      expect(captureElementView(port).anchorId).toBe(keys[start - 1]);
      expect(reads.mock.calls.map((call) => call[3])).toEqual([{ before: { entry: start, item: 0 } }]);
      await scroll(100, port.scrollTop + 100);
      await waitFor(() => expect(shown()).toEqual(keys.slice(start, start + 40)));
    } finally {
      cleanup();
      geometry.restore();
      releaseCachedThreadPreview(REF);
    }
  });

  it.each(["midpoint", "measured end"])(
    "turns over a local reader after cancellation and a failed read: %s",
    async (trigger) => {
      const keys = await openPagedReader(165);
      const { result, unmount } = renderHook(() => useTranscript(REF, "scrollback"));
      const shown = () => result.current.model?.turns.flatMap((turn) => turn.items.map((item) => item.transcriptKey));
      try {
        await act(async () => {
          const page = result.current.loadOlder();
          result.current.cancelOlder();
          await page;
        });
        expect(shown()).toEqual(keys.slice(-40));
        const disk = currentTranscriptCachePort();
        if (!(disk instanceof IndexedDBTranscriptCachePort)) throw new Error("missing IndexedDB port");
        const failure = new Error("storage unavailable");
        const reads = vi.spyOn(disk, "readOutlineWindow").mockRejectedValueOnce(failure);
        if (trigger === "midpoint") {
          await act(async () => expect(result.current.loadOlder()).rejects.toBe(failure));
        } else {
          act(() => result.current.loadOlderReportingError());
        }
        await waitFor(() => expect(result.current.olderError).not.toBeNull());
        expect(result.current.olderPermanent).toBe(false);
        const visibility = vi.spyOn(document, "visibilityState", "get").mockReturnValue("hidden");
        act(() => document.dispatchEvent(new Event("visibilitychange")));
        visibility.mockRestore();
        act(() => document.dispatchEvent(new Event("visibilitychange")));
        expect(result.current.olderError).not.toBeNull();
        await act(() => result.current.loadOlder());
        expect(reads).toHaveBeenCalledTimes(1);
        expect(shown()).toEqual(keys.slice(-40));
        act(() => result.current.loadOlderReportingError());
        await waitFor(() => expect(shown()).toEqual(keys.slice(-90)));
        expect(reads).toHaveBeenCalledTimes(2);
        expect(result.current.olderError).toBeNull();
        await act(() => result.current.loadOlder());
        expect(shown()).toEqual(keys.slice(25, 125));
        expect(result.current.hasNewer).toBe(true);
        await act(() => result.current.loadOlder());
        expect(shown()).toEqual(keys.slice(0, 100));
        expect(result.current.hasOlder).toBe(false);
        const atEnd = trigger === "measured end";
        // At the measured end even the first row is still visible: a full
        // window of mostly hidden items must not strand the reader there.
        await act(() =>
          result.current.onVisiblePosition?.(
            { entry: atEnd ? 0 : 50, item: 0 },
            { entry: atEnd ? 3 : 53, item: 0 },
            atEnd,
          ),
        );
        await waitFor(() => expect(shown()).toEqual(keys.slice(50, 150)));
        await act(() =>
          result.current.onVisiblePosition?.(
            atEnd ? undefined : { entry: 140, item: 0 },
            atEnd ? undefined : { entry: 149, item: 0 },
            atEnd,
          ),
        );
        await waitFor(() => expect(result.current.hasNewer).toBe(false));
        expect(shown()).toEqual(keys.slice(-100));
        act(() => result.current.returnToLive?.());
        expect(shown()).toEqual(keys.slice(-40));
      } finally {
        unmount();
        releaseCachedThreadPreview(REF);
      }
    },
  );

  it("keeps an anchored notice between its recorded neighbors in a detached reader", async () => {
    resetThreadsStoreForTests();
    const disk = new IndexedDBTranscriptCachePort({ indexedDB: new IDBFactory() });
    setTranscriptCachePortForTests(disk);
    const rows = Array.from({ length: 144 }, (_, entry) =>
      itemFixture({
        id: `row_${entry}`,
        turnId: entry < 6 ? "turn_anchored" : entry < 60 ? "turn_old" : "turn_new",
        position: { entry, item: 0 },
      }),
    );
    const previewRow = itemFixture({
      id: "temporary-preview",
      turnId: "turn_new",
      position: { entry: rows.length - 1, item: 0xffffffff },
      ephemeralFlush: true,
    });
    const client = connectOutlineClient((fake) =>
      fake.on("thread/read", () =>
        responseFixture({
          turns: turnsFromRows([...rows, previewRow]),
          snapshot: { incarnation: INCARNATION, length: rows.length },
          response: { olderCursor: "older" },
        }),
      ),
    );
    await threadsStore.getState().ensureThread(REF);
    await settleOutlineWritesForTests();
    const notice = (key: string, turnId: string, entry?: number): OverlayItem => ({
      key,
      kind: "notice",
      turnId,
      anchor: entry === undefined ? undefined : { entry, item: 1 << 30 },
      item: itemFixture({ id: key, turnId, type: "systemMessage" }),
    });
    const oldNotice = notice("notice:old", "turn_anchored", 5);
    const tailNotice = notice("notice:tail", "turn_new", 120);
    const stream: OverlayItem = {
      key: "stream:r1:agentMessage",
      kind: "stream",
      turnId: "turn_new",
      roundId: "r1",
      streamId: "r1/0",
      item: itemFixture({ id: "stream:r1", turnId: "turn_new", text: "streaming", status: "inProgress" }),
    };
    const preview: OverlayItem = {
      key: "preview:call",
      kind: "preview",
      turnId: "turn_new",
      callId: "call_preview",
      item: itemFixture({ id: "preview:call", turnId: "turn_new", type: "toolCall", text: "preview" }),
    };
    const tool: OverlayItem = {
      key: "tool:row_120",
      kind: "tool",
      turnId: "turn_new",
      historyKey: "row_120",
      item: itemFixture({
        id: "tool:row_120",
        turnId: "turn_new",
        type: "commandExecution",
        text: "running",
        status: "inProgress",
      }),
    };
    const overlays = [
      oldNotice,
      tailNotice,
      notice("before", "turn_anchored", 2),
      notice("floating", "turn_anchored"),
      stream,
      preview,
      tool,
    ];
    for (const item of overlays) emitOverlayUpsert(client, item);
    await flushUntil(
      () => overlays.every((item) => threadsStore.getState().threads.get(REF)?.overlay?.[item.key] !== undefined),
      "overlay frames applied",
    );
    liveSession().readerPageSize = 50;
    const { result, unmount } = renderHook(
      () => [useTranscript(REF, "scrollback"), useTranscript(REF, "live")] as const,
    );
    const items = (model?: ThreadModel) => model?.turns.flatMap((turn) => turn.items) ?? [];
    const ids = (model?: ThreadModel) => items(model).map((item) => item.id);
    try {
      const live = items(result.current[1].model);
      expect(live.find((item) => item.id === "row_120")?.overlayKey).toBe(tool.key);
      expect(ids(result.current[1].model)).toEqual(
        expect.arrayContaining([tailNotice.key, "stream:r1", preview.key, "temporary-preview"]),
      );

      await act(() => result.current[0].loadOlder());
      expect(result.current[0].hasNewer).toBe(false);
      expect(ids(result.current[0].model)).not.toContain(oldNotice.key);
      const middle = notice("notice:middle", "turn_old", 59);
      await act(() => emitOverlayUpsert(client, middle));
      const first = result.current[0].model?.turns[0];
      expect(first?.items.at(-1)?.id).toBe(middle.key);
      const latest = notice("notice:latest", "turn_new", 138);
      await act(() => emitOverlayUpsert(client, latest));
      for (const reader of result.current) expect(ids(reader.model)).toContain(latest.key);
      expect(result.current[0].model?.turns[0]).toBe(first);

      await act(() => emitOverlayUpsert(client, notice(middle.key, "turn_new", 139)));
      expect(result.current[0].model?.turns[0]?.items.at(-1)?.id).toBe(rows[59]?.id);
      expect(ids(result.current[0].model)).toContain(middle.key);
      await act(() => result.current[0].loadOlder());
      expect(result.current[0].hasNewer).toBe(true);
      const detached = result.current[0].model;
      expect(ids(detached)).toEqual(["row_5", oldNotice.key, ...rows.slice(6, 105).map((row) => row.id)]);
      expect(Object.keys(detached?.overlay ?? {})).toEqual([oldNotice.key]);
    } finally {
      unmount();
      threadsStore.getState().releaseThread(REF);
      disk.close();
    }
  });

  it("jump to latest releases the first older page that still includes the tail", async () => {
    const keys = await seedLocalPages(125);
    await previewCachedThread(REF);
    const { result, unmount } = renderHook(() => {
      const transcript = useTranscript(REF, "scrollback");
      const flow = useTranscriptScroll({
        ref: REF,
        model: transcript.model,
        listRef: { current: null },
        loadOlder: transcript.loadOlder,
        cancelOlder: transcript.cancelOlder,
        hasNewer: transcript.hasNewer,
        returnToLive: transcript.returnToLive,
      });
      return { transcript, flow };
    });
    const shown = () =>
      result.current.transcript.model?.turns.flatMap((turn) => turn.items.map((item) => item.transcriptKey));
    try {
      await act(() => result.current.transcript.loadOlder());
      expect(shown()).toEqual(keys);
      expect(result.current.transcript.hasNewer).toBe(false);

      await act(async () => {
        result.current.flow.jumpToBottom();
      });
      expect(shown()).toEqual(keys.slice(-40));
    } finally {
      unmount();
      releaseCachedThreadPreview(REF);
    }
  });
});

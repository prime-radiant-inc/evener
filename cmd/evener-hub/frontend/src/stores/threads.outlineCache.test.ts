// The outline cache seam: a fence-verified cached open, held-snapshot reads on
// outline-capable peers, delta/replace writes, the client-side delta discard
// repair, live body capture, clear suppression, older-chunk prefetch, and
// omitted ask_user hydration. Legacy peers keep the full-read path and never
// touch the cache port.
import "fake-indexeddb/auto";
import type {
  CachedSessionMeta,
  CacheFence,
  HistoryState,
  ItemModel,
  OutlineCacheWrite,
  OverlayItem,
  ThreadItem,
  ThreadModel,
  ThreadReadParams,
  ThreadReadResponse,
  ThreadTurnsListResponse,
  Turn,
  TurnModel,
} from "@evener/appwire-client";
import {
  acquireThreadSubscription,
  ErrorTranscriptHistoryFailed,
  hydrateThread,
  itemIsIdentityOnly,
  itemTextPresence,
  makeTranscriptDisplayConfig,
  markItemIdentityOnly,
  markItemTextOmitted,
  projectThread,
  pruneBackgroundHistoryBodies,
  WireError,
  wireItemToModel,
  withDisplay,
} from "@evener/appwire-client";
import { type Deferred, deferred } from "@evener/appwire-client/testing/deferred";
import { callsTo, type FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { nextMacrotask } from "@evener/appwire-client/testing/macrotask";
import { act, cleanup, fireEvent, render, renderHook, waitFor } from "@testing-library/react";
import { IDBFactory, IDBIndex, IDBObjectStore } from "fake-indexeddb";
import { createElement, createRef, useLayoutEffect, useMemo } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { useFindInSession } from "../panes/session/find/useFindInSession";
import { LoadOlderRow } from "../panes/session/transcript/flow/LoadOlderRow";
import { useTranscriptScroll } from "../panes/session/transcript/flow/useTranscriptScroll";
import { useTranscriptScrollKeys } from "../panes/session/transcript/flow/useTranscriptScrollKeys";
import { anchorFromCapture, captureElementView, restoreTopAnchor } from "../panes/session/transcript/flow/viewAnchor";
import { TranscriptBody, visiblePosition } from "../panes/session/transcript/TranscriptBody";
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
import { connectFakeClient, connectReadyFakeClient } from "../testing/connectionTestUtils";
import { testThread } from "../threadTestUtils";
import type { VirtualListHandle } from "../widgets";
import { BodyHydrator } from "./bodyHydrator";
import { connectionStore, resetConnectionStoreForTests } from "./connection";
import { IndexedDBTranscriptCachePort } from "./indexedDBTranscriptCache";
import {
  captureOutlineHistory,
  captureOutlineOverlay,
  clearOutlineCache,
  closeOutlineSession,
  commitOutlineRead,
  currentTranscriptCachePort,
  flushLiveWrite,
  hydrateOmittedAskUser,
  markOutlineCacheArchived,
  openCachedOutline,
  outlineCacheKey,
  outlineDeltaDiscarded,
  outlineHydratorFor,
  outlineReadParams,
  outlineSessionForTests,
  prefetchOlderOutlineAtMidpoint,
  prefetchOlderOutlineChunk,
  resetOutlineTranscriptSyncForTests,
  setOutlineArchivedReader,
  setOutlineRepairRequester,
  setOutlineWriteSuppressionReader,
  setTranscriptCachePortForTests,
  settleOutlineWritesForTests,
  shouldPrefetchOlderOutline,
  transcriptCacheHubScope,
} from "./outlineTranscriptSync";
import { SESSION_CACHE_DATABASE_NAME } from "./sessionCacheSchema";
import { holdCachedOpenDeadline } from "./testing/cachedOpenDeadline";
import { CACHE_STATE_STORE, holdNextTransaction, holdNextTranscriptWrite } from "./testing/stalledIndexedDB";
import {
  acquireBackgroundThread,
  clearCachedSessions,
  installHydrationRetrySchedulerForTests,
  markCacheSessionsDeleted,
  previewCachedThread,
  putThreadModel,
  releaseCachedThreadPreview,
  resetThreadsStoreForTests,
  settleEntryTranscriptForTests,
  threadsStore,
} from "./threads";
import { MemoryTranscriptCachePort, type TranscriptCachePort } from "./transcriptCachePort";
import { useThreadClaim } from "./useThreadModel";

let REF = "local:outline-session";
let THREAD_ID = `thr_${REF}`;
let refSequence = 0;
const INCARNATION = "inc-1";
const HUB = transcriptCacheHubScope();

function itemFixture(overrides: Partial<ThreadItem> & Pick<ThreadItem, "id" | "turnId">): ThreadItem {
  return {
    type: "agentMessage",
    text: "hello",
    position: { entry: 1, item: 0 },
    transcriptKey: overrides.id,
    version: 1,
    ...overrides,
  } as ThreadItem;
}

function turnFixture(id: string, items: ThreadItem[]): Turn {
  return { id, status: "completed", itemsView: "full", items, version: 1 } as Turn;
}

function responseFixture(
  overrides: {
    response?: Partial<ThreadReadResponse>;
    thread?: Parameters<typeof testThread>[1];
    snapshot?: { incarnation: string; length: number };
    turns?: Turn[];
  } = {},
): ThreadReadResponse {
  const snapshot = overrides.snapshot ?? { incarnation: INCARNATION, length: 40 };
  return {
    thread: testThread(REF, { turns: overrides.turns ?? [], ...overrides.thread }),
    bootGeneration: "1",
    epoch: 1,
    snapshot,
    ...overrides.response,
  } as ThreadReadResponse;
}

function turnsFromRows(rows: readonly ThreadItem[]): Turn[] {
  const grouped = new Map<string, ThreadItem[]>();
  for (const item of rows) {
    const group = grouped.get(item.turnId ?? "") ?? [];
    group.push(item);
    grouped.set(item.turnId ?? "", group);
  }
  return [...grouped].map(([id, items]) => turnFixture(id, items));
}

/**
 * The full outline a hub serves for the rows it holds. A read without a held
 * snapshot is answered from the server's history, not as a delta.
 */
async function servedOutline(port: TranscriptCachePort, incarnation = INCARNATION): Promise<ThreadReadResponse> {
  const session = (await port.getSessionByRef(HUB, REF)).session;
  const rows = (session?.items ?? []).map((row) => row.item as unknown as ThreadItem);
  return responseFixture({
    turns: turnsFromRows(rows),
    response: {
      snapshot: { incarnation, length: session?.meta.snapshotLength ?? 40 },
      ...(session?.meta.cachedHeader?.olderCursor === undefined
        ? {}
        : { olderCursor: session.meta.cachedHeader.olderCursor }),
    },
  });
}

function metaFor(cacheKey: string, snapshotLength: number, overlay?: Record<string, OverlayItem>): CachedSessionMeta {
  return {
    cacheKey,
    hubScope: HUB,
    hostId: HUB,
    sessionId: REF,
    requestedRefs: [REF],
    resolvedIdentity: { hubScope: HUB, hostId: HUB, sessionId: REF, incarnation: INCARNATION },
    incarnation: INCARNATION,
    bootGeneration: "1",
    epoch: 1,
    snapshotLength,
    outlineComplete: true,
    cachedHeader: {
      ref: REF,
      threadId: THREAD_ID,
      name: "Cached",
      modelProvider: "fake",
      model: "fake-model",
      ...(overlay === undefined ? {} : { overlay }),
      savedAt: 1,
    },
    savedAt: 1,
    accessedAt: 1,
    outlineBytes: 0,
    bodyBytes: 0,
  };
}

async function seedCachedOutline(
  port: TranscriptCachePort,
  snapshotLength = 40,
  markers: { textOmitted?: boolean; identityOnly?: boolean } = {},
  overlay?: Record<string, OverlayItem>,
  outlineComplete = true,
): Promise<CacheFence> {
  const fence = await port.readFence(HUB, [REF]);
  const cacheKey = outlineCacheKey(HUB, REF, INCARNATION);
  const item = wireItemToModel(itemFixture({ id: "item_cached", turnId: "turn_0", text: "cached hello" }));
  const write: OutlineCacheWrite = {
    hubScope: HUB,
    cacheKey,
    mode: "replace",
    fence,
    sourceAuthority: { bootGeneration: "1", epoch: 1, incarnation: INCARNATION, snapshotLength },
    meta: {
      ...metaFor(cacheKey, snapshotLength, overlay),
      outlineComplete,
    },
    items: [
      {
        transcriptKey: "key_cached",
        position: { entry: 1, item: 0 },
        version: 1,
        ...markers,
        item: { ...item, transcriptKey: "key_cached", position: { entry: 1, item: 0 }, version: 1 },
      },
    ],
    turns: [{ turnId: "turn_0", version: 1, metadata: {} as never }],
  };
  const outcome = await port.putOutline(write);
  expect(outcome).toBe("applied");
  return fence;
}

async function seedMixedCachedOutline(port: TranscriptCachePort): Promise<CacheFence> {
  const fence = await port.readFence(HUB, [REF]);
  const cacheKey = outlineCacheKey(HUB, REF, INCARNATION);
  const older = itemFixture({
    id: "item_old",
    turnId: "turn_0",
    text: "older intact reply",
    position: { entry: 1, item: 0 },
  });
  const poisoned = itemFixture({ id: "item_poisoned", turnId: "turn_1", position: { entry: 2, item: 0 } });
  const write: OutlineCacheWrite = {
    hubScope: HUB,
    cacheKey,
    mode: "replace",
    fence,
    sourceAuthority: { bootGeneration: "1", epoch: 1, incarnation: INCARNATION, snapshotLength: 42 },
    meta: metaFor(cacheKey, 42),
    items: [
      {
        transcriptKey: "key_old",
        position: { entry: 1, item: 0 },
        version: 1,
        item: {
          ...wireItemToModel(older),
          transcriptKey: "key_old",
          position: { entry: 1, item: 0 },
          version: 1,
        },
      },
      {
        transcriptKey: "key_poisoned",
        position: { entry: 2, item: 0 },
        version: 1,
        textOmitted: true,
        identityOnly: true,
        item: {
          ...wireItemToModel(poisoned),
          transcriptKey: "key_poisoned",
          position: { entry: 2, item: 0 },
          version: 1,
        },
      },
    ],
    turns: [
      { turnId: "turn_0", version: 1, metadata: {} as never },
      { turnId: "turn_1", version: 1, metadata: {} as never },
    ],
  };
  expect(await port.putOutline(write)).toBe("applied");
  return fence;
}

function outlineFeatureInitialize(): {
  serverInfo: { name: string; version: string };
  protocolVersion: number;
  sourceId: string;
  features: Record<string, boolean>;
} {
  return {
    serverInfo: { name: "outline-fake", version: "0.0.0" },
    protocolVersion: 1,
    sourceId: "outline-test",
    features: {
      threadList: false,
      threadTurnsList: true,
      turnStart: false,
      turnSteer: false,
      threadClear: false,
      threadShutdown: false,
      forkFromTurn: false,
      tasks: false,
      transcriptList: false,
      modelList: false,
      directoryComplete: false,
      auth: false,
      historyOutlineV1: true,
    },
  };
}

function connectOutlineClient(configure?: (fake: FakeClient) => void): FakeClient {
  return connectReadyFakeClient((fake) => {
    fake.scriptHandshake(outlineFeatureInitialize() as never);
    configure?.(fake);
  });
}

function connectSingleTurnOutlineClient(response?: Partial<ThreadReadResponse>): FakeClient {
  return connectOutlineClient((client) => {
    client.on("thread/read", () =>
      responseFixture({ response, turns: [turnFixture("turn_0", [itemFixture({ id: "item_0", turnId: "turn_0" })])] }),
    );
  });
}

async function flushUntil(check: () => boolean, label: string): Promise<void> {
  for (let attempt = 0; attempt < 200; attempt += 1) {
    if (check()) return;
    await new Promise((resolve) => setTimeout(resolve, 5));
  }
  throw new Error(`timed out waiting for ${label}`);
}

/**
 * Delivers one outline history notification the way a live hub does: the same
 * thread identity, boot generation, epoch, and snapshot envelope every test
 * needs, with only the rows and snapshot length varying.
 */
function emitHistory(
  client: FakeClient,
  params: {
    length: number;
    items: ThreadItem[];
    turns?: Turn[];
    bootGeneration?: string;
    incarnation?: string;
  },
): void {
  client.emitNotification({
    method: "history/updated",
    params: {
      threadId: THREAD_ID,
      ref: REF,
      bootGeneration: params.bootGeneration ?? "1",
      epoch: 1,
      snapshot: { incarnation: params.incarnation ?? INCARNATION, length: params.length },
      ...(params.turns === undefined ? {} : { turns: params.turns }),
      items: params.items,
    },
  });
}

function emitOverlayUpsert(client: FakeClient, item: OverlayItem): void {
  client.emitNotification({ method: "overlay/upserted", params: { ref: REF, threadId: THREAD_ID, item } });
}

function emitOverlayDelta(client: FakeClient, key: string, delta: string): void {
  client.emitNotification({
    method: "overlay/delta",
    params: { ref: REF, threadId: THREAD_ID, key, field: "text", delta },
  });
}

function emitOverlayReset(client: FakeClient, streamId: string): void {
  client.emitNotification({ method: "overlay/reset", params: { ref: REF, threadId: THREAD_ID, streamId } });
}

/** Seeds a thread model with the held history a resumed outline read starts from. */
function heldHistory(model: ThreadModel, length: number, turns: unknown[]): ThreadModel {
  model.history = {
    bootGeneration: "1",
    epoch: 1,
    incarnation: INCARNATION,
    length,
    appliedGeneration: 0,
    issuedGeneration: 0,
    deferredPages: [],
    turns: turns as never,
  };
  return model;
}

/** The live outline session the last foreground read installed, or a clear failure. */
function liveSession(): NonNullable<ReturnType<typeof outlineSessionForTests>> {
  const session = outlineSessionForTests(REF);
  if (session === undefined) throw new Error("missing outline session");
  return session;
}

class RecordingPort extends MemoryTranscriptCachePort {
  readonly writes: string[] = [];
  readonly outlines: OutlineCacheWrite[] = [];
  readonly bodies: string[] = [];
  readonly readFences: string[] = [];
  private heldGate: Deferred<void> | undefined;
  private releaseHeldGate: (() => void) | undefined;
  gateReached = false;

  // Holds the next gated cache operation (a delta write or cached-outline
  // lookup, depending on the subclass hook) until releaseGate(). Taking the
  // gate clears it, so a second operation arriving meanwhile bypasses it.
  holdGate(): void {
    this.gateReached = false;
    const gate = deferred<void>();
    this.heldGate = gate;
    this.releaseHeldGate = gate.resolve;
  }

  releaseGate(): void {
    this.releaseHeldGate?.();
    this.releaseHeldGate = undefined;
  }

  protected async awaitGate(): Promise<void> {
    const gate = this.heldGate;
    if (gate === undefined) return;
    this.heldGate = undefined;
    this.gateReached = true;
    await gate.promise;
  }

  override async readFence(hubScope: string, refs: readonly string[]) {
    this.readFences.push(refs.join(","));
    return super.readFence(hubScope, refs);
  }
  override async putOutline(write: OutlineCacheWrite) {
    this.outlines.push(write);
    this.writes.push(write.mode);
    return super.putOutline(write);
  }
  override async putBodies(
    hubScope: string,
    cacheKey: string,
    bodies: Parameters<TranscriptCachePort["putBodies"]>[2],
    fence: CacheFence,
    requestedRefs: readonly string[],
  ) {
    this.bodies.push(cacheKey);
    return super.putBodies(hubScope, cacheKey, bodies, fence, requestedRefs);
  }
}

class GapOncePort extends RecordingPort {
  gapNext = false;
  override async putOutline(write: OutlineCacheWrite) {
    if (this.gapNext && write.mode === "delta") {
      this.gapNext = false;
      return "predecessor-gap" as const;
    }
    return super.putOutline(write);
  }
}

class AbortOncePort extends RecordingPort {
  abortNext = false;
  abortAnyNext = false;
  override async putOutline(write: OutlineCacheWrite) {
    if (this.abortAnyNext) {
      this.abortAnyNext = false;
      throw new Error("transaction aborted");
    }
    if (this.abortNext && write.mode === "delta") {
      this.abortNext = false;
      throw new Error("transaction aborted");
    }
    return super.putOutline(write);
  }
}

class GatedWritePort extends RecordingPort {
  override async putOutline(write: OutlineCacheWrite) {
    if (write.mode === "delta") await this.awaitGate();
    return super.putOutline(write);
  }
}

class ClearOnFencePort extends MemoryTranscriptCachePort {
  override async readFence(hubScope: string, refs: readonly string[]) {
    await super.clear(hubScope);
    return super.readFence(hubScope, refs);
  }
}

class FailingLookupPort extends MemoryTranscriptCachePort {
  override async getSessionByRef(_hubScope: string, _ref: string): Promise<never> {
    throw new Error("storage unavailable");
  }
}

class FailingArchivePort extends MemoryTranscriptCachePort {
  override async setSessionArchived(): Promise<void> {
    throw new Error("storage unavailable");
  }
}

// Holds the next cached-outline lookup open until the test releases it, so a
// second ensureThread claim can supersede the first while it is still looking
// up the durable row.
class GatedOpenPort extends AbortOncePort {
  override async getSessionByRef(hubScope: string, ref: string) {
    await this.awaitGate();
    return super.getSessionByRef(hubScope, ref);
  }
}

let port: RecordingPort;

beforeEach(() => {
  refSequence += 1;
  REF = `local:outline-session-${refSequence}`;
  THREAD_ID = `thr_${REF}`;
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  resetOutlineTranscriptSyncForTests();
  port = new RecordingPort();
  setTranscriptCachePortForTests(port);
});

afterEach(() => {
  resetThreadsStoreForTests();
  resetConnectionStoreForTests();
});

const OUTLINE_CLIENT = {
  initializeResult: { features: { historyOutlineV1: true } },
  threadHistoryItemsFetch: async () => ({ items: [] }),
};

function featureClient(): never {
  return OUTLINE_CLIENT as never;
}

describe("cached outline open", () => {
  function outlineRow(entry: number, version = 1) {
    return itemFixture({ id: `row_${entry}`, turnId: "turn", position: { entry, item: 0 }, version });
  }

  function versionedRow(entry: number, version = 1) {
    return { ...outlineRow(entry, version), text: `${entry}:${version}` };
  }

  function savedPage(rows: ThreadItem[], end: number) {
    const start = Math.max(end - 40, 0);
    return {
      data: turnsFromRows(rows.slice(start, end)),
      nextCursor: start ? `before_${start}` : undefined,
      snapshot: { incarnation: INCARNATION, length: rows.length },
      bootGeneration: "daemonless",
      epoch: 0,
      servedFrom: "saved-index",
      fallbackReason: "live-read-failed",
    } as const;
  }

  type HiddenRows = { from: number; to: number; failedTurnEnd?: number };

  async function seedLocalPages(
    count: number,
    identityOnly = false,
    indexedDB = new IDBFactory(),
    matches: number[] = [],
    hidden?: HiddenRows,
  ) {
    const disk = new IndexedDBTranscriptCachePort({ indexedDB });
    setTranscriptCachePortForTests(disk);
    const cacheKey = outlineCacheKey(HUB, REF, INCARNATION);
    const items = Array.from({ length: count }, (_, entry) => {
      const position = { entry, item: 0 };
      const transcriptKey = `row_${entry}`;
      const text = matches.includes(entry) ? `needle ${entry}` : "hello";
      const type = hidden && entry >= hidden.from && entry < hidden.to ? "reasoning" : "agentMessage";
      const turnId = entry < (hidden?.failedTurnEnd ?? 0) ? "failed" : "turn";
      const item = wireItemToModel(itemFixture({ id: transcriptKey, turnId, position, text, type }));
      return { transcriptKey, position, version: 1, item, identityOnly: identityOnly && entry === 0 };
    });
    const outcome = await disk.putOutline({
      hubScope: HUB,
      cacheKey,
      mode: "replace",
      fence: await disk.readFence(HUB, [REF]),
      sourceAuthority: { bootGeneration: "1", epoch: 1, incarnation: INCARNATION, snapshotLength: count },
      meta: { ...metaFor(cacheKey, count), oldestOutlinePosition: items[0]?.position },
      items,
      turns: [
        ...(hidden?.failedTurnEnd
          ? [
              {
                turnId: "failed",
                version: hidden.failedTurnEnd,
                metadata: { status: "failed", error: { message: "failure" } },
              },
            ]
          : []),
        { turnId: "turn", version: 1, metadata: {} as never },
      ],
    });
    expect(outcome).toBe("applied");
    return items.map((row) => row.transcriptKey);
  }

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

  // Exercise eviction past two full pages without thousands of emulator cursor steps.
  async function openPagedReader(count: number, matches: number[] = []) {
    const keys = await seedLocalPages(count, false, new IDBFactory(), matches);
    await previewCachedThread(REF);
    liveSession().readerPageSize = 50;
    return keys;
  }

  async function abortSettingsClear(whilePending?: () => void) {
    let aborted = false;
    const put = IDBObjectStore.prototype.put;
    const spy = vi.spyOn(IDBObjectStore.prototype, "put").mockImplementation(function (
      this: IDBObjectStore,
      value,
      key,
    ) {
      const request = put.call(this, value, key);
      if (this.name === CACHE_STATE_STORE && value.hubScope === HUB) {
        this.transaction.addEventListener("abort", () => {
          aborted = true;
        });
        request.addEventListener("success", () => this.transaction.abort());
      }
      return request;
    });
    try {
      let clearing!: ReturnType<typeof clearCachedSessions>;
      act(() => {
        clearing = clearCachedSessions();
      });
      whilePending?.();
      await act(async () => expect(await clearing).toEqual({ committed: false }));
      expect(aborted).toBe(true);
    } finally {
      spy.mockRestore();
    }
  }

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

  async function mountPagingReader(pageSize: number, hidden?: HiddenRows, viewportHeight = 350) {
    const keys = await seedLocalPages(80, false, new IDBFactory(), [], hidden);
    await previewCachedThread(REF);
    liveSession().readerPageSize = pageSize;
    const config = makeTranscriptDisplayConfig({ kind: "preset", level: "chat" });
    const listRef = createRef<VirtualListHandle>();
    const geometry = installTranscriptGeometry(() => ({
      width: 480,
      viewportHeight,
      rowHeights: Array(pageSize * 2 + 1).fill(100),
    }));
    let transcript!: ReturnType<typeof useTranscript>;
    let flow!: ReturnType<typeof useTranscriptScroll>;
    let olderLoads = 0;
    let olderRead = Promise.resolve();
    // Bound an oscillating regression without hiding the first unwanted read.
    const cappedLoadOlder = (...args: Parameters<typeof transcript.loadOlder>) => {
      olderLoads += 1;
      if (olderLoads > 8) return Promise.resolve();
      olderRead = transcript.loadOlder(...args);
      return olderRead;
    };
    const cappedLoadOlderReportingError = (...args: Parameters<typeof transcript.loadOlderReportingError>) => {
      olderLoads += 1;
      if (olderLoads > 8) return;
      transcript.loadOlderReportingError(...args);
    };
    function Reader() {
      const { model, hasOlder, olderPageKey, loadingOlder, olderReadInFlight, olderError, readerActive } = transcript;
      const rows = model ? transcriptRowsForProjection(projectThread(model, config)) : [];
      flow = useTranscriptScroll({
        viewId: "scrollback",
        ref: REF,
        model,
        listRef,
        loadOlder: cappedLoadOlder,
        cancelOlder: transcript.cancelOlder,
        hasNewer: transcript.hasNewer,
        returnToLive: transcript.returnToLive,
        renderedRowCount: rows.length ? rows.length + 1 : 0,
        firstRenderedPosition: visiblePosition(rows, 0, "first"),
      });
      useTranscriptScrollKeys({
        paneId: "scrollback",
        listRef,
        jumpToBottom: flow.jumpToBottom,
        markGesture: flow.markGesture,
        markReaderScrolledUp: flow.markReaderScrolledUp,
        pageAtBoundary: flow.pageAtBoundary,
      });
      if (!model) return null;
      return createElement(TranscriptBody, {
        model,
        config,
        surface: "live",
        disclosureScope: REF,
        listRef,
        followingBottom: flow.isFollowingBottom,
        readerScrolledUp: flow.isReaderScrolledUp,
        holdsPlace: flow.holdsPlace,
        historyPosition: flow.historyPosition,
        onMeasurementsChange: flow.restoreViewAnchorAfterMeasurement,
        onVisiblePosition: transcript.onVisiblePosition,
        loadOlderRow: hasOlder
          ? createElement(LoadOlderRow, {
              onLoad: cappedLoadOlderReportingError,
              loading: loadingOlder,
              readInFlight: olderReadInFlight,
              error: olderError,
              pageKey: olderPageKey ?? null,
              readerActive,
              seekingOlder: flow.isSeekingOlder,
              scrollElement: () => listRef.current?.getScrollElement() ?? null,
            })
          : undefined,
      });
    }
    function Pane({ ready }: { ready: boolean }) {
      transcript = useTranscript(REF, "scrollback");
      return ready ? createElement(Reader) : null;
    }
    const view = render(createElement(Pane, { ready: false }));
    const shown = () => transcript.model?.turns.flatMap((turn) => turn.items.map((item) => item.transcriptKey)) ?? [];
    const mount = async () => {
      view.rerender(createElement(Pane, { ready: true }));
      await act(async () => geometry.notify());
      const port = listRef.current?.getScrollElement();
      if (!port) throw new Error("the transcript did not mount");
      return port;
    };
    return {
      keys,
      geometry,
      shown,
      mount,
      get flow() {
        return flow;
      },
      get transcript() {
        return transcript;
      },
      get olderLoads() {
        return olderLoads;
      },
      get olderRead() {
        return olderRead;
      },
    };
  }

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

  function previewResponse(answer: string, newer: ThreadItem) {
    return responseFixture({
      snapshot: { incarnation: answer === "other-incarnation" ? "inc-2" : INCARNATION, length: 40 },
      turns: [turnFixture("turn_1", [newer])],
      response: {
        bootGeneration: "1",
        ...(answer === "authoritative"
          ? { servedFrom: "live-daemon" }
          : { servedFrom: "saved-index", fallbackReason: "live-read-failed", bootGeneration: "daemonless" }),
      },
    });
  }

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

  it("holds an aliased window but cannot write through deletion of its sibling", async () => {
    await seedCachedOutline(port);
    const alias = `${REF}-alias`;
    const requestedRefs = [REF, alias];
    const seed = port.outlines[0];
    if (!seed) throw new Error("missing seed");
    expect(
      await port.putOutline({
        ...seed,
        meta: { ...seed.meta, requestedRefs },
        fence: await port.readFence(HUB, requestedRefs),
      }),
    ).toBe("applied");
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", async () => {
        await port.deleteSessionsByRefs(HUB, [alias]);
        return responseFixture({ response: { replacedHeldHistory: true } });
      });
    });
    await threadsStore.getState().ensureThread(REF);
    await settleOutlineWritesForTests();
    expect(fake.calls.filter((call) => call.method === "thread/read").map((call) => call.params)).toMatchObject([
      { heldSnapshot: { incarnation: INCARNATION, length: 40 } },
    ]);
    expect((await port.getSessionByRef(HUB, REF)).session).toBeUndefined();

    fake.on("thread/read", () => responseFixture());
    fake.emitNotification({ method: "evener/thread/resync", params: { ref: REF, threadId: THREAD_ID } });
    await settleEntryTranscriptForTests(REF);
    expect((await port.getSessionByRef(HUB, alias)).session?.meta.requestedRefs).toEqual(requestedRefs);
  });

  it("never adopts rows from a mismatched incarnation", async () => {
    await seedCachedOutline(port);
    const captured = await port.getSessionByRef(HUB, REF);
    if (!captured.session) throw new Error("missing seed");
    const { meta } = captured.session;
    vi.spyOn(port, "getSessionByRef").mockResolvedValue({
      ...captured,
      session: {
        ...captured.session,
        meta: { ...meta, resolvedIdentity: { ...meta.resolvedIdentity, incarnation: "other" } },
      },
    });
    const fake = connectSingleTurnOutlineClient();
    await threadsStore.getState().ensureThread(REF);
    const reads = fake.calls.filter((call) => call.method === "thread/read");
    expect(reads).toHaveLength(1);
    expect(reads[0]?.params).not.toHaveProperty("heldSnapshot");
    expect(
      threadsStore
        .getState()
        .threads.get(REF)
        ?.turns.flatMap((t) => t.items.map((i) => i.id)),
    ).toEqual(["item_0"]);
  });

  it("confirms cached history without renewing an activity subscription", async () => {
    await seedCachedOutline(port);
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", ({ includeTurns }) => responseFixture({ response: { deltaOnly: includeTurns } }));
    });
    const activityLease = acquireThreadSubscription(fake, REF);
    try {
      await activityLease.ensure();
      const readsBefore = callsTo(fake, "thread/read");
      const lease = acquireBackgroundThread(REF);
      try {
        await lease.ready;
        const reads = fake.calls.filter((call) => call.method === "thread/read").slice(readsBefore);
        expect(reads.map((read) => read.params)).toMatchObject([
          { subscribe: false, includeTurns: true, heldSnapshot: { incarnation: INCARNATION, length: 40 } },
        ]);
        expect(threadsStore.getState().threads.get(REF)?.turns[0]?.items[0]?.id).toBe("item_cached");
      } finally {
        await lease.release();
      }
    } finally {
      activityLease.release();
    }
  });

  it("does not paint a superseded claim's cached outline over the newer answer", async () => {
    const gated = new GatedOpenPort();
    setTranscriptCachePortForTests(gated);
    await seedCachedOutline(gated);
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", () => responseFixture({ thread: { name: "Live" } }));
    });
    gated.holdGate();
    const staleEnsure = threadsStore.getState().ensureThread(REF);
    await flushUntil(() => gated.gateReached, "the stale claim's cached-outline lookup");
    // A close/reopen releases the pane and claims the ref again while the
    // stale claim's lookup is still unsettled; the newer answer owns the pane.
    threadsStore.getState().releaseThread(REF);
    await threadsStore.getState().ensureThread(REF);
    gated.releaseGate();
    await staleEnsure;
    await nextMacrotask();
    expect(threadsStore.getState().threads.get(REF)?.name).toBe("Live");
    expect(fake.calls.filter((call) => call.method === "thread/read").length).toBeGreaterThanOrEqual(1);
  });

  it("restores the omitted-text and identity-only markers persisted beside a cached row", async () => {
    await seedCachedOutline(port, 40, { textOmitted: true, identityOnly: true });
    const stored = await port.getSessionByRef(HUB, REF);
    expect(stored.session?.items[0]?.textOmitted).toBe(true);
    expect(stored.session?.items[0]?.identityOnly).toBe(true);
    const opened = await openCachedOutline(featureClient(), REF);
    const item = opened?.model?.history?.turns[0]?.items[0];
    expect(item).toBeDefined();
    expect(itemTextPresence(item!)).toBe("omitted");
    expect(itemIsIdentityOnly(item!)).toBe(true);
  });

  it("refetches a full outline and heals a durable row poisoned with identity-only rows", async () => {
    await seedCachedOutline(port, 40, { textOmitted: true, identityOnly: true });
    const readCalls: Array<{ heldSnapshot?: unknown }> = [];
    connectOutlineClient((client) => {
      client.on("thread/read", (params) => {
        readCalls.push({ heldSnapshot: params.heldSnapshot });
        return responseFixture({
          snapshot: { incarnation: INCARNATION, length: 41 },
          turns: [
            turnFixture("turn_1", [
              itemFixture({
                id: "item_healed",
                turnId: "turn_1",
                transcriptKey: "key_healed",
                position: { entry: 2, item: 0 },
                text: "healed body",
              }),
            ]),
          ],
        });
      });
    });

    await threadsStore.getState().ensureThread(REF);
    expect(readCalls).toHaveLength(1);
    expect(readCalls[0]?.heldSnapshot).toBeUndefined();
    const shown = threadsStore
      .getState()
      .threads.get(REF)
      ?.turns.flatMap((turn) => turn.items);
    expect(shown?.some((item) => itemIsIdentityOnly(item))).toBe(false);
    expect(shown?.some((item) => item.text === "healed body")).toBe(true);

    await settleOutlineWritesForTests();
    const stored = await port.getSessionByRef(HUB, REF);
    expect(stored.session?.items.some((row) => row.identityOnly === true)).toBe(false);
    expect(stored.session?.items.some((row) => row.item.text === "healed body")).toBe(true);
    threadsStore.getState().releaseThread(REF);
  });

  it("never paints a durable row poisoned with identity-only rows as a preview", async () => {
    await seedCachedOutline(port, 40, { textOmitted: true, identityOnly: true });
    await previewCachedThread(REF);
    expect(threadsStore.getState().threads.has(REF)).toBe(false);
    releaseCachedThreadPreview(REF);
  });

  it("previews the intact rows of a cached outline that also holds an identity-only placeholder", async () => {
    await seedMixedCachedOutline(port);
    await previewCachedThread(REF);
    const preview = threadsStore
      .getState()
      .threads.get(REF)
      ?.turns.flatMap((turn) => turn.items);
    expect(preview?.some((item) => item.text === "older intact reply")).toBe(true);
    expect(preview?.some((item) => itemIsIdentityOnly(item))).toBe(false);
    releaseCachedThreadPreview(REF);
  });

  it.each(["fallback", "authoritative", "other-incarnation"])(
    "keeps an offline row after a fence timeout only for compatible fallback: %s",
    async (answer) => {
      const fence = await seedCachedOutline(port);
      await previewCachedThread(REF);
      const ids = () =>
        threadsStore
          .getState()
          .threads.get(REF)
          ?.turns.flatMap((turn) => turn.items.map((item) => item.id));
      expect(ids()).toEqual(["item_cached"]);
      const validation = deferred<CacheFence>();
      vi.spyOn(port, "readFence").mockReturnValueOnce(validation.promise);
      const reads: unknown[] = [];
      const newer = itemFixture({ id: "newer", turnId: "turn_1", position: { entry: 9, item: 0 } });
      connectOutlineClient((client) => {
        client.on("thread/read", ({ heldSnapshot }) => {
          reads.push(heldSnapshot);
          return previewResponse(answer, newer);
        });
      });
      vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
      try {
        const ready = threadsStore.getState().ensureThread(REF);
        releaseCachedThreadPreview(REF);
        await vi.advanceTimersByTimeAsync(49);
        expect(reads).toEqual([]);
        await vi.advanceTimersByTimeAsync(1);
        await ready;
        expect(reads).toEqual([undefined]);
        expect(ids()).toEqual(answer === "fallback" ? ["item_cached", "newer"] : ["newer"]);
      } finally {
        validation.resolve(fence);
        vi.useRealTimers();
      }
      await settleOutlineWritesForTests();
    },
  );

  it("keeps intact older cached rows when a poisoned repair read answers from the saved index", async () => {
    await seedMixedCachedOutline(port);

    const readCalls: Array<{ heldSnapshot?: unknown }> = [];
    let authoritative = false;
    let fallbackResponse: ThreadReadResponse | undefined;
    const parked = deferred<ThreadReadResponse>();
    connectOutlineClient((client) => {
      client.on("thread/read", (params) => {
        readCalls.push({ heldSnapshot: params.heldSnapshot });
        const response = responseFixture({
          snapshot: { incarnation: INCARNATION, length: authoritative ? 43 : 42 },
          turns: [
            turnFixture("turn_2", [
              itemFixture({
                id: "item_new",
                turnId: "turn_2",
                text: "fallback latest",
                position: { entry: 3, item: 0 },
              }),
            ]),
          ],
          response: (authoritative
            ? { servedFrom: "live-daemon" }
            : {
                servedFrom: "saved-index",
                fallbackReason: "live-read-failed",
                bootGeneration: "daemonless",
              }) as never,
        });
        if (!authoritative) fallbackResponse = response;
        return authoritative ? response : parked.promise;
      });
    });

    const ensuring = threadsStore.getState().ensureThread(REF);
    await flushUntil(
      () =>
        threadsStore
          .getState()
          .threads.get(REF)
          ?.turns.flatMap((turn) => turn.items)
          .some((item) => item.text === "older intact reply") === true,
      "the filtered cached preview",
    );
    const preview = threadsStore
      .getState()
      .threads.get(REF)
      ?.turns.flatMap((turn) => turn.items);
    expect(preview?.some((item) => itemIsIdentityOnly(item))).toBe(false);
    if (fallbackResponse === undefined) throw new Error("missing fallback response");
    parked.resolve(fallbackResponse);
    await ensuring;
    expect(readCalls).toHaveLength(1);
    expect(readCalls[0]?.heldSnapshot).toBeUndefined();
    const shown = threadsStore
      .getState()
      .threads.get(REF)
      ?.turns.flatMap((turn) => turn.items);
    expect(shown?.some((item) => item.text === "older intact reply")).toBe(true);
    expect(shown?.some((item) => item.text === "fallback latest")).toBe(true);
    expect(shown?.some((item) => itemIsIdentityOnly(item))).toBe(false);

    authoritative = true;
    await threadsStore.getState().refreshThread(REF);
    const refreshed = threadsStore
      .getState()
      .threads.get(REF)
      ?.turns.flatMap((turn) => turn.items);
    expect(refreshed?.some((item) => item.text === "fallback latest")).toBe(true);
    await settleOutlineWritesForTests();
    const stored = await port.getSessionByRef(HUB, REF);
    expect(stored.session?.items.some((row) => row.identityOnly === true)).toBe(false);
    expect(stored.session?.items.some((row) => row.item.text === "fallback latest")).toBe(true);
    threadsStore.getState().releaseThread(REF);
  });

  it("settles a poisoned cached open as failed when the repair read answers history-failed", async () => {
    await seedCachedOutline(port, 40, { textOmitted: true, identityOnly: true });
    const readCalls: Array<{ heldSnapshot?: unknown }> = [];
    connectOutlineClient((client) => {
      client.on("thread/read", (params) => {
        readCalls.push({ heldSnapshot: params.heldSnapshot });
        throw new WireError("thread history failed", -32603, {
          evenerErrorInfo: ErrorTranscriptHistoryFailed,
        });
      });
    });
    const retries: Array<() => void> = [];
    const restoreScheduler = installHydrationRetrySchedulerForTests((_attempt, retry) => {
      retries.push(retry);
      return () => {};
    });
    try {
      const opening = threadsStore
        .getState()
        .ensureThread(REF)
        .catch(() => undefined);
      await flushUntil(() => readCalls.length === 1, "poisoned repair read");
      await new Promise((resolve) => setTimeout(resolve, 0));
      // A settled open leaves nothing for the retry lifecycle to re-arm.
      for (const retry of retries.splice(0)) retry();
      await new Promise((resolve) => setTimeout(resolve, 0));

      const current = threadsStore.getState().threads.get(REF);
      expect(readCalls).toHaveLength(1);
      expect(readCalls[0]?.heldSnapshot).toBeUndefined();
      expect(current?.history?.failed).toBeDefined();
      expect(current?.turns.flatMap((turn) => turn.items).some((item) => itemIsIdentityOnly(item)) ?? true).toBe(false);
      await opening;
    } finally {
      restoreScheduler();
      threadsStore.getState().releaseThread(REF);
    }
  });

  it("refreshes a pruned model with a full window instead of its identity rows as a held snapshot", async () => {
    const readCalls: Array<{ heldSnapshot?: unknown }> = [];
    connectOutlineClient((client) => {
      client.on("thread/read", (params) => {
        readCalls.push({ heldSnapshot: params.heldSnapshot });
        return responseFixture({
          turns: [
            turnFixture("turn_0", [
              itemFixture({
                id: "item_0",
                turnId: "turn_0",
                text: "fresh body",
                position: { entry: 1, item: 0 },
                transcriptKey: "key_0",
              }),
            ]),
          ],
        });
      });
    });

    await threadsStore.getState().ensureThread(REF);
    const current = threadsStore.getState().threads.get(REF);
    if (current === undefined) throw new Error("missing model");
    putThreadModel(REF, pruneBackgroundHistoryBodies(current));
    await port.clear(HUB);
    const readsBefore = readCalls.length;
    await threadsStore.getState().refreshThread(REF);
    expect(readCalls.length).toBeGreaterThan(readsBefore);
    expect(readCalls[readsBefore]?.heldSnapshot).toBeUndefined();
    threadsStore.getState().releaseThread(REF);
  });

  it("restores the overlay persisted beside a cached outline", async () => {
    const noticeItem = itemFixture({
      id: "notice:3",
      turnId: "turn_0",
      type: "systemMessage",
      text: "cached notice",
    });
    const notice: OverlayItem = { key: "notice:3", kind: "notice", turnId: "turn_0", item: noticeItem };
    await seedCachedOutline(port, 40, {}, { "notice:3": notice });
    const opened = await openCachedOutline(featureClient(), REF);
    expect(opened?.model?.overlay?.["notice:3"]?.item.id).toBe("notice:3");
    const shown = opened?.model?.turns.flatMap((turn) => turn.items).find((item) => item.id === "notice:3");
    expect(shown?.text).toBe("cached notice");
  });

  it("persists an overlay notice so the next cached open paints it", async () => {
    await seedCachedOutline(port);
    const parked = deferred<ThreadReadResponse>();
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", () => parked.promise);
    });
    const ensuring = threadsStore.getState().ensureThread(REF);
    await flushUntil(() => threadsStore.getState().threads.get(REF)?.name === "Cached", "cached paint");
    parked.resolve(responseFixture());
    await ensuring;
    const noticeItem = itemFixture({
      id: "notice:3",
      turnId: "turn_0",
      type: "systemMessage",
      text: "live notice",
    });
    emitOverlayUpsert(fake, { key: "notice:3", kind: "notice", turnId: "turn_0", item: noticeItem });
    await flushUntil(
      () => threadsStore.getState().threads.get(REF)?.overlay?.["notice:3"] !== undefined,
      "overlay applied",
    );
    let storedOverlay: Record<string, OverlayItem> | undefined;
    for (let attempt = 0; attempt < 300 && storedOverlay === undefined; attempt += 1) {
      const stored = await port.getSessionByRef(HUB, REF);
      storedOverlay = stored.session?.meta.cachedHeader?.overlay;
      if (storedOverlay === undefined) await new Promise((resolve) => setTimeout(resolve, 5));
    }
    expect(storedOverlay?.["notice:3"]?.item.id).toBe("notice:3");
    const reopened = await openCachedOutline(featureClient(), REF);
    expect(reopened?.model?.overlay?.["notice:3"]?.item.id).toBe("notice:3");
  });

  it("paints the cached overlay when a pane claims the ref", async () => {
    const noticeItem = itemFixture({
      id: "notice:3",
      turnId: "turn_0",
      type: "systemMessage",
      text: "cached notice",
    });
    await seedCachedOutline(
      port,
      40,
      {},
      {
        "notice:3": { key: "notice:3", kind: "notice", turnId: "turn_0", item: noticeItem },
      },
    );
    const parked = deferred<ThreadReadResponse>();
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", () => parked.promise);
    });
    const ensuring = threadsStore.getState().ensureThread(REF);
    await flushUntil(
      () => threadsStore.getState().threads.get(REF)?.overlay?.["notice:3"] !== undefined,
      "cached overlay paint",
    );
    const painted = threadsStore
      .getState()
      .threads.get(REF)
      ?.turns.flatMap((turn) => turn.items)
      .find((item) => item.id === "notice:3");
    expect(painted?.text).toBe("cached notice");
    parked.resolve(responseFixture({ response: { deltaOnly: true } }));
    await ensuring;
    expect(fake.calls.filter((call) => call.method === "thread/read")).toHaveLength(1);
  });

  it.each(["deleted", "failed"])("settles a delayed cold open without retry: %s", async (outcome) => {
    const gated = new GatedOpenPort();
    setTranscriptCachePortForTests(gated);
    await seedCachedOutline(gated);
    const retries: number[] = [];
    const restore = installHydrationRetrySchedulerForTests((attempt) => {
      retries.push(attempt);
      return () => {};
    });
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", () => {
        throw new WireError("failed", -32603, { evenerErrorInfo: ErrorTranscriptHistoryFailed });
      });
    });
    vi.useFakeTimers({ toFake: ["Date", "setTimeout", "clearTimeout"] });
    try {
      gated.holdGate();
      const opening = threadsStore.getState().ensureThread(REF);
      await vi.advanceTimersByTimeAsync(49);
      expect(gated.gateReached).toBe(true);
      if (outcome === "deleted") markCacheSessionsDeleted([REF]);
      await vi.advanceTimersByTimeAsync(1);
      gated.releaseGate();
      await vi.advanceTimersByTimeAsync(0);
      expect(retries).toEqual([]);
      await opening;
      expect(callsTo(fake, "thread/read")).toBe(outcome === "deleted" ? 0 : 1);
      const model = threadsStore.getState().threads.get(REF);
      if (outcome === "deleted") expect(model).toBeUndefined();
      else {
        expect(model?.history?.failed).toBeDefined();
        expect(model?.turns[0]?.items[0]?.id).toBe("item_cached");
      }
    } finally {
      gated.releaseGate();
      vi.useRealTimers();
      restore();
    }
  });

  it("starts the hub read before a stalled cached-outline lookup settles", async () => {
    const gated = new GatedOpenPort();
    setTranscriptCachePortForTests(gated);
    await seedCachedOutline(gated);
    let reads = 0;
    connectOutlineClient((client) => {
      client.on("thread/read", () => {
        reads += 1;
        return responseFixture({ thread: { name: "Live" } });
      });
    });
    gated.holdGate();
    const ensuring = threadsStore.getState().ensureThread(REF);
    await flushUntil(() => reads === 1, "the hub read");
    expect(gated.gateReached).toBe(true);
    await ensuring;
    expect(threadsStore.getState().threads.get(REF)?.name).toBe("Live");
    gated.releaseGate();
    await nextMacrotask();
    expect(threadsStore.getState().threads.get(REF)?.name).toBe("Live");
  });

  it("starts a foreground read over a pruned display before its cached lookup settles", async () => {
    const gated = new GatedOpenPort();
    setTranscriptCachePortForTests(gated);
    await seedCachedOutline(gated);
    let reads = 0;
    connectOutlineClient((client) => {
      client.on("thread/read", () => {
        reads += 1;
        return responseFixture({
          thread: { name: "Live" },
          turns: [
            turnFixture("turn_0", [
              itemFixture({
                id: "item_0",
                turnId: "turn_0",
                text: "fresh body",
                position: { entry: 1, item: 0 },
                transcriptKey: "key_0",
              }),
            ]),
          ],
        });
      });
    });
    await threadsStore.getState().ensureThread(REF);
    const live = threadsStore.getState().threads.get(REF);
    if (live === undefined) throw new Error("missing live model");
    threadsStore.getState().releaseThread(REF);
    putThreadModel(REF, pruneBackgroundHistoryBodies(live));
    reads = 0;
    gated.holdGate();
    const ensuring = threadsStore.getState().ensureThread(REF);
    await flushUntil(() => reads === 1, "the reopen read");
    expect(gated.gateReached).toBe(true);
    await ensuring;
    gated.releaseGate();
    await nextMacrotask();
    expect(threadsStore.getState().threads.get(REF)?.name).toBe("Live");
  });

  it("discards a cached outline that arrives after the authoritative answer", async () => {
    const gated = new GatedOpenPort();
    setTranscriptCachePortForTests(gated);
    await seedCachedOutline(gated);
    connectOutlineClient((client) => {
      client.on("thread/read", () => responseFixture({ thread: { name: "Live" } }));
    });
    gated.holdGate();
    const ensuring = threadsStore.getState().ensureThread(REF);
    await flushUntil(() => threadsStore.getState().threads.get(REF)?.name === "Live", "the authoritative answer");
    await ensuring;
    expect(gated.gateReached).toBe(true);
    gated.releaseGate();
    await nextMacrotask();
    await nextMacrotask();
    expect(threadsStore.getState().threads.get(REF)?.name).toBe("Live");
  });

  it("paints a cached outline that resolves before the authoritative answer", async () => {
    await seedCachedOutline(port);
    const parked = deferred<ThreadReadResponse>();
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", () => parked.promise);
    });
    const ensuring = threadsStore.getState().ensureThread(REF);
    await flushUntil(() => threadsStore.getState().threads.get(REF)?.name === "Cached", "cached paint");
    parked.resolve(responseFixture({ thread: { name: "Live" } }));
    await ensuring;
    const reads = fake.calls.filter((call) => call.method === "thread/read");
    expect(reads).toHaveLength(1);
    expect(reads[0]?.params).toMatchObject({ heldSnapshot: { incarnation: INCARNATION, length: 40 } });
    expect(threadsStore.getState().threads.get(REF)?.name).toBe("Live");
  });

  it("discards a cached open whose fence a concurrent Clear changed", async () => {
    await seedCachedOutline(port);
    setTranscriptCachePortForTests(new ClearOnFencePort());
    const read = deferred<ThreadReadResponse>();
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", () => read.promise);
    });
    const ensuring = threadsStore.getState().ensureThread(REF);
    await flushUntil(() => fake.calls.some((call) => call.method === "thread/read"), "network read");
    expect(threadsStore.getState().threads.get(REF)?.name).not.toBe("Cached");
    read.resolve(responseFixture({ response: { deltaOnly: true } }));
    await ensuring;
  });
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

describe("cache lookup failures", () => {
  it("adopts an in-memory outline session when the lookup fails", async () => {
    setTranscriptCachePortForTests(new FailingLookupPort());
    connectOutlineClient((client) => {
      client.on("thread/read", () => responseFixture());
    });
    await threadsStore.getState().ensureThread(REF);
    expect(outlineSessionForTests(REF)?.cacheWritten).toBe(false);
    expect(outlineHydratorFor(REF)).toBeDefined();
  });
});

describe("legacy peers", () => {
  it("keep full reads and never touch the cache port", async () => {
    let params: { itemsView?: string; itemLimit?: number } | undefined;
    const fake = connectReadyFakeClient((client) => {
      client.on("thread/read", (readParams) => {
        params = readParams;
        return responseFixture();
      });
    });
    await threadsStore.getState().ensureThread(REF);
    expect(params?.itemsView).toBe("full");
    expect(params?.itemLimit).toBe(40);
    expect(port.writes).toHaveLength(0);
    expect(outlineSessionForTests(REF)).toBeUndefined();
    expect(fake.initializeResult?.features?.historyOutlineV1).not.toBe(true);
  });

  it("retries a refused outline read in the legacy full view", async () => {
    const views: string[] = [];
    connectOutlineClient((client) => {
      client.on("thread/read", (params) => {
        views.push(params.itemsView ?? "");
        if (params.itemsView === "outline")
          throw new WireError("outline unsupported", -32602, { evenerErrorInfo: "outlineUnsupported" });
        return responseFixture({
          turns: [turnFixture("turn_0", [itemFixture({ id: "item_full", turnId: "turn_0" })])],
        });
      });
    });
    await threadsStore.getState().ensureThread(REF);
    expect(views).toEqual(["outline", "full"]);
    expect(outlineSessionForTests(REF)).toBeUndefined();
    expect(threadsStore.getState().threads.get(REF)?.turns[0]?.items[0]?.id).toBe("item_full");
  });

  it("keeps a saved-index fallback out of session metadata", async () => {
    connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          response: { servedFrom: "saved-index", fallbackReason: "live-unavailable" } as never,
        }),
      );
    });
    await threadsStore.getState().ensureThread(REF);
    expect((await port.getSessionByRef(HUB, REF)).session).toBeUndefined();
  });
});

describe("outline normalization", () => {
  it("captures history as outline rows while the hydrator retains the complete body", async () => {
    connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          turns: [turnFixture("turn_0", [itemFixture({ id: "item_0", turnId: "turn_0" })])],
        }),
      );
    });
    await threadsStore.getState().ensureThread(REF);
    const session = outlineSessionForTests(REF);
    const bigText = "normalized body ".repeat(2000);
    const liveItem = wireItemToModel(
      itemFixture({ id: "item_norm", turnId: "turn_1", position: { entry: 2, item: 0 }, text: bigText }),
    );
    const withKey: ItemModel = { ...liveItem, transcriptKey: "key_norm", version: 1 };
    const model = { ...testThread(REF), ref: REF, threadId: THREAD_ID } as unknown as ThreadModel;
    model.turns = [{ id: "turn_1", items: [withKey] } as never];
    heldHistory(model, 41, [{ id: "turn_1", items: [withKey] }]);
    const normalized = captureOutlineHistory(REF, model, undefined, false);
    const item = normalized.history?.turns[0]?.items[0];
    expect(item?.bodyOmitted).toBe(true);
    expect(session?.hydrator.bodyFor({ transcriptKey: "key_norm", version: 1 })?.text).toBe(bigText);
  });

  it("leaves bodies captured by an ordinary read evictable", async () => {
    connectOutlineClient((client) => {
      client.on("thread/read", () => responseFixture());
    });
    await threadsStore.getState().ensureThread(REF);
    const items = Array.from({ length: 201 }, (_, entry) => ({
      ...wireItemToModel(
        itemFixture({
          id: `item_${entry}`,
          turnId: "turn_0",
          position: { entry, item: 0 },
          type: "commandExecution",
          toolName: "read_file",
          argumentsJson: "{}",
          output: "x".repeat(600),
          transcriptKey: `key_${entry}`,
        }),
      ),
      transcriptKey: `key_${entry}`,
      version: 1,
    }));
    const model = { ...testThread(REF), ref: REF, threadId: THREAD_ID } as unknown as ThreadModel;
    model.turns = [{ id: "turn_0", items }] as never;
    heldHistory(model, 201, [{ id: "turn_0", items }]);
    captureOutlineHistory(REF, model);
    const oldest = items[0];
    if (oldest === undefined) throw new Error("missing oldest item");
    expect(outlineHydratorFor(REF)?.bodyFor(oldest)).toBeUndefined();
  });

  it("does not admit an outline skeleton as a complete body", async () => {
    connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          turns: [turnFixture("turn_0", [itemFixture({ id: "item_0", turnId: "turn_0" })])],
        }),
      );
    });
    await threadsStore.getState().ensureThread(REF);
    const session = outlineSessionForTests(REF);
    const skeleton = markItemIdentityOnly(
      markItemTextOmitted({
        id: "item_skel",
        turnId: "turn_1",
        type: "userMessage",
        text: "",
        transcriptKey: "key_skel",
        position: { entry: 2, item: 0 },
        version: 1,
      }),
    );
    const model = { ...testThread(REF), ref: REF, threadId: THREAD_ID } as unknown as ThreadModel;
    model.turns = [{ id: "turn_1", items: [skeleton] } as never];
    heldHistory(model, 41, [{ id: "turn_1", items: [skeleton] }]);
    captureOutlineHistory(REF, model, undefined, false);
    expect(session?.hydrator.bodyFor({ transcriptKey: "key_skel", version: 1 })).toBeUndefined();
  });
});

describe("outline watches", () => {
  it("watchThread with includeTurns requests outline mode on an outline peer", async () => {
    let readParams: { itemsView?: string; includeTurns?: boolean; itemLimit?: number } | undefined;
    connectOutlineClient((client) => {
      client.on("thread/read", (params) => {
        readParams = params;
        return responseFixture({
          response: { olderCursor: "older-1" },
          turns: [turnFixture("turn_0", [itemFixture({ id: "item_0", turnId: "turn_0" })])],
        });
      });
    });
    await threadsStore.getState().watchThread(REF, { includeTurns: true });
    expect(readParams).toMatchObject({ itemsView: "outline", includeTurns: true, itemLimit: 1000 });
  });

  it("keeps one outline page for a visible rich watch through commit and warm reopen", async () => {
    resetThreadsStoreForTests();
    const disk = new IndexedDBTranscriptCachePort({ indexedDB: new IDBFactory() });
    setTranscriptCachePortForTests(disk);
    const turns = Array.from({ length: 10 }, (_, turnIndex) =>
      turnFixture(
        `turn_${turnIndex}`,
        Array.from({ length: 6 }, (_, itemIndex) => {
          const entry = turnIndex * 6 + itemIndex;
          const isCall = itemIndex % 2 === 1;
          return itemFixture({
            id: `item_${entry}`,
            turnId: `turn_${turnIndex}`,
            position: { entry, item: 0 },
            transcriptKey: `key_${entry}`,
            text: isCall ? `call ${entry}` : `quote ${entry}`,
            ...(isCall ? { type: "commandExecution", toolName: "shell" } : {}),
          });
        }),
      ),
    );
    const expectedIds = turns.flatMap((turn) => (turn.items ?? []).map((item) => item.id));
    const total = expectedIds.length;
    const expectedTurnIds = turns.map((turn) => turn.id);
    const readParams: Array<{
      itemsView?: string;
      includeTurns?: boolean;
      itemLimit?: number;
      heldSnapshotLength?: number;
    }> = [];
    connectOutlineClient((client) => {
      client.on("thread/read", (params) => {
        readParams.push({
          itemsView: params.itemsView,
          includeTurns: params.includeTurns,
          itemLimit: params.itemLimit,
          ...(params.heldSnapshot === undefined ? {} : { heldSnapshotLength: params.heldSnapshot.length }),
        });
        if (params.heldSnapshot !== undefined) {
          return responseFixture({
            turns: [],
            response: { deltaOnly: true, snapshot: { incarnation: INCARNATION, length: total } },
          });
        }
        return responseFixture({ turns, snapshot: { incarnation: INCARNATION, length: total } });
      });
    });
    const watched = () => threadsStore.getState().watchedThreads.get(REF);
    const shown = () => watched()?.turns.flatMap((turn) => turn.items);

    await threadsStore.getState().watchThread(REF, { includeTurns: true });
    await settleOutlineWritesForTests();
    expect(readParams[0]).toMatchObject({ itemsView: "outline", includeTurns: true, itemLimit: 1000 });
    expect(readParams[0]?.heldSnapshotLength).toBeUndefined();
    expect(shown()?.map((item) => item.id)).toEqual(expectedIds);
    expect(watched()?.turns.map((turn) => turn.id)).toEqual(expectedTurnIds);
    expect(shown()?.filter((item) => item.type === "commandExecution")).toHaveLength(30);

    threadsStore.getState().releaseWatchedThread(REF);
    await settleOutlineWritesForTests();
    expect(watched()).toBeUndefined();

    // This case exercises a cache hit before the online read deadline.
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    try {
      await threadsStore.getState().watchThread(REF, { includeTurns: true });
    } finally {
      vi.useRealTimers();
    }
    await settleOutlineWritesForTests();
    expect(readParams).toHaveLength(2);
    expect(readParams[1]).toMatchObject({
      itemsView: "outline",
      includeTurns: true,
      itemLimit: 1000,
      heldSnapshotLength: total,
    });
    expect(shown()?.map((item) => item.id)).toEqual(expectedIds);
    expect(watched()?.turns.map((turn) => turn.id)).toEqual(expectedTurnIds);
  });

  it.each(["normal", "background"] as const)(
    "caps a %s thread tail at 40 items after its committed outline write",
    async (mode) => {
      resetThreadsStoreForTests();
      const disk = new IndexedDBTranscriptCachePort({ indexedDB: new IDBFactory() });
      setTranscriptCachePortForTests(disk);
      const rows = Array.from({ length: 60 }, (_, entry) =>
        itemFixture({
          id: `row_${entry}`,
          turnId: `turn_${Math.floor(entry / 6)}`,
          position: { entry, item: 0 },
          transcriptKey: `key_${entry}`,
        }),
      );
      connectOutlineClient((client) => {
        client.on("thread/read", () =>
          responseFixture({
            turns: turnsFromRows(rows),
            snapshot: { incarnation: INCARNATION, length: rows.length },
          }),
        );
      });
      let release: (() => Promise<void>) | undefined;
      if (mode === "normal") {
        await threadsStore.getState().ensureThread(REF);
      } else {
        const lease = acquireBackgroundThread(REF);
        release = () => lease.release();
        await lease.ready;
      }
      await settleOutlineWritesForTests();
      expect(
        threadsStore
          .getState()
          .threads.get(REF)
          ?.turns.flatMap((turn) => turn.items.map((item) => item.id)),
      ).toEqual(rows.slice(-40).map((row) => row.id));
      if (release) await release();
      else threadsStore.getState().releaseThread(REF);
    },
  );

  it("keeps a reopened earlier turn's newest row when the committed tail trims interleaved turns", async () => {
    resetThreadsStoreForTests();
    const disk = new IndexedDBTranscriptCachePort({ indexedDB: new IDBFactory() });
    setTranscriptCachePortForTests(disk);
    const row = (entry: number, turnId: string) =>
      itemFixture({
        id: `row_${entry}`,
        turnId,
        position: { entry, item: 0 },
        transcriptKey: `key_${entry}`,
        version: entry === 42 ? 2 : 1,
      });
    const turns: Turn[] = [
      {
        ...turnFixture("turn_reopened", [row(1, "turn_reopened"), row(42, "turn_reopened")]),
        version: 2,
      },
      turnFixture(
        "turn_tail",
        Array.from({ length: 40 }, (_, index) => row(index + 2, "turn_tail")),
      ),
    ];
    connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          turns,
          snapshot: { incarnation: INCARNATION, length: 42 },
        }),
      );
    });
    await threadsStore.getState().ensureThread(REF);
    await settleOutlineWritesForTests();
    const model = threadsStore.getState().threads.get(REF);
    expect(model?.turns.map((turn) => turn.id)).toEqual(["turn_reopened", "turn_tail"]);
    expect(model?.turns[0]?.items.map((item) => item.position?.entry)).toEqual([42]);
    expect(model?.turns[1]?.items.map((item) => item.position?.entry)).toEqual(
      Array.from({ length: 39 }, (_, index) => index + 3),
    );
    const { result, unmount } = renderHook(() => useTranscript(REF, "scrollback"));
    try {
      expect(result.current.olderPageKey).toBe("local:3:0:0");
    } finally {
      unmount();
      threadsStore.getState().releaseThread(REF);
    }
  });
});

describe("outline regressions", () => {
  it("subscribes a background owner after painting a complete cached outline so live updates arrive", async () => {
    await seedCachedOutline(port, 40);

    const readGate = deferred<ThreadReadResponse>();
    const started = deferred<void>();
    const reads: Array<{ subscribe?: boolean; heldSnapshot?: { incarnation: string; length: number } }> = [];
    const client = connectOutlineClient((fake) => {
      fake.on("thread/read", (params) => {
        reads.push({ subscribe: params.subscribe, heldSnapshot: params.heldSnapshot });
        started.resolve();
        return readGate.promise;
      });
    });

    const lease = acquireBackgroundThread(REF);
    try {
      // The cached outline paints immediately while the subscribing confirmation read is still in flight.
      await started.promise;
      expect(threadsStore.getState().threads.get(REF)?.turns[0]?.items[0]?.text).toBe("cached hello");
      expect(reads).toHaveLength(1);
      expect(reads[0]).toMatchObject({ subscribe: true });
      expect(reads[0]?.heldSnapshot).toEqual({ incarnation: INCARNATION, length: 40 });

      readGate.resolve(
        responseFixture({
          response: { deltaOnly: true },
          snapshot: { incarnation: INCARNATION, length: 40 },
        }),
      );
      await lease.ready;

      emitHistory(client, {
        length: 41,
        items: [
          itemFixture({
            id: "item_live",
            turnId: "turn_1",
            position: { entry: 2, item: 0 },
            transcriptKey: "key_live",
            text: "live update",
          }),
        ],
      });
      const historyItem = threadsStore
        .getState()
        .threads.get(REF)
        ?.history?.turns.flatMap((turn) => turn.items)
        .find((item) => item.id === "item_live");
      expect(historyItem).toBeDefined();
      if (historyItem === undefined) throw new Error("missing live item");
      expect(historyItem.text).toBe("live update");
      expect(outlineHydratorFor(REF)?.bodyFor(historyItem)).toBeUndefined();
    } finally {
      await lease.release();
    }
  });

  it("applies a prefetched older outline page on loadOlderTurns without re-downloading it", async () => {
    const listCursors: string[] = [];
    connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          response: { olderCursor: "older-1" },
          turns: [
            turnFixture("turn_2", [
              itemFixture({ id: "item_2", turnId: "turn_2", position: { entry: 20, item: 0 }, text: "newer" }),
            ]),
          ],
        }),
      );
      client.on("thread/turns/list", (params) => {
        listCursors.push(String(params.cursor ?? ""));
        return {
          data: [
            turnFixture("turn_1", [
              itemFixture({
                id: "item_1",
                turnId: "turn_1",
                position: { entry: 10, item: 0 },
                text: "prefetched older",
              }),
            ]),
          ],
          bootGeneration: "1",
          epoch: 1,
          snapshot: { incarnation: INCARNATION, length: 40 },
        };
      });
    });

    await threadsStore.getState().ensureThread(REF);
    await prefetchOlderOutlineChunk(REF, "older-1");
    expect(listCursors).toEqual(["older-1"]);

    await threadsStore.getState().loadOlderTurns(REF);
    expect(listCursors).toEqual(["older-1"]);
    const texts = (threadsStore.getState().threads.get(REF)?.turns ?? []).flatMap((turn) =>
      turn.items.map((item) => item.text),
    );
    expect(texts).toContain("prefetched older");
  });

  async function seedColdTwoTabCache(
    indexedDB: IDBFactory,
    windowItem: ThreadItem,
    olderItem: ThreadItem,
    options: { retained?: "complete" | "deeper"; snapshotLength?: number } = {},
  ): Promise<IndexedDBTranscriptCachePort> {
    const firstTab = new IndexedDBTranscriptCachePort({ indexedDB });
    setTranscriptCachePortForTests(firstTab);
    connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          response: { olderCursor: "older-1" },
          turns: [turnFixture("turn_2", [windowItem])],
        }),
      );
      client.on("thread/turns/list", () => ({
        data: [turnFixture("turn_1", [olderItem])],
        ...(options.retained === "deeper" ? { nextCursor: "older-2" } : {}),
        bootGeneration: "1",
        epoch: 1,
        snapshot: { incarnation: INCARNATION, length: 40 },
      }));
    });
    await threadsStore.getState().ensureThread(REF);
    await settleOutlineWritesForTests();
    await prefetchOlderOutlineChunk(REF, "older-1");
    if (options.snapshotLength !== undefined && options.snapshotLength !== 40) {
      await firstTab.putOutline({
        hubScope: HUB,
        cacheKey: outlineCacheKey(HUB, REF, INCARNATION),
        mode: "delta",
        fence: await firstTab.readFence(HUB, [REF]),
        sourceAuthority: {
          bootGeneration: "1",
          epoch: 1,
          incarnation: INCARNATION,
          snapshotLength: options.snapshotLength,
        },
        baseSnapshotLength: 40,
        meta: {
          ...metaFor(outlineCacheKey(HUB, REF, INCARNATION), options.snapshotLength),
          outlineComplete: true,
          oldestOutlinePosition: olderItem.position,
        },
        items: [],
        turns: [],
      });
    }
    await settleOutlineWritesForTests();
    return firstTab;
  }

  it.each(["unchanged", "delta", "stale"] as const)("cold reopen holds the committed rows: %s", async (reply) => {
    const indexedDB = new IDBFactory();
    const row = (entry: number) =>
      itemFixture({ id: `item_${entry}`, turnId: entry === 3 ? "turn_1" : "turn_2", position: { entry, item: 0 } });
    const [older, latest, added] = [row(3), row(17), row(51)];
    const committed = { incarnation: INCARNATION, length: 40 };
    const { snapshot, ids } = {
      unchanged: { snapshot: committed, ids: [older.id, latest.id] },
      delta: { snapshot: { incarnation: INCARNATION, length: 88 }, ids: [older.id, latest.id, added.id] },
      stale: { snapshot: { incarnation: "other", length: 88 }, ids: [added.id] },
    }[reply];
    await seedColdTwoTabCache(indexedDB, latest, older, { retained: "deeper" });
    resetConnectionStoreForTests();
    resetThreadsStoreForTests();
    const disk = new IndexedDBTranscriptCachePort({ indexedDB });
    setTranscriptCachePortForTests(disk);
    const lookups = vi.spyOn(disk, "readOutlineWindow");
    const fullReads = vi.spyOn(disk, "getSessionByRef");
    const requests: Array<{ heldSnapshot?: unknown }> = [];
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", (params) => {
        requests.push(params);
        if (reply === "stale" && !params.heldSnapshot) return responseFixture({ turns: turnsFromRows([added]) });
        return responseFixture({
          snapshot,
          response: {
            deltaOnly: true,
            changes: { items: reply === "delta" ? [added] : [] },
          },
        });
      });
    });
    // Let IndexedDB finish before the grace timer, independent of host load.
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    try {
      await threadsStore.getState().ensureThread(REF);
    } finally {
      vi.useRealTimers();
    }
    await settleOutlineWritesForTests();
    expect(lookups).toHaveBeenCalledTimes(1);
    expect(fullReads).not.toHaveBeenCalled();
    expect(requests.map((r) => r.heldSnapshot)).toEqual(reply === "stale" ? [committed, undefined] : [committed]);
    const model = threadsStore.getState().threads.get(REF);
    expect(model?.turns.flatMap((turn) => turn.items.map((item) => item.id))).toEqual(ids);
    expect(model?.olderCursor).toBe(reply === "stale" ? undefined : "older-2");
    if (reply !== "unchanged") return;
    await threadsStore.getState().ensureThread(REF);
    expect(requests).toHaveLength(1);
    fake.emitStateChange("reconnecting");
    fake.emitReady();
    await nextMacrotask();
    expect(requests.map((r) => r.heldSnapshot)).toEqual([committed, committed]);
    expect(lookups).toHaveBeenCalledTimes(1);
  });

  it.each([
    { first: "cache", replacement: false, fallback: false, retained: "complete" },
    { first: "hub", replacement: false, fallback: false, retained: "complete" },
    { first: "hub+append", replacement: false, fallback: false, retained: "complete" },
    { first: "cache", replacement: false, fallback: false, retained: "deeper" },
    { first: "hub", replacement: false, fallback: false, retained: "deeper" },
    { first: "hub+append", replacement: false, fallback: false, retained: "deeper" },
    { first: "cache", replacement: false, fallback: true, retained: "complete" },
    { first: "cache", replacement: false, fallback: true, retained: "deeper" },
    { first: "cache", replacement: true, fallback: false, retained: "complete" },
    { first: "hub", replacement: true, fallback: false, retained: "complete" },
    { first: "cache", replacement: true, fallback: false, retained: "deeper" },
    { first: "hub", replacement: true, fallback: false, retained: "deeper" },
  ] as const)(
    "reopens older pages $first first, $retained cache, replacement $replacement, fallback $fallback",
    async (row) => {
      const { first, replacement, fallback, retained } = row;
      const indexedDB = new IDBFactory();
      const windowItem = itemFixture({
        id: "item_2",
        turnId: "turn_2",
        position: { entry: 20, item: 0 },
        text: "newer",
      });
      const olderItem = itemFixture({
        id: "item_1",
        turnId: "turn_1",
        position: { entry: 10, item: 0 },
        text: "older page",
      });
      const fallbackNewer = itemFixture({
        id: "item_3",
        turnId: "turn_3",
        position: { entry: 30, item: 0 },
        text: "fallback added",
      });
      const latest = responseFixture({
        response: { olderCursor: "older-1", servedFrom: "live-daemon", asOf: "2026-12-11T00:00:00Z" } as never,
        turns: [turnFixture("turn_2", [windowItem])],
      });
      const firstTab = await seedColdTwoTabCache(indexedDB, windowItem, olderItem, { retained });
      const seeded = (await firstTab.getSessionByRef(HUB, REF)).session;
      expect(seeded?.meta.oldestOutlinePosition).toEqual({ entry: 10, item: 0 });

      // A cold tab keeps only the disk contents. The hub serves the latest window.
      resetConnectionStoreForTests();
      resetThreadsStoreForTests();
      const disk = new IndexedDBTranscriptCachePort({ indexedDB });
      setTranscriptCachePortForTests(disk);
      const answer = deferred<ThreadReadResponse>();
      const readStarted = deferred<void>();
      const readParams: Array<{ heldSnapshot?: unknown }> = [];
      const fake = connectOutlineClient((client) => {
        if (fallback && retained === "deeper")
          client.on("thread/turns/list", () => ({
            data: [
              turnFixture("turn_0", [itemFixture({ id: "item_0", turnId: "turn_0", position: { entry: 1, item: 0 } })]),
            ],
            servedFrom: "saved-index",
            fallbackReason: "live-read-failed",
            asOf: "2026-12-11T00:00:00Z",
            bootGeneration: "daemonless",
            epoch: 1,
            snapshot: { incarnation: INCARNATION, length: 40 },
          }));
        client.on("thread/read", (params) => {
          readParams.push({ heldSnapshot: params.heldSnapshot });
          readStarted.resolve();
          return answer.promise;
        });
      });
      const hold = first !== "cache" ? holdNextTransaction(["cacheState", "refGenerations"], "readonly") : undefined;
      const append =
        first === "hub+append"
          ? [itemFixture({ id: "item_3", turnId: "turn_2", position: { entry: 40, item: 0 } })]
          : [];
      vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
      const reopening = threadsStore.getState().ensureThread(REF);
      try {
        if (hold) {
          await hold.reached;
          await vi.advanceTimersByTimeAsync(50);
        }
        await readStarted.promise;
        if (first === "cache") {
          const preview = threadsStore.getState().threads.get(REF);
          expect(preview?.turns.flatMap((turn) => turn.items.map((item) => item.id))).toContain(olderItem.id);
        }
        answer.resolve(
          fallback
            ? responseFixture({
                turns: [turnFixture("turn_2", [windowItem]), turnFixture("turn_3", [fallbackNewer])],
                response: {
                  olderCursor: "older-1",
                  servedFrom: "saved-index",
                  fallbackReason: "live-read-failed",
                  bootGeneration: "daemonless",
                  asOf: "2026-12-11T00:00:00Z",
                } as never,
              })
            : { ...latest, replacedHeldHistory: replacement },
        );
        await reopening;
        if (hold) expect(threadsStore.getState().threads.get(REF)?.olderCursor).toBe("older-1");
        if (append.length) emitHistory(fake, { length: 41, items: append });
      } finally {
        hold?.release();
        vi.useRealTimers();
      }
      await settleOutlineWritesForTests();
      if (append.length) await flushLiveWrite(liveSession());

      expect(readParams).toHaveLength(1);
      expect(readParams[0]?.heldSnapshot).toEqual(first === "cache" ? latest.snapshot : undefined);
      const visible = threadsStore.getState().threads.get(REF);
      const visibleIds = (visible?.turns ?? []).flatMap((turn) => turn.items.map((item) => item.id));
      const keepsVisibleOlder = first === "cache" && !replacement;
      const tailIds = [windowItem.id, ...append.map((item) => item.id)];
      const expectedCursor = replacement ? "older-1" : retained === "deeper" ? "older-2" : undefined;
      expect(visible?.status.type).not.toBe("");
      expect(visibleIds).toEqual(
        fallback
          ? [olderItem.id, windowItem.id, fallbackNewer.id]
          : keepsVisibleOlder
            ? [olderItem.id, ...tailIds]
            : tailIds,
      );
      expect(visible?.olderCursor).toBe(expectedCursor);
      expect(visible?.olderFrontier).toBe(expectedCursor ?? "none");
      if (fallback && retained === "deeper") {
        const { result, unmount } = renderHook(() => useTranscript(REF));
        if (!visible) throw new Error("missing saved history");
        await act(async () => {
          result.current.onVisiblePosition?.(olderItem.position, windowItem.position);
          prefetchOlderOutlineAtMidpoint(REF, visible, olderItem.position);
          await settleOutlineWritesForTests();
        });
        await act(() => result.current.loadOlder());
        const paged = result.current.model;
        unmount();
        expect(
          fake.calls.filter((call) => call.method === "thread/turns/list").map((call) => call.params),
        ).toMatchObject([{ itemsView: "full", before: olderItem.position }]);
        expect(paged?.turns.flatMap((turn) => turn.items.map((item) => item.id))).toEqual(["item_0", ...visibleIds]);
        expect(paged?.olderFrontier).toBe("none");
        await settleOutlineWritesForTests();
        expect((await disk.getSessionByRef(HUB, REF)).session?.items).toEqual(seeded?.items);
      }
      if (fallback) return;

      const reloaded = (await disk.getSessionByRef(HUB, REF)).session;
      const expectedComplete = !replacement && retained === "complete";
      const expected = replacement ? tailIds : [olderItem.id, ...tailIds];
      expect(reloaded?.meta.snapshotLength).toBe(40 + append.length);
      const offline = await openCachedOutline(undefined, REF);
      expect(reloaded?.items.map((row) => row.transcriptKey)).toEqual(expected);
      expect(reloaded?.meta.oldestOutlinePosition).toEqual(replacement ? windowItem.position : olderItem.position);
      expect(reloaded?.meta.cachedHeader?.olderCursor).toBe(expectedCursor);
      expect(reloaded?.meta.outlineComplete).toBe(expectedComplete);
      const offlineIds = (offline?.model?.history?.turns ?? []).flatMap((turn) => turn.items.map((item) => item.id));
      expect(offlineIds).toEqual(expected);
      expect(offline?.model?.olderCursor).toBe(expectedCursor);
      expect(offline?.model?.olderFrontier).toBe(expectedCursor ?? "none");
      expect(offline?.model?.history?.outlineComplete).toBe(expectedComplete);
      if (hold && !replacement) {
        const cursors: unknown[] = [];
        const oldest = itemFixture({ id: "item_0", turnId: "turn_0", position: { entry: 1, item: 0 } });
        fake.on("thread/turns/list", ({ cursor }) => {
          cursors.push(cursor);
          return {
            data: turnsFromRows([cursor === "older-1" ? olderItem : oldest]),
            ...(cursor === "older-1" && retained === "deeper" ? { nextCursor: "older-2" } : {}),
            bootGeneration: "1",
            epoch: 1,
            snapshot: { incarnation: INCARNATION, length: 40 + append.length },
          };
        });
        await threadsStore.getState().loadOlderTurns(REF);
        await threadsStore.getState().loadOlderTurns(REF);
        expect(cursors).toEqual(retained === "deeper" ? ["older-2"] : []);
        expect(threadsStore.getState().threads.get(REF)?.olderFrontier).toBe("none");
      }
    },
  );

  it.each([
    { control: "advanced-cut" as const },
    { control: "different-incarnation" as const },
    { control: "newer-epoch" as const },
    { control: "newer-boot" as const },
    { control: "shorter-authoritative" as const },
  ])("replaces cold painted older rows when the authoritative response diverges ($control)", async ({ control }) => {
    const indexedDB = new IDBFactory();
    const windowItem = itemFixture({ id: "item_2", turnId: "turn_2", position: { entry: 20, item: 0 }, text: "newer" });
    const olderItem = itemFixture({
      id: "item_1",
      turnId: "turn_1",
      position: { entry: 10, item: 0 },
      text: "older page",
    });
    await seedColdTwoTabCache(indexedDB, windowItem, olderItem, {
      ...(control === "shorter-authoritative" ? { snapshotLength: 50 } : {}),
    });

    resetConnectionStoreForTests();
    resetThreadsStoreForTests();
    setTranscriptCachePortForTests(new IndexedDBTranscriptCachePort({ indexedDB }));
    const answer = deferred<ThreadReadResponse>();
    connectOutlineClient((client) => {
      client.on("thread/read", () => answer.promise);
    });
    const reopening = threadsStore.getState().ensureThread(REF);
    await flushUntil(
      () =>
        threadsStore
          .getState()
          .threads.get(REF)
          ?.turns.some((turn) => turn.items.some((item) => item.id === olderItem.id)) === true,
      "cold older cached row to paint",
    );
    const replyByControl: Record<typeof control, ThreadReadResponse> = {
      "advanced-cut": responseFixture({
        turns: [turnFixture("turn_2", [windowItem])],
        snapshot: { incarnation: INCARNATION, length: 45 },
        response: { olderCursor: "older-1", servedFrom: "live-daemon", asOf: "2026-12-11T00:00:00Z" } as never,
      }),
      "different-incarnation": responseFixture({
        turns: [turnFixture("turn_2", [windowItem])],
        snapshot: { incarnation: "inc-2", length: 40 },
        response: { olderCursor: "older-1", servedFrom: "live-daemon" } as never,
      }),
      "newer-epoch": responseFixture({
        turns: [turnFixture("turn_2", [windowItem])],
        response: { olderCursor: "older-1", epoch: 2, servedFrom: "live-daemon" } as never,
      }),
      "newer-boot": responseFixture({
        turns: [turnFixture("turn_2", [windowItem])],
        response: { olderCursor: "older-1", bootGeneration: "2", servedFrom: "live-daemon" } as never,
      }),
      "shorter-authoritative": responseFixture({
        turns: [turnFixture("turn_2", [windowItem])],
        snapshot: { incarnation: INCARNATION, length: 40 },
        response: { olderCursor: "older-1", servedFrom: "live-daemon" } as never,
      }),
    };
    answer.resolve(replyByControl[control]);
    await reopening;

    const visible = threadsStore.getState().threads.get(REF);
    expect(visible?.status.type).not.toBe("");
    expect((visible?.turns ?? []).flatMap((turn) => turn.items.map((item) => item.id))).toEqual([windowItem.id]);
    expect(visible?.olderCursor).toBe("older-1");
    expect(visible?.olderFrontier).toBe("older-1");
  });

  it("drops painted cold cached older rows across Clear and deletion", async () => {
    const indexedDB = new IDBFactory();
    const windowItem = itemFixture({ id: "item_2", turnId: "turn_2", position: { entry: 20, item: 0 }, text: "newer" });
    const olderItem = itemFixture({ id: "item_1", turnId: "turn_1", position: { entry: 10, item: 0 }, text: "older" });
    await seedColdTwoTabCache(indexedDB, windowItem, olderItem);

    // Settings Clear while an open's cache lookup is in flight blocks painting older cached rows.
    resetConnectionStoreForTests();
    resetThreadsStoreForTests();
    setTranscriptCachePortForTests(new IndexedDBTranscriptCachePort({ indexedDB }));
    const parked = deferred<ThreadReadResponse>();
    connectOutlineClient((client) => {
      client.on("thread/read", () => parked.promise);
    });
    const hold = holdNextTransaction(["cacheState", "refGenerations"], "readonly");
    const opening = threadsStore.getState().ensureThread(REF);
    await hold.reached;
    const clearing = clearCachedSessions();
    hold.release();
    await clearing;
    parked.resolve(
      responseFixture({
        response: { olderCursor: "older-1", servedFrom: "live-daemon" } as never,
        turns: [turnFixture("turn_2", [windowItem])],
      }),
    );
    await opening;
    const afterClear = threadsStore.getState().threads.get(REF);
    expect((afterClear?.turns ?? []).flatMap((turn) => turn.items.map((item) => item.id))).toEqual([windowItem.id]);
    expect(afterClear?.olderCursor).toBe("older-1");
    expect(afterClear?.olderFrontier).toBe("older-1");

    // Deletion removes the visible model and ignores a late hub answer.
    resetConnectionStoreForTests();
    resetThreadsStoreForTests();
    const deletePort = new RecordingPort();
    setTranscriptCachePortForTests(deletePort);
    await seedCachedOutline(deletePort);
    const deleteRead = deferred<ThreadReadResponse>();
    connectOutlineClient((client) => {
      client.on("thread/read", () => deleteRead.promise);
    });
    const openingDelete = threadsStore.getState().ensureThread(REF);
    await flushUntil(() => threadsStore.getState().threads.get(REF)?.name === "Cached", "cached paint before delete");
    markCacheSessionsDeleted([REF]);
    expect(threadsStore.getState().deletedRefs.has(REF)).toBe(true);
    deleteRead.resolve(
      responseFixture({
        response: { olderCursor: "older-1", servedFrom: "live-daemon" } as never,
        turns: [turnFixture("turn_2", [windowItem])],
      }),
    );
    await openingDelete;
    const afterDelete = threadsStore.getState().threads.get(REF);
    expect(afterDelete?.turns.flatMap((turn) => turn.items.map((item) => item.id))).not.toContain(windowItem.id);
    expect(threadsStore.getState().deletedRefs.has(REF)).toBe(true);
    threadsStore.getState().releaseThread(REF);
    expect(threadsStore.getState().threads.has(REF)).toBe(false);
  });

  it("reuses a prefetched older page when only a newer live watermark prevented caching it", async () => {
    const listCursors: string[] = [];
    const olderOneGate = deferred<void>();
    const olderOneStarted = deferred<void>();
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          response: { olderCursor: "older-1" },
          turns: [
            turnFixture("turn_2", [
              itemFixture({ id: "item_2", turnId: "turn_2", position: { entry: 20, item: 0 }, text: "newer" }),
            ]),
          ],
        }),
      );
      client.on("thread/turns/list", async (params) => {
        const cursor = String(params.cursor ?? "");
        listCursors.push(cursor);
        if (cursor === "older-1") {
          olderOneStarted.resolve();
          await olderOneGate.promise;
          return {
            data: [
              turnFixture("turn_1", [
                itemFixture({
                  id: "item_1",
                  turnId: "turn_1",
                  position: { entry: 10, item: 0 },
                  text: "prefetched older 1",
                }),
              ]),
            ],
            nextCursor: "older-2",
            bootGeneration: "1",
            epoch: 1,
            snapshot: { incarnation: INCARNATION, length: 40 },
          };
        }
        return {
          data: [
            turnFixture("turn_0", [
              itemFixture({
                id: "item_0",
                turnId: "turn_0",
                position: { entry: 5, item: 0 },
                text: "prefetched older 2",
              }),
            ]),
          ],
          bootGeneration: "1",
          epoch: 1,
          snapshot: { incarnation: INCARNATION, length: 41 },
        };
      });
    });

    await threadsStore.getState().ensureThread(REF);
    const session = liveSession();

    // Start prefetching older-1 (stamped at length 40), then commit a live write at length 41 before it stores.
    const prefetchPromise = prefetchOlderOutlineChunk(REF, "older-1");
    await olderOneStarted.promise;
    emitHistory(fake, {
      length: 41,
      items: [
        itemFixture({
          id: "item_live",
          turnId: "turn_2",
          position: { entry: 21, item: 0 },
          transcriptKey: "key_live",
          text: "live output",
        }),
      ],
    });
    await flushLiveWrite(session as never);
    olderOneGate.resolve();
    const outcome = await prefetchPromise;
    expect(outcome).toBe("source-authority");

    // Durable cache freshness: older-1 is not prepended past watermark 41.
    const cachedAfterLive = await port.getSessionByRef(HUB, REF);
    expect(cachedAfterLive.session?.meta.snapshotLength).toBe(41);
    expect(cachedAfterLive.session?.meta.oldestOutlinePosition).toEqual({ entry: 20, item: 0 });

    // Scrolling into older-1 consumes the in-memory prefetched page without re-downloading older-1.
    await threadsStore.getState().loadOlderTurns(REF);
    expect(listCursors.filter((cursor) => cursor === "older-1")).toEqual(["older-1"]);
    const afterFirstScroll = (threadsStore.getState().threads.get(REF)?.turns ?? []).flatMap((turn) =>
      turn.items.map((item) => item.id),
    );
    expect(afterFirstScroll).toContain("item_1");
    await settleOutlineWritesForTests();

    // Follow-up prefetch of older-2 must not create a gap in durable storage by skipping unpersisted older-1.
    const cachedAfterSecondPrefetch = await port.getSessionByRef(HUB, REF);
    expect(cachedAfterSecondPrefetch.session?.meta.oldestOutlinePosition).toEqual({ entry: 20, item: 0 });

    // Scrolling into older-2 still applies without re-downloading older-2.
    await threadsStore.getState().loadOlderTurns(REF);
    expect(listCursors.filter((cursor) => cursor === "older-2")).toEqual(["older-2"]);
    const afterSecondScroll = (threadsStore.getState().threads.get(REF)?.turns ?? []).flatMap((turn) =>
      turn.items.map((item) => item.id),
    );
    expect(afterSecondScroll).toContain("item_0");
  });

  it("preserves the durable olderCursor on delta refresh after consuming an unpersisted prefetched page", async () => {
    const fake = connectOutlineClient((client) => {
      let readCount = 0;
      client.on("thread/read", () => {
        readCount += 1;
        if (readCount === 1) {
          return responseFixture({
            response: { olderCursor: "older-1" },
            turns: [
              turnFixture("turn_2", [
                itemFixture({ id: "item_2", turnId: "turn_2", position: { entry: 20, item: 0 }, text: "newer" }),
              ]),
            ],
          });
        }
        if (readCount === 2) {
          return responseFixture({
            turns: [],
            response: {
              deltaOnly: true,
              snapshot: { incarnation: INCARNATION, length: 42 },
              changes: {
                items: [
                  itemFixture({
                    id: "item_delta",
                    turnId: "turn_2",
                    position: { entry: 22, item: 0 },
                    transcriptKey: "key_delta",
                    text: "delta after scroll",
                  }),
                ],
              },
            },
          });
        }
        return servedOutline(port);
      });
      client.on("thread/turns/list", () => ({
        data: [
          turnFixture("turn_1", [
            itemFixture({
              id: "item_1",
              turnId: "turn_1",
              position: { entry: 10, item: 0 },
              text: "in-memory older 1",
            }),
          ]),
        ],
        nextCursor: "older-2",
        bootGeneration: "1",
        epoch: 1,
        snapshot: { incarnation: INCARNATION, length: 40 },
      }));
    });

    await threadsStore.getState().ensureThread(REF);
    const session = liveSession();

    // Advance durable watermark to 41 so prefetching older-1 at 40 stays in memory only.
    emitHistory(fake, {
      length: 41,
      items: [
        itemFixture({
          id: "item_live",
          turnId: "turn_2",
          position: { entry: 21, item: 0 },
          transcriptKey: "key_live",
          text: "live output",
        }),
      ],
    });
    await flushLiveWrite(session as never);
    expect(await prefetchOlderOutlineChunk(REF, "older-1")).toBe("source-authority");

    // Scrolling into older-1 advances the display model's olderCursor to older-2,
    // while durable storage still stops at entry 20 / older-1.
    await threadsStore.getState().loadOlderTurns(REF);
    expect(threadsStore.getState().threads.get(REF)?.olderCursor).toBe("older-2");
    await settleOutlineWritesForTests();

    // A delta refresh commits length 42 without overwriting cachedHeader.olderCursor with older-2.
    await threadsStore.getState().refreshThread(REF);
    await settleOutlineWritesForTests();
    const stored = await port.getSessionByRef(HUB, REF);
    expect(stored.session?.meta.snapshotLength).toBe(42);
    expect(stored.session?.meta.oldestOutlinePosition).toEqual({ entry: 20, item: 0 });
    expect(stored.session?.meta.cachedHeader?.olderCursor).toBe("older-1");

    // Reopening against an empty delta resumes paging at older-1 instead of skipping it.
    threadsStore.getState().releaseThread(REF);
    await settleOutlineWritesForTests();
    await threadsStore.getState().ensureThread(REF);
    expect(threadsStore.getState().threads.get(REF)?.olderCursor).toBe("older-1");
  });

  it("falls through to a fresh fetch when a retained prefetched page has since become stale", async () => {
    const listCursors: string[] = [];
    let pageLength = 40;
    let pageText = "stale prefetched older";
    const fake = connectOutlineClient((client) => {
      let readCount = 0;
      client.on("thread/read", () => {
        readCount += 1;
        if (readCount === 1) {
          return responseFixture({
            response: { olderCursor: "older-1" },
            turns: [
              turnFixture("turn_2", [
                itemFixture({ id: "item_2", turnId: "turn_2", position: { entry: 20, item: 0 }, text: "newer" }),
              ]),
            ],
          });
        }
        return responseFixture({
          turns: [],
          response: {
            deltaOnly: true,
            snapshot: { incarnation: INCARNATION, length: 45 },
            changes: {
              items: [
                itemFixture({
                  id: "item_fresh",
                  turnId: "turn_2",
                  position: { entry: 22, item: 0 },
                  transcriptKey: "key_fresh",
                  text: "after read",
                }),
              ],
            },
          },
        });
      });
      client.on("thread/turns/list", (params) => {
        listCursors.push(String(params.cursor ?? ""));
        return {
          data: [
            turnFixture("turn_1", [
              itemFixture({
                id: pageLength === 40 ? "item_stale" : "item_refetched",
                turnId: "turn_1",
                position: { entry: 10, item: 0 },
                text: pageText,
              }),
            ]),
          ],
          bootGeneration: "1",
          epoch: 1,
          snapshot: { incarnation: INCARNATION, length: pageLength },
        };
      });
    });

    await threadsStore.getState().ensureThread(REF);
    const session = liveSession();

    // Live update advances durable cache to 41 so the length-40 prefetch is retained in memory only.
    emitHistory(fake, {
      length: 41,
      items: [
        itemFixture({
          id: "item_live",
          turnId: "turn_2",
          position: { entry: 21, item: 0 },
          transcriptKey: "key_live",
          text: "live output",
        }),
      ],
    });
    await flushLiveWrite(session as never);
    expect(await prefetchOlderOutlineChunk(REF, "older-1")).toBe("source-authority");
    expect(listCursors).toEqual(["older-1"]);

    // A fresh delta latest-window read advances length to 45 and resets readLength,
    // making the retained length-40 prefetched page stale under pageDisposition.
    await threadsStore.getState().refreshThread(REF);
    expect(threadsStore.getState().threads.get(REF)?.history?.length).toBe(45);
    expect(threadsStore.getState().threads.get(REF)?.history?.readLength).toBeUndefined();

    pageLength = 45;
    pageText = "freshly fetched older";
    await threadsStore.getState().loadOlderTurns(REF);
    expect(listCursors).toEqual(["older-1", "older-1"]);
    const texts = (threadsStore.getState().threads.get(REF)?.turns ?? []).flatMap((turn) =>
      turn.items.map((item) => item.text),
    );
    expect(texts).toContain("freshly fetched older");
    expect(texts).not.toContain("stale prefetched older");
  });

  it("retires the outline session and body hydrator when the last owner releases the ref", async () => {
    connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          turns: [turnFixture("turn_0", [itemFixture({ id: "item_0", turnId: "turn_0", text: "saved" })])],
        }),
      );
    });

    await threadsStore.getState().ensureThread(REF);
    await threadsStore.getState().ensureThread(REF);
    const hydrator = outlineHydratorFor(REF);
    expect(hydrator).toBeDefined();

    // Releasing one of two holders keeps the shared hydrator alive.
    threadsStore.getState().releaseThread(REF);
    expect(outlineHydratorFor(REF)).toBe(hydrator);

    // Releasing the last holder retires the session and closes its hydrator.
    threadsStore.getState().releaseThread(REF);
    expect(outlineSessionForTests(REF)).toBeUndefined();
    expect(outlineHydratorFor(REF)).toBeUndefined();
  });

  it("preserves a running tool overlay when captureOutlineHistory normalizes the recorded row", async () => {
    connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          turns: [turnFixture("turn_0", [itemFixture({ id: "item_0", turnId: "turn_0" })])],
        }),
      );
    });
    await threadsStore.getState().ensureThread(REF);

    const bigArgs = JSON.stringify({ command: `echo ${"x".repeat(3000)}` });
    const recordedCall: ItemModel = {
      ...wireItemToModel(
        itemFixture({
          id: "cmd_1",
          turnId: "turn_1",
          type: "commandExecution",
          toolName: "run_shell_command",
          callId: "call_cmd_1",
          argumentsJson: bigArgs,
          output: "",
          status: "inProgress",
          position: { entry: 2, item: 0 },
          transcriptKey: "key_cmd_1",
          version: 1,
        }),
      ),
      transcriptKey: "key_cmd_1",
      version: 1,
    };
    const runningOverlay: OverlayItem = {
      key: "tool:call_cmd_1",
      kind: "tool",
      turnId: "turn_1",
      historyKey: "key_cmd_1",
      item: {
        id: "cmd_1",
        turnId: "turn_1",
        type: "commandExecution",
        toolName: "run_shell_command",
        callId: "call_cmd_1",
        output: "streaming stdout line 1\nline 2",
        status: "inProgress",
      } as ThreadItem,
    };
    const model = { ...testThread(REF), ref: REF, threadId: THREAD_ID } as unknown as ThreadModel;
    model.overlay = { [runningOverlay.key]: runningOverlay };
    heldHistory(model, 41, [{ id: "turn_1", status: "inProgress", items: [recordedCall] }]);
    model.turns = [
      {
        id: "turn_1",
        status: "inProgress",
        items: [{ ...recordedCall, output: "streaming stdout line 1\nline 2", overlayKey: runningOverlay.key }],
      } as never,
    ];

    const captured = captureOutlineHistory(REF, model, undefined, false);
    const displayItem = captured.turns[0]?.items[0];
    expect(displayItem?.overlayKey).toBe("tool:call_cmd_1");
    expect(displayItem?.output).toBe("streaming stdout line 1\nline 2");
    expect(displayItem?.status).toBe("inProgress");
    expect(captured.history?.turns[0]?.items[0]?.bodyOmitted).toBe(true);
  });

  it("does not install an ownerless outline session when an initial read resolves after the last pane closes", async () => {
    const readGate = deferred<ThreadReadResponse>();
    connectOutlineClient((client) => {
      client.on("thread/read", () => readGate.promise);
    });

    const opening = threadsStore.getState().ensureThread(REF);
    await new Promise((resolve) => setTimeout(resolve, 10));
    threadsStore.getState().releaseThread(REF);

    readGate.resolve(
      responseFixture({
        turns: [turnFixture("turn_0", [itemFixture({ id: "item_late", turnId: "turn_0", text: "late reply" })])],
      }),
    );
    await opening;
    await settleOutlineWritesForTests();

    expect(outlineSessionForTests(REF)).toBeUndefined();
    expect(outlineHydratorFor(REF)).toBeUndefined();
  });

  it("persists the advanced cursor on prepend and restores olderFrontier as none once complete", async () => {
    let pageCall = 0;
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          response: { olderCursor: "older-1" },
          turns: [
            turnFixture("turn_3", [
              itemFixture({ id: "item_3", turnId: "turn_3", position: { entry: 30, item: 0 }, text: "newest" }),
            ]),
          ],
        }),
      );
      client.on("thread/turns/list", () => {
        pageCall += 1;
        if (pageCall === 1) {
          return {
            data: [
              turnFixture("turn_2", [
                itemFixture({ id: "item_2", turnId: "turn_2", position: { entry: 20, item: 0 }, text: "middle" }),
              ]),
            ],
            nextCursor: "older-2",
            bootGeneration: "1",
            epoch: 1,
            snapshot: { incarnation: INCARNATION, length: 40 },
          };
        }
        return {
          data: [
            turnFixture("turn_1", [
              itemFixture({ id: "item_1", turnId: "turn_1", position: { entry: 10, item: 0 }, text: "oldest" }),
            ]),
          ],
          bootGeneration: "1",
          epoch: 1,
          snapshot: { incarnation: INCARNATION, length: 40 },
        };
      });
    });

    await threadsStore.getState().ensureThread(REF);
    await settleOutlineWritesForTests();

    // First prepend advances the durable cursor from older-1 to older-2.
    await prefetchOlderOutlineChunk(REF, "older-1");
    await settleOutlineWritesForTests();
    const midOpen = await openCachedOutline(fake, REF);
    expect(midOpen?.model?.olderCursor).toBe("older-2");
    expect(midOpen?.model?.olderFrontier).toBe("older-2");

    // Final prepend exhausts history; reopen must mark the frontier exhausted, not unknown.
    await prefetchOlderOutlineChunk(REF, "older-2");
    await settleOutlineWritesForTests();
    const finalOpen = await openCachedOutline(fake, REF);
    expect(finalOpen?.session?.outlineComplete).toBe(true);
    expect(finalOpen?.model?.olderCursor).toBeUndefined();
    expect(finalOpen?.model?.olderFrontier).toBe("none");
  });

  it("restores a stripped >512 B outlined shell row on warm reopen over a background-pruned model", async () => {
    const shellOutline = wireItemToModel(
      itemFixture({
        id: "cmd_big",
        turnId: "turn_0",
        type: "commandExecution",
        toolName: "run_shell_command",
        callId: "call_big_shell",
        text: "",
        output: "",
        bodyOmitted: true,
        status: "completed",
        position: { entry: 1, item: 0 },
        transcriptKey: "key_big_shell",
        version: 1,
        outlineMeta: { toolSummary: "make test" } as never,
      }),
    );
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          turns: [
            turnFixture("turn_0", [
              itemFixture({
                id: "cmd_big",
                turnId: "turn_0",
                type: "commandExecution",
                toolName: "run_shell_command",
                callId: "call_big_shell",
                text: "",
                output: "",
                bodyOmitted: true,
                status: "completed",
                position: { entry: 1, item: 0 },
                transcriptKey: "key_big_shell",
                version: 1,
                outlineMeta: { toolSummary: "make test" } as never,
              }),
            ]),
          ],
        }),
      );
    });

    // Background owner warms the session; its slim outline row stays in memory.
    const bg = acquireBackgroundThread(REF);
    try {
      await bg.ready;
      await settleOutlineWritesForTests();
      const backgroundItem = threadsStore.getState().threads.get(REF)?.history?.turns[0]?.items[0];
      expect(backgroundItem).toBeDefined();
      if (backgroundItem === undefined) throw new Error("missing background shell item");
      expect(itemIsIdentityOnly(backgroundItem)).toBe(false);
      expect(backgroundItem.bodyOmitted).toBe(true);

      // A model pruned by an earlier background pass must still restore its
      // shell metadata from the durable outline on a foreground open.
      const current = threadsStore.getState().threads.get(REF);
      if (current === undefined) throw new Error("missing background model");
      putThreadModel(REF, pruneBackgroundHistoryBodies(current));

      // Opening from foreground reads once, then merges the cached outline's shell metadata.
      const readsBefore = fake.calls.filter((call) => call.method === "thread/read").length;
      await threadsStore.getState().ensureThread(REF);
      expect(fake.calls.filter((call) => call.method === "thread/read")).toHaveLength(readsBefore + 1);
      const restored = threadsStore.getState().threads.get(REF)?.turns[0]?.items[0];
      expect(restored).toBeDefined();
      if (restored === undefined) throw new Error("missing restored shell item");
      expect(itemIsIdentityOnly(restored)).toBe(false);
      expect(restored.toolName).toBe(shellOutline.toolName);
      expect(restored.status).toBe("completed");
      expect(restored.outlineMeta).toEqual(shellOutline.outlineMeta);
      threadsStore.getState().releaseThread(REF);
    } finally {
      await bg.release();
    }
  });

  it("queues full chat rows across a >64-item burst while resident bodies stay evictable", async () => {
    connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          turns: [turnFixture("turn_0", [itemFixture({ id: "item_0", turnId: "turn_0" })])],
        }),
      );
    });
    await threadsStore.getState().ensureThread(REF);
    await settleOutlineWritesForTests();
    const session = liveSession();

    const bigText = "burst payload ".repeat(2000);
    const burstItems: ItemModel[] = Array.from({ length: 70 }, (_, idx) => ({
      ...wireItemToModel(
        itemFixture({
          id: `burst_${idx}`,
          turnId: "turn_1",
          position: { entry: idx + 2, item: 0 },
          transcriptKey: `key_burst_${idx}`,
          text: bigText,
          version: 1,
        }),
      ),
      transcriptKey: `key_burst_${idx}`,
      version: 1,
    }));
    const model = { ...testThread(REF), ref: REF, threadId: THREAD_ID } as unknown as ThreadModel;
    model.turns = [{ id: "turn_1", items: burstItems } as never];
    heldHistory(model, 120, [{ id: "turn_1", items: burstItems }]);

    captureOutlineHistory(REF, model, undefined, true);

    // Pending durable rows keep the whole recorded chat; live bodies are not
    // pinned by a cache write.
    const queuedRow = session.pending.items.get("key_burst_0");
    expect(queuedRow?.text).toBe(bigText);
    expect(queuedRow?.bodyOmitted).not.toBe(true);
    expect(session.hydrator.isPinned("liveWrite", "key_burst_0")).toBe(false);
    const filler: ItemModel[] = Array.from({ length: 210 }, (_, idx) => ({
      ...wireItemToModel(
        itemFixture({
          id: `fill_${idx}`,
          turnId: "turn_2",
          position: { entry: idx + 200, item: 0 },
          transcriptKey: `key_fill_${idx}`,
          text: "short",
          version: 1,
        }),
      ),
      transcriptKey: `key_fill_${idx}`,
      version: 1,
    }));
    expect(session.hydrator.bodyFor({ transcriptKey: "key_burst_0", version: 1 })).toBeDefined();
    session.hydrator.remember(filler);
    expect(session.hydrator.bodyFor({ transcriptKey: "key_burst_0", version: 1 })).toBeUndefined();
    expect(session.hydrator.bodyFor({ transcriptKey: "key_burst_69", version: 1 })).toBeUndefined();
  });

  it("queues only a changed turn when a preserved sibling turn is unchanged", async () => {
    connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          turns: [turnFixture("turn_seed", [itemFixture({ id: "item_seed", turnId: "turn_seed" })])],
        }),
      );
    });
    await threadsStore.getState().ensureThread(REF);
    await settleOutlineWritesForTests();
    const session = liveSession();

    const previousTurns = ["turn_0", "turn_1", "turn_2"].map(
      (turnId, index) =>
        ({
          id: turnId,
          status: "completed",
          itemsView: "full",
          version: 1,
          items: [
            wireItemToModel(
              itemFixture({
                id: `item_${index}`,
                turnId,
                position: { entry: index + 1, item: 0 },
                transcriptKey: `key_${index}`,
                text: `body ${index}`,
                version: 1,
              }),
            ),
          ],
        }) as TurnModel,
    );
    const previous = { ...testThread(REF), ref: REF, threadId: THREAD_ID } as unknown as ThreadModel;
    previous.turns = previousTurns;
    previous.history = {
      bootGeneration: "1",
      epoch: 1,
      incarnation: INCARNATION,
      length: 40,
      appliedGeneration: 0,
      issuedGeneration: 0,
      deferredPages: [],
      turns: previousTurns,
    };

    const nextTurns = previousTurns.map((turn) => ({
      ...turn,
      items: turn.items.map((item) => ({ ...item })),
    }));
    nextTurns[1]!.version = 2;
    nextTurns[1]!.items[0]!.version = 2;
    nextTurns[1]!.items[0]!.text = "confirmed body";
    const next = {
      ...previous,
      turns: nextTurns,
      history: { ...previous.history, turns: nextTurns },
    } as ThreadModel;

    captureOutlineHistory(REF, next, previous, true);

    expect([...session.pending.turns.keys()]).toEqual(["turn_1"]);
    await flushLiveWrite(session);
    expect(port.outlines.at(-1)?.turns.map((turn) => turn.turnId)).toEqual(["turn_1"]);
  });

  it("keeps a background multi-page session's slim rows in memory and avoids heldSnapshot empty-delta when a pruned cache is missing", async () => {
    const readCalls: Array<{ heldSnapshot?: unknown }> = [];
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", (params) => {
        readCalls.push({ heldSnapshot: params.heldSnapshot });
        if (params.heldSnapshot !== undefined) {
          return responseFixture({
            response: { deltaOnly: true, olderCursor: "older-1" },
          });
        }
        return responseFixture({
          response: { olderCursor: "older-1" },
          turns: [
            turnFixture("turn_2", [
              itemFixture({
                id: "item_multi",
                turnId: "turn_2",
                position: { entry: 20, item: 0 },
                transcriptKey: "key_multi",
                text: "multi page body",
              }),
            ]),
          ],
        });
      });
    });

    // Background warms a multi-page session (outlineComplete=false) and keeps
    // its slim outline rows resident instead of pruning them to identity.
    const bg = acquireBackgroundThread(REF);
    try {
      await bg.ready;
      await settleOutlineWritesForTests();
      expect(outlineSessionForTests(REF)?.outlineComplete).toBe(false);
      const backgroundRows = threadsStore.getState().threads.get(REF)?.history?.turns[0]?.items[0];
      expect(backgroundRows && itemIsIdentityOnly(backgroundRows)).toBe(false);
      expect(backgroundRows?.text).toBe("multi page body");

      // Foreground promotion keeps those rows even though older pages remain.
      const readsBeforePromotion = readCalls.length;
      await threadsStore.getState().ensureThread(REF);
      expect(readCalls).toHaveLength(readsBeforePromotion);
      const restored = threadsStore.getState().threads.get(REF)?.turns[0]?.items[0];
      expect(restored?.text).toBe("multi page body");
      expect(restored && itemIsIdentityOnly(restored)).toBe(false);
      threadsStore.getState().releaseThread(REF);

      // Now re-prune in background and clear the cache: foreground open cannot
      // restore locally, so it must omit heldSnapshot and fetch a fresh window
      // instead of sending a heldSnapshot empty delta over pruned rows.
      const beforePrune = threadsStore.getState().threads.get(REF);
      if (beforePrune === undefined) throw new Error("missing restored model");
      putThreadModel(REF, pruneBackgroundHistoryBodies(beforePrune));
      await port.clear(HUB);
      const callsBefore = readCalls.length;
      await threadsStore.getState().ensureThread(REF);
      expect(readCalls.length).toBeGreaterThan(callsBefore);
      expect(readCalls[callsBefore]?.heldSnapshot).toBeUndefined();
      const refetched = threadsStore.getState().threads.get(REF)?.turns[0]?.items[0];
      expect(refetched?.text).toBe("multi page body");
      expect(fake.calls.some((call) => call.method === "thread/read")).toBe(true);
      threadsStore.getState().releaseThread(REF);
    } finally {
      await bg.release();
    }
  });

  it("normalizes heavy bodies in a background legacy session and re-reads its full window on foreground open", async () => {
    const fullLegacyText = "legacy full body ".repeat(1200);
    const readParams: Array<{ itemsView?: string; heldSnapshot?: unknown }> = [];
    connectReadyFakeClient((client) => {
      client.on("thread/read", (params) => {
        readParams.push({ itemsView: params.itemsView, heldSnapshot: params.heldSnapshot });
        return responseFixture({
          turns: [turnFixture("turn_0", [itemFixture({ id: "item_legacy", turnId: "turn_0", text: fullLegacyText })])],
        });
      });
    });

    const bg = acquireBackgroundThread(REF);
    try {
      await bg.ready;
      // A legacy background session keeps its row and only drops the heavy
      // body; it never becomes an identity-only shell.
      const normalized = threadsStore.getState().threads.get(REF)?.history?.turns[0]?.items[0];
      expect(normalized && itemIsIdentityOnly(normalized)).toBe(false);
      expect(normalized?.bodyOmitted).toBe(true);
      expect(normalized?.text).not.toBe(fullLegacyText);
      expect(normalized?.text.startsWith("legacy full body")).toBe(true);

      const readsBefore = readParams.length;
      await threadsStore.getState().ensureThread(REF);
      expect(readParams.length).toBe(readsBefore + 1);
      expect(readParams[readsBefore]?.itemsView).toBe("full");
      expect(readParams[readsBefore]?.heldSnapshot).toBeUndefined();
      expect(threadsStore.getState().threads.get(REF)?.turns[0]?.items[0]?.text).toBe(fullLegacyText);
      threadsStore.getState().releaseThread(REF);
    } finally {
      await bg.release();
    }
  });

  it("publishes a terminal history failure against a background-normalized legacy model", async () => {
    const fullLegacyText = "legacy full body ".repeat(1200);
    const readParams: Array<{ heldSnapshot?: unknown }> = [];
    let failing = false;
    connectReadyFakeClient((client) => {
      client.on("thread/read", (params) => {
        readParams.push({ heldSnapshot: params.heldSnapshot });
        if (failing) {
          throw new WireError("thread history failed", -32603, {
            evenerErrorInfo: ErrorTranscriptHistoryFailed,
          });
        }
        return responseFixture({
          turns: [turnFixture("turn_0", [itemFixture({ id: "item_legacy", turnId: "turn_0", text: fullLegacyText })])],
        });
      });
    });

    const bg = acquireBackgroundThread(REF);
    try {
      await bg.ready;
      const preview = threadsStore.getState().threads.get(REF)?.history?.turns[0]?.items[0];
      expect(preview?.bodyOmitted).toBe(true);
      expect(preview?.text.startsWith("legacy full body")).toBe(true);

      const retries: Array<() => void> = [];
      const restoreScheduler = installHydrationRetrySchedulerForTests((_attempt, retry) => {
        retries.push(retry);
        return () => {};
      });
      try {
        failing = true;
        const readsBefore = readParams.length;
        await threadsStore
          .getState()
          .refreshThread(REF)
          .catch(() => undefined);
        await new Promise((resolve) => setTimeout(resolve, 0));
        // Flush anything the failed attempt re-armed; a settled failure has none.
        for (const retry of retries.splice(0)) retry();
        await new Promise((resolve) => setTimeout(resolve, 0));

        expect(readParams.length).toBe(readsBefore + 1);
        expect(readParams[readsBefore]?.heldSnapshot).toBeUndefined();
        expect(retries).toHaveLength(0);
        const current = threadsStore.getState().threads.get(REF);
        expect(current?.history?.failed).toBeDefined();
        const shown = current?.turns[0]?.items[0];
        expect(shown?.bodyOmitted).toBe(true);
        expect(shown?.text.startsWith("legacy full body")).toBe(true);
      } finally {
        restoreScheduler();
      }
    } finally {
      await bg.release();
    }
  });

  it("proceeds with thread/read and hydrates omitted bodies when IndexedDB is unavailable", async () => {
    setTranscriptCachePortForTests(undefined);
    const savedIDB = globalThis.indexedDB;
    // Simulate a browser profile where IndexedDB is disabled.
    Object.defineProperty(globalThis, "indexedDB", { value: undefined, configurable: true });
    try {
      const fullText = `Full reply ${"body ".repeat(80)}hydrated without idb`;
      connectOutlineClient((client) => {
        client.on("thread/read", () =>
          responseFixture({
            turns: [
              turnFixture("turn_0", [
                itemFixture({
                  id: "item_omitted",
                  turnId: "turn_0",
                  text: "Preview",
                  bodyOmitted: true,
                  position: { entry: 1, item: 0 },
                  transcriptKey: "key_no_idb",
                  version: 1,
                }),
              ]),
            ],
          }),
        );
        client.on("evener/thread/history/items/fetch", () => ({
          items: [
            itemFixture({
              id: "item_omitted",
              turnId: "turn_0",
              text: fullText,
              position: { entry: 1, item: 0 },
              transcriptKey: "key_no_idb",
              version: 1,
            }),
          ],
        }));
      });

      await threadsStore.getState().ensureThread(REF);
      const item = threadsStore.getState().threads.get(REF)?.turns[0]?.items[0];
      expect(item?.id).toBe("item_omitted");
      const hydrator = outlineHydratorFor(REF);
      expect(hydrator).toBeDefined();
      const fetched = await hydrator?.ensureBody({
        position: { entry: 1, item: 0 },
        transcriptKey: "key_no_idb",
        version: 1,
      });
      expect(fetched?.text).toBe(fullText);
      threadsStore.getState().releaseThread(REF);
    } finally {
      Object.defineProperty(globalThis, "indexedDB", { value: savedIDB, configurable: true });
      setTranscriptCachePortForTests(port);
    }
  });

  it("reclaims unpinned hydrated bodies while keeping background rows and liveWrite pins when releasing to background-only", async () => {
    connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          turns: [
            turnFixture("turn_0", [
              itemFixture({
                id: "item_bg_prune",
                turnId: "turn_0",
                position: { entry: 1, item: 0 },
                transcriptKey: "key_bg_prune",
                text: "completed prose",
              }),
            ]),
          ],
        }),
      );
    });

    const bg = acquireBackgroundThread(REF);
    try {
      await bg.ready;
      await settleOutlineWritesForTests();
      await threadsStore.getState().ensureThread(REF);
      const hydrator = outlineHydratorFor(REF);
      expect(hydrator).toBeDefined();
      const evictableItem: ItemModel = {
        ...wireItemToModel(
          itemFixture({
            id: "item_evict",
            turnId: "turn_0",
            position: { entry: 2, item: 0 },
            transcriptKey: "key_evict",
            text: "evictable resident body",
          }),
        ),
        transcriptKey: "key_evict",
        version: 1,
      };
      const pinnedItem: ItemModel = {
        ...wireItemToModel(
          itemFixture({
            id: "item_pin",
            turnId: "turn_0",
            position: { entry: 3, item: 0 },
            transcriptKey: "key_pin",
            text: "pinned live write body",
          }),
        ),
        transcriptKey: "key_pin",
        version: 1,
      };
      hydrator?.remember([evictableItem]);
      hydrator?.remember([pinnedItem], { pin: "liveWrite" });

      // Closing the only foreground pane while the background lease stays active
      // keeps the background owner's outline rows (useThreadClaim.handoff.test.tsx)
      // while immediately reclaiming evictable hydrated bodies and preserving liveWrite pins.
      threadsStore.getState().releaseThread(REF);
      const historyItem = threadsStore.getState().threads.get(REF)?.history?.turns[0]?.items[0];
      expect(historyItem?.id).toBe("item_bg_prune");
      expect(outlineHydratorFor(REF)).toBe(hydrator);
      expect(hydrator?.bodyFor(evictableItem)).toBeUndefined();
      expect(hydrator?.bodyFor(pinnedItem)?.text).toBe("pinned live write body");
    } finally {
      await bg.release();
    }
  });

  it("re-seeds the durable outline cache and accepts live updates on a fresh foreground open after Settings Clear", async () => {
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          turns: [
            turnFixture("turn_0", [
              itemFixture({
                id: "item_initial",
                turnId: "turn_0",
                position: { entry: 1, item: 0 },
                transcriptKey: "key_initial",
                text: "initial body",
              }),
            ]),
          ],
        }),
      );
    });

    const bg = acquireBackgroundThread(REF);
    try {
      await bg.ready;
      await settleOutlineWritesForTests();
      expect((await port.getSessionByRef(HUB, REF)).session).toBeDefined();

      // Clear cached sessions while the background lease holds the session.
      const cleared = await clearCachedSessions();
      expect(cleared.committed).toBe(true);
      expect((await port.getSessionByRef(HUB, REF)).session).toBeUndefined();

      // Fresh explicit foreground open lifts suppression and re-seeds the cache.
      await threadsStore.getState().ensureThread(REF);
      await settleOutlineWritesForTests();
      expect((await port.getSessionByRef(HUB, REF)).session).toBeDefined();
      expect(outlineSessionForTests(REF)?.paused).toBe(false);

      // Subsequent live updates persist into the rebuilt outline cache.
      emitHistory(fake, {
        length: 41,
        items: [
          itemFixture({
            id: "item_after_clear",
            turnId: "turn_1",
            position: { entry: 2, item: 0 },
            transcriptKey: "key_after_clear",
            text: "after clear update",
          }),
        ],
      });
      await new Promise((resolve) => setTimeout(resolve, 300));
      await settleOutlineWritesForTests();
      const rebuilt = await port.getSessionByRef(HUB, REF);
      expect(rebuilt.session?.items.some((row) => row.transcriptKey === "key_after_clear")).toBe(true);
      threadsStore.getState().releaseThread(REF);
    } finally {
      await bg.release();
    }
  });

  it("performs only one cache lookup on cold foreground and unsubscribed background opens", async () => {
    await seedCachedOutline(port, 40);
    let lookups = 0;
    const origGet = port.getSessionByRef.bind(port);
    port.getSessionByRef = async (...args) => {
      lookups += 1;
      return origGet(...args);
    };
    connectOutlineClient((client) => {
      client.on("thread/read", () => responseFixture({ response: { deltaOnly: true } }));
    });

    // Cold foreground open looks up the durable outline once (inside readThreadHydration).
    await threadsStore.getState().ensureThread(REF);
    expect(lookups).toBe(1);
    threadsStore.getState().releaseThread(REF);

    // Cold unsubscribed background open also looks up the durable outline once.
    lookups = 0;
    const bg = acquireBackgroundThread(REF);
    try {
      await bg.ready;
      expect(lookups).toBe(1);
    } finally {
      await bg.release();
    }
  });

  it("opens offline outlines when client is omitted, gates on outline capability when a client is supplied, and restores live-confirmed pruned multi-page sessions with live fields intact", async () => {
    await seedCachedOutline(port, 40);
    const offlineOpen = await openCachedOutline(undefined, REF);
    expect(offlineOpen?.model?.name).toBe("Cached");
    expect(offlineOpen?.session?.client).toBeUndefined();
    expect(await openCachedOutline({ initializeResult: { features: {} } } as never, REF)).toBeUndefined();
    await port.clear(HUB);

    const skills = [
      {
        name: "preserved-skill",
        description: "kept across pruned restore",
        disableModelInvocation: false,
        userInvocable: true,
        available: true,
      },
    ];
    const readCalls: Array<{ heldSnapshot?: unknown }> = [];
    const cutGate = deferred<void>();
    let holdNextRead = false;
    let overlayAtCut: OverlayItem[] = [];
    const streamHello: OverlayItem = {
      key: "stream:1:agentMessage",
      kind: "stream",
      turnId: "turn_2",
      streamId: "1",
      item: itemFixture({ id: "stream_1", turnId: "turn_2", text: "Hello" }),
    };
    const noticeBg: OverlayItem = {
      key: "notice:bg",
      kind: "notice",
      turnId: "turn_2",
      item: itemFixture({ id: "notice:bg", turnId: "turn_2", type: "systemMessage", text: "withheld notice" }),
    };
    const streamReset: OverlayItem = {
      key: "stream:reset:agentMessage",
      kind: "stream",
      turnId: "turn_2",
      streamId: "reset",
      item: itemFixture({ id: "stream_reset", turnId: "turn_2", text: "discarded draft" }),
    };
    const streamRetry: OverlayItem = {
      key: "stream:retry:agentMessage",
      kind: "stream",
      turnId: "turn_2",
      streamId: "retry",
      item: itemFixture({ id: "stream_retry", turnId: "turn_2", text: "retry reply" }),
    };
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", async (params) => {
        readCalls.push({ heldSnapshot: params.heldSnapshot });
        if (holdNextRead) {
          holdNextRead = false;
          await cutGate.promise;
        }
        const resp = responseFixture({
          response: { olderCursor: "older-cursor-1" },
          turns: [
            turnFixture("turn_2", [
              itemFixture({
                id: "item_long",
                turnId: "turn_2",
                position: { entry: 20, item: 0 },
                transcriptKey: "key_long",
                text: "long session row",
              }),
            ]),
          ],
        });
        resp.thread.evener.diagnostics = { skills };
        resp.thread.evener.capabilities.send = true;
        resp.overlay = overlayAtCut;
        return resp;
      });
    });

    const bg = acquireBackgroundThread(REF);
    try {
      await bg.ready;
      await settleOutlineWritesForTests();
      expect(outlineSessionForTests(REF)?.outlineComplete).toBe(false);
      const backgroundModel = threadsStore.getState().threads.get(REF);
      expect(
        backgroundModel?.history?.turns[0]?.items[0] && itemIsIdentityOnly(backgroundModel.history.turns[0].items[0]),
      ).toBe(false);

      // A model pruned by an earlier background pass still restores from the
      // durable outline on a foreground open, with live fields intact.
      if (backgroundModel === undefined) throw new Error("missing background model");
      putThreadModel(REF, pruneBackgroundHistoryBodies(backgroundModel));

      // Seed both a live streaming overlay and a notice before foreground open.
      emitOverlayUpsert(fake, noticeBg);
      emitOverlayUpsert(fake, streamHello);
      emitOverlayUpsert(fake, streamReset);
      await flushUntil(
        () =>
          threadsStore.getState().threads.get(REF)?.overlay?.["stream:1:agentMessage"]?.item.text === "Hello" &&
          threadsStore.getState().threads.get(REF)?.overlay?.["stream:reset:agentMessage"]?.item.text ===
            "discarded draft",
        "streaming overlay applied",
      );
      const outlineSession = outlineSessionForTests(REF);
      if (outlineSession === undefined) throw new Error("missing outline session");
      await flushLiveWrite(outlineSession);
      await settleOutlineWritesForTests();
      const storedOverlay = (await port.getSessionByRef(HUB, REF)).session?.meta.cachedHeader?.overlay;
      expect(storedOverlay?.["notice:bg"]?.item.id).toBe("notice:bg");
      expect(storedOverlay?.["stream:reset:agentMessage"]).toBeUndefined();
      expect(storedOverlay?.["stream:1:agentMessage"]).toBeUndefined();

      // Returning to the live-confirmed background-pruned session while an
      // overlay/delta arrives mid-lookup opens the cached history, keeps the
      // latest streamed delta, and restores withheld notices.
      const origGet = port.getSessionByRef.bind(port);
      const lookupGate = deferred<Awaited<ReturnType<typeof origGet>>>();
      let lookupStarted = false;
      port.getSessionByRef = async () => {
        lookupStarted = true;
        port.getSessionByRef = origGet;
        return lookupGate.promise;
      };
      const readsBefore = readCalls.length;
      holdNextRead = true;
      const opening = threadsStore.getState().ensureThread(REF);
      await flushUntil(() => lookupStarted, "pruned cache lookup started");
      emitOverlayDelta(fake, "stream:1:agentMessage", " world");
      emitOverlayReset(fake, "reset");
      emitOverlayUpsert(fake, streamRetry);
      // The read's cut answers after these frames, so the response carries the
      // streamed text and the retry slot the frames produced, and no reset slot.
      overlayAtCut = [{ ...streamHello, item: { ...streamHello.item, text: "Hello world" } }, noticeBg, streamRetry];
      cutGate.resolve();
      lookupGate.resolve(await origGet(HUB, REF));
      await opening;
      expect(readCalls).toHaveLength(readsBefore + 1);
      const restored = threadsStore.getState().threads.get(REF);
      const restoredLong = restored?.turns[0]?.items.find((item) => item.id === "item_long");
      expect(restoredLong?.text).toBe("long session row");
      expect(restoredLong && itemIsIdentityOnly(restoredLong)).toBe(false);
      expect(restored?.overlay?.["stream:reset:agentMessage"]).toBeUndefined();
      expect(restored?.overlay?.["stream:retry:agentMessage"]?.item.text).toBe("retry reply");
      expect(restored?.overlay?.["stream:1:agentMessage"]?.item.text).toBe("Hello world");
      expect(restored?.overlay?.["notice:bg"]?.item.id).toBe("notice:bg");
      emitOverlayDelta(fake, "stream:1:agentMessage", "!");
      await flushUntil(
        () =>
          threadsStore.getState().threads.get(REF)?.overlay?.["stream:1:agentMessage"]?.item.text === "Hello world!",
        "post-restore overlay delta",
      );
      expect(restored?.olderCursor).toBe("older-cursor-1");
      expect(restored?.olderFrontier).toBe("older-cursor-1");
      expect(restored?.skills).toEqual(skills);
      expect(restored?.capabilities.send).toBe(true);
      threadsStore.getState().releaseThread(REF);

      // When the live model's snapshot length diverges from the cached outline
      // while outlineComplete is false, a confirming read still runs.
      const current = threadsStore.getState().threads.get(REF);
      if (current?.history === undefined) throw new Error("missing model history");
      putThreadModel(
        REF,
        pruneBackgroundHistoryBodies({
          ...current,
          history: { ...current.history, length: current.history.length + 5 },
        }),
      );
      const readsBeforeMismatch = readCalls.length;
      await threadsStore.getState().ensureThread(REF);
      expect(readCalls.length).toBeGreaterThan(readsBeforeMismatch);
      threadsStore.getState().releaseThread(REF);
    } finally {
      await bg.release();
    }
  });
});

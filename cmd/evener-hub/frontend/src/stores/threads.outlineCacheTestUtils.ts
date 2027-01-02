// Shared harness, fixtures, and fake cache ports for the outline cache test suites.
import "fake-indexeddb/auto";
import type {
  CachedSessionMeta,
  CacheFence,
  OutlineCacheWrite,
  OverlayItem,
  ThreadItem,
  ThreadModel,
  ThreadReadResponse,
  Turn,
} from "@evener/appwire-client";
import { makeTranscriptDisplayConfig, projectThread, wireItemToModel } from "@evener/appwire-client";
import { type Deferred, deferred } from "@evener/appwire-client/testing/deferred";
import type { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, render } from "@testing-library/react";
import { IDBFactory, IDBObjectStore } from "fake-indexeddb";
import { createElement, createRef } from "react";
import { expect, vi } from "vitest";
import { LoadOlderRow } from "../panes/session/transcript/flow/LoadOlderRow";
import { useTranscriptScroll } from "../panes/session/transcript/flow/useTranscriptScroll";
import { useTranscriptScrollKeys } from "../panes/session/transcript/flow/useTranscriptScrollKeys";
import { TranscriptBody, visiblePosition } from "../panes/session/transcript/TranscriptBody";
import { installTranscriptGeometry } from "../panes/session/transcript/transcriptReadingGeometryTestUtils";
import { transcriptRowsForProjection } from "../panes/session/transcript/transcriptRows";
import { useTranscript } from "../panes/session/transcript/useTranscript";
import { connectReadyFakeClient } from "../testing/connectionTestUtils";
import { testThread } from "../threadTestUtils";
import type { VirtualListHandle } from "../widgets";
import { resetConnectionStoreForTests } from "./connection";
import { IndexedDBTranscriptCachePort } from "./indexedDBTranscriptCache";
import {
  outlineCacheKey,
  outlineSessionForTests,
  resetOutlineTranscriptSyncForTests,
  setTranscriptCachePortForTests,
  transcriptCacheHubScope,
} from "./outlineTranscriptSync";
import { CACHE_STATE_STORE } from "./testing/stalledIndexedDB";
import { clearCachedSessions, previewCachedThread, resetThreadsStoreForTests } from "./threads";
import { MemoryTranscriptCachePort, type TranscriptCachePort } from "./transcriptCachePort";

let REF = "local:outline-session";
let THREAD_ID = `thr_${REF}`;
let refSequence = 0;
export const INCARNATION = "inc-1";
export const HUB = transcriptCacheHubScope();

export function itemFixture(overrides: Partial<ThreadItem> & Pick<ThreadItem, "id" | "turnId">): ThreadItem {
  return {
    type: "agentMessage",
    text: "hello",
    position: { entry: 1, item: 0 },
    transcriptKey: overrides.id,
    version: 1,
    ...overrides,
  } as ThreadItem;
}

export function turnFixture(id: string, items: ThreadItem[]): Turn {
  return { id, status: "completed", itemsView: "full", items, version: 1 } as Turn;
}

export function responseFixture(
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

export function turnsFromRows(rows: readonly ThreadItem[]): Turn[] {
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
export async function servedOutline(port: TranscriptCachePort, incarnation = INCARNATION): Promise<ThreadReadResponse> {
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

export function metaFor(
  cacheKey: string,
  snapshotLength: number,
  overlay?: Record<string, OverlayItem>,
): CachedSessionMeta {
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

export async function seedCachedOutline(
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

export async function seedMixedCachedOutline(port: TranscriptCachePort): Promise<CacheFence> {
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

export function outlineFeatureInitialize(): {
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

export function connectOutlineClient(configure?: (fake: FakeClient) => void): FakeClient {
  return connectReadyFakeClient((fake) => {
    fake.scriptHandshake(outlineFeatureInitialize() as never);
    configure?.(fake);
  });
}

export function connectSingleTurnOutlineClient(response?: Partial<ThreadReadResponse>): FakeClient {
  return connectOutlineClient((client) => {
    client.on("thread/read", () =>
      responseFixture({ response, turns: [turnFixture("turn_0", [itemFixture({ id: "item_0", turnId: "turn_0" })])] }),
    );
  });
}

export async function flushUntil(check: () => boolean, label: string): Promise<void> {
  await vi.waitFor(() => {
    expect(check(), label).toBe(true);
  });
}

/**
 * Delivers one outline history notification the way a live hub does: the same
 * thread identity, boot generation, epoch, and snapshot envelope every test
 * needs, with only the rows and snapshot length varying.
 */
export function emitHistory(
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

export function emitOverlayUpsert(client: FakeClient, item: OverlayItem): void {
  client.emitNotification({ method: "overlay/upserted", params: { ref: REF, threadId: THREAD_ID, item } });
}

export function emitOverlayDelta(client: FakeClient, key: string, delta: string): void {
  client.emitNotification({
    method: "overlay/delta",
    params: { ref: REF, threadId: THREAD_ID, key, field: "text", delta },
  });
}

export function emitOverlayReset(client: FakeClient, streamId: string): void {
  client.emitNotification({ method: "overlay/reset", params: { ref: REF, threadId: THREAD_ID, streamId } });
}

/** Seeds a thread model with the held history a resumed outline read starts from. */
export function heldHistory(model: ThreadModel, length: number, turns: unknown[]): ThreadModel {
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
export function liveSession(): NonNullable<ReturnType<typeof outlineSessionForTests>> {
  const session = outlineSessionForTests(REF);
  if (session === undefined) throw new Error("missing outline session");
  return session;
}

export class RecordingPort extends MemoryTranscriptCachePort {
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

export class GapOncePort extends RecordingPort {
  gapNext = false;
  override async putOutline(write: OutlineCacheWrite) {
    if (this.gapNext && write.mode === "delta") {
      this.gapNext = false;
      return "predecessor-gap" as const;
    }
    return super.putOutline(write);
  }
}

export class AbortOncePort extends RecordingPort {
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

export class GatedWritePort extends RecordingPort {
  override async putOutline(write: OutlineCacheWrite) {
    if (write.mode === "delta") await this.awaitGate();
    return super.putOutline(write);
  }
}

export class ClearOnFencePort extends MemoryTranscriptCachePort {
  override async readFence(hubScope: string, refs: readonly string[]) {
    await super.clear(hubScope);
    return super.readFence(hubScope, refs);
  }
}

export class FailingLookupPort extends MemoryTranscriptCachePort {
  override async getSessionByRef(_hubScope: string, _ref: string): Promise<never> {
    throw new Error("storage unavailable");
  }
}

export class FailingArchivePort extends MemoryTranscriptCachePort {
  override async setSessionArchived(): Promise<void> {
    throw new Error("storage unavailable");
  }
}

// Holds the next cached-outline lookup open until the test releases it, so a
// second ensureThread claim can supersede the first while it is still looking
// up the durable row.
export class GatedOpenPort extends AbortOncePort {
  override async getSessionByRef(hubScope: string, ref: string) {
    await this.awaitGate();
    return super.getSessionByRef(hubScope, ref);
  }
}

export interface OutlineTestEnv {
  ref: string;
  threadId: string;
  port: RecordingPort;
}

export function resetOutlineTestEnv(): OutlineTestEnv {
  refSequence += 1;
  REF = `local:outline-session-${refSequence}`;
  THREAD_ID = `thr_${REF}`;
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  resetOutlineTranscriptSyncForTests();
  const port = new RecordingPort();
  setTranscriptCachePortForTests(port);
  return { ref: REF, threadId: THREAD_ID, port };
}

export function teardownOutlineTestEnv(): void {
  resetThreadsStoreForTests();
  resetConnectionStoreForTests();
}

const OUTLINE_CLIENT = {
  initializeResult: { features: { historyOutlineV1: true } },
  threadHistoryItemsFetch: async () => ({ items: [] }),
};

export function featureClient(): never {
  return OUTLINE_CLIENT as never;
}

export function outlineRow(entry: number, version = 1) {
  return itemFixture({ id: `row_${entry}`, turnId: "turn", position: { entry, item: 0 }, version });
}

export function versionedRow(entry: number, version = 1) {
  return { ...outlineRow(entry, version), text: `${entry}:${version}` };
}

export function savedPage(rows: ThreadItem[], end: number) {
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

export type HiddenRows = { from: number; to: number; failedTurnEnd?: number };

export async function seedLocalPages(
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

// Exercise eviction past two full pages without thousands of emulator cursor steps.
export async function openPagedReader(count: number, matches: number[] = []) {
  const keys = await seedLocalPages(count, false, new IDBFactory(), matches);
  await previewCachedThread(REF);
  liveSession().readerPageSize = 50;
  return keys;
}

export async function abortSettingsClear(whilePending?: () => void) {
  let aborted = false;
  const put = IDBObjectStore.prototype.put;
  const spy = vi.spyOn(IDBObjectStore.prototype, "put").mockImplementation(function (this: IDBObjectStore, value, key) {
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

export async function mountPagingReader(pageSize: number, hidden?: HiddenRows, viewportHeight = 350) {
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

export function previewResponse(answer: string, newer: ThreadItem) {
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

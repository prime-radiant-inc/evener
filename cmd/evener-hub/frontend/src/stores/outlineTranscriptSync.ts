import type {
  AppwireClientLike,
  CachedItemBody,
  CachedOutlineItem,
  CachedSessionHeader,
  CachedSessionMeta,
  CachedSessionOutline,
  CachedSessionRecord,
  CachedTurnScalars,
  CacheFence,
  CacheSourceAuthority,
  CacheWriteOutcome,
  HistoryState,
  ItemModel,
  OutlineCacheWrite,
  OverlayItem,
  SnapshotIdentity,
  ThreadItemPosition,
  ThreadModel,
  ThreadReadResponse,
  ThreadTurnsListResponse,
  Turn,
  TurnModel,
} from "@evener/appwire-client";
import {
  comparePositions,
  historyFallback,
  itemIsIdentityOnly,
  itemTextPresence,
  readDisposition,
  threadModelFromCache,
  wireItemToModel,
  withDisplay,
} from "@evener/appwire-client";
import { hasIPhoneSQLiteCache } from "../shell/iPhoneHost";
import { BODY_HYDRATOR_MAX_BATCH, BodyHydrator, normalizeItemToOutline } from "./bodyHydrator";
import {
  type EntryRetainedBody,
  type EntryWriteAdmission,
  type EntryWriteAdmissionSnapshot,
  outlineWriteAdmission,
  resetOutlineWriteAdmissionForTests,
} from "./entryWriteAdmission";
import { IndexedDBTranscriptCachePort } from "./indexedDBTranscriptCache";
import { IOSQLiteTranscriptCachePort } from "./iosSQLiteTranscriptCache";
import { SESSION_CACHE_DATABASE_NAME } from "./sessionCacheSchema";
import {
  TRANSCRIPT_CACHE_LOOKUP_DEADLINE_MS,
  type TranscriptCachePort,
  transcriptCacheKey,
} from "./transcriptCachePort";

/** The outline page size an outline-capable peer serves. */
export const OUTLINE_ITEM_LIMIT = 1000;
/** Live frames coalesce into one cache write per window. */
export const OUTLINE_LIVE_WRITE_DEBOUNCE_MS = 250;
/** The lookup a first paint may spend before the network read owns the open. */
export const OUTLINE_OPEN_LOOKUP_MS = TRANSCRIPT_CACHE_LOOKUP_DEADLINE_MS;

const encoder = new TextEncoder();

/**
 * Discards a superseded IndexedDB transcript cache when the native store takes
 * over. The cache is derived, and the old database would otherwise keep the
 * previous release's transcript copies on the device with no reader.
 */
function discardLegacyIndexedDBTranscriptCache(): void {
  const indexedDB = globalThis.indexedDB;
  if (indexedDB === undefined) return;
  try {
    indexedDB.deleteDatabase(SESSION_CACHE_DATABASE_NAME);
  } catch {
    // A cache cleanup failure must not stop the native store from loading.
  }
}

/** The native bridge on an iPhone host, IndexedDB on every other client. */
function defaultTranscriptCachePort(): TranscriptCachePort {
  if (!hasIPhoneSQLiteCache()) return new IndexedDBTranscriptCachePort();
  discardLegacyIndexedDBTranscriptCache();
  return new IOSQLiteTranscriptCachePort();
}

let portInstance: TranscriptCachePort | undefined;

/** The one cache port this tab writes through. */
export function currentTranscriptCachePort(): TranscriptCachePort {
  portInstance ??= defaultTranscriptCachePort();
  return portInstance;
}

/** Returns the active cache port, or undefined when durable storage is unavailable. */
function tryCurrentTranscriptCachePort(): TranscriptCachePort | undefined {
  try {
    return currentTranscriptCachePort();
  } catch {
    return undefined;
  }
}

/** True when durable transcript cache storage is available in this runtime. */
export function hasTranscriptCachePort(): boolean {
  return tryCurrentTranscriptCachePort() !== undefined;
}

/** Test-only: install a port directly, or undefined to restore the factory. */
export function setTranscriptCachePortForTests(port: TranscriptCachePort | undefined): void {
  portInstance?.close();
  portInstance = port;
}

/** The hub scope a browser tab uses for its own hub. */
export function transcriptCacheHubScope(): string {
  const origin = globalThis.location?.origin;
  return origin === undefined || origin === "" ? "evener" : origin;
}

/** True when the connected peer serves outline reads and item fetches. */
export function outlineProtocolEnabled(client: Pick<AppwireClientLike, "initializeResult"> | undefined): boolean {
  return client?.initializeResult?.features?.historyOutlineV1 === true;
}

/**
 * A cache key that is stable across tabs for one ref and incarnation. The ref
 * already names the hub, so the hub scope is enough of a host identity.
 */
export function outlineCacheKey(hubScope: string, ref: string, incarnation: string): string {
  return transcriptCacheKey(hubScope, hubScope, ref, incarnation);
}

export interface OutlineReadParams {
  readonly ref: string;
  readonly includeTurns: boolean;
  readonly itemsView: "outline";
  readonly itemLimit: number;
  readonly requestGeneration?: number;
  readonly heldSnapshot?: SnapshotIdentity;
}

/** The wire params an outline-capable read sends. */
export function outlineReadParams(
  ref: string,
  includeTurns: boolean,
  requestGeneration: number | undefined,
  heldSnapshot: SnapshotIdentity | undefined,
): OutlineReadParams {
  return {
    ref,
    includeTurns,
    itemsView: "outline",
    itemLimit: OUTLINE_ITEM_LIMIT,
    ...(requestGeneration !== undefined ? { requestGeneration } : {}),
    ...(heldSnapshot !== undefined ? { heldSnapshot } : {}),
  };
}

function withTimeout<T>(work: Promise<T>, ms: number, fallback: T): Promise<T> {
  return new Promise<T>((resolve) => {
    let settled = false;
    const timer = setTimeout(() => {
      if (settled) return;
      settled = true;
      resolve(fallback);
    }, ms);
    work.then(
      (value) => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        resolve(value);
      },
      () => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        resolve(fallback);
      },
    );
  });
}

function fencesEqual(left: CacheFence, right: CacheFence): boolean {
  if (left.clearEpoch !== right.clearEpoch) return false;
  const leftKeys = Object.keys(left.refGenerations);
  const rightKeys = Object.keys(right.refGenerations);
  if (leftKeys.length !== rightKeys.length) return false;
  return leftKeys.every((ref) => left.refGenerations[ref] === right.refGenerations[ref]);
}

function earliestPosition(items: readonly ItemModel[]): ThreadItemPosition | undefined {
  let oldest: ThreadItemPosition | undefined;
  for (const item of items) {
    if (item.position === undefined) continue;
    if (oldest === undefined || comparePositions(item.position, oldest) < 0) oldest = item.position;
  }
  return oldest;
}

/** True when both overlays name the same slots with the same live items. */
function overlaysEqual(
  left: Record<string, OverlayItem> | undefined,
  right: Record<string, OverlayItem> | undefined,
): boolean {
  const a = left ?? {};
  const b = right ?? {};
  const keys = Object.keys(a);
  if (keys.length !== Object.keys(b).length) return false;
  return keys.every((key) => a[key] === b[key]);
}

function latestPosition(items: readonly ItemModel[]): ThreadItemPosition | undefined {
  let newest: ThreadItemPosition | undefined;
  for (const item of items) {
    if (item.position === undefined) continue;
    if (newest === undefined || comparePositions(item.position, newest) > 0) newest = item.position;
  }
  return newest;
}

function cachedModel(session: CachedSessionOutline, now: number): ThreadModel {
  const { meta } = session;
  const header = meta.cachedHeader;
  if (header === undefined) throw new Error("cached outline carries no display header");
  const itemsByTurn = new Map<string, ItemModel[]>();
  for (const row of session.items) {
    // The durable row keeps position and version beside the item payload; the
    // display model reads both off the item.
    // The codec's enumerable marker fields survive the row's storage round
    // trip; threadModelFromCache decodes them back into the private symbols.
    // Without the row fields a restored empty body reads as authoritative and
    // blocks the page that later brings its text.
    const item = {
      ...row.item,
      transcriptKey: row.transcriptKey,
      position: { ...row.position },
      version: row.version,
      ...(row.textOmitted === true ? { textOmitted: true } : {}),
      ...(row.identityOnly === true ? { identityOnly: true } : {}),
    } as ItemModel & { textOmitted?: true; identityOnly?: true };
    const items = itemsByTurn.get(row.item.turnId);
    if (items === undefined) itemsByTurn.set(row.item.turnId, [item]);
    else items.push(item);
  }
  for (const items of itemsByTurn.values()) {
    items.sort((left, right) =>
      left.position === undefined || right.position === undefined ? 0 : comparePositions(left.position, right.position),
    );
  }
  const turns = session.turns.map((turn) => ({
    id: turn.turnId,
    ...(turn.version === undefined ? {} : { version: turn.version }),
    ...turn.metadata,
    items: itemsByTurn.get(turn.turnId) ?? [],
  }));
  turns.sort((left, right) => {
    const oldest = (items: ItemModel[]) => items.find((item) => item.position !== undefined)?.position;
    const leftOldest = oldest(left.items);
    const rightOldest = oldest(right.items);
    return leftOldest === undefined || rightOldest === undefined ? 0 : comparePositions(leftOldest, rightOldest);
  });
  const record: CachedSessionRecord = {
    ref: header.ref,
    threadId: header.threadId,
    name: header.name,
    modelProvider: header.modelProvider,
    model: header.model,
    ...(header.imageSessionId === undefined ? {} : { imageSessionId: header.imageSessionId }),
    ...(header.olderCursor === undefined ? {} : { olderCursor: header.olderCursor }),
    savedAt: header.savedAt,
    history: {
      bootGeneration: meta.bootGeneration,
      epoch: meta.epoch,
      incarnation: meta.incarnation,
      length: meta.snapshotLength,
      appliedGeneration: 0,
      issuedGeneration: 0,
      turns,
    },
  };
  const model = threadModelFromCache(record, now, header.overlay ?? {});
  // A complete cached outline holds every recorded turn, so its older frontier
  // is exhausted rather than unknown; an incomplete cached outline records its
  // persisted continuation cursor as the frontier provenance so a confirming
  // delta keeps paging beyond the oldest stored row.
  if (meta.outlineComplete) {
    model.olderCursor = undefined;
    model.olderFrontier = "none";
  } else if (model.olderCursor !== undefined) {
    model.olderFrontier = model.olderCursor;
  }
  if (model.history !== undefined) {
    model.history = {
      ...model.history,
      outlineComplete: meta.outlineComplete,
      ...(meta.oldestOutlinePosition === undefined ? {} : { oldestOutlinePosition: meta.oldestOutlinePosition }),
    };
  }
  return model;
}

interface PendingLive {
  items: Map<string, ItemModel>;
  turns: Map<string, CachedTurnScalars>;
  authority: CacheSourceAuthority;
  timer: ReturnType<typeof setTimeout> | undefined;
  /** The display header (including the overlay) changed since the last write. */
  headerDirty: boolean;
  /** Live bodies charged to the shared admission for the next cache write. */
  retained: Array<{ readonly body: EntryRetainedBody; readonly item: ItemModel }>;
  /** A refused retention publishes the outline at once and skips body writes. */
  bodyWriteRefused: boolean;
}

export interface OutlineSession {
  readonly client: AppwireClientLike | undefined;
  readonly ref: string;
  readonly hubScope: string;
  readonly cacheKey: string;
  incarnation: string;
  requestedRefs: readonly string[];
  threadId: string | undefined;
  fence: CacheFence;
  held: SnapshotIdentity;
  authority: CacheSourceAuthority;
  cacheWritten: boolean;
  cacheSnapshotLength: number;
  /** The authority of the last committed write; the source for header-only writes. */
  storedAuthority: CacheSourceAuthority;
  outlineComplete: boolean;
  oldest: ThreadItemPosition | undefined;
  /**
   * The cursor the next older outline chunk pages from. A prefetched page
   * moves this past the rows it stored, so the next midpoint crossing asks
   * for the chunk above it instead of refetching the same page.
   */
  olderCursor: string | undefined;
  /** The display scalars and overlay the next write commits. */
  header: CachedSessionHeader | undefined;
  hydrator: BodyHydrator;
  admission: EntryWriteAdmission;
  admissionOwner: object;
  /** Older pages a prefetch already read, keyed by the cursor they answered. */
  prefetchedOlder: Map<string, ThreadTurnsListResponse>;
  pending: PendingLive;
  paused: boolean;
}

const sessions = new Map<string, OutlineSession>();
const inFlightWrites = new Set<Promise<unknown>>();
const refWriteChains = new Map<string, Promise<unknown>>();
// A session adopted without a cache lookup has no fence to write under; an
// epoch no store can hold makes every write attempt a refusal, so the session
// serves the hydrator and the display only.
const NO_CACHE_FENCE: CacheFence = { clearEpoch: -1, refGenerations: {} };
/** The newest chunk the reader crossed the midpoint for, per ref. */
const olderPrefetchFor = new Map<string, string>();
// A ref whose serving peer refused an outline view keeps to the legacy full
// window for this page's connection, cache and paging included.
const outlineFallbackRefs = new Set<string>();

/** Records that a ref's serving peer cannot answer outline views. */
export function noteOutlineUnsupported(ref: string): void {
  outlineFallbackRefs.add(ref);
  const session = sessions.get(ref);
  if (session === undefined) return;
  clearPendingLive(session);
  session.hydrator.close();
  sessions.delete(ref);
  olderPrefetchFor.delete(ref);
}

/** Whether this page has learned the ref's peer needs full-view reads. */
export function outlineReadsDisabled(ref: string): boolean {
  return outlineFallbackRefs.has(ref);
}

function trackWrite<T>(work: Promise<T>): Promise<T> {
  inFlightWrites.add(work);
  void work.then(
    () => inFlightWrites.delete(work),
    () => inFlightWrites.delete(work),
  );
  return work;
}

function serializeRefWrite<T>(ref: string, work: () => Promise<T>): Promise<T> {
  const prev = refWriteChains.get(ref) ?? Promise.resolve();
  const next = prev.then(work, work);
  const tail = next.then(
    () => {
      if (refWriteChains.get(ref) === tail) refWriteChains.delete(ref);
    },
    () => {
      if (refWriteChains.get(ref) === tail) refWriteChains.delete(ref);
    },
  );
  refWriteChains.set(ref, tail);
  return trackWrite(next);
}

/**
 * Waits for every cache write this module started, optionally bounded by a
 * deadline so a stalled IndexedDB transaction never wedges a pane open.
 */
export async function settleOutlineWrites(timeoutMs?: number): Promise<void> {
  const drain = async (): Promise<void> => {
    while (inFlightWrites.size > 0) {
      await Promise.allSettled([...inFlightWrites]);
    }
  };
  if (timeoutMs === undefined) {
    await drain();
    return;
  }
  await withTimeout(drain(), timeoutMs, undefined);
}

/** Test-only alias for {@link settleOutlineWrites}. */
export function settleOutlineWritesForTests(): Promise<void> {
  return settleOutlineWrites();
}

let suppressionReader: (ref: string) => boolean = () => false;
let repairRequester: ((client: AppwireClientLike, ref: string) => void) | undefined;
let archivedReader: (ref: string) => boolean | undefined = () => undefined;

function sharedAdmission(): EntryWriteAdmission {
  return outlineWriteAdmission();
}

/** Test-only: the retained-bytes snapshot the browser guard inspects. */
export function getOutlineAdmissionSnapshotForTests(): EntryWriteAdmissionSnapshot {
  return outlineWriteAdmission().snapshotForTesting();
}

/** Install the store's clear-suppression predicate. */
export function setOutlineWriteSuppressionReader(reader: (ref: string) => boolean): void {
  suppressionReader = reader;
}

/** Install the navigation store's archive decision reader. */
export function setOutlineArchivedReader(reader: (ref: string) => boolean | undefined): void {
  archivedReader = reader;
}

/** Install the store's authoritative repair-read requester. */
export function setOutlineRepairRequester(requester: (client: AppwireClientLike, ref: string) => void): void {
  repairRequester = requester;
}

export interface OutlineOpen {
  readonly fence: CacheFence;
  readonly heldSnapshot?: SnapshotIdentity;
  readonly model?: ThreadModel;
  readonly session?: OutlineSession;
  /** The row the fence came from, so a caller may write against it without adopting it. */
  readonly cached?: CachedSessionOutline;
}

/**
 * Reads the cached outline a first paint may use. When a live client is
 * supplied, gates on the peer's outline protocol feature; when omitted
 * (pre-ready preview), opens an offline session whose hydrator serves cached
 * bodies locally and upgrades cleanly once an outline-capable client connects.
 * The fence is captured with the rows and re-read before the rows are returned,
 * so a Clear or a deletion that committed during the lookup discards the open
 * instead of painting rows the cache no longer authorizes. A stalled lookup
 * yields no open and lets the network read proceed.
 */
export async function openCachedOutline(
  client: AppwireClientLike | undefined,
  ref: string,
  options: { now?: number; readerOpened?: boolean; stillValid?: () => boolean; threadId?: string } = {},
): Promise<OutlineOpen | undefined> {
  if (client !== undefined && !outlineProtocolEnabled(client)) return undefined;
  if (outlineReadsDisabled(ref)) return undefined;
  const port = tryCurrentTranscriptCachePort();
  if (port === undefined) return undefined;
  const hubScope = transcriptCacheHubScope();
  const captured = await withTimeout(
    port.getSessionByRef(hubScope, ref).catch(() => undefined),
    OUTLINE_OPEN_LOOKUP_MS,
    undefined as { fence: CacheFence; session?: CachedSessionOutline } | undefined,
  );
  if (captured === undefined) return undefined;
  const liveFence = await withTimeout(
    port.readFence(hubScope, [ref]).catch(() => undefined),
    OUTLINE_OPEN_LOOKUP_MS,
    undefined as CacheFence | undefined,
  );
  if (liveFence === undefined || !fencesEqual(captured.fence, liveFence)) return undefined;
  // A caller that lost its claim still learns the fence the rows were read
  // under, so a later authoritative read can replace the row; it must not
  // install a session or a model for rows the caller already retired.
  if (options.stillValid?.() === false) return { fence: captured.fence, cached: captured.session };
  const cached = captured.session;
  if (cached === undefined || cached.meta.cachedHeader === undefined) return { fence: captured.fence };
  const authority = authorityFromMeta(cached.meta);
  const session = ensureSession({
    client,
    ref,
    fence: captured.fence,
    authority,
    cacheKey: cached.meta.cacheKey,
    requestedRefs: cached.meta.requestedRefs,
    threadId: options.threadId ?? cached.meta.cachedHeader.threadId,
    cacheWritten: true,
    cacheSnapshotLength: cached.meta.snapshotLength,
    header: cached.meta.cachedHeader,
    outlineComplete: cached.meta.outlineComplete,
    ...(cached.meta.oldestOutlinePosition === undefined ? {} : { oldest: cached.meta.oldestOutlinePosition }),
  });
  session.authority = authority;
  session.held = { incarnation: cached.meta.incarnation, length: cached.meta.snapshotLength };
  const model = cachedModel(cached, options.now ?? Date.now());
  session.oldest = earliestPosition(model.history?.turns.flatMap((turn) => turn.items) ?? []);
  return {
    fence: captured.fence,
    heldSnapshot: { incarnation: cached.meta.incarnation, length: cached.meta.snapshotLength },
    model,
    session,
  };
}

function authorityOf(response: {
  snapshot?: SnapshotIdentity;
  bootGeneration?: string;
  epoch?: number;
}): CacheSourceAuthority | undefined {
  const snapshot = response.snapshot;
  if (snapshot?.incarnation === undefined) return undefined;
  return {
    bootGeneration: response.bootGeneration ?? "",
    epoch: response.epoch ?? 0,
    incarnation: snapshot.incarnation,
    snapshotLength: snapshot.length,
  };
}

function authorityFromMeta(meta: CachedSessionMeta): CacheSourceAuthority {
  return {
    bootGeneration: meta.bootGeneration,
    epoch: meta.epoch,
    incarnation: meta.incarnation,
    snapshotLength: meta.snapshotLength,
  };
}

/** The outline row for one positioned, complete item. */
function outlineRowOf(item: ItemModel): CachedOutlineItem | undefined {
  if (item.position === undefined || item.transcriptKey === undefined) return undefined;
  if (item.ephemeralFlush === true) return undefined;
  // A placeholder carries no body to persist; writing it would poison the
  // durable row with data no later page can distinguish from a real outline.
  if (itemIsIdentityOnly(item)) return undefined;
  const textOmitted = itemTextPresence(item) === "omitted";
  return {
    transcriptKey: item.transcriptKey,
    position: item.position,
    version: item.version ?? 0,
    ...(textOmitted ? { textOmitted: true } : {}),
    item: normalizeItemToOutline(item),
  };
}

/** True when a model's history still holds background-pruned identity-only placeholders. */
export function hasIdentityOnlyRows(model: ThreadModel | undefined): boolean {
  return model?.history?.turns.some((turn) => turn.items.some((item) => itemIsIdentityOnly(item))) === true;
}

function outlineItemsOfModel(model: ThreadModel): CachedOutlineItem[] {
  const rows: CachedOutlineItem[] = [];
  for (const turn of model.history?.turns ?? []) {
    for (const item of turn.items) {
      const row = outlineRowOf(item);
      if (row !== undefined) rows.push(row);
    }
  }
  return rows;
}

function turnScalarOf(turn: TurnModel): CachedTurnScalars {
  const { id: _id, items: _items, ...metadata } = turn;
  return {
    turnId: turn.id,
    ...(turn.version === undefined ? {} : { version: turn.version }),
    metadata,
  };
}

function wireTurnScalarOf(turn: Turn): CachedTurnScalars {
  const { id: _id, items: _items, ...metadata } = turn;
  return {
    turnId: turn.id,
    ...(turn.version === undefined ? {} : { version: turn.version }),
    metadata: metadata as CachedTurnScalars["metadata"],
  };
}

function displayHeader(model: ThreadModel, ref: string, now: number): NonNullable<CachedSessionMeta["cachedHeader"]> {
  return {
    ref,
    threadId: model.threadId,
    name: model.name,
    modelProvider: model.modelProvider,
    model: model.model,
    ...(model.imageSessionId === undefined ? {} : { imageSessionId: model.imageSessionId }),
    ...(model.olderCursor === undefined ? {} : { olderCursor: model.olderCursor }),
    ...(model.overlay === undefined || Object.keys(model.overlay).length === 0 ? {} : { overlay: model.overlay }),
    savedAt: now,
  };
}

function headerForSession(
  session: OutlineSession,
  model: ThreadModel,
  now: number,
): NonNullable<CachedSessionMeta["cachedHeader"]> {
  const base = displayHeader(model, session.ref, now);
  if (session.outlineComplete) {
    const { olderCursor: _dropped, ...rest } = base;
    return rest;
  }
  const cursor = session.olderCursor ?? base.olderCursor;
  return cursor === undefined ? base : { ...base, olderCursor: cursor };
}

function metaFor(
  session: OutlineSession,
  authority: CacheSourceAuthority,
  outlineComplete: boolean,
  oldest: ThreadItemPosition | undefined,
  header: CachedSessionMeta["cachedHeader"] = session.header,
): CachedSessionMeta {
  const archived = archivedReader(session.ref);
  return {
    cacheKey: session.cacheKey,
    hubScope: session.hubScope,
    hostId: session.hubScope,
    sessionId: session.ref,
    requestedRefs: session.requestedRefs,
    resolvedIdentity: {
      hubScope: session.hubScope,
      hostId: session.hubScope,
      sessionId: session.ref,
      incarnation: authority.incarnation,
    },
    incarnation: authority.incarnation,
    bootGeneration: authority.bootGeneration,
    epoch: authority.epoch,
    snapshotLength: authority.snapshotLength,
    outlineComplete,
    ...(oldest === undefined ? {} : { oldestOutlinePosition: oldest }),
    ...(header === undefined ? {} : { cachedHeader: header }),
    savedAt: Date.now(),
    accessedAt: Date.now(),
    ...(archived === undefined ? {} : { archived }),
    outlineBytes: 0,
    bodyBytes: 0,
  };
}

async function putOutlineSafely(write: OutlineCacheWrite): Promise<CacheWriteOutcome> {
  const port = tryCurrentTranscriptCachePort();
  if (port === undefined) return "skipped";
  try {
    return await port.putOutline(write);
  } catch {
    return "skipped";
  }
}

async function readOutlineFenceNow(ref: string): Promise<CacheFence | undefined> {
  const port = tryCurrentTranscriptCachePort();
  if (port === undefined) return undefined;
  return withTimeout(
    port.readFence(transcriptCacheHubScope(), [ref]).catch(() => undefined),
    OUTLINE_OPEN_LOOKUP_MS,
    undefined as CacheFence | undefined,
  );
}

function ensureSession(input: {
  client: AppwireClientLike | undefined;
  ref: string;
  fence?: CacheFence;
  authority: CacheSourceAuthority;
  cacheKey?: string;
  requestedRefs?: readonly string[];
  threadId?: string;
  cacheWritten?: boolean;
  cacheSnapshotLength?: number;
  outlineComplete?: boolean;
  oldest?: ThreadItemPosition;
  header?: CachedSessionHeader;
}): OutlineSession {
  const current = sessions.get(input.ref);
  if (
    current !== undefined &&
    (input.client === undefined || current.client === input.client) &&
    current.incarnation === input.authority.incarnation &&
    (input.cacheKey === undefined || current.cacheKey === input.cacheKey)
  ) {
    if (input.fence !== undefined) current.fence = input.fence;
    current.authority = input.authority;
    current.held = { incarnation: input.authority.incarnation, length: input.authority.snapshotLength };
    current.cacheWritten = input.cacheWritten ?? current.cacheWritten;
    current.cacheSnapshotLength = input.cacheSnapshotLength ?? current.cacheSnapshotLength;
    current.outlineComplete = input.outlineComplete ?? current.outlineComplete;
    current.oldest = input.oldest ?? current.oldest;
    current.header = input.header ?? current.header;
    return current;
  }
  if (current !== undefined) clearPendingLive(current);
  current?.hydrator.close();
  const hubScope = transcriptCacheHubScope();
  const cacheKey = input.cacheKey ?? outlineCacheKey(hubScope, input.ref, input.authority.incarnation);
  const admissionOwner = {};
  const hydrator = new BodyHydrator({
    client: input.client,
    incarnation: input.authority.incarnation,
    threadId: input.threadId,
    ref: input.ref,
    port: tryCurrentTranscriptCachePort(),
    hubScope,
    cacheKey,
    requestedRefs: input.requestedRefs ?? [input.ref],
    admission: sharedAdmission(),
    admissionOwner,
  });
  const session: OutlineSession = {
    client: input.client,
    ref: input.ref,
    hubScope,
    cacheKey,
    incarnation: input.authority.incarnation,
    requestedRefs: input.requestedRefs ?? [input.ref],
    threadId: input.threadId,
    fence: input.fence ?? NO_CACHE_FENCE,
    held: { incarnation: input.authority.incarnation, length: input.authority.snapshotLength },
    authority: input.authority,
    cacheWritten: input.cacheWritten ?? false,
    cacheSnapshotLength: input.cacheSnapshotLength ?? 0,
    storedAuthority: input.authority,
    outlineComplete: input.outlineComplete ?? true,
    oldest: input.oldest,
    olderCursor: input.header?.olderCursor,
    header: input.header,
    hydrator,
    admission: sharedAdmission(),
    admissionOwner,
    prefetchedOlder: new Map(),
    pending: {
      items: new Map(),
      turns: new Map(),
      authority: input.authority,
      timer: undefined,
      headerDirty: false,
      retained: [],
      bodyWriteRefused: false,
    },
    paused: false,
  };
  sessions.set(input.ref, session);
  return session;
}

/** The hydrator a session's panes render with, if one has been opened. */
export function outlineHydratorFor(ref: string): BodyHydrator | undefined {
  return sessions.get(ref)?.hydrator;
}

/** Test-only: the live session record for a ref. */
export function outlineSessionForTests(ref: string): OutlineSession | undefined {
  return sessions.get(ref);
}

/**
 * Retires a ref's in-memory outline session once its last owner lets go. Any
 * queued live write finishes through the tracked writer so a quick reopen sees
 * the committed durable outline while resident bodies are released.
 */
export function closeOutlineSession(ref: string): void {
  const session = sessions.get(ref);
  if (session === undefined) return;
  sessions.delete(ref);
  olderPrefetchFor.delete(ref);
  session.prefetchedOlder.clear();
  void flushLiveWrite(session).catch(() => {
    // The durable row keeps the last committed outline either way.
  });
  session.hydrator.close();
}

/**
 * Reclaims evictable resident bodies when a session drops to background-only
 * ownership, flushing any debounced live write first so pinned write bodies
 * settle cleanly while the shared hydrator stays open.
 */
export function reclaimOutlineBodiesForBackground(ref: string): void {
  const session = sessions.get(ref);
  if (session === undefined) return;
  if (session.pending.timer !== undefined) {
    void flushLiveWrite(session).catch(() => {
      // The durable row keeps the last committed outline either way.
    });
  }
  session.hydrator.evictUnpinned();
}

/** Takes a prefetched older page for this cursor when one is already held. */
export function takePrefetchedOlderPage(ref: string, cursor: string): ThreadTurnsListResponse | undefined {
  const pages = sessions.get(ref)?.prefetchedOlder;
  if (pages === undefined) return undefined;
  const page = pages.get(cursor);
  if (page === undefined) return undefined;
  pages.delete(cursor);
  return page;
}

/** Whether a v5 outline session (a cache-backed display) exists for the ref. */
export function hasOutlineSession(ref: string): boolean {
  return sessions.has(ref);
}

/** Whether durable outline writes for this ref are paused pending cache repair. */
export function outlineSessionPaused(ref: string): boolean {
  return sessions.get(ref)?.paused === true;
}

function releaseLivePins(session: OutlineSession, items: Iterable<ItemModel>): void {
  for (const item of items) {
    if (item.transcriptKey !== undefined) session.hydrator.unpin("liveWrite", item.transcriptKey);
  }
}

function releasePendingBodies(session: OutlineSession): void {
  const retained = session.pending.retained;
  session.pending.retained = [];
  if (retained.length === 0) return;
  releaseLivePins(
    session,
    retained.map((entry) => entry.item),
  );
  session.admission.release(
    retained.map((entry) => entry.body),
    session.admissionOwner,
  );
}

function clearPendingLive(session: OutlineSession): void {
  const pending = session.pending;
  if (pending.timer !== undefined) {
    clearTimeout(pending.timer);
    pending.timer = undefined;
  }
  releasePendingBodies(session);
  pending.items.clear();
  pending.turns.clear();
  pending.headerDirty = false;
  pending.bodyWriteRefused = false;
}

function bodyBytes(item: ItemModel): number {
  return encoder.encode(JSON.stringify(item)).byteLength;
}

/**
 * Charges the queued live bodies to the shared admission before the debounce
 * schedules a write, pinning only admitted entries so overflow or refused
 * bodies remain subject to ordinary hydrator eviction.
 */
function retainLiveBodies(session: OutlineSession, items: readonly ItemModel[]): void {
  const pending = session.pending;
  if (pending.bodyWriteRefused) return;
  const fresh: Array<{ body: EntryRetainedBody; item: ItemModel }> = [];
  for (const item of items) {
    if (item.transcriptKey === undefined) continue;
    const prior = pending.retained.findIndex((entry) => entry.item.transcriptKey === item.transcriptKey);
    if (prior >= 0) {
      const [replaced] = pending.retained.splice(prior, 1);
      if (replaced !== undefined) {
        releaseLivePins(session, [replaced.item]);
        session.admission.release([replaced.body], session.admissionOwner);
      }
    }
    if (pending.retained.length + fresh.length >= BODY_HYDRATOR_MAX_BATCH) continue;
    fresh.push({ body: { key: item as object, bytes: bodyBytes(item) }, item });
  }
  if (fresh.length === 0) return;
  if (
    !session.admission.retain(
      fresh.map((entry) => entry.body),
      session.admissionOwner,
      "background",
    )
  ) {
    pending.bodyWriteRefused = true;
    releaseLivePins(
      session,
      pending.retained.map((entry) => entry.item),
    );
    void flushLiveWrite(session);
    return;
  }
  pending.retained.push(...fresh);
  session.hydrator.remember(
    fresh.map((entry) => entry.item),
    { pin: "liveWrite" },
  );
}

function scheduleLiveWrite(session: OutlineSession): void {
  if (session.pending.timer !== undefined) return;
  session.pending.timer = setTimeout(() => {
    session.pending.timer = undefined;
    void flushLiveWrite(session);
  }, OUTLINE_LIVE_WRITE_DEBOUNCE_MS);
}

function pauseOutlineSession(
  session: OutlineSession,
  client: AppwireClientLike | undefined,
  outcome: CacheWriteOutcome,
): void {
  const newlyPaused = !session.paused;
  session.paused = true;
  if (
    !newlyPaused ||
    client === undefined ||
    outcome === "stale-fence" ||
    sessions.get(session.ref) !== session ||
    suppressionReader(session.ref)
  ) {
    return;
  }
  repairRequester?.(client, session.ref);
}

/**
 * Writes one coalesced live batch, or drops it when writes are suppressed. A
 * predecessor gap suspends later live writes until an authoritative read
 * repairs the cache, while live frames keep publishing in memory.
 */
export function flushLiveWrite(session: OutlineSession): Promise<CacheWriteOutcome> {
  const pending = session.pending;
  const retained = pending.retained;
  pending.retained = [];
  const items = [...pending.items.values()];
  const turns = [...pending.turns.values()];
  const headerDirty = pending.headerDirty;
  const bodyWriteRefused = pending.bodyWriteRefused;
  const pendingAuthority = { ...pending.authority };
  // Detach this batch at queue entry so a waiting flush never scoops up rows or
  // watermarks arriving after an intervening refresh read.
  clearPendingLive(session);
  return serializeRefWrite(session.ref, async (): Promise<CacheWriteOutcome> => {
    const releaseRetained = (): void => {
      if (retained.length === 0) return;
      releaseLivePins(
        session,
        retained.map((entry) => entry.item),
      );
      session.admission.release(
        retained.map((entry) => entry.body),
        session.admissionOwner,
      );
    };
    try {
      if (suppressionReader(session.ref) || !session.cacheWritten || session.paused) return "skipped";
      const headerOnly = items.length === 0 && turns.length === 0;
      if (headerOnly && !headerDirty) return "applied";
      if (!headerOnly) {
        if (pendingAuthority.incarnation !== session.incarnation) return "incarnation-mismatch";
        if (
          pendingAuthority.bootGeneration !== session.storedAuthority.bootGeneration ||
          pendingAuthority.epoch < session.storedAuthority.epoch ||
          (pendingAuthority.epoch === session.storedAuthority.epoch &&
            pendingAuthority.snapshotLength < session.cacheSnapshotLength)
        ) {
          return "source-authority";
        }
      }
      // A header-only write carries no rows, so it must not advance the stored
      // snapshot: the rows of a newer frame may still be in the debounce window.
      const authority = headerOnly ? session.storedAuthority : pendingAuthority;
      const write: OutlineCacheWrite = {
        hubScope: session.hubScope,
        cacheKey: session.cacheKey,
        mode: "delta",
        fence: session.fence,
        sourceAuthority: authority,
        baseSnapshotLength: headerOnly ? authority.snapshotLength : session.cacheSnapshotLength,
        meta: metaFor(session, authority, session.outlineComplete, session.oldest),
        items: items.flatMap((item) => {
          const row = outlineRowOf(item);
          return row === undefined ? [] : [row];
        }),
        turns,
      };
      const outcome = await putOutlineSafely(write);
      if (outcome === "applied") {
        if (!headerOnly) {
          session.cacheSnapshotLength = authority.snapshotLength;
          session.storedAuthority = { ...authority };
          session.held = { incarnation: authority.incarnation, length: authority.snapshotLength };
          if (items.length > 0 && !bodyWriteRefused) await putLiveBodies(session, retained);
        }
        return outcome;
      }
      // A failed row write already cleared its pending batch, so later batches
      // must not advance the durable snapshot past those missing rows.
      if (!headerOnly || outcome === "predecessor-gap") {
        pauseOutlineSession(session, session.client, outcome);
      }
      return outcome;
    } finally {
      releaseRetained();
    }
  });
}

async function putLiveBodies(
  session: OutlineSession,
  retained: ReadonlyArray<{ readonly body: EntryRetainedBody; readonly item: ItemModel }>,
): Promise<void> {
  const bodies: CachedItemBody[] = [];
  for (const { body, item } of retained) {
    if (item.transcriptKey === undefined) continue;
    bodies.push({
      transcriptKey: item.transcriptKey,
      version: item.version ?? 0,
      item,
      encodedBytes: body.bytes,
      accessedAt: Date.now(),
    });
  }
  if (bodies.length === 0) return;
  const port = tryCurrentTranscriptCachePort();
  if (port === undefined) return;
  await port.putBodies(session.hubScope, session.cacheKey, bodies, session.fence, session.requestedRefs);
}

/** The cache rows a delta response names. */
function deltaItemCount(response: ThreadReadResponse): number {
  let count = 0;
  for (const turn of response.thread.turns ?? []) count += (turn.items ?? []).length;
  for (const turn of response.changes?.turns ?? []) count += (turn.items ?? []).length;
  // The hub's outline delta carries changed items flat, outside a turn.
  count += response.changes?.items?.length ?? 0;
  return count;
}

/** True when a delta repeats no rows and only confirms the held snapshot. */
export function isEmptyDelta(response: ThreadReadResponse): boolean {
  return response.deltaOnly === true && deltaItemCount(response) === 0;
}

export interface OutlineCommit {
  readonly session: OutlineSession;
  readonly outcome: CacheWriteOutcome;
}

/**
 * Applies one accepted read to the cache: an empty delta confirms in place, a
 * non-empty delta merges from the committed outline, and a replaced or first
 * history writes a fresh outline. Saved-index fallbacks stay in memory and
 * never overwrite session metadata.
 */
export interface OutlineCommitInput {
  client: AppwireClientLike;
  ref: string;
  model: ThreadModel;
  response: ThreadReadResponse;
  fence?: CacheFence;
  /** Cache lookup started with the read; its row supplies the fence and the delta baseline. */
  pendingOpen?: Promise<OutlineOpen | undefined>;
  /** Reads a fresh fence when committing a qualifying post-Clear foreground open. */
  readFreshFence?: boolean;
  cachedKey?: string;
  requestedRefs?: readonly string[];
  stillValid?: () => boolean;
}

function sessionForCommit(
  input: OutlineCommitInput,
  authority: CacheSourceAuthority,
  fence: CacheFence | undefined,
): OutlineSession {
  const existing = sessions.get(input.ref);
  const sameIncarnation = existing !== undefined && existing.incarnation === authority.incarnation;
  const header =
    input.response.deltaOnly === true && sameIncarnation
      ? headerForSession(existing, input.model, Date.now())
      : displayHeader(input.model, input.ref, Date.now());
  if (sameIncarnation && existing.client === input.client) {
    existing.header = header;
    return existing;
  }
  const cachedKey = existing === undefined || sameIncarnation ? input.cachedKey : undefined;
  return ensureSession({
    client: input.client,
    ref: input.ref,
    fence,
    authority,
    ...(cachedKey === undefined ? {} : { cacheKey: cachedKey }),
    ...(input.requestedRefs === undefined ? {} : { requestedRefs: input.requestedRefs }),
    threadId: input.model.threadId,
    cacheWritten: cachedKey !== undefined ? true : sameIncarnation ? existing.cacheWritten : false,
    cacheSnapshotLength: sameIncarnation ? existing.cacheSnapshotLength : 0,
    ...(sameIncarnation
      ? { outlineComplete: existing.outlineComplete, oldest: existing.oldest }
      : input.response.deltaOnly !== true
        ? { outlineComplete: input.response.olderCursor === undefined }
        : {}),
    header,
  });
}

/** Applies one accepted read to the cache; the caller may fire and forget. */
export function commitOutlineRead(input: OutlineCommitInput): Promise<OutlineCommit | undefined> {
  if (!outlineProtocolEnabled(input.client)) return Promise.resolve(undefined);
  if (outlineReadsDisabled(input.ref)) return Promise.resolve(undefined);
  const authority = authorityOf(input.response);
  if (authority === undefined || historyFallback(input.response)) return Promise.resolve(undefined);
  if (hasIdentityOnlyRows(input.model)) return Promise.resolve(undefined);
  // Authorize synchronously before queuing behind an earlier write: the read
  // can publish and retire its pending hydration before its queue turn runs.
  if (input.stillValid?.() === false) return Promise.resolve(undefined);
  const authorizedSession = input.readFreshFence === true ? undefined : sessionForCommit(input, authority, input.fence);
  return serializeRefWrite(input.ref, () => commitOutlineReadNow(input, authority, authorizedSession));
}

async function commitOutlineReadNow(
  input: OutlineCommitInput,
  authority: CacheSourceAuthority,
  authorizedSession: OutlineSession | undefined,
): Promise<OutlineCommit | undefined> {
  if (outlineReadsDisabled(input.ref) || suppressionReader(input.ref)) return undefined;
  // The fence is read once, when the read attempt starts; a lookup still in
  // flight supplies it here without re-reading, so a Clear that landed in
  // between yields a stale fence and is rejected instead of being adopted.
  const deferredOpen =
    input.cachedKey === undefined && input.pendingOpen !== undefined ? await input.pendingOpen : undefined;
  const fence =
    input.fence ??
    deferredOpen?.fence ??
    (input.readFreshFence === true ? await readOutlineFenceNow(input.ref) : undefined);
  if (
    (deferredOpen !== undefined || input.readFreshFence === true) &&
    (input.stillValid?.() === false || suppressionReader(input.ref))
  ) {
    return undefined;
  }
  const session = authorizedSession ?? sessionForCommit(input, authority, fence);
  // A read that outran its lookup still writes against the row the lookup
  // found: the delta patch needs that row's baseline length and paging state,
  // and a row that exists may be patched even when this attempt's own replace
  // never landed.
  const disk = deferredOpen?.cached;
  if (disk !== undefined && !session.cacheWritten && disk.meta.incarnation === authority.incarnation) {
    session.cacheWritten = true;
    session.cacheSnapshotLength = disk.meta.snapshotLength;
    session.outlineComplete = disk.meta.outlineComplete;
    session.oldest = disk.meta.oldestOutlinePosition;
    session.olderCursor = disk.meta.cachedHeader?.olderCursor;
    session.storedAuthority = authorityFromMeta(disk.meta);
  }
  if (fence !== undefined) session.fence = fence;
  session.authority = authority;
  session.held = { incarnation: authority.incarnation, length: authority.snapshotLength };
  // A delta response confirms the held snapshot instead of serving a fresh
  // window, so its missing cursor says nothing about the older rows. Only a
  // windowed read can decide whether the stored outline reaches the top.
  if (input.response.deltaOnly !== true) {
    session.outlineComplete = input.response.olderCursor === undefined;
    session.olderCursor = input.response.olderCursor;
  }
  const items = outlineItemsOfModel(input.model);
  if (input.response.deltaOnly !== true || session.oldest === undefined) {
    session.oldest = earliestPosition(items.map((row) => row.item));
  }

  if (input.response.deltaOnly === true) {
    if (
      isEmptyDelta(input.response) &&
      !session.paused &&
      session.storedAuthority.bootGeneration === authority.bootGeneration &&
      session.storedAuthority.epoch === authority.epoch &&
      session.cacheSnapshotLength >= authority.snapshotLength
    ) {
      const archived = archivedReader(session.ref);
      if (archived !== undefined) await markOutlineCacheArchived(session.requestedRefs, archived);
      return { session, outcome: "applied" };
    }
    if (!session.cacheWritten) return { session, outcome: "session-missing" };
    const write: OutlineCacheWrite = {
      hubScope: session.hubScope,
      cacheKey: session.cacheKey,
      mode: "delta",
      fence: session.fence,
      sourceAuthority: authority,
      baseSnapshotLength: session.cacheSnapshotLength,
      meta: metaFor(session, authority, session.outlineComplete, session.oldest),
      items,
      turns: (input.model.history?.turns ?? []).map(turnScalarOf),
    };
    const outcome = await putOutlineSafely(write);
    if (outcome === "applied") {
      session.cacheSnapshotLength = authority.snapshotLength;
      session.storedAuthority = { ...authority };
      session.paused = false;
    } else if (outcome !== "source-authority" && outcome !== "ignored") {
      pauseOutlineSession(session, input.client, outcome);
    }
    return { session, outcome };
  }
  const replace: OutlineCacheWrite = {
    hubScope: session.hubScope,
    cacheKey: session.cacheKey,
    mode: "replace",
    fence: session.fence,
    sourceAuthority: authority,
    meta: metaFor(session, authority, session.outlineComplete, session.oldest),
    items,
    turns: (input.model.history?.turns ?? []).map(turnScalarOf),
  };
  // Without a captured fence there is no durable row this read may replace;
  // the in-memory session still serves the hydrator and the display.
  const outcome = fence === undefined ? "session-missing" : await putOutlineSafely(replace);
  if (outcome === "applied") {
    session.cacheWritten = true;
    session.cacheSnapshotLength = authority.snapshotLength;
    session.storedAuthority = { ...authority };
    session.incarnation = authority.incarnation;
    session.prefetchedOlder.clear();
    session.paused = false;
  } else if (fence !== undefined && outcome !== "source-authority" && outcome !== "ignored") {
    pauseOutlineSession(session, input.client, outcome);
  }
  return { session, outcome };
}

/**
 * Normalizes the recorded history an outline session holds and captures each
 * complete body in the hydrator. Display turns are normalized too, so every
 * consumer sees outline granularity until a body is layered back at render.
 */
export function captureOutlineHistory(
  ref: string,
  model: ThreadModel,
  previous?: ThreadModel,
  queueLiveWrites = false,
): ThreadModel {
  const session = sessions.get(ref);
  if (session === undefined || model.history === undefined) return model;
  const previousVersions = new Map<string, number>();
  const previousTurnVersions = new Map<string, number>();
  for (const turn of previous?.history?.turns ?? []) {
    previousTurnVersions.set(turn.id, turn.version ?? 0);
    for (const item of turn.items) {
      if (item.transcriptKey !== undefined) previousVersions.set(item.transcriptKey, item.version ?? 0);
    }
  }
  const isNew = (item: ItemModel): boolean =>
    item.transcriptKey !== undefined && (previousVersions.get(item.transcriptKey) ?? -1) < (item.version ?? 0);
  const queued: ItemModel[] = [];
  let changed = false;
  const turns = model.history.turns.map((turn) => {
    let turnChanged = false;
    const items = turn.items.map((item) => {
      // Only a complete item is a body. An outline skeleton captured from a
      // restored or pruned model carries no body of its own; admitting it
      // would pin an empty item as the authoritative body and suppress the
      // fetch that should fill it. Omitted text alone is not a skeleton: a
      // tool item routinely carries its output and arguments without text.
      const completeBody = item.bodyOmitted !== true && !itemIsIdentityOnly(item);
      const outline = normalizeItemToOutline(item);
      if (completeBody && item.transcriptKey !== undefined && item.ephemeralFlush !== true) {
        // Remember complete bodies evictably first; retainLiveBodies pins only
        // entries admitted within the live-write batch budget and cap.
        session.hydrator.remember([item]);
        if (queueLiveWrites && item.position !== undefined && isNew(item)) {
          session.pending.items.set(item.transcriptKey, outline);
          queued.push(item);
        }
      }
      if (outline !== item) turnChanged = true;
      return outline;
    });
    if (turnChanged) changed = true;
    if (
      queueLiveWrites &&
      ((previousTurnVersions.get(turn.id) ?? -1) < (turn.version ?? 0) || (turnChanged && previous !== undefined))
    ) {
      session.pending.turns.set(turn.id, turnScalarOf(turn));
    }
    return turnChanged ? { ...turn, items } : turn;
  });
  const history: HistoryState = changed ? { ...model.history, turns } : model.history;
  if (queueLiveWrites && history.incarnation !== undefined) {
    session.pending.authority = {
      bootGeneration: history.bootGeneration,
      epoch: history.epoch,
      incarnation: history.incarnation,
      snapshotLength: history.length,
    };
    const header = headerForSession(session, model, Date.now());
    if (!overlaysEqual(session.header?.overlay, header.overlay)) session.pending.headerDirty = true;
    session.header = header;
  }
  if (
    queueLiveWrites &&
    (session.pending.items.size > 0 || session.pending.turns.size > 0 || session.pending.headerDirty)
  ) {
    retainLiveBodies(session, queued);
    scheduleLiveWrite(session);
  }
  // Compose the display from the normalized history and active overlay so a
  // running tool overlay keeps its streaming output, status, and images.
  return changed ? withDisplay(model, history, model.overlay ?? {}) : model;
}

/**
 * Records the display header (scalars and overlay) an overlay frame produced.
 * A cache-only open paints that overlay until the socket answers; the notice
 * and live items a reader saw before a reload survive with the outline.
 */
export function captureOutlineOverlay(ref: string, model: ThreadModel): void {
  const session = sessions.get(ref);
  if (session === undefined || !session.cacheWritten) return;
  const header = headerForSession(session, model, Date.now());
  const changed = !overlaysEqual(session.header?.overlay, header.overlay);
  session.header = header;
  if (!changed) return;
  session.pending.headerDirty = true;
  scheduleLiveWrite(session);
}

/** The midpoint below which the reader wants the next older outline chunk. */
export function shouldPrefetchOlderOutline(input: {
  outlineComplete: boolean;
  oldest: ThreadItemPosition | undefined;
  newest: ThreadItemPosition | undefined;
  firstVisible: ThreadItemPosition | undefined;
}): boolean {
  if (input.outlineComplete) return false;
  if (input.oldest === undefined || input.newest === undefined || input.firstVisible === undefined) return false;
  const midpoint = {
    entry: Math.floor((input.oldest.entry + input.newest.entry) / 2),
    item: Math.floor((input.oldest.item + input.newest.item) / 2),
  };
  return comparePositions(input.firstVisible, midpoint) <= 0;
}

/** The page fields both an outline read and a turns-list page carry. */
export interface OlderOutlinePage {
  readonly data: readonly Turn[];
  readonly nextCursor?: string;
  readonly bootGeneration?: string;
  readonly epoch?: number;
  readonly snapshot?: SnapshotIdentity;
}

/**
 * Prepends one older chunk already read from the source to the ref's outline
 * rows. The scroll-back page and the idle prefetch both land here, so a reopen
 * paints either chunk without another read.
 */
export async function stashOlderOutlinePage(
  ref: string,
  page: OlderOutlinePage,
  cursor?: string,
): Promise<CacheWriteOutcome | undefined> {
  const session = sessions.get(ref);
  if (session === undefined || session.outlineComplete || session.oldest === undefined) return undefined;
  if (suppressionReader(ref)) return undefined;
  return serializeRefWrite(session.ref, () => writeOlderOutlinePage(session, page, cursor));
}

async function writeOlderOutlinePage(
  session: OutlineSession,
  page: OlderOutlinePage,
  cursor?: string,
): Promise<CacheWriteOutcome | undefined> {
  const authority = authorityOf(page);
  if (authority === undefined) return undefined;
  if (cursor !== undefined && session.olderCursor !== undefined && cursor !== session.olderCursor) {
    return "prepend-position";
  }
  const turns = page.data;
  const items: ItemModel[] = [];
  for (const turn of turns) {
    for (const item of turn.items ?? []) items.push(wireItemToModel(item));
  }
  if (items.length === 0) {
    session.outlineComplete = true;
    session.olderCursor = undefined;
    if (session.header?.olderCursor !== undefined) {
      const { olderCursor: _dropped, ...rest } = session.header;
      session.header = rest;
      session.pending.headerDirty = true;
      scheduleLiveWrite(session);
    }
    return "applied";
  }
  const nextOldest = earliestPosition(items) ?? session.oldest;
  const nextHeader =
    session.header === undefined
      ? undefined
      : page.nextCursor === undefined
        ? (({ olderCursor: _dropped, ...rest }) => rest)(session.header)
        : { ...session.header, olderCursor: page.nextCursor };
  const write: OutlineCacheWrite = {
    hubScope: session.hubScope,
    cacheKey: session.cacheKey,
    mode: "prepend",
    fence: session.fence,
    sourceAuthority: authority,
    expectedOldestPosition: session.oldest,
    pageSnapshotLength: page.snapshot?.length ?? 0,
    meta: metaFor(session, authority, page.nextCursor === undefined, nextOldest, nextHeader),
    items: items.flatMap((item) => {
      const row = outlineRowOf(item);
      return row === undefined ? [] : [row];
    }),
    turns: turns.map(wireTurnScalarOf),
  };
  const outcome = await putOutlineSafely(write);
  if (outcome === "applied") {
    session.outlineComplete = page.nextCursor === undefined;
    session.oldest = nextOldest;
    session.olderCursor = page.nextCursor;
    session.header = nextHeader;
  }
  return outcome;
}

/** Reads and stores the next older outline chunk. */
export async function prefetchOlderOutlineChunk(ref: string, cursor: string): Promise<CacheWriteOutcome | undefined> {
  const session = sessions.get(ref);
  if (session === undefined || session.client === undefined || session.outlineComplete || session.oldest === undefined)
    return undefined;
  if (suppressionReader(ref)) return undefined;
  const response = await session.client.request("thread/turns/list", {
    ref,
    itemsView: "outline",
    itemLimit: OUTLINE_ITEM_LIMIT,
    cursor,
  });
  const outcome = await stashOlderOutlinePage(
    ref,
    {
      data: response.data,
      ...(response.nextCursor === undefined ? {} : { nextCursor: response.nextCursor }),
      bootGeneration: response.bootGeneration,
      epoch: response.epoch,
      snapshot: response.snapshot,
    },
    cursor,
  );
  if (sessions.get(ref) === session && !suppressionReader(ref)) {
    // Hold the prefetched page by its cursor so the upcoming scroll-back
    // applies it directly instead of re-fetching the same page from the wire;
    // loadOlderTurns validates it through page admission and falls through if stale.
    session.prefetchedOlder.set(cursor, response);
    while (session.prefetchedOlder.size > 3) {
      const oldest = session.prefetchedOlder.keys().next().value;
      if (oldest === undefined) break;
      session.prefetchedOlder.delete(oldest);
    }
  }
  return outcome;
}

/**
 * Asks for the next older outline chunk once the reader's first visible row
 * reaches the midpoint of the oldest loaded chunk. The request is deduplicated
 * by the chunk it pages from, so scrolling around the midpoint issues one read
 * per loaded chunk; a successful read advances the session's oldest position
 * and lets the next crossing ask for the chunk above it.
 */
export function prefetchOlderOutlineAtMidpoint(
  ref: string,
  model: ThreadModel,
  firstVisible: ThreadItemPosition | undefined,
): void {
  const session = sessions.get(ref);
  if (session === undefined || session.client === undefined || firstVisible === undefined || session.outlineComplete)
    return;
  const oldest = session.oldest;
  const newest = latestPosition((model.history?.turns ?? []).flatMap((turn) => turn.items));
  if (oldest === undefined || newest === undefined) return;
  if (!shouldPrefetchOlderOutline({ outlineComplete: session.outlineComplete, oldest, newest, firstVisible })) return;
  const cursor = session.olderCursor ?? model.olderCursor;
  if (cursor === undefined) return;
  const requestKey = `${oldest.entry}:${oldest.item}\0${cursor}`;
  if (olderPrefetchFor.get(ref) === requestKey) return;
  olderPrefetchFor.set(ref, requestKey);
  void trackWrite(prefetchOlderOutlineChunk(ref, cursor));
}

/** True when a delta response answers history this client no longer holds. */
export function outlineDeltaDiscarded(held: HistoryState | undefined, response: ThreadReadResponse): boolean {
  if (held === undefined) return false;
  if (response.deltaOnly !== true && response.replacedHeldHistory !== true) return false;
  return readDisposition(held, response) === "discard";
}

/** Hydrates a pending ask_user call whose body the outline omitted. */
export function hydrateOmittedAskUser(ref: string, model: ThreadModel): void {
  const session = sessions.get(ref);
  if (session === undefined || model.askPending !== true) return;
  const omitted: ItemModel[] = [];
  for (const turn of model.history?.turns ?? []) {
    for (const item of turn.items) {
      // The producer emits an ask_user call as a commandExecution item whose
      // toolName is "ask_user"; a pending call's body is the tool arguments.
      if (item.toolName !== "ask_user" || item.bodyOmitted !== true) continue;
      if (item.transcriptKey !== undefined && session.hydrator.bodyFor(item) !== undefined) continue;
      omitted.push(item);
    }
  }
  if (omitted.length === 0) return;
  session.hydrator.requestItems(omitted, "visible");
}

/** Clears the whole cache, bumping the durable epoch. */
export async function clearOutlineCache(): Promise<{ committed: boolean; epoch: number }> {
  for (const session of sessions.values()) {
    session.paused = true;
    clearPendingLive(session);
  }
  try {
    return await currentTranscriptCachePort().clear(transcriptCacheHubScope());
  } catch {
    // A runtime without IndexedDB has no durable clear to commit; the
    // settings row must report the uncertain outcome, never claim success.
    return { committed: false, epoch: 0 };
  }
}

/** Counts the sessions the cache stores. */
export async function countOutlineCache(): Promise<number | undefined> {
  try {
    return await currentTranscriptCachePort().count(transcriptCacheHubScope());
  } catch {
    // A runtime without IndexedDB cannot prove the store is empty.
    return undefined;
  }
}

/** Subscribes to cross-tab cache writes. */
export function subscribeOutlineCacheWrites(listener: () => void): () => void {
  try {
    return currentTranscriptCachePort().subscribeWrites(listener);
  } catch {
    // A runtime without IndexedDB has no durable outline cache to follow.
    return () => {};
  }
}

/** Deletes every stored incarnation of the given refs. */
export async function deleteOutlineCacheRefs(refs: readonly string[]): Promise<void> {
  for (const ref of refs) {
    const session = sessions.get(ref);
    if (session !== undefined) {
      session.paused = true;
      clearPendingLive(session);
    }
  }
  try {
    await currentTranscriptCachePort().deleteSessionsByRefs(transcriptCacheHubScope(), refs);
  } catch {
    // A deletion fault surfaces as a later miss; it must not throw into callers.
  }
}

/** Marks cached outlines archived or unarchived; storage faults stay a miss. */
export async function markOutlineCacheArchived(refs: readonly string[], archived: boolean): Promise<void> {
  try {
    await tryCurrentTranscriptCachePort()?.setSessionArchived?.(transcriptCacheHubScope(), refs, archived);
  } catch {
    // Archive state is display metadata; a cache fault must not fail the action.
  }
}

/** Reconciles cached archive state from settled navigation; an unconfirmed unarchive never clears it. */
export async function syncOutlineCacheArchived(ref: string, requestedArchived: boolean): Promise<void> {
  const effective = archivedReader(ref) ?? (requestedArchived ? true : undefined);
  if (effective !== undefined) await syncOutlineCacheArchivedValue(ref, effective);
}

export async function syncOutlineCacheArchivedValue(ref: string, archived: boolean): Promise<void> {
  const refs = ref.startsWith("local:") ? [ref, ref.slice(6)] : ref.includes(":") ? [ref] : [ref, `local:${ref}`];
  await markOutlineCacheArchived(refs, archived);
}

/** Test-only: clears sessions, admission, port, and installed hooks. */
export function resetOutlineTranscriptSyncForTests(): void {
  for (const session of sessions.values()) {
    clearPendingLive(session);
    session.hydrator.close();
  }
  sessions.clear();
  olderPrefetchFor.clear();
  inFlightWrites.clear();
  refWriteChains.clear();
  outlineFallbackRefs.clear();
  resetOutlineWriteAdmissionForTests();
  repairRequester = undefined;
  suppressionReader = () => false;
  archivedReader = () => undefined;
  portInstance?.close();
  portInstance = undefined;
}

import type {
  AppwireClientLike,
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
  ThreadItem,
  ThreadItemPosition,
  ThreadModel,
  ThreadReadResponse,
  ThreadTurnsListParams,
  ThreadTurnsListResponse,
  Turn,
  TurnModel,
} from "@evener/appwire-client";
import {
  comparePositions,
  historyFallback,
  isTranscriptChat,
  itemIsIdentityOnly,
  itemTextPresence,
  mergeHistory,
  readDisposition,
  threadModelFromCache,
  wireItemToModel,
  withDisplay,
} from "@evener/appwire-client";
import { hasIPhoneSQLiteCache } from "../shell/iPhoneHost";
import { BodyHydrator, hasCompleteBody, normalizeItemToOutline } from "./bodyHydrator";
import {
  type EntryWriteAdmission,
  type EntryWriteAdmissionSnapshot,
  outlineWriteAdmission,
  resetOutlineWriteAdmissionForTests,
} from "./entryWriteAdmission";
import { IndexedDBTranscriptCachePort } from "./indexedDBTranscriptCache";
import { IOSQLiteTranscriptCachePort } from "./iosSQLiteTranscriptCache";
import { filterOverlayNotices } from "./overlayNotices";
import { SESSION_CACHE_DATABASE_NAME } from "./sessionCacheSchema";
import {
  TRANSCRIPT_CACHE_LOOKUP_DEADLINE_MS,
  type TranscriptCachePort,
  transcriptCacheKey,
} from "./transcriptCachePort";

/** The outline page size an outline-capable peer serves. */
export const OUTLINE_ITEM_LIMIT = 1000;
export const TRANSCRIPT_ITEM_PAGE_SIZE = 40;

/** Items are ordered within each turn, but a reopened turn can overlap later ones. */
export function outlineBounds(turns: readonly TurnModel[], from?: ThreadItemPosition) {
  let first: ThreadItemPosition | undefined;
  let last: ThreadItemPosition | undefined;
  let interleaved = false;
  for (const turn of turns) {
    const start = from
      ? turn.items.find((item) => comparePositions(item.position, from) >= 0)?.position
      : turn.items[0]?.position;
    if (!start) continue;
    const end = turn.items.at(-1)?.position ?? latestPosition(turn.items);
    if (last && comparePositions(start, last) < 0) interleaved = true;
    if (comparePositions(start, first) < 0) first = start;
    if (!last || comparePositions(end, last) > 0) last = end;
  }
  return { first, last, interleaved };
}

/** Retain empty turn scalars and the requested end of the positioned window. */
export function limitOutlineTurns(
  turns: TurnModel[],
  limit: number,
  keep: "oldest" | "newest",
  preserveBefore?: ThreadItemPosition,
): TurnModel[] {
  const excess = turns.reduce((count, turn) => count + turn.items.length, 0) - limit;
  if (excess <= 0) return turns;
  let skip = keep === "newest" ? excess : 0;
  const { interleaved, first } = outlineBounds(turns);
  if (interleaved || (preserveBefore && comparePositions(first, preserveBefore) < 0)) {
    const ordered = turns.flatMap((turn) => turn.items);
    if (interleaved) ordered.sort((a, b) => comparePositions(a.position, b.position));
    const selected = new Set(ordered.slice(skip, skip + limit));
    if (preserveBefore) {
      for (const item of ordered) {
        if (comparePositions(item.position, preserveBefore) >= 0) break;
        selected.add(item);
      }
      if (selected.size === ordered.length) return turns;
    }
    return turns.flatMap((turn) => {
      const items = turn.items.filter((item) => selected.has(item));
      if (items.length === turn.items.length) return [turn];
      return items.length ? [{ ...turn, items }] : [];
    });
  }
  const retained: TurnModel[] = [];
  for (const turn of turns) {
    const count = turn.items.length;
    if (!count) {
      retained.push(turn);
      continue;
    }
    const start = Math.min(count, skip);
    const end = Math.min(count, start + limit);
    skip -= start;
    limit -= end - start;
    if (end > start) retained.push(end - start === count ? turn : { ...turn, items: turn.items.slice(start, end) });
  }
  return retained;
}
/** Live frames coalesce into one cache write per window. */
export const OUTLINE_LIVE_WRITE_DEBOUNCE_MS = 250;
/** A paused session asks for repair at this pace, doubling while storage refuses. */
const OUTLINE_REPAIR_RETRY_MS = 5_000;
const OUTLINE_REPAIR_RETRY_MAX_MS = 300_000;
/** The lookup a first paint may spend before the network read owns the open. */
export const OUTLINE_OPEN_LOOKUP_MS = TRANSCRIPT_CACHE_LOOKUP_DEADLINE_MS;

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
  if (!hasIPhoneSQLiteCache()) return new IndexedDBTranscriptCachePort({ archiveLookup: outlineCacheArchiveLookup });
  discardLegacyIndexedDBTranscriptCache();
  return new IOSQLiteTranscriptCachePort();
}

/** Resolves cached-session archive state from the installed navigation reader. */
export function outlineCacheArchiveLookup(meta: CachedSessionMeta): boolean | undefined {
  if (meta.hubScope !== transcriptCacheHubScope()) return undefined;
  for (const ref of [meta.sessionId, ...meta.requestedRefs]) {
    const archived = archivedReader(ref);
    if (archived !== undefined) return archived;
  }
  return undefined;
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
  if (left === right) return true;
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

export function cachedModel(session: CachedSessionOutline, now: number): ThreadModel {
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
  // An item delta can introduce a turn before its scalars arrive. Use the
  // same provisional status as the live history merge until they do.
  const recorded = new Set(turns.map((turn) => turn.id));
  for (const [id, items] of itemsByTurn) {
    if (!recorded.has(id)) turns.push({ id, status: "inProgress", items });
  }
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
}

export interface OlderPage {
  response: ThreadTurnsListResponse;
  stash: Promise<CacheWriteOutcome | undefined>;
}

interface PendingOlderPage {
  readerStillOwns: (() => boolean) | undefined;
  result: Promise<OlderPage | undefined>;
}

export interface OutlineSession {
  client: AppwireClientLike | undefined;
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
  /** The hub named the end of the range that hubOutlineGap describes. */
  gapFilled?: boolean;
  /**
   * The cursor the next older outline chunk pages from. A prefetched page
   * moves this past the rows it stored, so the next midpoint crossing asks
   * for the chunk above it instead of refetching the same page.
   */
  olderCursor: string | undefined;
  /** The display scalars and overlay the next write commits. */
  header: CachedSessionHeader | undefined;
  hydrator: BodyHydrator;
  pendingOlder: Map<string, PendingOlderPage>;
  /** Only a requested page refused by storage may appear before it commits. */
  prefetchedOlder: Map<string, { response: ThreadTurnsListResponse; requested: boolean }>;
  readerPageSize: number;
  /** A live batch can postpone the first trim of a newly read window. */
  untrimmedReadLength?: number;
  /** Identify a trim without keeping the wider window alive for unmounted readers. */
  readonly tailTrims: WeakMap<TurnModel[], TurnModel[]>;
  readonly readers: Set<(changes?: { items: ItemModel[]; turns: TurnModel[] }) => void>;
  pending: PendingLive;
  paused: boolean;
  repairTimer?: ReturnType<typeof setTimeout>;
}

const sessions = new Map<string, OutlineSession>();
const uncachedOlderReads = new Map<string, PendingOlderPage>();
// An immutable outline can outlive its hydrator entry. A new object at the
// same key and version can still carry a body or new observation evidence.
const capturedOutlines = new WeakSet<ItemModel>();
const inFlightWrites = new Set<Promise<unknown>>();
const inFlightClears = new Set<Promise<unknown>>();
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

type CacheAccess = "display" | "storage";
let suppressionReader: (ref: string, access?: CacheAccess) => boolean = () => false;
let repairRequester: ((client: AppwireClientLike, ref: string) => void) | undefined;
let onCommitted: ((session: OutlineSession, coveredCursor?: string) => void) | undefined;
let archivedReader: (ref: string) => boolean | undefined = () => undefined;

function sharedAdmission(): EntryWriteAdmission {
  return outlineWriteAdmission();
}

/** Test-only: the retained-bytes snapshot the browser guard inspects. */
export function getOutlineAdmissionSnapshotForTests(): EntryWriteAdmissionSnapshot {
  return outlineWriteAdmission().snapshotForTesting();
}

/** Install the store's clear-suppression predicate. */
export function setOutlineWriteSuppressionReader(reader: typeof suppressionReader): void {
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

export function setOutlineCommitListener(listener: NonNullable<typeof onCommitted>): void {
  onCommitted = listener;
}

function publishCommitted(session: OutlineSession, write: OutlineCacheWrite, windowCursor?: string): void {
  if (localOutlineSession(session.ref) !== session) return;
  session.oldest ??= earliestPosition(write.items.map((row) => row.item));
  if (session.readers.size) {
    const changes =
      write.mode === "replace"
        ? undefined
        : {
            items: write.items.map((row) => normalizeItemToOutline(row.item)),
            turns: write.turns.map((row) => ({ ...row.metadata, id: row.turnId, items: [] })),
          };
    for (const reader of session.readers) reader(changes);
  }
  onCommitted?.(session, windowCursor);
}

export interface OutlineOpen {
  readonly fence: CacheFence;
  readonly heldSnapshot?: SnapshotIdentity;
  readonly model?: ThreadModel;
  readonly session?: OutlineSession;
  /** The row the fence came from, so a caller may write against it without adopting it. */
  readonly cached?: CachedSessionOutline;
}

/** Bound the whole connected decision, including validation, without cancelling persistence. */
export function waitForOutlineBase(
  open: Promise<OutlineOpen | undefined>,
): Promise<OutlineOpen | undefined | "timeout"> {
  return withTimeout<OutlineOpen | undefined | "timeout">(
    open.catch(() => undefined),
    50,
    "timeout",
  );
}

export async function outlineWriteFence(ref: string): Promise<OutlineOpen | undefined> {
  const session = sessions.get(ref);
  const fence =
    session && session.fence !== NO_CACHE_FENCE
      ? session.fence
      : await readOutlineFenceNow(session?.requestedRefs ?? [ref]);
  return fence === undefined ? undefined : { fence };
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
  options: {
    now?: number;
    readerOpened?: boolean;
    stillValid?: () => boolean;
    threadId?: string;
    preview?: Promise<OutlineOpen | undefined>;
    windowLimit?: number;
  } = {},
): Promise<OutlineOpen | undefined> {
  if (client !== undefined && !outlineProtocolEnabled(client)) return undefined;
  if (outlineReadsDisabled(ref)) return undefined;
  const port = tryCurrentTranscriptCachePort();
  if (port === undefined) return undefined;
  const hubScope = transcriptCacheHubScope();
  const preview = options.preview && (await options.preview);
  const captured = options.preview
    ? preview && { fence: preview.fence, session: preview.cached }
    : await withTimeout(
        (port.readOutlineWindow
          ? port
              .readOutlineWindow(
                hubScope,
                ref,
                options.windowLimit ?? TRANSCRIPT_ITEM_PAGE_SIZE,
                undefined,
                options.readerOpened,
              )
              .then(({ fence, window }) => ({ fence, session: window }))
          : port.getSessionByRef(hubScope, ref, options.readerOpened === true)
        ).catch(() => undefined),
        OUTLINE_OPEN_LOOKUP_MS,
        undefined as { fence: CacheFence; session?: CachedSessionOutline } | undefined,
      );
  if (captured === undefined) return undefined;
  const cached = captured.session;
  if (cached === undefined || cached.meta.cachedHeader === undefined) return { fence: captured.fence };
  const { meta } = cached;
  const identity = meta.resolvedIdentity;
  if (
    meta.hubScope !== hubScope ||
    identity.hubScope !== hubScope ||
    identity.hostId !== meta.hostId ||
    identity.sessionId !== meta.sessionId ||
    identity.incarnation !== meta.incarnation ||
    !meta.requestedRefs.includes(ref) ||
    !meta.requestedRefs.includes(cached.meta.cachedHeader.ref) ||
    meta.cacheKey !== transcriptCacheKey(hubScope, identity.hostId, identity.sessionId, identity.incarnation)
  )
    return { fence: captured.fence };
  const liveFence = await withTimeout(
    port.readFence(hubScope, meta.requestedRefs).catch(() => undefined),
    OUTLINE_OPEN_LOOKUP_MS,
    undefined as CacheFence | undefined,
  );
  if (liveFence === undefined || !fencesEqual(captured.fence, liveFence)) return undefined;
  // A caller that lost its claim still learns the fence the rows were read
  // under, so a later authoritative read can replace the row; it must not
  // install a session or a model for rows the caller already retired.
  if (options.stillValid?.() === false) return { fence: captured.fence, cached: captured.session };
  const authority = authorityFromMeta(cached.meta);
  const session = ensureSession({
    client,
    ref,
    preview: preview?.heldSnapshot && preview.session,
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
  session.oldest = meta.oldestOutlinePosition ?? cached.items[0]?.position;
  return {
    fence: captured.fence,
    cached,
    ...(!port.readOutlineWindow || validatedWindow(cached) ? { heldSnapshot: session.held } : {}),
    model,
    session,
  };
}

function validatedWindow(cached: CachedSessionOutline): boolean {
  if (cached.meta.outlineValidated !== true) return false;
  if (cached.items.length === 0 && cached.meta.oldestOutlinePosition !== undefined) return false;
  return comparePositions(cached.items.at(-1)?.position, cached.meta.newestOutlinePosition) === 0;
}

/** A refused write pauses new reads but leaves already displayed pages usable. */
export function readerOutlineSession(ref: string, access: CacheAccess = "display"): OutlineSession | undefined {
  const session = sessions.get(ref);
  return session?.cacheWritten && !suppressionReader(ref, access) && tryCurrentTranscriptCachePort()?.readOutlineWindow
    ? session
    : undefined;
}

/** The durable frontier belongs to the session, not to a pane's visible rows. */
export function localOutlineSession(ref: string): OutlineSession | undefined {
  const session = readerOutlineSession(ref, "storage");
  return session?.paused ? undefined : session;
}

// Clear or a refused write retires the local page, but its lower bound still
// proves which rows the display trimmed. The server cursor (or end) borders
// that wider range. A delta from a restarted daemon keeps the held rows, so
// the boot generation may differ from the stored one.
export function hubOutlineGap(ref: string, model: ThreadModel) {
  if (!model.capabilities?.pageBefore) return;
  const session = sessions.get(ref);
  if (!session?.paused && !suppressionReader(ref, "display")) return;
  const history = model.history;
  if (
    !session?.oldest ||
    session.gapFilled ||
    !history ||
    history.incarnation !== session.storedAuthority.incarnation ||
    history.epoch !== session.storedAuthority.epoch
  )
    return;
  // A saved prefix precedes the trimmed range and cannot prove its middle is loaded.
  const before = outlineBounds(history.turns, session.oldest).first;
  if (before && comparePositions(session.oldest, before) < 0) return { session, before };
}

export async function readLocalOutlinePage(
  session: OutlineSession,
  edge: { before: ThreadItemPosition } | { after: ThreadItemPosition },
  limit = session.readerPageSize,
) {
  const { ref, storedAuthority } = session;
  const read = () => readFencedOutlinePage(session, edge, limit);
  const page = await read();
  if (localOutlineSession(ref) !== session) return;
  // A live write can advance the cut between the range and fence reads.
  // Give that request one turn between writes, even on a busy thread.
  return session.storedAuthority === storedAuthority ? page : serializeRefWrite(ref, read);
}

/** A pane may outlive the last owner. Reload its range because even the same cut can have replacement rows. */
export async function restoreOutlinePage(
  previous: OutlineSession,
  session: OutlineSession,
  turns: TurnModel[],
  oldest: ThreadItemPosition | undefined,
) {
  const cut = previous.storedAuthority;
  if (
    previous.cacheKey !== session.cacheKey ||
    !fencesEqual(previous.fence, session.fence) ||
    cut.bootGeneration !== session.storedAuthority.bootGeneration ||
    cut.epoch !== session.storedAuthority.epoch ||
    cut.snapshotLength !== session.storedAuthority.snapshotLength
  )
    return;
  const { first, last } = outlineBounds(turns);
  if (!first || !last) return;
  // The storage edge is exclusive. Include the last visible sub-item.
  const before = { ...last, sub: (last.sub ?? 0) + 1 };
  const limit = turns.reduce((count, turn) => count + turn.items.length, 0);
  const result = await readLocalOutlinePage(session, { before }, limit);
  if (!result) return;
  // A background replacement can move the same session's boundary while the pane is away.
  const saved = oldest && comparePositions(first, oldest) < 0 && comparePositions(oldest, session.oldest) === 0;
  const held = saved ? outlineBounds(turns, oldest) : { first, last };
  const bounds = outlineBounds(result.turns);
  if (comparePositions(held.first, bounds.first) !== 0 || comparePositions(held.last, bounds.last) !== 0) return;
  if (!saved) return result.turns;
  const prefix = limitOutlineTurns(turns, 0, "newest", oldest);
  const items = result.turns.flatMap((turn) => turn.items);
  return mergeHistory(prefix, { items, turns: result.turns }, false, false);
}

async function readFencedOutlinePage(
  session: OutlineSession,
  edge: { before: ThreadItemPosition } | { after: ThreadItemPosition },
  limit: number,
) {
  const port = tryCurrentTranscriptCachePort();
  if (!port?.readOutlineWindow) return;
  const { ref, hubScope, storedAuthority } = session;
  const result = await port.readOutlineWindow(hubScope, ref, limit, edge);
  const cached = result.window;
  // Storage can evict a copy without a write to report it.
  if (!cached && localOutlineSession(ref) === session && session.storedAuthority === storedAuthority) {
    const outcome = fencesEqual(result.fence, session.fence) ? "session-missing" : "stale-fence";
    pauseOutlineSession(session, session.client, outcome);
    return;
  }
  if (
    !cached?.meta.cachedHeader ||
    cached.meta.cacheKey !== session.cacheKey ||
    !cached.meta.requestedRefs.includes(ref) ||
    cached.meta.incarnation !== session.incarnation ||
    cached.meta.bootGeneration !== storedAuthority.bootGeneration ||
    cached.meta.epoch !== storedAuthority.epoch ||
    cached.meta.snapshotLength !== storedAuthority.snapshotLength ||
    !fencesEqual(result.fence, session.fence)
  )
    return;
  const fence = await port.readFence(hubScope, cached.meta.requestedRefs);
  if (
    localOutlineSession(ref) !== session ||
    session.storedAuthority !== storedAuthority ||
    hubScope !== transcriptCacheHubScope() ||
    !fencesEqual(result.fence, fence)
  )
    return;
  return { turns: cachedModel(cached, Date.now()).history?.turns ?? [], more: result.more };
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
    item: isTranscriptChat(item) ? item : normalizeItemToOutline(item, "on-demand"),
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

/** The rows wire items contribute, dropping the ones a durable row cannot hold. */
function outlineRowsOfWire(items: readonly ThreadItem[]): CachedOutlineItem[] {
  return items.flatMap((item) => {
    const row = outlineRowOf(wireItemToModel(item));
    return row === undefined ? [] : [row];
  });
}

/** The rows a delta response names, in the cache's shape. */
function changedRowsOf(changes: ThreadReadResponse["changes"]): {
  items: CachedOutlineItem[];
  turns: CachedTurnScalars[];
} {
  const turns = changes?.turns ?? [];
  return {
    items: outlineRowsOfWire([...turns.flatMap((turn) => turn.items ?? []), ...(changes?.items ?? [])]),
    turns: turns.map(wireTurnScalarOf),
  };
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

function displayHeader(
  model: ThreadModel,
  ref: string,
  now: number,
  sameNotices?: CachedSessionHeader,
): CachedSessionHeader {
  let overlay = sameNotices?.overlay;
  if (sameNotices === undefined) {
    const notices = filterOverlayNotices(model.overlay, true);
    if (Object.keys(notices).length > 0) overlay = notices;
  }
  return {
    ref,
    threadId: model.threadId,
    name: model.name,
    modelProvider: model.modelProvider,
    model: model.model,
    ...(model.imageSessionId === undefined ? {} : { imageSessionId: model.imageSessionId }),
    ...(model.olderCursor === undefined ? {} : { olderCursor: model.olderCursor }),
    ...(overlay === undefined ? {} : { overlay }),
    savedAt: now,
  };
}

function headerForSession(
  session: OutlineSession,
  model: ThreadModel,
  now: number,
  sameNotices?: CachedSessionHeader,
): NonNullable<CachedSessionMeta["cachedHeader"]> {
  const base = displayHeader(model, session.ref, now, sameNotices);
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

async function readOutlineFenceNow(refs: readonly string[]): Promise<CacheFence | undefined> {
  const port = tryCurrentTranscriptCachePort();
  if (port === undefined) return undefined;
  return withTimeout(
    port.readFence(transcriptCacheHubScope(), refs).catch(() => undefined),
    OUTLINE_OPEN_LOOKUP_MS,
    undefined as CacheFence | undefined,
  );
}

function ensureSession(input: {
  client: AppwireClientLike | undefined;
  ref: string;
  preview?: OutlineSession;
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
  // Only the exact preview whose fence we rechecked can carry its readers
  // online. A replacement from the hub retires their pages at commit.
  if (current && current === input.preview && !current.client && input.client) {
    current.client = input.client;
    current.hydrator = hydrator;
    return current;
  }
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
    pendingOlder: new Map(),
    prefetchedOlder: new Map(),
    readerPageSize: OUTLINE_ITEM_LIMIT,
    tailTrims: new WeakMap(),
    readers: new Set(),
    pending: {
      items: new Map(),
      turns: new Map(),
      authority: input.authority,
      timer: undefined,
      headerDirty: false,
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
  stopOutlineRepair(session);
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
  return page.response;
}

/** Whether a v5 outline session (a cache-backed display) exists for the ref. */
export function hasOutlineSession(ref: string): boolean {
  return sessions.has(ref);
}

/** The session whose failed batch needs replay from its last committed cut. */
export function pausedOutlineSession(ref: string): OutlineSession | undefined {
  const session = sessions.get(ref);
  return session?.paused ? session : undefined;
}

function clearPendingLive(session: OutlineSession): void {
  const pending = session.pending;
  if (pending.timer !== undefined) {
    clearTimeout(pending.timer);
    pending.timer = undefined;
  }
  pending.items.clear();
  pending.turns.clear();
  pending.headerDirty = false;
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
  session.paused = true;
  if (outcome === "stale-fence") {
    // Clear or deletion retired both the fence and its predecessor. Only a
    // subsequent source read may capture a new fence and seed a full window.
    session.cacheWritten = false;
    session.fence = NO_CACHE_FENCE;
    return;
  }
  // No held cut reaches a copy that is gone, so the repair reads and writes a
  // full window. Displayed pages stay usable: only Clear and deletion retire them.
  if (outcome === "session-missing") session.cacheSnapshotLength = Number.POSITIVE_INFINITY;
  if (session.repairTimer === undefined) requestOutlineRepair(session, client, OUTLINE_REPAIR_RETRY_MS);
}

/** Asks for a repair now and again after each delay until a write lands. */
function requestOutlineRepair(session: OutlineSession, client: AppwireClientLike | undefined, delay: number): void {
  stopOutlineRepair(session);
  if (
    !session.paused ||
    client === undefined ||
    sessions.get(session.ref) !== session ||
    suppressionReader(session.ref)
  )
    return;
  session.repairTimer = setTimeout(
    () => requestOutlineRepair(session, client, Math.min(2 * delay, OUTLINE_REPAIR_RETRY_MAX_MS)),
    delay,
  );
  repairRequester?.(client, session.ref);
}

function stopOutlineRepair(session: OutlineSession): void {
  clearTimeout(session.repairTimer);
  session.repairTimer = undefined;
}

/**
 * Writes one coalesced live batch, or drops it when writes are suppressed. A
 * predecessor gap suspends later live writes until an authoritative read
 * repairs the cache, while live frames keep publishing in memory.
 */
export function flushLiveWrite(session: OutlineSession): Promise<CacheWriteOutcome> {
  const pending = session.pending;
  const items = [...pending.items.values()];
  const turns = [...pending.turns.values()];
  const headerDirty = pending.headerDirty;
  const pendingAuthority = { ...pending.authority };
  // Detach this batch at queue entry so a waiting flush never scoops up rows or
  // watermarks arriving after an intervening refresh read.
  clearPendingLive(session);
  return serializeRefWrite(session.ref, async (): Promise<CacheWriteOutcome> => {
    // Keep this batch in order until Clear commits or aborts. Dropping it
    // on an abort would let a later snapshot advance past missing rows.
    while (inFlightClears.size) await Promise.allSettled(inFlightClears);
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
        publishCommitted(session, write);
      }
      return outcome;
    }
    // A failed row write already cleared its pending batch, so later batches
    // must not advance the durable snapshot past those missing rows.
    if (!headerOnly || outcome === "predecessor-gap") {
      pauseOutlineSession(session, session.client, outcome);
    }
    return outcome;
  });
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
  /** The cut sent to the hub; its delta only covers changes after this point. */
  heldSnapshotLength?: number;
  /** The model kept its held rows, complete to the read's cut, and the read's
   * window supplies an older cursor in place of a refused one. */
  renewsOlderCursor?: boolean;
  fence?: CacheFence;
  /** Cache lookup started with the read; its row supplies the fence and durable paging state. */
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
    // A new hydration can reuse the session and cursor without owning the previous read.
    existing.pendingOlder.clear();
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
  const deferredOpen = await input.pendingOpen;
  const fence =
    input.fence ??
    deferredOpen?.fence ??
    (input.readFreshFence === true ? await readOutlineFenceNow([input.ref]) : undefined);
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
  const deltaOnly = input.response.deltaOnly === true;
  const changed = deltaOnly ? changedRowsOf(input.response.changes) : undefined;
  const items = changed?.items ?? outlineItemsOfModel(input.model);
  const windowOldest = earliestPosition(items.map((row) => row.item));
  // A full window merges only when the durable row holds this exact cut and
  // valid older pages below it; a stale or poisoned row, another incarnation,
  // a hub that replaced the held history, and the post-Clear re-seed replace.
  const mergesWindow =
    !deltaOnly &&
    input.readFreshFence !== true &&
    input.response.replacedHeldHistory !== true &&
    disk !== undefined &&
    disk.meta.bootGeneration === authority.bootGeneration &&
    disk.meta.epoch === authority.epoch &&
    disk.meta.incarnation === authority.incarnation &&
    disk.meta.snapshotLength === authority.snapshotLength &&
    disk.meta.oldestOutlinePosition !== undefined &&
    windowOldest !== undefined &&
    comparePositions(disk.meta.oldestOutlinePosition, windowOldest) < 0 &&
    (tryCurrentTranscriptCachePort()?.readOutlineWindow
      ? validatedWindow(disk)
      : !disk.items.some((row) => itemIsIdentityOnly(row.item)));
  // The durable range can reach below the rows the model holds, so a read that
  // only renews its cursor merges too.
  const renewsCursor =
    !deltaOnly &&
    input.renewsOlderCursor === true &&
    session.cacheWritten &&
    !session.paused &&
    session.storedAuthority.bootGeneration === authority.bootGeneration &&
    session.storedAuthority.epoch === authority.epoch &&
    session.storedAuthority.incarnation === authority.incarnation;
  const merge = deltaOnly || mergesWindow || renewsCursor;
  // A merged same-cut row already holds the history below this window, so it
  // keeps its own completeness and older cursor; any other read states its own.
  const keepsPaging = mergesWindow && input.response.olderCursor !== undefined;
  if (!deltaOnly && !keepsPaging) {
    // The write takes the model's rows, which can reach further back than the
    // response's window. Only the model's cursor borders them.
    session.outlineComplete = input.model.olderCursor === undefined;
    session.olderCursor = input.model.olderCursor;
  }
  // The durable header records the row's frontier, not the window's.
  if (!deltaOnly) session.header = headerForSession(session, input.model, Date.now());
  if (!merge || session.oldest === undefined) session.oldest = windowOldest;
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
  const write: OutlineCacheWrite = {
    hubScope: session.hubScope,
    cacheKey: session.cacheKey,
    mode: merge ? "delta" : "replace",
    fence: session.fence,
    sourceAuthority: authority,
    ...(merge ? { baseSnapshotLength: deltaOnly ? input.heldSnapshotLength : session.cacheSnapshotLength } : {}),
    meta: metaFor(session, authority, session.outlineComplete, session.oldest),
    items,
    turns: changed?.turns ?? (input.model.history?.turns ?? []).map(turnScalarOf),
  };
  // Without a captured fence there is no durable row this read may replace;
  // the in-memory session still serves the hydrator and the display.
  if (fence === undefined || (merge && !session.cacheWritten)) return { session, outcome: "session-missing" };
  const outcome = await putOutlineSafely(write);
  if (outcome === "applied") {
    session.cacheWritten = true;
    session.cacheSnapshotLength = authority.snapshotLength;
    session.storedAuthority = { ...authority };
    if (!merge) {
      session.incarnation = authority.incarnation;
      session.prefetchedOlder.clear();
    }
    session.paused = false;
    session.gapFilled = false;
    stopOutlineRepair(session);
    session.untrimmedReadLength = authority.snapshotLength;
    publishCommitted(session, write, keepsPaging ? input.response.olderCursor : undefined);
  } else if (outcome !== "source-authority" && outcome !== "ignored") {
    pauseOutlineSession(session, input.client, outcome);
  }
  return { session, outcome };
}

function itemKeepsBody(session: OutlineSession, item: ItemModel, outline: ItemModel): boolean {
  if (!isTranscriptChat(item) || outline.bodyOmitted === true) return true;
  const key = item.transcriptKey;
  if (key === undefined) return false;
  return session.hydrator.residentCovers(key, undefined) || session.hydrator.pinnedKey(key);
}

/**
 * Normalizes the recorded history an outline session holds and captures each
 * changed complete body in the hydrator. Display turns are normalized too, so
 * every consumer sees outline granularity until a body is layered back at render.
 */
export function captureOutlineHistory(
  ref: string,
  model: ThreadModel,
  previous?: ThreadModel,
  queueLiveWrites = false,
): ThreadModel {
  const session = sessions.get(ref);
  if (session === undefined || model.history === undefined) return model;
  const previousTurns = new Map<string, TurnModel>();
  for (const turn of previous?.history?.turns ?? []) {
    previousTurns.set(turn.id, turn);
  }
  const bodies: ItemModel[] = [];
  let changed = false;
  const turns = model.history.turns.map((turn) => {
    const priorTurn = previousTurns.get(turn.id);
    // Shared turns and unchanged item arrays need no row walk; a turn scalar
    // change still reaches the pending turn batch below.
    if (priorTurn === turn) return turn;
    let turnChanged = false;
    let items = turn.items;
    if (priorTurn === undefined || priorTurn.items !== turn.items) {
      const priorItems = new Map<string, ItemModel>();
      if (priorTurn !== undefined) {
        for (const priorItem of priorTurn.items) {
          if (priorItem.transcriptKey !== undefined) priorItems.set(priorItem.transcriptKey, priorItem);
        }
      }
      items = turn.items.map((item) => {
        const prior = item.transcriptKey === undefined ? undefined : priorItems.get(item.transcriptKey);
        if (prior === item) return item;
        // Only a complete item is a body. An outline skeleton captured from a
        // restored or pruned model carries no body of its own; admitting it
        // would pin an empty item as the authoritative body and suppress the
        // fetch that should fill it. Omitted text alone is not a skeleton: a
        // tool item routinely carries its output and arguments without text.
        const outline = capturedOutlines.has(item) ? item : normalizeItemToOutline(item);
        if (
          hasCompleteBody(item) &&
          item.transcriptKey !== undefined &&
          item.ephemeralFlush !== true &&
          itemKeepsBody(session, item, outline)
        ) {
          bodies.push(item);
        }
        if (outline !== item) {
          capturedOutlines.add(outline);
          turnChanged = true;
        }
        if (queueLiveWrites) {
          const row = outlineRowOf(item);
          if (row !== undefined) {
            session.pending.items.set(row.transcriptKey, row.item);
          }
        }
        return outline;
      });
    }
    if (turnChanged) changed = true;
    if (queueLiveWrites && (priorTurn === undefined || (priorTurn.version ?? 0) < (turn.version ?? 0))) {
      session.pending.turns.set(turn.id, turnScalarOf(turn));
    }
    return turnChanged ? { ...turn, items } : turn;
  });
  // Check all rows before admission can evict a later resident in this frame.
  session.hydrator.remember(bodies);
  const history: HistoryState = changed ? { ...model.history, turns } : model.history;
  if (queueLiveWrites && history.incarnation !== undefined) {
    const { bootGeneration, epoch, incarnation } = history;
    const queued = session.pending.authority;
    const sameRecord =
      queued.bootGeneration === bootGeneration && queued.epoch === epoch && queued.incarnation === incarnation;
    // The saved copy names the length up to which nothing is missing, even
    // while it holds later rows. A pane and a watch feed one copy: the one that
    // is whole further along has given it every row up to there.
    const wholeLength = history.wholeLength ?? history.length;
    session.pending.authority = {
      bootGeneration,
      epoch,
      incarnation,
      snapshotLength: sameRecord ? Math.max(wholeLength, queued.snapshotLength) : wholeLength,
    };
    const header = headerForSession(session, model, Date.now());
    if (!overlaysEqual(session.header?.overlay, header.overlay)) session.pending.headerDirty = true;
    session.header = header;
  }
  if (
    queueLiveWrites &&
    (session.pending.items.size > 0 || session.pending.turns.size > 0 || session.pending.headerDirty)
  ) {
    scheduleLiveWrite(session);
  }
  // Compose the display from the normalized history and active overlay so a
  // running tool overlay keeps its streaming output, status, and images.
  return changed ? withDisplay(model, history, model.overlay ?? {}) : model;
}

// A delta replaces just its target. Reuse notices only when this holder's
// input produced the session's current header. A cache restore or another
// holder's capture supersedes that header. Weak keys keep live bodies out of it.
const overlayHeaders = new WeakMap<Record<string, OverlayItem>, CachedSessionHeader>();

export function captureOutlineOverlay(
  ref: string,
  model: ThreadModel,
  previous?: ThreadModel["overlay"],
  deltaKey?: string,
): void {
  const session = sessions.get(ref);
  if (session === undefined || !session.cacheWritten) return;
  const kind = deltaKey === undefined ? undefined : model.overlay?.[deltaKey]?.kind;
  const sameNotices =
    (kind === "stream" || kind === "preview" || kind === "tool") &&
    previous !== undefined &&
    session.header !== undefined &&
    overlayHeaders.get(previous) === session.header;
  const header = headerForSession(session, model, Date.now(), sameNotices ? session.header : undefined);
  const changed = !overlaysEqual(session.header?.overlay, header.overlay);
  session.header = header;
  if (model.overlay !== undefined) overlayHeaders.set(model.overlay, header);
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

/**
 * Prepends one older chunk already read from the source to the ref's outline
 * rows. The scroll-back page and the idle prefetch both land here, so a reopen
 * paints either chunk without another read.
 */
async function writeOlderOutlinePage(
  session: OutlineSession,
  page: ThreadTurnsListResponse,
  cursor: string,
): Promise<CacheWriteOutcome | undefined> {
  const authority = authorityOf(page);
  if (authority === undefined) return undefined;
  if (session.olderCursor !== undefined && cursor !== session.olderCursor) {
    return "prepend-position";
  }
  const turns = page.data;
  const wireItems = turns.flatMap((turn) => turn.items ?? []);
  const items = outlineRowsOfWire(wireItems);
  if (wireItems.length === 0) {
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
  // A cursor that stands above the stored edge pages through stored rows first.
  const pageOldest = earliestPosition(items.map((row) => row.item));
  const nextOldest = pageOldest && comparePositions(pageOldest, session.oldest) < 0 ? pageOldest : session.oldest;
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
    items,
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
  return (await readOlderPage(session.client, { ref, itemsView: "outline", itemLimit: OUTLINE_ITEM_LIMIT, cursor }))
    ?.stash;
}

/** Only matching ranges share work. A reader joining a prefetch owns publication through the write. */
export async function readOlderPage(
  client: AppwireClientLike,
  params: ThreadTurnsListParams & { ref: string },
  readerStillOwns?: () => boolean,
): Promise<OlderPage | undefined> {
  const { ref, cursor, before, itemsView } = params;
  const session = sessions.get(ref);
  const reads = session?.client === client ? session.pendingOlder : uncachedOlderReads;
  const key = JSON.stringify([ref, itemsView, params.itemLimit, cursor, before?.entry, before?.item]);
  const pending = reads.get(key);
  if (pending && pending.readerStillOwns?.() !== false) {
    if (readerStillOwns) pending.readerStillOwns = readerStillOwns;
    return pending.result;
  }
  // Saved history and post-Clear gap requests page from display positions.
  // Neither may consume or advance the durable live cursor. A position at the
  // durable edge continues that range.
  const atEdge = !before || comparePositions(before, session?.oldest) === 0;
  const outline = itemsView === "outline" && atEdge && cursor && session?.client === client ? session : undefined;
  if (outline && cursor) {
    if (!readerStillOwns && outline.prefetchedOlder.has(cursor)) return;
    if (
      localOutlineSession(ref) === outline &&
      (outline.outlineComplete || (outline.olderCursor && outline.olderCursor !== cursor))
    )
      return;
  }
  const held = outline && cursor ? takePrefetchedOlderPage(ref, cursor) : undefined;
  const current = () => reads.get(key) === read && (!outline || sessions.get(ref) === outline);
  const store = async (response: ThreadTurnsListResponse) => {
    if (!outline || !cursor || outline.outlineComplete || !outline.oldest || suppressionReader(ref)) return;
    const outcome = historyFallback(response)
      ? undefined
      : await serializeRefWrite(ref, () => writeOlderOutlinePage(outline, response, cursor)).catch(() => undefined);
    if (current() && !read.readerStillOwns && !suppressionReader(ref)) {
      retainPrefetchedOlderPage(outline, cursor, response, outcome);
    }
    return outcome;
  };
  const source = held ? Promise.resolve(held) : client.request("thread/turns/list", params);
  const read: PendingOlderPage = {
    readerStillOwns,
    result: source.then((response) => {
      if (!current() || read.readerStillOwns?.() === false) return;
      return { response, stash: store(response) };
    }),
  };
  reads.set(key, read);
  const release = () => {
    if (reads.get(key) === read) reads.delete(key);
  };
  // Memory-only readers can display the reply before storage finishes. A prefetch waits for both.
  void read.result.then((page) => page?.stash).then(release, release);
  return read.result;
}

function retainPrefetchedOlderPage(
  session: OutlineSession,
  cursor: string,
  response: ThreadTurnsListResponse,
  outcome: CacheWriteOutcome | undefined,
): void {
  if (outcome === "applied" && localOutlineSession(session.ref) === session) {
    onCommitted?.(session, cursor);
    return;
  }
  // loadOlderTurns checks the retained response against the current page authority.
  session.prefetchedOlder.set(cursor, { response, requested: false });
  while (session.prefetchedOlder.size > 3) {
    const oldest = session.prefetchedOlder.keys().next().value;
    if (oldest === undefined) break;
    session.prefetchedOlder.delete(oldest);
  }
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
  if (historyFallback(model.servingFacts)) return;
  const session = sessions.get(ref);
  if (session === undefined || session.client === undefined || firstVisible === undefined || session.outlineComplete)
    return;
  const oldest = session.oldest;
  const newest = outlineBounds(model.history?.turns ?? []).last;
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
export function clearOutlineCache(): Promise<{ committed: boolean; epoch: number }> {
  const clear = commitOutlineClear();
  inFlightClears.add(clear);
  void clear.then(() => inFlightClears.delete(clear));
  return clear;
}

async function commitOutlineClear(): Promise<{ committed: boolean; epoch: number }> {
  try {
    const result = await currentTranscriptCachePort().clear(transcriptCacheHubScope());
    if (result.committed) {
      for (const session of sessions.values()) {
        if (session.fence.clearEpoch >= result.epoch) continue;
        session.paused = true;
        session.cacheWritten = false;
        clearPendingLive(session);
      }
    }
    return result;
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
      session.cacheWritten = false;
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
    stopOutlineRepair(session);
    session.hydrator.close();
  }
  sessions.clear();
  olderPrefetchFor.clear();
  uncachedOlderReads.clear();
  inFlightWrites.clear();
  inFlightClears.clear();
  refWriteChains.clear();
  outlineFallbackRefs.clear();
  resetOutlineWriteAdmissionForTests();
  repairRequester = undefined;
  onCommitted = undefined;
  suppressionReader = () => false;
  archivedReader = () => undefined;
  portInstance?.close();
  portInstance = undefined;
}

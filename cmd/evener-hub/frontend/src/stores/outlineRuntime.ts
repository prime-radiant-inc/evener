import type {
  AppwireClientLike,
  CachedSessionHeader,
  CachedSessionMeta,
  CachedSessionOutline,
  CachedTurnScalars,
  CacheFence,
  CacheSourceAuthority,
  CacheWriteOutcome,
  ItemModel,
  OutlineCacheWrite,
  OverlayItem,
  SnapshotIdentity,
  ThreadItemPosition,
  ThreadModel,
  ThreadReadResponse,
  ThreadTurnsListResponse,
  TurnModel,
} from "@evener/appwire-client";
import { hasIPhoneSQLiteCache } from "../shell/iPhoneHost";
import { BodyHydrator, normalizeItemToOutline } from "./bodyHydrator";
import {
  type EntryWriteAdmission,
  type EntryWriteAdmissionSnapshot,
  outlineWriteAdmission,
  resetOutlineWriteAdmissionForTests,
} from "./entryWriteAdmission";
import { IndexedDBTranscriptCachePort } from "./indexedDBTranscriptCache";
import { IOSQLiteTranscriptCachePort } from "./iosSQLiteTranscriptCache";
import {
  earliestPosition,
  NO_CACHE_FENCE,
  OUTLINE_ITEM_LIMIT,
  OUTLINE_OPEN_LOOKUP_MS,
  outlineCacheKey,
  transcriptCacheHubScope,
  withTimeout,
} from "./outlineModel";
import { SESSION_CACHE_DATABASE_NAME } from "./sessionCacheSchema";
import type { TranscriptCachePort } from "./transcriptCachePort";

export interface PendingLive {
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

export interface PendingOlderPage {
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

export type CacheAccess = "display" | "storage";

export interface OutlineOpen {
  readonly fence: CacheFence;
  readonly heldSnapshot?: SnapshotIdentity;
  readonly model?: ThreadModel;
  readonly session?: OutlineSession;
  /** The row the fence came from, so a caller may write against it without adopting it. */
  readonly cached?: CachedSessionOutline;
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

// All mutable module-level state is centralized here so
// resetOutlineTranscriptSyncForTests remains complete and single-source.
let portInstance: TranscriptCachePort | undefined;
const sessions = new Map<string, OutlineSession>();
const uncachedOlderReads = new Map<string, PendingOlderPage>();
// An immutable outline can outlive its hydrator entry. A new object at the
// same key and version can still carry a body or new observation evidence.
const capturedOutlines = new WeakSet<ItemModel>();
const inFlightWrites = new Set<Promise<unknown>>();
const inFlightClears = new Set<Promise<unknown>>();
const refWriteChains = new Map<string, Promise<unknown>>();
/** The newest chunk the reader crossed the midpoint for, per ref. */
const olderPrefetchFor = new Map<string, string>();
// A ref whose serving peer refused an outline view keeps to the legacy full
// window for this page's connection, cache and paging included.
const outlineFallbackRefs = new Set<string>();
// A delta replaces just its target. Reuse notices only when this holder's
// input produced the session's current header. A cache restore or another
// holder's capture supersedes that header. Weak keys keep live bodies out of it.
const overlayHeaders = new WeakMap<Record<string, OverlayItem>, CachedSessionHeader>();

let suppressionReader: (ref: string, access?: CacheAccess) => boolean = () => false;
let repairRequester: ((client: AppwireClientLike, ref: string) => void) | undefined;
let onCommitted: ((session: OutlineSession, coveredCursor?: string) => void) | undefined;
let archivedReader: (ref: string) => boolean | undefined = () => undefined;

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

/** The one cache port this tab writes through. */
export function currentTranscriptCachePort(): TranscriptCachePort {
  portInstance ??= defaultTranscriptCachePort();
  return portInstance;
}

/** Returns the active cache port, or undefined when durable storage is unavailable. */
export function tryCurrentTranscriptCachePort(): TranscriptCachePort | undefined {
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

export async function putOutlineSafely(write: OutlineCacheWrite): Promise<CacheWriteOutcome> {
  const port = tryCurrentTranscriptCachePort();
  if (port === undefined) return "skipped";
  try {
    return await port.putOutline(write);
  } catch {
    return "skipped";
  }
}

export async function readOutlineFenceNow(refs: readonly string[]): Promise<CacheFence | undefined> {
  const port = tryCurrentTranscriptCachePort();
  if (port === undefined) return undefined;
  return withTimeout(
    port.readFence(transcriptCacheHubScope(), refs).catch(() => undefined),
    OUTLINE_OPEN_LOOKUP_MS,
    undefined as CacheFence | undefined,
  );
}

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

export function trackWrite<T>(work: Promise<T>): Promise<T> {
  inFlightWrites.add(work);
  void work.then(
    () => inFlightWrites.delete(work),
    () => inFlightWrites.delete(work),
  );
  return work;
}

export function trackClear<T>(clear: Promise<T>): Promise<T> {
  inFlightClears.add(clear);
  void clear.then(() => inFlightClears.delete(clear));
  return clear;
}

export async function waitForInFlightClears(): Promise<void> {
  while (inFlightClears.size) await Promise.allSettled(inFlightClears);
}

export function serializeRefWrite<T>(ref: string, work: () => Promise<T>): Promise<T> {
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

function sharedAdmission(): EntryWriteAdmission {
  return outlineWriteAdmission();
}

/** Test-only: the retained-bytes snapshot the browser guard inspects. */
export function getOutlineAdmissionSnapshotForTests(): EntryWriteAdmissionSnapshot {
  return outlineWriteAdmission().snapshotForTesting();
}

/** Install the store's clear-suppression predicate. */
export function setOutlineWriteSuppressionReader(reader: (ref: string, access?: CacheAccess) => boolean): void {
  suppressionReader = reader;
}

export function isOutlineWriteSuppressed(ref: string, access?: CacheAccess): boolean {
  return suppressionReader(ref, access);
}

/** Install the navigation store's archive decision reader. */
export function setOutlineArchivedReader(reader: (ref: string) => boolean | undefined): void {
  archivedReader = reader;
}

export function readOutlineArchived(ref: string): boolean | undefined {
  return archivedReader(ref);
}

/** Install the store's authoritative repair-read requester. */
export function setOutlineRepairRequester(requester: (client: AppwireClientLike, ref: string) => void): void {
  repairRequester = requester;
}

export function notifyOutlineRepairNeeded(client: AppwireClientLike, ref: string): void {
  repairRequester?.(client, ref);
}

export function setOutlineCommitListener(listener: (session: OutlineSession, coveredCursor?: string) => void): void {
  onCommitted = listener;
}

export function notifyOutlineCommitted(session: OutlineSession, coveredCursor?: string): void {
  onCommitted?.(session, coveredCursor);
}

export function publishCommitted(session: OutlineSession, write: OutlineCacheWrite, windowCursor?: string): void {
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
  notifyOutlineCommitted(session, windowCursor);
}

export function ensureSession(input: {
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

/** Whether a v5 outline session (a cache-backed display) exists for the ref. */
export function hasOutlineSession(ref: string): boolean {
  return sessions.has(ref);
}

/** The session whose failed batch needs replay from its last committed cut. */
export function pausedOutlineSession(ref: string): OutlineSession | undefined {
  const session = sessions.get(ref);
  return session?.paused ? session : undefined;
}

/** A refused write pauses new reads but leaves already displayed pages usable. */
export function readerOutlineSession(ref: string, access: CacheAccess = "display"): OutlineSession | undefined {
  const session = sessions.get(ref);
  return session?.cacheWritten &&
    !isOutlineWriteSuppressed(ref, access) &&
    tryCurrentTranscriptCachePort()?.readOutlineWindow
    ? session
    : undefined;
}

/** The durable frontier belongs to the session, not to a pane's visible rows. */
export function localOutlineSession(ref: string): OutlineSession | undefined {
  const session = readerOutlineSession(ref, "storage");
  return session?.paused ? undefined : session;
}

export function clearPendingLive(session: OutlineSession): void {
  const pending = session.pending;
  if (pending.timer !== undefined) {
    clearTimeout(pending.timer);
    pending.timer = undefined;
  }
  pending.items.clear();
  pending.turns.clear();
  pending.headerDirty = false;
}

export function stopOutlineRepair(session: OutlineSession): void {
  clearTimeout(session.repairTimer);
  session.repairTimer = undefined;
}

export function getOutlineSession(ref: string): OutlineSession | undefined {
  return sessions.get(ref);
}

/** Removes a session and its midpoint prefetch key together. */
export function takeOutlineSession(ref: string): OutlineSession | undefined {
  const session = sessions.get(ref);
  if (session === undefined) return undefined;
  sessions.delete(ref);
  olderPrefetchFor.delete(ref);
  return session;
}

/** Pauses every live session whose fence precedes a committed cache clear epoch. */
export function pauseSessionsBeforeClearEpoch(epoch: number): void {
  for (const session of sessions.values()) {
    if (session.fence.clearEpoch >= epoch) continue;
    session.paused = true;
    session.cacheWritten = false;
    clearPendingLive(session);
  }
}

export function isCapturedOutline(item: ItemModel): boolean {
  return capturedOutlines.has(item);
}

export function markCapturedOutline(item: ItemModel): void {
  capturedOutlines.add(item);
}

/** Records a midpoint prefetch key if it is not already claimed for this ref. */
export function claimOlderPrefetchKey(ref: string, requestKey: string): boolean {
  if (olderPrefetchFor.get(ref) === requestKey) return false;
  olderPrefetchFor.set(ref, requestKey);
  return true;
}

export function matchesOverlayHeader(overlay: Record<string, OverlayItem>, header: CachedSessionHeader): boolean {
  return overlayHeaders.get(overlay) === header;
}

export function recordOverlayHeader(overlay: Record<string, OverlayItem>, header: CachedSessionHeader): void {
  overlayHeaders.set(overlay, header);
}

/**
 * Binds one older-page read slot to the registry active at entry (either the
 * session's pending map or the module's uncached map) without exposing either
 * map across module boundaries.
 */
export function openOlderReadSlot(
  session: OutlineSession | undefined,
  client: AppwireClientLike,
  key: string,
): {
  readonly pending: PendingOlderPage | undefined;
  set: (read: PendingOlderPage) => void;
  isCurrent: (read: PendingOlderPage) => boolean;
  release: (read: PendingOlderPage) => void;
} {
  const reads = session?.client === client ? session.pendingOlder : uncachedOlderReads;
  return {
    pending: reads.get(key),
    set: (read) => {
      reads.set(key, read);
    },
    isCurrent: (read) => reads.get(key) === read,
    release: (read) => {
      if (reads.get(key) === read) reads.delete(key);
    },
  };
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

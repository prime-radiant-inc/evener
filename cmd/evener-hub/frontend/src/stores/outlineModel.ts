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
  HistoryState,
  ItemModel,
  OverlayItem,
  SnapshotIdentity,
  ThreadItem,
  ThreadItemPosition,
  ThreadModel,
  ThreadReadResponse,
  Turn,
  TurnModel,
} from "@evener/appwire-client";
import {
  comparePositions,
  isTranscriptChat,
  itemIsIdentityOnly,
  itemTextPresence,
  readDisposition,
  threadModelFromCache,
  wireItemToModel,
} from "@evener/appwire-client";
import { normalizeItemToOutline } from "./bodyHydrator";
import { filterOverlayNotices } from "./overlayNotices";
import { TRANSCRIPT_CACHE_LOOKUP_DEADLINE_MS, transcriptCacheKey } from "./transcriptCachePort";

/** The outline page size an outline-capable peer serves. */
export const OUTLINE_ITEM_LIMIT = 1000;
export const TRANSCRIPT_ITEM_PAGE_SIZE = 40;
/** Live frames coalesce into one cache write per window. */
export const OUTLINE_LIVE_WRITE_DEBOUNCE_MS = 250;
/** A paused session asks for repair at this pace, doubling while storage refuses. */
export const OUTLINE_REPAIR_RETRY_MS = 5_000;
export const OUTLINE_REPAIR_RETRY_MAX_MS = 300_000;
/** The lookup a first paint may spend before the network read owns the open. */
export const OUTLINE_OPEN_LOOKUP_MS = TRANSCRIPT_CACHE_LOOKUP_DEADLINE_MS;
// A session adopted without a cache lookup has no fence to write under; an
// epoch no store can hold makes every write attempt a refusal, so the session
// serves the hydrator and the display only.
export const NO_CACHE_FENCE: CacheFence = { clearEpoch: -1, refGenerations: {} };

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

export function withTimeout<T>(work: Promise<T>, ms: number, fallback: T): Promise<T> {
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

export function fencesEqual(left: CacheFence, right: CacheFence): boolean {
  if (left.clearEpoch !== right.clearEpoch) return false;
  const leftKeys = Object.keys(left.refGenerations);
  const rightKeys = Object.keys(right.refGenerations);
  if (leftKeys.length !== rightKeys.length) return false;
  return leftKeys.every((ref) => left.refGenerations[ref] === right.refGenerations[ref]);
}

export function earliestPosition(items: readonly ItemModel[]): ThreadItemPosition | undefined {
  let oldest: ThreadItemPosition | undefined;
  for (const item of items) {
    if (item.position === undefined) continue;
    if (oldest === undefined || comparePositions(item.position, oldest) < 0) oldest = item.position;
  }
  return oldest;
}

/** True when both overlays name the same slots with the same live items. */
export function overlaysEqual(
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

export function validatedWindow(cached: CachedSessionOutline): boolean {
  if (cached.meta.outlineValidated !== true) return false;
  if (cached.items.length === 0 && cached.meta.oldestOutlinePosition !== undefined) return false;
  return comparePositions(cached.items.at(-1)?.position, cached.meta.newestOutlinePosition) === 0;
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

export function authorityOf(response: {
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

export function authorityFromMeta(meta: CachedSessionMeta): CacheSourceAuthority {
  return {
    bootGeneration: meta.bootGeneration,
    epoch: meta.epoch,
    incarnation: meta.incarnation,
    snapshotLength: meta.snapshotLength,
  };
}

/** The outline row for one positioned, complete item. */
export function outlineRowOf(item: ItemModel): CachedOutlineItem | undefined {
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

export function outlineItemsOfModel(model: ThreadModel): CachedOutlineItem[] {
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
export function outlineRowsOfWire(items: readonly ThreadItem[]): CachedOutlineItem[] {
  return items.flatMap((item) => {
    const row = outlineRowOf(wireItemToModel(item));
    return row === undefined ? [] : [row];
  });
}

/** The rows a delta response names, in the cache's shape. */
export function changedRowsOf(changes: ThreadReadResponse["changes"]): {
  items: CachedOutlineItem[];
  turns: CachedTurnScalars[];
} {
  const turns = changes?.turns ?? [];
  return {
    items: outlineRowsOfWire([...turns.flatMap((turn) => turn.items ?? []), ...(changes?.items ?? [])]),
    turns: turns.map(wireTurnScalarOf),
  };
}

export function turnScalarOf(turn: TurnModel): CachedTurnScalars {
  const { id: _id, items: _items, ...metadata } = turn;
  return {
    turnId: turn.id,
    ...(turn.version === undefined ? {} : { version: turn.version }),
    metadata,
  };
}

export function wireTurnScalarOf(turn: Turn): CachedTurnScalars {
  const { id: _id, items: _items, ...metadata } = turn;
  return {
    turnId: turn.id,
    ...(turn.version === undefined ? {} : { version: turn.version }),
    metadata: metadata as CachedTurnScalars["metadata"],
  };
}

export function displayHeader(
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

export function headerForSession(
  session: { readonly ref: string; readonly outlineComplete: boolean; readonly olderCursor: string | undefined },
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

export function metaFor(
  session: {
    readonly cacheKey: string;
    readonly hubScope: string;
    readonly ref: string;
    readonly requestedRefs: readonly string[];
    readonly header: CachedSessionHeader | undefined;
  },
  authority: CacheSourceAuthority,
  outlineComplete: boolean,
  oldest: ThreadItemPosition | undefined,
  archived: boolean | undefined,
  header: CachedSessionMeta["cachedHeader"] = session.header,
): CachedSessionMeta {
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

/** True when a delta response answers history this client no longer holds. */
export function outlineDeltaDiscarded(held: HistoryState | undefined, response: ThreadReadResponse): boolean {
  if (held === undefined) return false;
  if (response.deltaOnly !== true && response.replacedHeldHistory !== true) return false;
  return readDisposition(held, response) === "discard";
}

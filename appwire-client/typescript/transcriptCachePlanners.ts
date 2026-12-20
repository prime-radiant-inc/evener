// Storage-independent planning for the local transcript cache. Both the web
// IndexedDB port and the iOS SQLite store apply these results, so the fence,
// source-authority, delta/prepend, body-version, and eviction ordering rules
// live here once.

import { isUserAuthoredSteer } from "./askShared";
import { compareBootGeneration } from "./bootGeneration";
import type {
  CachedItemBody,
  CachedOutlineItem,
  CachedSessionMeta,
  CachedTurnScalars,
  CacheFence,
  CacheSourceAuthority,
  CacheWriteOutcome,
  ItemModel,
  OutlineCacheWrite,
} from "./model";
import { comparePositions } from "./model";
import { withAskEvidence } from "./transcriptHistory";
import { itemIsIdentityOnly } from "./transcriptItems";
import type { ThreadItemPosition } from "./types.gen";

/** A stored outline row: the shared record plus the keys a store needs. */
export interface TranscriptOutlineRow extends CachedOutlineItem {
  readonly cacheKey: string;
  readonly posEntry: number;
  readonly posItem: number;
  readonly posSub: number;
}

export interface TranscriptTurnRow extends CachedTurnScalars {
  readonly cacheKey: string;
}

/** The cache key of one incarnation of one session. */
export function transcriptCacheKey(hubScope: string, hostId: string, sessionId: string, incarnation: string): string {
  return JSON.stringify([hubScope, hostId, sessionId, incarnation]);
}

/** Builds the fence a read returns, defaulting unseen refs to generation 0. */
export function transcriptCacheFence(
  clearEpoch: number,
  refs: readonly string[],
  generation: (ref: string) => number,
): CacheFence {
  const refGenerations: Record<string, number> = {};
  for (const ref of refs) refGenerations[ref] = generation(ref);
  return { clearEpoch, refGenerations };
}

/** True when a write's captured fence still matches durable storage. */
export function transcriptFenceHolds(
  fence: CacheFence,
  clearEpoch: number,
  refs: readonly string[],
  generation: (ref: string) => number,
): boolean {
  if (fence.clearEpoch !== clearEpoch) return false;
  return refs.every((ref) => (fence.refGenerations[ref] ?? 0) === generation(ref));
}

export function positionKey(position: ThreadItemPosition): string {
  return `${position.entry}:${position.item}:${position.sub ?? 0}`;
}

export function outlineRow(cacheKey: string, item: CachedOutlineItem): TranscriptOutlineRow {
  return {
    cacheKey,
    transcriptKey: item.transcriptKey,
    position: item.position,
    posEntry: item.position.entry,
    posItem: item.position.item,
    posSub: item.position.sub ?? 0,
    version: item.version,
    ...(item.textOmitted === true ? { textOmitted: true } : {}),
    ...(item.identityOnly === true ? { identityOnly: true } : {}),
    item: item.item,
  };
}

export function turnRow(cacheKey: string, turn: CachedTurnScalars): TranscriptTurnRow {
  return { cacheKey, turnId: turn.turnId, version: turn.version, metadata: turn.metadata };
}

export interface OutlineWritePlanInput {
  readonly write: OutlineCacheWrite;
  readonly stored: CachedSessionMeta | undefined;
  readonly storedItems: readonly TranscriptOutlineRow[];
  readonly storedTurns: readonly TranscriptTurnRow[];
  readonly clearEpoch: number;
  readonly generations: Readonly<Record<string, number>>;
  readonly now: number;
  /** IndexedDB supplies just the rows at the incoming keys. */
  readonly touchedOnly?: boolean;
}

export interface AppliedOutlineWrite {
  readonly outcome: "applied";
  readonly meta: CachedSessionMeta;
  readonly items: readonly TranscriptOutlineRow[];
  readonly turns: readonly TranscriptTurnRow[];
  readonly prunedCacheKeys: readonly string[];
}

export type OutlineWritePlan = AppliedOutlineWrite | { readonly outcome: Exclude<CacheWriteOutcome, "applied"> };

function authorityOutcome(
  stored: CachedSessionMeta | undefined,
  incoming: CacheSourceAuthority,
): "accept" | "ignored" | "source-authority" {
  if (stored === undefined) return "accept";
  const action = compareBootGeneration(stored.bootGeneration, incoming.bootGeneration);
  if (action === "ignore") return "ignored";
  if (action === "apply") {
    if (incoming.epoch < stored.epoch) return "source-authority";
    if (
      incoming.epoch === stored.epoch &&
      incoming.incarnation === stored.incarnation &&
      incoming.snapshotLength < stored.snapshotLength
    ) {
      return "source-authority";
    }
  }
  return "accept";
}

function durableItems(write: OutlineCacheWrite): CachedOutlineItem[] {
  return write.items.filter((item) => item.item.ephemeralFlush !== true);
}

export function isTranscriptChat(item: ItemModel): boolean {
  return (
    item.type === "userMessage" ||
    item.type === "agentMessage" ||
    (item.type === "steering" && isUserAuthoredSteer(item))
  );
}

export function isCompleteChat(row: CachedOutlineItem): boolean {
  return isTranscriptChat(row.item) && !row.identityOnly && !row.textOmitted && !row.item.bodyOmitted;
}

function mergeOutlineItem(rows: Map<string, TranscriptOutlineRow>, row: TranscriptOutlineRow): void {
  const key = positionKey(row.position);
  const existing = rows.get(key);
  // An identity-only row is a bodyless placeholder, so any real row at the
  // same version is strictly richer and replaces it.
  if (existing === undefined || row.version > existing.version) {
    rows.set(key, row);
    return;
  }
  if (row.version !== existing.version || row.transcriptKey !== existing.transcriptKey) return;
  if (
    (existing.identityOnly === true && row.identityOnly !== true) ||
    (isCompleteChat(row) && !isCompleteChat(existing))
  ) {
    rows.set(key, row);
    return;
  }
  const item = withAskEvidence(existing.item, row.item);
  if (item !== existing.item) rows.set(key, { ...existing, item });
}

function mergeTurn(rows: Map<string, TranscriptTurnRow>, row: TranscriptTurnRow): void {
  const existing = rows.get(row.turnId);
  if (existing === undefined || (row.version ?? 0) > (existing.version ?? 0)) rows.set(row.turnId, row);
}

function unionRefs(left: readonly string[], right: readonly string[]): string[] {
  return [...new Set([...left, ...right])];
}

function oldestOf(rows: readonly TranscriptOutlineRow[]): ThreadItemPosition | undefined {
  let oldest: ThreadItemPosition | undefined;
  for (const row of rows) {
    if (oldest === undefined || comparePositions(row.position, oldest) < 0) oldest = row.position;
  }
  return oldest;
}

export function compareOutlineRows(left: TranscriptOutlineRow, right: TranscriptOutlineRow): number {
  return comparePositions(left.position, right.position) || left.transcriptKey.localeCompare(right.transcriptKey);
}

function rowIsIdentityOnly(row: CachedOutlineItem): boolean {
  return row.identityOnly === true || itemIsIdentityOnly(row.item);
}

const encoder = new TextEncoder();

function outlineBytesOf(items: readonly TranscriptOutlineRow[], turns: readonly TranscriptTurnRow[]): number {
  return encoder.encode(JSON.stringify([items, turns])).byteLength;
}

/**
 * Plans one outline write against the stored session, refusing stale fences,
 * older sources, holes, and prepend cut mismatches before any store mutates.
 * Both adapters apply the returned rows, so the ordering rules live here once.
 */
export function planOutlineWrite(input: OutlineWritePlanInput): OutlineWritePlan {
  const { write, stored, now } = input;
  const refs = write.meta.requestedRefs;
  if (!transcriptFenceHolds(write.fence, input.clearEpoch, refs, (ref) => input.generations[ref] ?? 0)) {
    return { outcome: "stale-fence" };
  }
  const authority = authorityOutcome(stored, write.sourceAuthority);
  if (authority !== "accept") return { outcome: authority };

  const incoming = durableItems(write);
  let cacheKey: string;
  let items: Map<string, TranscriptOutlineRow>;
  let turns: Map<string, TranscriptTurnRow>;
  let prunedCacheKeys: readonly string[] = [];
  let incarnation: string;
  let snapshotLength: number;
  let outlineComplete: boolean;
  let oldest: ThreadItemPosition | undefined;
  let requestedRefs: readonly string[];
  let mergedIncomingItems: readonly CachedOutlineItem[] = incoming;

  if (write.mode === "replace") {
    cacheKey = write.cacheKey;
    incarnation = write.sourceAuthority.incarnation;
    snapshotLength = write.sourceAuthority.snapshotLength;
    items = new Map();
    for (const item of incoming) mergeOutlineItem(items, outlineRow(cacheKey, item));
    for (const held of input.storedItems) {
      const next = items.get(positionKey(held.position));
      if (
        held.cacheKey === cacheKey &&
        next?.transcriptKey === held.transcriptKey &&
        next.version === held.version &&
        isCompleteChat(held)
      ) {
        mergeOutlineItem(items, held);
      }
    }
    turns = new Map();
    for (const turn of write.turns) mergeTurn(turns, turnRow(cacheKey, turn));
    outlineComplete = write.meta.outlineComplete;
    oldest = oldestOf([...items.values()]) ?? write.meta.oldestOutlinePosition;
    requestedRefs = write.meta.requestedRefs;
    prunedCacheKeys = stored !== undefined && stored.cacheKey !== cacheKey ? [stored.cacheKey] : [];
  } else {
    if (stored === undefined) return { outcome: "session-missing" };
    if (write.sourceAuthority.incarnation !== stored.incarnation) return { outcome: "incarnation-mismatch" };
    if (stored.snapshotLength > write.sourceAuthority.snapshotLength) return { outcome: "source-authority" };
    cacheKey = stored.cacheKey;
    incarnation = stored.incarnation;
    items = new Map();
    for (const row of input.storedItems) mergeOutlineItem(items, row);
    turns = new Map();
    for (const row of input.storedTurns) mergeTurn(turns, row);
    if (write.mode === "delta") {
      if (write.baseSnapshotLength === undefined) return { outcome: "invalid" };
      if (write.baseSnapshotLength > stored.snapshotLength) return { outcome: "predecessor-gap" };
      const cut = stored.oldestOutlinePosition;
      const accepted: CachedOutlineItem[] = [];
      for (const item of incoming) {
        if (!stored.outlineComplete && cut !== undefined && comparePositions(item.position, cut) < 0) continue;
        accepted.push(item);
        mergeOutlineItem(items, outlineRow(cacheKey, item));
      }
      mergedIncomingItems = accepted;
      for (const turn of write.turns) mergeTurn(turns, turnRow(cacheKey, turn));
      snapshotLength = write.sourceAuthority.snapshotLength;
      outlineComplete = stored.outlineComplete;
      oldest = stored.oldestOutlinePosition ?? oldestOf([...items.values()]);
    } else {
      if (comparePositions(write.expectedOldestPosition, stored.oldestOutlinePosition) !== 0) {
        return { outcome: "prepend-position" };
      }
      if (write.pageSnapshotLength === undefined) return { outcome: "invalid" };
      if (write.pageSnapshotLength < stored.snapshotLength) return { outcome: "page-authority" };
      for (const item of incoming) mergeOutlineItem(items, outlineRow(cacheKey, item));
      for (const turn of write.turns) mergeTurn(turns, turnRow(cacheKey, turn));
      snapshotLength = stored.snapshotLength;
      outlineComplete = stored.outlineComplete || write.meta.outlineComplete;
      oldest = oldestOf([...items.values()]);
      if (comparePositions(stored.oldestOutlinePosition, oldest) < 0) oldest = stored.oldestOutlinePosition;
    }
    requestedRefs = unionRefs(stored.requestedRefs, write.meta.requestedRefs);
  }

  const finalItems = [...items.values()].sort(compareOutlineRows);
  let newest = finalItems.at(-1)?.position;
  const previousNewest = stored?.newestOutlinePosition;
  if (write.mode !== "replace" && previousNewest && (!newest || comparePositions(previousNewest, newest) > 0)) {
    newest = previousNewest;
  }
  const finalTurns = [...turns.values()].sort((left, right) => left.turnId.localeCompare(right.turnId));
  const finalTurnIds = new Set(finalTurns.map((row) => row.turnId));
  const cleanRows = !finalItems.some(rowIsIdentityOnly);
  const outlineValidated = write.mode === "replace" ? cleanRows : stored?.outlineValidated === true && cleanRows;
  const scalarOnly = new Set<string>();
  const provisional = new Set<string>();
  if (write.mode === "replace") {
    const itemTurns = new Set(finalItems.map((row) => row.item.turnId));
    for (const row of finalTurns) {
      if (!itemTurns.has(row.turnId)) scalarOnly.add(row.turnId);
    }
    for (const turnId of itemTurns) {
      if (!finalTurnIds.has(turnId)) provisional.add(turnId);
    }
  } else {
    const storedProvisional = new Set(stored?.provisionalTurnIds ?? []);
    for (const turnId of stored?.scalarOnlyTurnIds ?? []) scalarOnly.add(turnId);
    for (const turnId of storedProvisional) provisional.add(turnId);
    const incomingItemTurns = new Set<string>();
    for (const item of mergedIncomingItems) {
      incomingItemTurns.add(item.item.turnId);
      scalarOnly.delete(item.item.turnId);
      if (finalTurnIds.has(item.item.turnId)) provisional.delete(item.item.turnId);
      else provisional.add(item.item.turnId);
    }
    const storedTurnIds = new Set(input.storedTurns.map((row) => row.turnId));
    for (const turn of write.turns) {
      if (
        !incomingItemTurns.has(turn.turnId) &&
        !scalarOnly.has(turn.turnId) &&
        !storedProvisional.has(turn.turnId) &&
        !storedTurnIds.has(turn.turnId)
      ) {
        scalarOnly.add(turn.turnId);
      }
      provisional.delete(turn.turnId);
    }
  }
  const scalarOnlyTurnIds = [...scalarOnly].sort((left, right) => left.localeCompare(right));
  const provisionalTurnIds = [...provisional].sort((left, right) => left.localeCompare(right));
  const archived = write.meta.archived ?? stored?.archived;
  const meta: CachedSessionMeta = {
    cacheKey,
    hubScope: write.hubScope,
    hostId: write.meta.resolvedIdentity.hostId,
    sessionId: write.meta.resolvedIdentity.sessionId,
    requestedRefs,
    resolvedIdentity: { ...write.meta.resolvedIdentity, hubScope: write.hubScope, incarnation },
    incarnation,
    bootGeneration: write.sourceAuthority.bootGeneration,
    epoch: write.sourceAuthority.epoch,
    snapshotLength,
    outlineComplete,
    ...(outlineValidated ? { outlineValidated: true } : {}),
    ...(scalarOnlyTurnIds.length === 0 ? {} : { scalarOnlyTurnIds }),
    ...(provisionalTurnIds.length === 0 ? {} : { provisionalTurnIds }),
    oldestOutlinePosition: oldest,
    newestOutlinePosition: newest,
    cachedHeader: write.meta.cachedHeader ?? stored?.cachedHeader,
    savedAt: write.meta.savedAt,
    accessedAt: now,
    ...(archived === undefined ? {} : { archived }),
    outlineBytes: input.touchedOnly
      ? roughBytes(finalItems, finalTurns) +
        (write.mode === "replace" ? 0 : (stored?.outlineBytes ?? 0) - roughBytes(input.storedItems, input.storedTurns))
      : outlineBytesOf(finalItems, finalTurns),
    bodyBytes: 0,
  };
  return { outcome: "applied", meta, items: finalItems, turns: finalTurns, prunedCacheKeys };
}

function roughBytes(items: readonly TranscriptOutlineRow[], turns: readonly TranscriptTurnRow[]): number {
  return items.reduce(
    (sum, { item }) =>
      sum +
      256 +
      (isTranscriptChat(item) ? (item.bodyBytes ?? encoder.encode(item.text).byteLength) : item.text.length * 2),
    turns.length * 256,
  );
}

/** One session's size inputs. `key` identifies the row across callers, so a
 * store with a composite identity can keep its own delete fields. */
export interface EvictionSession<Key extends string = string> {
  readonly key: Key;
  readonly archived?: boolean;
  readonly outlineBytes: number;
  readonly bodyBytes: number;
  readonly accessedAt: number;
}

/** One stored body's size inputs, identified by its owning session and key. */
export interface EvictionBody<Key extends string = string> {
  readonly key: Key;
  readonly transcriptKey: string;
  readonly encodedBytes: number;
  readonly accessedAt: number;
}

export interface EvictionPlanInput<
  Key extends string,
  Session extends EvictionSession<Key>,
  Body extends EvictionBody<Key>,
> {
  readonly sessions: readonly Session[];
  readonly bodies: readonly Body[];
  readonly activeKey: Key;
  readonly incomingBytes: number;
  readonly maxBytes: number;
  readonly ttlMs: number;
  readonly now: number;
  /** Expire only sessions the caller marks archived; unarchived rows stay. */
  readonly expireOnlyArchived?: boolean;
  /** Stored rows the incoming write replaces; never evict them. */
  readonly replacedBodies?: readonly { readonly key: Key; readonly transcriptKey: string }[];
}

export interface EvictionPlan<
  Session extends EvictionSession<string> = EvictionSession,
  Body extends EvictionBody<string> = EvictionBody,
> {
  readonly deleteBodies: readonly Body[];
  readonly deleteSessions: readonly Session[];
  /** Remaining body bytes per surviving session key, after body deletions. */
  readonly bodyBytes: ReadonlyMap<string, number>;
  /** The cache total after every planned deletion. */
  readonly used: number;
}

/** True when a cached session has expired on TTL. */
export function isExpiredSession(
  session: Pick<EvictionSession, "archived" | "accessedAt">,
  now: number,
  ttlMs: number,
  expireOnlyArchived = false,
): boolean {
  return (!expireOnlyArchived || session.archived === true) && now - session.accessedAt > ttlMs;
}

/**
 * Orders eviction: expired sessions, then archived bodies, unarchived bodies,
 * active bodies, then whole non-active sessions (archived first). It deletes
 * only what the incoming bytes need and never the active session's outline.
 */
export function planEviction<Key extends string, Session extends EvictionSession<Key>, Body extends EvictionBody<Key>>(
  input: EvictionPlanInput<Key, Session, Body>,
): EvictionPlan<Session, Body> {
  const states = new Map<string, { session: Session; bodyBytes: number; deleted: boolean }>();
  for (const session of input.sessions) {
    states.set(session.key, { session, bodyBytes: session.bodyBytes, deleted: false });
  }
  const deleteSessions: Session[] = [];
  for (const [key, state] of states) {
    if (key !== input.activeKey && isExpiredSession(state.session, input.now, input.ttlMs, input.expireOnlyArchived)) {
      state.deleted = true;
      deleteSessions.push(state.session);
    }
  }
  let used = 0;
  for (const state of states.values()) {
    if (!state.deleted) used += state.session.outlineBytes + state.bodyBytes;
  }
  const deleteBodies: Body[] = [];
  const replaced = new Set((input.replacedBodies ?? []).map((row) => JSON.stringify([row.key, row.transcriptKey])));
  const archivedRank = (archived: boolean | undefined): number => (archived === true ? 0 : 1);
  if (used + input.incomingBytes > input.maxBytes) {
    const bodies = input.bodies
      .filter(
        (row) => states.get(row.key)?.deleted === false && !replaced.has(JSON.stringify([row.key, row.transcriptKey])),
      )
      .map((row) => ({ row, archived: archivedRank(states.get(row.key)?.session.archived) }))
      .sort((left, right) => {
        const leftActive = left.row.key === input.activeKey ? 1 : 0;
        const rightActive = right.row.key === input.activeKey ? 1 : 0;
        return (
          leftActive - rightActive ||
          left.archived - right.archived ||
          left.row.accessedAt - right.row.accessedAt ||
          left.row.key.localeCompare(right.row.key) ||
          left.row.transcriptKey.localeCompare(right.row.transcriptKey)
        );
      });
    for (const { row } of bodies) {
      if (used + input.incomingBytes <= input.maxBytes) break;
      const state = states.get(row.key);
      if (state === undefined || state.deleted) continue;
      state.bodyBytes -= row.encodedBytes;
      used -= row.encodedBytes;
      deleteBodies.push(row);
    }
  }
  if (used + input.incomingBytes > input.maxBytes) {
    const sessions = [...states]
      .filter(([key, state]) => !state.deleted && key !== input.activeKey)
      .sort(
        (left, right) =>
          archivedRank(left[1].session.archived) - archivedRank(right[1].session.archived) ||
          left[1].session.accessedAt - right[1].session.accessedAt ||
          left[0].localeCompare(right[0]),
      );
    for (const [, state] of sessions) {
      if (used + input.incomingBytes <= input.maxBytes) break;
      state.deleted = true;
      deleteSessions.push(state.session);
      used -= state.session.outlineBytes + state.bodyBytes;
    }
  }
  const bodyBytes = new Map<string, number>();
  for (const [key, state] of states) {
    if (!state.deleted) bodyBytes.set(key, state.bodyBytes);
  }
  return { deleteBodies, deleteSessions, bodyBytes, used };
}

export interface BodyWritePlanInput {
  readonly bodies: readonly CachedItemBody[];
  readonly stored: ReadonlyMap<string, Pick<CachedItemBody, "version" | "encodedBytes">>;
  readonly maxBytes: number;
}

export type BodyWritePlan =
  | { readonly outcome: "skipped" }
  | { readonly outcome: "noop" }
  | {
      readonly outcome: "write";
      readonly effective: readonly CachedItemBody[];
      readonly addedBytes: number;
      /** Stored rows this write replaces, which the fit check already counts. */
      readonly replaced: readonly string[];
    };

/**
 * Plans which bodies a write actually changes. A body larger than the whole
 * cache cap can never fit; a body already stored at an equal or newer version
 * is a no-op. The returned added bytes feed eviction and the post-eviction fit
 * check.
 */
export function planBodyWrite(input: BodyWritePlanInput): BodyWritePlan {
  const candidates = input.bodies.filter((body) => body.encodedBytes <= input.maxBytes);
  if (candidates.length === 0) return { outcome: "skipped" };
  let addedBytes = 0;
  const effective: CachedItemBody[] = [];
  const replaced: string[] = [];
  for (const candidate of candidates) {
    const existing = input.stored.get(candidate.transcriptKey);
    if (existing !== undefined && existing.version >= candidate.version) continue;
    addedBytes += candidate.encodedBytes - (existing?.encodedBytes ?? 0);
    effective.push(candidate);
    if (existing !== undefined) replaced.push(candidate.transcriptKey);
  }
  if (effective.length === 0) return { outcome: "noop" };
  return { outcome: "write", effective, addedBytes, replaced };
}

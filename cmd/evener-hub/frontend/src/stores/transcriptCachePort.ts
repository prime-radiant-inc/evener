import type {
  CachedItemBody,
  CachedOutlineItem,
  CachedSessionMeta,
  CachedSessionOutline,
  CachedTurnScalars,
  CacheFence,
  CacheSourceAuthority,
  CacheWriteOutcome,
  OutlineCacheWrite,
  ThreadItemPosition,
} from "@evener/appwire-client";
import { compareBootGeneration, comparePositions } from "@evener/appwire-client";

/** Web cache budget cap before the browser quota fraction is applied. */
export const TRANSCRIPT_CACHE_DEFAULT_MAX_BYTES = 256 * 1024 * 1024;
export const TRANSCRIPT_CACHE_TTL_MS = 30 * 24 * 60 * 60 * 1000;
export const TRANSCRIPT_CACHE_LOOKUP_DEADLINE_MS = 5_000;

export interface TranscriptCachePortOptions {
  maxBytes?: number;
  ttlMs?: number;
  now?: () => number;
  lookupDeadlineMs?: number;
}

/**
 * Storage-agnostic cache port for outline rows and hydrated item bodies. The
 * server transcript stays authoritative; every read can be refilled from it.
 * The two deletion fences are durable: a Clear bumps the hub's epoch and a ref
 * deletion bumps that ref's generation, and both survive eviction.
 */
export interface TranscriptCachePort {
  readonly kind: "indexeddb" | "ios-sqlite" | "memory";
  readFence(hubScope: string, refs: readonly string[]): Promise<CacheFence>;
  getSessionByRef(hubScope: string, ref: string): Promise<{ fence: CacheFence; session?: CachedSessionOutline }>;
  getSession(hubScope: string, cacheKey: string): Promise<{ fence: CacheFence; session?: CachedSessionOutline }>;
  putOutline(write: OutlineCacheWrite): Promise<CacheWriteOutcome>;
  getBodies(hubScope: string, cacheKey: string, keys: readonly string[]): Promise<Map<string, CachedItemBody>>;
  putBodies(
    hubScope: string,
    cacheKey: string,
    bodies: readonly CachedItemBody[],
    fence: CacheFence,
    requestedRefs: readonly string[],
  ): Promise<CacheWriteOutcome>;
  deleteSessionsByRefs(hubScope: string, refs: readonly string[]): Promise<void>;
  clear(hubScope: string): Promise<{ committed: boolean; epoch: number }>;
  count(hubScope: string): Promise<number | undefined>;
  subscribeWrites(listener: () => void): () => void;
  close(): void;
}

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

export interface TranscriptBodyRow extends CachedItemBody {
  readonly cacheKey: string;
}

export interface TranscriptSessionRefRow {
  hubScope: string;
  ref: string;
  cacheKey: string;
  updatedAt: number;
}

export interface TranscriptCacheStateRow {
  hubScope: string;
  clearEpoch: number;
}

export interface TranscriptRefGenerationRow {
  hubScope: string;
  ref: string;
  generation: number;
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

function mergeOutlineItem(rows: Map<string, TranscriptOutlineRow>, row: TranscriptOutlineRow): void {
  const key = positionKey(row.position);
  const existing = rows.get(key);
  if (existing === undefined || row.version > existing.version) rows.set(key, row);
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

function compareOutlineRows(left: TranscriptOutlineRow, right: TranscriptOutlineRow): number {
  return comparePositions(left.position, right.position) || left.transcriptKey.localeCompare(right.transcriptKey);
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

  if (write.mode === "replace") {
    cacheKey = write.cacheKey;
    incarnation = write.sourceAuthority.incarnation;
    snapshotLength = write.sourceAuthority.snapshotLength;
    items = new Map();
    for (const item of incoming) mergeOutlineItem(items, outlineRow(cacheKey, item));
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
      for (const item of incoming) {
        if (!stored.outlineComplete && cut !== undefined && comparePositions(item.position, cut) < 0) continue;
        mergeOutlineItem(items, outlineRow(cacheKey, item));
      }
      for (const turn of write.turns) mergeTurn(turns, turnRow(cacheKey, turn));
      snapshotLength = write.sourceAuthority.snapshotLength;
      outlineComplete = stored.outlineComplete;
      oldest = stored.oldestOutlinePosition;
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
      oldest = oldestOf([...items.values()]) ?? stored.oldestOutlinePosition;
    }
    requestedRefs = unionRefs(stored.requestedRefs, write.meta.requestedRefs);
  }

  const finalItems = [...items.values()].sort(compareOutlineRows);
  const finalTurns = [...turns.values()].sort((left, right) => left.turnId.localeCompare(right.turnId));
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
    oldestOutlinePosition: oldest,
    cachedHeader: write.meta.cachedHeader ?? stored?.cachedHeader,
    savedAt: write.meta.savedAt,
    accessedAt: now,
    outlineBytes: outlineBytesOf(finalItems, finalTurns),
    bodyBytes: 0,
  };
  return { outcome: "applied", meta, items: finalItems, turns: finalTurns, prunedCacheKeys };
}

export interface EvictionSession {
  readonly cacheKey: string;
  readonly outlineBytes: number;
  readonly bodyBytes: number;
  readonly accessedAt: number;
}

export interface EvictionBody {
  readonly cacheKey: string;
  readonly transcriptKey: string;
  readonly encodedBytes: number;
  readonly accessedAt: number;
}

export interface EvictionPlanInput {
  readonly sessions: readonly EvictionSession[];
  readonly bodies: readonly EvictionBody[];
  readonly activeCacheKey: string;
  readonly incomingBytes: number;
  readonly maxBytes: number;
  readonly ttlMs: number;
  readonly now: number;
  /** Stored rows the incoming write replaces; never evict them. */
  readonly replacedBodies?: readonly { readonly cacheKey: string; readonly transcriptKey: string }[];
}

export interface EvictionPlan {
  readonly deleteBodies: readonly { readonly cacheKey: string; readonly transcriptKey: string }[];
  readonly deleteSessions: readonly string[];
  /** Remaining body bytes per surviving session, after body deletions. */
  readonly bodyBytes: ReadonlyMap<string, number>;
  /** The cache total after every planned deletion. */
  readonly used: number;
}

interface SessionSize {
  outlineBytes: number;
  bodyBytes: number;
  accessedAt: number;
  deleted: boolean;
}

/**
 * Orders eviction for one write: expired sessions first, then non-active
 * bodies, then active bodies, then whole non-active sessions. It deletes only
 * as much as the incoming bytes need, never the active session's outline, and
 * reports the resulting total so a caller can skip optional bytes that still
 * do not fit.
 */
export function planEviction(input: EvictionPlanInput): EvictionPlan {
  const states = new Map<string, SessionSize>();
  for (const session of input.sessions) {
    states.set(session.cacheKey, {
      outlineBytes: session.outlineBytes,
      bodyBytes: session.bodyBytes,
      accessedAt: session.accessedAt,
      deleted: false,
    });
  }
  const deleteSessions: string[] = [];
  for (const [cacheKey, state] of states) {
    if (cacheKey !== input.activeCacheKey && input.now - state.accessedAt > input.ttlMs) {
      state.deleted = true;
      deleteSessions.push(cacheKey);
    }
  }
  let used = 0;
  for (const state of states.values()) {
    if (!state.deleted) used += state.outlineBytes + state.bodyBytes;
  }
  const deleteBodies: { cacheKey: string; transcriptKey: string }[] = [];
  const replaced = new Set(
    (input.replacedBodies ?? []).map((row) => JSON.stringify([row.cacheKey, row.transcriptKey])),
  );
  if (used + input.incomingBytes > input.maxBytes) {
    const bodies = input.bodies
      .filter(
        (row) =>
          states.get(row.cacheKey)?.deleted === false &&
          !replaced.has(JSON.stringify([row.cacheKey, row.transcriptKey])),
      )
      .sort((left, right) => {
        const leftActive = left.cacheKey === input.activeCacheKey ? 1 : 0;
        const rightActive = right.cacheKey === input.activeCacheKey ? 1 : 0;
        return (
          leftActive - rightActive ||
          left.accessedAt - right.accessedAt ||
          left.cacheKey.localeCompare(right.cacheKey) ||
          left.transcriptKey.localeCompare(right.transcriptKey)
        );
      });
    for (const row of bodies) {
      if (used + input.incomingBytes <= input.maxBytes) break;
      const state = states.get(row.cacheKey);
      if (state === undefined || state.deleted) continue;
      state.bodyBytes -= row.encodedBytes;
      used -= row.encodedBytes;
      deleteBodies.push({ cacheKey: row.cacheKey, transcriptKey: row.transcriptKey });
    }
  }
  if (used + input.incomingBytes > input.maxBytes) {
    const sessions = [...states]
      .filter(([cacheKey, state]) => !state.deleted && cacheKey !== input.activeCacheKey)
      .sort((left, right) => left[1].accessedAt - right[1].accessedAt || left[0].localeCompare(right[0]));
    for (const [cacheKey, state] of sessions) {
      if (used + input.incomingBytes <= input.maxBytes) break;
      state.deleted = true;
      deleteSessions.push(cacheKey);
      used -= state.outlineBytes + state.bodyBytes;
    }
  }
  const bodyBytes = new Map<string, number>();
  for (const [cacheKey, state] of states) {
    if (!state.deleted) bodyBytes.set(cacheKey, state.bodyBytes);
  }
  return { deleteBodies, deleteSessions, bodyBytes, used };
}

export interface BodyWritePlanInput {
  readonly bodies: readonly CachedItemBody[];
  readonly stored: ReadonlyMap<string, CachedItemBody>;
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

interface MemorySession {
  meta: CachedSessionMeta;
  items: Map<string, TranscriptOutlineRow>;
  turns: Map<string, TranscriptTurnRow>;
  bodies: Map<string, TranscriptBodyRow>;
}

function refKey(hubScope: string, ref: string): string {
  return JSON.stringify([hubScope, ref]);
}

/**
 * The in-memory port. It shares every ordering rule with the IndexedDB port and
 * adds none of its own; it exists for environments without durable storage and
 * for testing the installed-client flows.
 */
export class MemoryTranscriptCachePort implements TranscriptCachePort {
  readonly kind = "memory" as const;
  readonly #now: () => number;
  readonly #maxBytes: number;
  readonly #ttlMs: number;
  readonly #clearEpochs = new Map<string, number>();
  readonly #refGenerations = new Map<string, number>();
  readonly #sessions = new Map<string, MemorySession>();
  readonly #refs = new Map<string, string>();
  readonly #listeners = new Set<() => void>();

  constructor(options: TranscriptCachePortOptions = {}) {
    this.#now = options.now ?? Date.now;
    this.#maxBytes = options.maxBytes ?? TRANSCRIPT_CACHE_DEFAULT_MAX_BYTES;
    this.#ttlMs = options.ttlMs ?? TRANSCRIPT_CACHE_TTL_MS;
  }

  #generation(hubScope: string, ref: string): number {
    return this.#refGenerations.get(refKey(hubScope, ref)) ?? 0;
  }

  #fence(hubScope: string, refs: readonly string[]): CacheFence {
    return transcriptCacheFence(this.#clearEpochs.get(hubScope) ?? 0, refs, (ref) => this.#generation(hubScope, ref));
  }

  #findByIdentity(write: OutlineCacheWrite): CachedSessionMeta | undefined {
    for (const session of this.#sessions.values()) {
      const meta = session.meta;
      if (
        meta.hubScope === write.hubScope &&
        meta.hostId === write.meta.resolvedIdentity.hostId &&
        meta.sessionId === write.meta.resolvedIdentity.sessionId
      ) {
        return meta;
      }
    }
    return undefined;
  }

  #deleteSession(cacheKey: string): void {
    this.#sessions.delete(cacheKey);
    for (const [key, value] of [...this.#refs]) {
      if (value === cacheKey) this.#refs.delete(key);
    }
  }

  #writeRefs(meta: CachedSessionMeta): void {
    for (const [key, value] of [...this.#refs]) {
      if (value === meta.cacheKey) this.#refs.delete(key);
    }
    for (const ref of meta.requestedRefs) {
      this.#refs.set(refKey(meta.hubScope, ref), meta.cacheKey);
    }
  }

  #applyEviction(activeCacheKey: string, incomingBytes: number, replaced: readonly string[] = []): EvictionPlan {
    const sessions: EvictionSession[] = [];
    const bodies: EvictionBody[] = [];
    for (const session of this.#sessions.values()) {
      sessions.push({
        cacheKey: session.meta.cacheKey,
        outlineBytes: session.meta.outlineBytes,
        bodyBytes: session.meta.bodyBytes,
        accessedAt: session.meta.accessedAt,
      });
      for (const row of session.bodies.values()) {
        bodies.push({
          cacheKey: row.cacheKey,
          transcriptKey: row.transcriptKey,
          encodedBytes: row.encodedBytes,
          accessedAt: row.accessedAt,
        });
      }
    }
    const plan = planEviction({
      sessions,
      bodies,
      activeCacheKey,
      incomingBytes,
      maxBytes: this.#maxBytes,
      ttlMs: this.#ttlMs,
      now: this.#now(),
      replacedBodies: replaced.map((transcriptKey) => ({ cacheKey: activeCacheKey, transcriptKey })),
    });
    for (const row of plan.deleteBodies) this.#sessions.get(row.cacheKey)?.bodies.delete(row.transcriptKey);
    for (const cacheKey of plan.deleteSessions) this.#deleteSession(cacheKey);
    for (const [cacheKey, bodyBytes] of plan.bodyBytes) {
      const session = this.#sessions.get(cacheKey);
      if (session !== undefined && session.meta.bodyBytes !== bodyBytes) {
        session.meta = { ...session.meta, bodyBytes };
      }
    }
    return plan;
  }

  #notify(): void {
    for (const listener of [...this.#listeners]) {
      try {
        listener();
      } catch {
        // A listener fault must never fail the write that committed.
      }
    }
  }

  #snapshot(session: MemorySession): CachedSessionOutline {
    return {
      meta: session.meta,
      items: [...session.items.values()].sort(compareOutlineRows),
      turns: [...session.turns.values()],
    };
  }

  async readFence(hubScope: string, refs: readonly string[]): Promise<CacheFence> {
    return this.#fence(hubScope, refs);
  }

  async getSessionByRef(hubScope: string, ref: string): Promise<{ fence: CacheFence; session?: CachedSessionOutline }> {
    const cacheKey = this.#refs.get(refKey(hubScope, ref));
    const session = cacheKey === undefined ? undefined : this.#sessions.get(cacheKey);
    const fence = this.#fence(hubScope, session?.meta.requestedRefs ?? [ref]);
    if (session === undefined || session.meta.hubScope !== hubScope) return { fence };
    session.meta = { ...session.meta, accessedAt: this.#now() };
    return { fence, session: this.#snapshot(session) };
  }

  async getSession(hubScope: string, cacheKey: string): Promise<{ fence: CacheFence; session?: CachedSessionOutline }> {
    const session = this.#sessions.get(cacheKey);
    const fence = this.#fence(hubScope, session?.meta.requestedRefs ?? []);
    if (session === undefined || session.meta.hubScope !== hubScope) return { fence };
    session.meta = { ...session.meta, accessedAt: this.#now() };
    return { fence, session: this.#snapshot(session) };
  }

  async putOutline(write: OutlineCacheWrite): Promise<CacheWriteOutcome> {
    const now = this.#now();
    const refs = write.meta.requestedRefs;
    const generations: Record<string, number> = {};
    for (const ref of refs) generations[ref] = this.#generation(write.hubScope, ref);
    const stored = this.#findByIdentity(write);
    const plan = planOutlineWrite({
      write,
      stored,
      storedItems: stored === undefined ? [] : [...(this.#sessions.get(stored.cacheKey)?.items.values() ?? [])],
      storedTurns: stored === undefined ? [] : [...(this.#sessions.get(stored.cacheKey)?.turns.values() ?? [])],
      clearEpoch: this.#clearEpochs.get(write.hubScope) ?? 0,
      generations,
      now,
    });
    if (plan.outcome !== "applied") return plan.outcome;
    for (const key of plan.prunedCacheKeys) this.#deleteSession(key);
    const prior = this.#sessions.get(plan.meta.cacheKey);
    const bodies = prior?.bodies ?? new Map<string, TranscriptBodyRow>();
    let bodyBytes = 0;
    for (const row of bodies.values()) bodyBytes += row.encodedBytes;
    const meta: CachedSessionMeta = { ...plan.meta, bodyBytes };
    const session: MemorySession = {
      meta,
      items: new Map(plan.items.map((row) => [positionKey(row.position), row])),
      turns: new Map(plan.turns.map((row) => [row.turnId, row])),
      bodies,
    };
    this.#sessions.set(meta.cacheKey, session);
    this.#writeRefs(meta);
    this.#applyEviction(meta.cacheKey, 0);
    this.#notify();
    return "applied";
  }

  async getBodies(hubScope: string, cacheKey: string, keys: readonly string[]): Promise<Map<string, CachedItemBody>> {
    const found = new Map<string, CachedItemBody>();
    const session = this.#sessions.get(cacheKey);
    if (session === undefined || session.meta.hubScope !== hubScope) return found;
    const now = this.#now();
    for (const key of keys) {
      const row = session.bodies.get(key);
      if (row === undefined) continue;
      const bumped: TranscriptBodyRow = { ...row, accessedAt: now };
      session.bodies.set(key, bumped);
      found.set(key, bumped);
    }
    session.meta = { ...session.meta, accessedAt: now };
    return found;
  }

  async putBodies(
    hubScope: string,
    cacheKey: string,
    bodies: readonly CachedItemBody[],
    fence: CacheFence,
    requestedRefs: readonly string[],
  ): Promise<CacheWriteOutcome> {
    const now = this.#now();
    const clearEpoch = this.#clearEpochs.get(hubScope) ?? 0;
    if (!transcriptFenceHolds(fence, clearEpoch, requestedRefs, (ref) => this.#generation(hubScope, ref))) {
      return "stale-fence";
    }
    const session = this.#sessions.get(cacheKey);
    if (session === undefined) return "session-missing";
    const stored = new Map<string, CachedItemBody>();
    for (const row of session.bodies.values()) stored.set(row.transcriptKey, row);
    const bodyPlan = planBodyWrite({ bodies, stored, maxBytes: this.#maxBytes });
    if (bodyPlan.outcome === "skipped") return "skipped";
    if (bodyPlan.outcome === "noop") return "applied";
    const eviction = this.#applyEviction(cacheKey, Math.max(0, bodyPlan.addedBytes), bodyPlan.replaced);
    if (eviction.used + Math.max(0, bodyPlan.addedBytes) > this.#maxBytes) return "skipped";
    for (const candidate of bodyPlan.effective) {
      session.bodies.set(candidate.transcriptKey, { ...candidate, cacheKey, accessedAt: now });
    }
    let bodyBytes = 0;
    for (const row of session.bodies.values()) bodyBytes += row.encodedBytes;
    session.meta = { ...session.meta, bodyBytes, accessedAt: now };
    this.#notify();
    return "applied";
  }

  async deleteSessionsByRefs(hubScope: string, refs: readonly string[]): Promise<void> {
    for (const ref of refs) this.#refGenerations.set(refKey(hubScope, ref), this.#generation(hubScope, ref) + 1);
    const keys = new Set<string>();
    for (const ref of refs) {
      const cacheKey = this.#refs.get(refKey(hubScope, ref));
      if (cacheKey !== undefined) keys.add(cacheKey);
    }
    for (const key of keys) this.#deleteSession(key);
    this.#notify();
  }

  async clear(hubScope: string): Promise<{ committed: boolean; epoch: number }> {
    const epoch = (this.#clearEpochs.get(hubScope) ?? 0) + 1;
    this.#clearEpochs.set(hubScope, epoch);
    for (const [cacheKey, session] of [...this.#sessions]) {
      if (session.meta.hubScope === hubScope) this.#deleteSession(cacheKey);
    }
    this.#notify();
    return { committed: true, epoch };
  }

  async count(hubScope: string): Promise<number | undefined> {
    const now = this.#now();
    let total = 0;
    for (const session of this.#sessions.values()) {
      if (session.meta.hubScope === hubScope && now - session.meta.accessedAt <= this.#ttlMs) total += 1;
    }
    return total;
  }

  subscribeWrites(listener: () => void): () => void {
    this.#listeners.add(listener);
    return () => this.#listeners.delete(listener);
  }

  close(): void {
    this.#listeners.clear();
    this.#sessions.clear();
    this.#refs.clear();
  }
}

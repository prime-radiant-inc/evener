import type {
  CachedItemBody,
  CachedSessionMeta,
  CachedSessionOutline,
  CacheFence,
  CacheWriteOutcome,
  EvictionBody,
  EvictionPlan,
  EvictionSession,
  OutlineCacheWrite,
  ThreadItemPosition,
  TranscriptOutlineRow,
  TranscriptTurnRow,
} from "@evener/appwire-client";
import {
  compareOutlineRows,
  isExpiredSession,
  planBodyWrite,
  planEviction,
  planOutlineWrite,
  positionKey,
  transcriptCacheFence,
  transcriptFenceHolds,
} from "@evener/appwire-client";

export type {
  AppliedOutlineWrite,
  BodyWritePlan,
  BodyWritePlanInput,
  EvictionBody,
  EvictionPlan,
  EvictionPlanInput,
  EvictionSession,
  OutlineWritePlan,
  OutlineWritePlanInput,
  TranscriptOutlineRow,
  TranscriptTurnRow,
} from "@evener/appwire-client";
export {
  compareOutlineRows,
  isExpiredSession,
  outlineRow,
  planBodyWrite,
  planEviction,
  planOutlineWrite,
  positionKey,
  transcriptCacheFence,
  transcriptCacheKey,
  transcriptFenceHolds,
  turnRow,
} from "@evener/appwire-client";

/** Web cache budget cap before the browser quota fraction is applied. */
export const TRANSCRIPT_CACHE_DEFAULT_MAX_BYTES = 256 * 1024 * 1024;
export const TRANSCRIPT_CACHE_TTL_MS = 30 * 24 * 60 * 60 * 1000;
export const TRANSCRIPT_CACHE_LOOKUP_DEADLINE_MS = 5_000;

/** Resolves a cached session's current archive state from live navigation. */
export type TranscriptCacheArchiveLookup = (meta: CachedSessionMeta) => boolean | undefined;

export interface TranscriptCachePortOptions {
  /** Disk target for cleanup; excess may live between passes. */
  maxBytes?: number;
  ttlMs?: number;
  now?: () => number;
  lookupDeadlineMs?: number;
  /** Live archive state; stored metadata is the fallback when this returns undefined. */
  archiveLookup?: TranscriptCacheArchiveLookup;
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
  /** `readerOpened` marks a foreground open; background acquisition must not refresh recency. */
  getSessionByRef(
    hubScope: string,
    ref: string,
    readerOpened?: boolean,
  ): Promise<{ fence: CacheFence; session?: CachedSessionOutline }>;
  /**
   * Reads at most `limit` outline rows from the stored position order. Absent
   * `edge` reads the newest rows; `before` and `after` exclude the full
   * boundary position. Rows are chronological and `more` reports another local
   * row in the requested direction. Only IndexedDB implements this bounded read.
   */
  readOutlineWindow?(
    hubScope: string,
    ref: string,
    limit: number,
    edge?: { before: ThreadItemPosition } | { after: ThreadItemPosition },
    readerOpened?: boolean,
  ): Promise<{ fence: CacheFence; window?: CachedSessionOutline; more: boolean }>;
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
  setSessionArchived?(hubScope: string, refs: readonly string[], archived: boolean): Promise<void>;
  clear(hubScope: string): Promise<{ committed: boolean; epoch: number }>;
  count(hubScope: string): Promise<number | undefined>;
  subscribeWrites(listener: () => void): () => void;
  close(): void;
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

interface WebEvictionSession extends EvictionSession<string> {
  readonly cacheKey: string;
}

interface WebEvictionBody extends EvictionBody<string> {
  readonly cacheKey: string;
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

export function effectiveArchived(
  meta: CachedSessionMeta,
  lookup: TranscriptCacheArchiveLookup | undefined,
): boolean | undefined {
  const live = lookup?.(meta);
  return live === undefined ? meta.archived : live;
}

export function withEffectiveArchived(
  meta: CachedSessionMeta,
  lookup: TranscriptCacheArchiveLookup | undefined,
): CachedSessionMeta {
  const archived = effectiveArchived(meta, lookup);
  return archived === meta.archived ? meta : { ...meta, archived };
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
  readonly #archiveLookup?: TranscriptCacheArchiveLookup;
  readonly #clearEpochs = new Map<string, number>();
  readonly #refGenerations = new Map<string, number>();
  readonly #sessions = new Map<string, MemorySession>();
  readonly #refs = new Map<string, string>();
  readonly #listeners = new Set<() => void>();

  constructor(options: TranscriptCachePortOptions = {}) {
    this.#now = options.now ?? Date.now;
    this.#maxBytes = options.maxBytes ?? TRANSCRIPT_CACHE_DEFAULT_MAX_BYTES;
    this.#ttlMs = options.ttlMs ?? TRANSCRIPT_CACHE_TTL_MS;
    this.#archiveLookup = options.archiveLookup;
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

  #applyEviction(
    activeCacheKey: string,
    incomingBytes: number,
    replaced: readonly string[] = [],
  ): EvictionPlan<WebEvictionSession, WebEvictionBody> {
    const sessions: WebEvictionSession[] = [];
    const bodies: WebEvictionBody[] = [];
    for (const session of this.#sessions.values()) {
      sessions.push({
        key: session.meta.cacheKey,
        cacheKey: session.meta.cacheKey,
        outlineBytes: session.meta.outlineBytes,
        bodyBytes: session.meta.bodyBytes,
        accessedAt: session.meta.accessedAt,
        archived: effectiveArchived(session.meta, this.#archiveLookup),
      });
      for (const row of session.bodies.values()) {
        bodies.push({
          key: row.cacheKey,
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
      activeKey: activeCacheKey,
      incomingBytes,
      maxBytes: this.#maxBytes,
      ttlMs: this.#ttlMs,
      now: this.#now(),
      expireOnlyArchived: true,
      replacedBodies: replaced.map((transcriptKey) => ({ key: activeCacheKey, transcriptKey })),
    });
    for (const row of plan.deleteBodies) this.#sessions.get(row.cacheKey)?.bodies.delete(row.transcriptKey);
    for (const session of plan.deleteSessions) this.#deleteSession(session.cacheKey);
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
      meta: withEffectiveArchived(session.meta, this.#archiveLookup),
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

  async setSessionArchived(hubScope: string, refs: readonly string[], archived: boolean): Promise<void> {
    const cacheKeys = new Set<string>();
    for (const ref of refs) {
      const cacheKey = this.#refs.get(refKey(hubScope, ref));
      if (cacheKey !== undefined) cacheKeys.add(cacheKey);
    }
    let changed = false;
    for (const cacheKey of cacheKeys) {
      const session = this.#sessions.get(cacheKey);
      if (session !== undefined && session.meta.archived !== archived) {
        session.meta = { ...session.meta, archived };
        changed = true;
      }
    }
    if (changed) this.#notify();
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
      const effective = {
        archived: effectiveArchived(session.meta, this.#archiveLookup),
        accessedAt: session.meta.accessedAt,
      };
      if (session.meta.hubScope === hubScope && !isExpiredSession(effective, now, this.#ttlMs, true)) {
        total += 1;
      }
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

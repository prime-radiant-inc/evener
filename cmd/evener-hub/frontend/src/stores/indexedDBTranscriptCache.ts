import type {
  CachedItemBody,
  CachedSessionMeta,
  CachedSessionOutline,
  CacheFence,
  CacheWriteOutcome,
  OutlineCacheWrite,
  ThreadItemPosition,
} from "@evener/appwire-client";
import { comparePositions, isCompleteChat, isTranscriptChat } from "@evener/appwire-client";
import { normalizeItemToOutline } from "./bodyHydrator";
import { IDBConnection, nextTask, requestResult, transactionCompletion, tryAbortTransaction } from "./idbConnection";
import { SESSION_CACHE_DATABASE_NAME, SESSION_CACHE_DATABASE_VERSION } from "./sessionCacheSchema";
import type {
  TranscriptBodyRow,
  TranscriptCachePort,
  TranscriptCachePortOptions,
  TranscriptCacheStateRow,
  TranscriptOutlineRow,
  TranscriptRefGenerationRow,
  TranscriptSessionRefRow,
  TranscriptTurnRow,
} from "./transcriptCachePort";
import {
  planOutlineWrite,
  positionKey,
  TRANSCRIPT_CACHE_LOOKUP_DEADLINE_MS,
  transcriptCacheFence,
  transcriptFenceHolds,
} from "./transcriptCachePort";

/** The v6 schema. Derived stores from older versions are reset, never migrated. */
export const TRANSCRIPT_CACHE_DATABASE_VERSION = SESSION_CACHE_DATABASE_VERSION;

const CACHE_STATE_STORE = "cacheState";
const REF_GENERATION_STORE = "refGenerations";
const SESSION_META_STORE = "sessionMeta";
const SESSION_REF_STORE = "sessionRefs";
const OUTLINE_ITEM_STORE = "outlineItems";
const TURN_STORE = "turns";
const ITEM_BODY_STORE = "itemBodies";
const MESSAGE_TEXT_STORE = "messageText";

// These stores use compound keys starting with the session cache key.
const SESSION_RANGE_STORES = [OUTLINE_ITEM_STORE, TURN_STORE, ITEM_BODY_STORE, MESSAGE_TEXT_STORE] as const;
const DERIVED_TRANSCRIPT_STORES = [SESSION_META_STORE, SESSION_REF_STORE, ...SESSION_RANGE_STORES] as const;
const TRANSCRIPT_CACHE_STORES = [CACHE_STATE_STORE, REF_GENERATION_STORE, ...DERIVED_TRANSCRIPT_STORES] as const;
const SESSION_READ_STORES = [
  CACHE_STATE_STORE,
  REF_GENERATION_STORE,
  SESSION_REF_STORE,
  SESSION_META_STORE,
  OUTLINE_ITEM_STORE,
  TURN_STORE,
] as const;

// Every store version 4 or earlier could have left behind. The cache is
// rebuilt from the server, so the upgrade discards these instead of migrating.
const LEGACY_TRANSCRIPT_STORE_NAMES = [
  "records",
  "meta",
  "current",
  "currentMeta",
  "transcriptItems",
  "transcriptTurns",
  "transcriptCoverage",
  "transcriptMeta",
] as const;

const OUTLINE_INDEX = "cacheKey";
const IDENTITY_INDEX = "identity";
const HUB_INDEX = "hubScope";

const TRANSCRIPT_CACHE_OPEN_WAIT_MS = 10_000;
const TRANSCRIPT_CACHE_WRITE_DEADLINE_MS = 15_000;
const TRANSCRIPT_CACHE_SOFT_TARGET_BYTES = 512 * 1024 * 1024;
const RECENCY_BUCKET_MS = 60 * 60 * 1000;
const HOUSEKEEPING_IDLE_DELAY_MS = 30 * 1000;
const HOUSEKEEPING_INTERVAL_MS = 60 * 60 * 1000;
const HOUSEKEEPING_MAX_SESSIONS = 16;
const OPTIONAL_COOLDOWN_MS = 60 * 1000;

export function isQuotaExceededError(error: unknown): boolean {
  return error instanceof Error && error.name === "QuotaExceededError";
}

function hasStore(database: IDBDatabase, name: string): boolean {
  return database.objectStoreNames.contains(name);
}

async function pointRows<T>(store: IDBObjectStore, keys: IDBValidKey[]): Promise<T[]> {
  const unique = new Map(keys.map((key) => [JSON.stringify(key), key]));
  return (await Promise.all(Array.from(unique.values(), (key) => requestResult(store.get(key))))).filter(
    (row) => row !== undefined,
  );
}

function messageTextKey(row: TranscriptOutlineRow): IDBValidKey[] {
  return [row.cacheKey, row.transcriptKey, positionKey(row.position), row.version];
}

function itemAt(transaction: IDBTransaction, cacheKey: string, key: string): Promise<TranscriptOutlineRow | undefined> {
  return requestResult(
    transaction.objectStore(OUTLINE_ITEM_STORE).index("cacheKey_transcriptKey").get([cacheKey, key]),
  );
}

/** Rebuild only derived transcript data; fences and unrelated stores survive. */
export function upgradeTranscriptCache(database: IDBDatabase): void {
  for (const name of [...LEGACY_TRANSCRIPT_STORE_NAMES, ...DERIVED_TRANSCRIPT_STORES]) {
    if (hasStore(database, name)) database.deleteObjectStore(name);
  }
  if (!hasStore(database, CACHE_STATE_STORE)) {
    database.createObjectStore(CACHE_STATE_STORE, { keyPath: "hubScope" });
  }
  if (!hasStore(database, REF_GENERATION_STORE)) {
    database.createObjectStore(REF_GENERATION_STORE, { keyPath: ["hubScope", "ref"] });
  }
  const meta = database.createObjectStore(SESSION_META_STORE, { keyPath: "cacheKey" });
  meta.createIndex(IDENTITY_INDEX, ["hubScope", "hostId", "sessionId"], { unique: false });
  meta.createIndex(HUB_INDEX, "hubScope", { unique: false });
  const refs = database.createObjectStore(SESSION_REF_STORE, { keyPath: ["hubScope", "ref"] });
  refs.createIndex(OUTLINE_INDEX, "cacheKey", { unique: false });
  const items = database.createObjectStore(OUTLINE_ITEM_STORE, {
    keyPath: ["cacheKey", "posEntry", "posItem", "posSub"],
  });
  items.createIndex(OUTLINE_INDEX, "cacheKey", { unique: false });
  items.createIndex("cacheKey_transcriptKey", ["cacheKey", "transcriptKey"], { unique: false });
  const turns = database.createObjectStore(TURN_STORE, { keyPath: ["cacheKey", "turnId"] });
  turns.createIndex(OUTLINE_INDEX, "cacheKey", { unique: false });
  const bodies = database.createObjectStore(ITEM_BODY_STORE, { keyPath: ["cacheKey", "transcriptKey"] });
  bodies.createIndex(OUTLINE_INDEX, "cacheKey", { unique: false });
  bodies.createIndex("accessedAt", "accessedAt", { unique: false });
  database.createObjectStore(MESSAGE_TEXT_STORE);
}

export interface IndexedDBTranscriptCachePortOptions extends TranscriptCachePortOptions {
  indexedDB?: IDBFactory;
  keyRange?: typeof IDBKeyRange;
  databaseName?: string;
}

/**
 * The durable web port. Every mutation runs in one IndexedDB transaction that
 * re-reads both fences and the stored source authority, so a write captured
 * before a Clear, a ref deletion, an incarnation replacement, or an eviction
 * can never land afterwards.
 */
export class IndexedDBTranscriptCachePort implements TranscriptCachePort {
  readonly kind = "indexeddb" as const;
  readonly #connection: IDBConnection;
  readonly #keyRange: typeof IDBKeyRange;
  readonly #now: () => number;
  readonly #lookupDeadlineMs: number;
  readonly #maxBytes: number;
  readonly #listeners = new Set<() => void>();
  #housekeepingTimer: ReturnType<typeof setTimeout> | undefined;
  #quotaCleanup: Promise<void> | undefined;
  #isForeground: (meta: CachedSessionMeta) => boolean = () => false;
  #nextHousekeeping = 0;
  #skipOptionalUntil = 0;

  constructor(options: IndexedDBTranscriptCachePortOptions = {}) {
    const indexedDB = options.indexedDB ?? globalThis.indexedDB;
    if (indexedDB === undefined) throw new Error("IndexedDBTranscriptCachePort requires an indexedDB factory");
    this.#keyRange = options.keyRange ?? globalThis.IDBKeyRange;
    this.#now = options.now ?? Date.now;
    this.#lookupDeadlineMs = options.lookupDeadlineMs ?? TRANSCRIPT_CACHE_LOOKUP_DEADLINE_MS;
    this.#maxBytes = options.maxBytes ?? TRANSCRIPT_CACHE_SOFT_TARGET_BYTES;
    this.#connection = new IDBConnection({
      indexedDB,
      databaseName: options.databaseName ?? SESSION_CACHE_DATABASE_NAME,
      databaseVersion: TRANSCRIPT_CACHE_DATABASE_VERSION,
      waitMs: TRANSCRIPT_CACHE_OPEN_WAIT_MS,
      upgrade: upgradeTranscriptCache,
      errors: {
        open: () => new Error("transcript cache database open failed"),
        blocked: () => new Error("transcript cache database open blocked"),
        superseded: () => new Error("transcript cache database connection was superseded"),
        timeout: () => new Error("transcript cache database open timed out"),
      },
      reportDiagnostic: () => {
        // Storage diagnostics belong to the caller's telemetry, not this port.
      },
    });
  }

  async #run<T>(
    stores: readonly string[],
    mode: IDBTransactionMode,
    timeoutMs: number,
    operation: (transaction: IDBTransaction, complete: Promise<void>) => Promise<T>,
    database?: IDBDatabase,
    outcome?: { cacheIntact?: boolean },
  ): Promise<T> {
    let transaction: IDBTransaction | undefined;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const deadline = new Promise<never>((_resolve, reject) => {
      timer = setTimeout(() => {
        if (transaction !== undefined) {
          const rolledBack = tryAbortTransaction(transaction);
          if (outcome !== undefined) outcome.cacheIntact = rolledBack;
          if (database !== undefined && mode !== "readonly") this.#connection.retire(database);
        } else if (outcome !== undefined) {
          outcome.cacheIntact = true;
        }
        reject(new Error("transcript cache operation timed out; durable outcome is unknown"));
      }, timeoutMs);
    });
    try {
      database ??= await Promise.race([this.#connection.open(), deadline]);
      const opened = database.transaction([...stores], mode);
      transaction = opened;
      const complete = transactionCompletion(opened, "abort");
      void complete.catch(() => {});
      const work = (async () => {
        try {
          return await operation(opened, complete);
        } catch (error) {
          const rolledBack = tryAbortTransaction(opened);
          const committed = await complete.then(
            () => true,
            () => false,
          );
          if (outcome !== undefined) outcome.cacheIntact = rolledBack || !committed;
          throw error;
        }
      })();
      return await Promise.race([work, deadline]);
    } finally {
      clearTimeout(timer);
    }
  }

  async #read<T>(
    stores: readonly string[],
    operation: (transaction: IDBTransaction, complete: Promise<void>) => Promise<T>,
  ): Promise<T> {
    return this.#run(stores, "readonly", this.#lookupDeadlineMs, operation);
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

  async #fenceIn(transaction: IDBTransaction, hubScope: string, refs: readonly string[]): Promise<CacheFence> {
    const state = (await requestResult(transaction.objectStore(CACHE_STATE_STORE).get(hubScope))) as
      | TranscriptCacheStateRow
      | undefined;
    const generations: Record<string, number> = {};
    const generationStore = transaction.objectStore(REF_GENERATION_STORE);
    for (const ref of refs) {
      const row = (await requestResult(generationStore.get([hubScope, ref]))) as TranscriptRefGenerationRow | undefined;
      generations[ref] = row?.generation ?? 0;
    }
    return transcriptCacheFence(state?.clearEpoch ?? 0, refs, (ref) => generations[ref] ?? 0);
  }

  #outlineRows(transaction: IDBTransaction, cacheKey: string): Promise<TranscriptOutlineRow[]> {
    return requestResult(
      transaction.objectStore(OUTLINE_ITEM_STORE).index(OUTLINE_INDEX).getAll(this.#keyRange.only(cacheKey)),
    ) as Promise<TranscriptOutlineRow[]>;
  }

  #turnRows(transaction: IDBTransaction, cacheKey: string): Promise<TranscriptTurnRow[]> {
    return requestResult(
      transaction.objectStore(TURN_STORE).index(OUTLINE_INDEX).getAll(this.#keyRange.only(cacheKey)),
    ) as Promise<TranscriptTurnRow[]>;
  }

  async #findStoredMeta(transaction: IDBTransaction, write: OutlineCacheWrite): Promise<CachedSessionMeta | undefined> {
    const identity = write.meta.resolvedIdentity;
    return requestResult(
      transaction
        .objectStore(SESSION_META_STORE)
        .index(IDENTITY_INDEX)
        .get([write.hubScope, identity.hostId, identity.sessionId]),
    );
  }

  async #deleteByIndex(
    transaction: IDBTransaction,
    storeName: string,
    indexName: string,
    value: string,
  ): Promise<void> {
    const store = transaction.objectStore(storeName);
    const keys = (await requestResult(store.index(indexName).getAllKeys(this.#keyRange.only(value)))) as IDBValidKey[];
    for (const key of keys) store.delete(key);
  }

  async #deleteSessionRows(transaction: IDBTransaction, cacheKey: string): Promise<void> {
    const range = this.#keyRange.bound([cacheKey], [cacheKey, []], false, true);
    for (const name of SESSION_RANGE_STORES) transaction.objectStore(name).delete(range);
    await this.#deleteByIndex(transaction, SESSION_REF_STORE, OUTLINE_INDEX, cacheKey);
    transaction.objectStore(SESSION_META_STORE).delete(cacheKey);
  }

  /** Re-open activity at most once an hour, keeping the user's real recency. */
  #touch(meta: CachedSessionMeta, now: number): CachedSessionMeta {
    if (Math.floor(meta.accessedAt / RECENCY_BUCKET_MS) === Math.floor(now / RECENCY_BUCKET_MS)) return meta;
    return { ...meta, accessedAt: now };
  }

  async #recordOpen(db: IDBDatabase, ref: string, opened: CachedSessionMeta, fence: CacheFence): Promise<void> {
    // The preview still needs a second fence read. Queue its transaction before
    // this optional writer can take the same stores.
    await nextTask();
    await this.#run(
      [CACHE_STATE_STORE, REF_GENERATION_STORE, SESSION_REF_STORE, SESSION_META_STORE],
      "readwrite",
      TRANSCRIPT_CACHE_WRITE_DEADLINE_MS,
      async (tx, committed) => {
        await this.#touchIfCurrent(tx, ref, opened, fence);
        await committed;
      },
      db,
    );
  }

  async #touchIfCurrent(tx: IDBTransaction, ref: string, opened: CachedSessionMeta, fence: CacheFence): Promise<void> {
    const { hubScope, cacheKey, requestedRefs, accessedAt } = opened;
    const refRow: TranscriptSessionRefRow | undefined = await requestResult(
      tx.objectStore(SESSION_REF_STORE).get([hubScope, ref]),
    );
    // The cache key identifies the session incarnation. A clear or deletion can
    // recreate that same key, so the original read's fences must still hold.
    if (refRow?.cacheKey !== cacheKey) return;
    const durable = await this.#fenceIn(tx, hubScope, requestedRefs);
    if (!transcriptFenceHolds(fence, durable.clearEpoch, requestedRefs, (r) => durable.refGenerations[r] ?? 0)) return;
    const store = tx.objectStore(SESSION_META_STORE);
    const current: CachedSessionMeta | undefined = await requestResult(store.get(cacheKey));
    if (!current || current.accessedAt >= accessedAt) return;
    const bumped = this.#touch(current, accessedAt);
    if (bumped !== current) await requestResult(store.put(bumped));
  }

  /** One pending pass at a time; a quota rejection may pull it forward. */
  #scheduleHousekeeping(quotaKey?: string): void {
    if (quotaKey === undefined && this.#housekeepingTimer !== undefined) return;
    clearTimeout(this.#housekeepingTimer);
    const run = () => {
      this.#housekeepingTimer = undefined;
      this.#nextHousekeeping = this.#now() + HOUSEKEEPING_INTERVAL_MS;
      this.#quotaCleanup = this.#housekeep(quotaKey);
    };
    const delay = Math.max(HOUSEKEEPING_IDLE_DELAY_MS, this.#nextHousekeeping - this.#now());
    if (quotaKey === undefined) this.#housekeepingTimer = setTimeout(run, delay);
    else run();
  }

  async #housekeep(quotaKey?: string): Promise<void> {
    const pressure = quotaKey !== undefined;
    try {
      await this.#run(
        DERIVED_TRANSCRIPT_STORES,
        "readwrite",
        TRANSCRIPT_CACHE_WRITE_DEADLINE_MS,
        async (transaction, complete) => {
          const metaStore = transaction.objectStore(SESSION_META_STORE);
          const order = (await requestResult(metaStore.getAll())) as CachedSessionMeta[];
          let total = order.reduce((sum, meta) => sum + meta.outlineBytes + meta.bodyBytes, 0);
          const goal = pressure ? Math.min(this.#maxBytes, Math.floor(total * 0.9)) : this.#maxBytes;
          if (total <= goal) return complete;
          order.sort((a, b) => Number(!!b.archived) - Number(!!a.archived) || a.accessedAt - b.accessedAt);
          let victims = 0;
          for (const meta of order) {
            if (total <= goal || victims >= HOUSEKEEPING_MAX_SESSIONS) break;
            if (meta.bodyBytes === 0 || (!pressure && this.#isForeground(meta))) continue;
            const range = this.#keyRange.bound([meta.cacheKey], [meta.cacheKey, []], false, true);
            transaction.objectStore(ITEM_BODY_STORE).delete(range);
            metaStore.put({ ...meta, bodyBytes: 0 });
            total -= meta.bodyBytes;
            victims += 1;
          }
          if (pressure) {
            for (const meta of order) {
              if (total <= goal || victims >= HOUSEKEEPING_MAX_SESSIONS) break;
              if (meta.cacheKey === quotaKey || this.#isForeground(meta) || meta.outlineBytes === 0) continue;
              await this.#deleteSessionRows(transaction, meta.cacheKey);
              total -= meta.outlineBytes;
              victims += 1;
            }
          }
          await complete;
        },
      );
    } catch {
      // Cleanup is opportunistic; a fault leaves the cache usable for the next pass.
    }
  }

  /**
   * Called when a write transaction is rejected. A quota rejection pauses
   * optional writes for one cooldown and asks for one early cleanup pass.
   */
  #quotaFailure(error: unknown, cacheKey: string): boolean {
    if (!isQuotaExceededError(error)) return false;
    const now = this.#now();
    if (this.#skipOptionalUntil > now) return true;
    this.#skipOptionalUntil = now + OPTIONAL_COOLDOWN_MS;
    this.#scheduleHousekeeping(cacheKey);
    return true;
  }

  async #replaceRefs(transaction: IDBTransaction, meta: CachedSessionMeta, now: number): Promise<void> {
    const store = transaction.objectStore(SESSION_REF_STORE);
    await this.#deleteByIndex(transaction, SESSION_REF_STORE, OUTLINE_INDEX, meta.cacheKey);
    for (const ref of meta.requestedRefs) {
      store.put({ hubScope: meta.hubScope, ref, cacheKey: meta.cacheKey, updatedAt: now });
    }
  }

  async readFence(hubScope: string, refs: readonly string[]): Promise<CacheFence> {
    return this.#read([CACHE_STATE_STORE, REF_GENERATION_STORE], async (transaction, complete) => {
      const fence = await this.#fenceIn(transaction, hubScope, refs);
      await complete;
      return fence;
    });
  }

  async #readRefSession<T>(
    hubScope: string,
    ref: string,
    readerOpened: boolean,
    read: (transaction: IDBTransaction, meta: CachedSessionMeta) => Promise<T>,
  ): Promise<{ fence: CacheFence; meta?: CachedSessionMeta; value?: T }> {
    if (readerOpened) this.#isForeground = (meta) => meta.hubScope === hubScope && meta.requestedRefs.includes(ref);
    const now = this.#now();
    return this.#read([...SESSION_READ_STORES], async (transaction, complete) => {
      const refRow = (await requestResult(transaction.objectStore(SESSION_REF_STORE).get([hubScope, ref]))) as
        | TranscriptSessionRefRow
        | undefined;
      const meta =
        refRow === undefined
          ? undefined
          : ((await requestResult(transaction.objectStore(SESSION_META_STORE).get(refRow.cacheKey))) as
              | CachedSessionMeta
              | undefined);
      const fence = await this.#fenceIn(transaction, hubScope, meta?.requestedRefs ?? [ref]);
      if (meta === undefined || meta.hubScope !== hubScope) {
        await complete;
        return { fence };
      }
      const value = await read(transaction, meta);
      const bumped = readerOpened && now > meta.accessedAt ? this.#touch(meta, now) : meta;
      await complete;
      if (bumped !== meta) void this.#recordOpen(transaction.db, ref, bumped, fence).catch(() => {});
      return { fence, meta: bumped, value };
    });
  }

  async getSessionByRef(
    hubScope: string,
    ref: string,
    readerOpened = false,
  ): Promise<{ fence: CacheFence; session?: CachedSessionOutline }> {
    const result = await this.#readRefSession(hubScope, ref, readerOpened, async (transaction, meta) => ({
      items: await this.#outlineRows(transaction, meta.cacheKey),
      turns: await this.#turnRows(transaction, meta.cacheKey),
    }));
    if (result.meta === undefined || result.value === undefined) return { fence: result.fence };
    return { fence: result.fence, session: { meta: result.meta, ...result.value } };
  }

  #windowOutlineRows(
    transaction: IDBTransaction,
    cacheKey: string,
    limit: number,
    edge: { before: ThreadItemPosition } | { after: ThreadItemPosition } | undefined,
  ): Promise<{ items: TranscriptOutlineRow[]; more: boolean }> {
    const keyOf = (position: ThreadItemPosition): IDBValidKey => [
      cacheKey,
      position.entry,
      position.item,
      position.sub ?? 0,
    ];
    let range: IDBKeyRange;
    let direction: IDBCursorDirection;
    if (edge === undefined) {
      range = this.#keyRange.bound([cacheKey], [cacheKey, []], false, true);
      direction = "prev";
    } else if ("before" in edge) {
      range = this.#keyRange.bound([cacheKey], keyOf(edge.before), false, true);
      direction = "prev";
    } else {
      range = this.#keyRange.bound(keyOf(edge.after), [cacheKey, []], true, true);
      direction = "next";
    }
    return new Promise((resolve, reject) => {
      const rows: TranscriptOutlineRow[] = [];
      const request = transaction.objectStore(OUTLINE_ITEM_STORE).openCursor(range, direction);
      request.addEventListener("error", () => reject(request.error), { once: true });
      request.addEventListener("success", () => {
        const cursor = request.result;
        if (cursor === null || rows.length >= limit) {
          resolve({ items: direction === "prev" ? rows.reverse() : rows, more: cursor !== null });
          return;
        }
        rows.push(cursor.value as TranscriptOutlineRow);
        cursor.continue();
      });
    });
  }

  async readOutlineWindow(
    hubScope: string,
    ref: string,
    limit: number,
    edge?: { before: ThreadItemPosition } | { after: ThreadItemPosition },
    readerOpened = false,
  ): Promise<{ fence: CacheFence; window?: CachedSessionOutline; more: boolean }> {
    const max = Number.isFinite(limit) ? Math.max(0, Math.floor(limit)) : 0;
    const result = await this.#readRefSession(hubScope, ref, readerOpened, async (transaction, meta) => {
      const window = await this.#windowOutlineRows(transaction, meta.cacheKey, max, edge);
      const turnIds = new Set<string>();
      for (const row of window.items) turnIds.add(row.item.turnId);
      for (const turnId of meta.scalarOnlyTurnIds ?? []) turnIds.add(turnId);
      const turns = await pointRows<TranscriptTurnRow>(
        transaction.objectStore(TURN_STORE),
        [...turnIds].map((turnId) => [meta.cacheKey, turnId]),
      );
      turns.sort((left, right) => left.turnId.localeCompare(right.turnId));
      return { items: window.items, turns, more: window.more };
    });
    if (result.meta === undefined || result.value === undefined) return { fence: result.fence, more: false };
    return {
      fence: result.fence,
      window: { meta: result.meta, items: result.value.items, turns: result.value.turns },
      more: result.value.more,
    };
  }

  async getSession(hubScope: string, cacheKey: string): Promise<{ fence: CacheFence; session?: CachedSessionOutline }> {
    const now = this.#now();
    return this.#run(
      [CACHE_STATE_STORE, REF_GENERATION_STORE, SESSION_META_STORE, OUTLINE_ITEM_STORE, TURN_STORE],
      "readwrite",
      this.#lookupDeadlineMs,
      async (transaction, complete) => {
        const meta = (await requestResult(transaction.objectStore(SESSION_META_STORE).get(cacheKey))) as
          | CachedSessionMeta
          | undefined;
        const fence = await this.#fenceIn(transaction, hubScope, meta?.requestedRefs ?? []);
        if (meta === undefined || meta.hubScope !== hubScope) {
          await complete;
          return { fence };
        }
        const items = await this.#outlineRows(transaction, cacheKey);
        const turns = await this.#turnRows(transaction, cacheKey);
        const bumped = this.#touch(meta, now);
        if (bumped !== meta) transaction.objectStore(SESSION_META_STORE).put(bumped);
        await complete;
        return { fence, session: { meta: bumped, items, turns } };
      },
    );
  }

  async #putItem(transaction: IDBTransaction, row: TranscriptOutlineRow): Promise<number> {
    if (isCompleteChat(row)) {
      const preview = normalizeItemToOutline(row.item);
      if (preview.bodyOmitted) {
        const store = transaction.objectStore(MESSAGE_TEXT_STORE);
        const key = messageTextKey(row);
        if ((await requestResult(store.getKey(key))) === undefined) {
          store.delete(this.#keyRange.bound([row.cacheKey, row.transcriptKey], [row.cacheKey, row.transcriptKey, []]));
          store.put(row.item.text, key);
        }
        row = { ...row, item: preview };
      }
    }
    transaction.objectStore(OUTLINE_ITEM_STORE).put(row);
    return row.item.bodyBytes ?? row.item.text.length * 2;
  }

  async putOutline(write: OutlineCacheWrite): Promise<CacheWriteOutcome> {
    const now = this.#now();
    const refs = write.meta.requestedRefs;
    const outcome = await this.#run(
      TRANSCRIPT_CACHE_STORES,
      "readwrite",
      TRANSCRIPT_CACHE_WRITE_DEADLINE_MS,
      async (transaction, complete) => {
        const fence = await this.#fenceIn(transaction, write.hubScope, refs);
        const stored = await this.#findStoredMeta(transaction, write);
        const itemStore = transaction.objectStore(OUTLINE_ITEM_STORE);
        const turnStore = transaction.objectStore(TURN_STORE);
        const cacheKey = write.mode === "replace" ? write.cacheKey : (stored?.cacheKey ?? write.cacheKey);
        const storedItems = await pointRows<TranscriptOutlineRow>(
          itemStore,
          write.items.map(({ position: p }) => [cacheKey, p.entry, p.item, p.sub ?? 0]),
        );
        const turnIds = [
          ...new Set([
            ...write.turns.map((t) => t.turnId),
            ...write.items.filter((row) => row.item.ephemeralFlush !== true).map((row) => row.item.turnId),
          ]),
        ];
        const storedTurns =
          write.mode === "replace"
            ? []
            : await pointRows<TranscriptTurnRow>(
                turnStore,
                turnIds.map((turnId) => [cacheKey, turnId]),
              );
        const generations = fence.refGenerations;
        const plan = planOutlineWrite({
          write,
          stored,
          storedItems,
          storedTurns,
          clearEpoch: fence.clearEpoch,
          generations,
          now,
          touchedOnly: true,
        });
        if (plan.outcome !== "applied") {
          await complete;
          return plan.outcome;
        }
        for (const key of plan.prunedCacheKeys) await this.#deleteSessionRows(transaction, key);
        const same = stored?.cacheKey === plan.meta.cacheKey ? stored : undefined;
        const replace = write.mode === "replace" && same !== undefined;
        if (replace) {
          const range = this.#keyRange.bound([write.cacheKey], [write.cacheKey, []]);
          itemStore.delete(range);
          turnStore.delete(range);
          const textStore = transaction.objectStore(MESSAGE_TEXT_STORE);
          const keep = new Set(
            plan.items.filter((row) => isTranscriptChat(row.item)).map((row) => JSON.stringify(messageTextKey(row))),
          );
          for (const key of (await requestResult(textStore.getAllKeys(range))) as IDBValidKey[]) {
            if (!keep.has(JSON.stringify(key))) textStore.delete(key);
          }
        }
        const held = replace ? undefined : new Set([...storedItems, ...storedTurns]);
        for (const row of plan.items) if (!held?.has(row)) await this.#putItem(transaction, row);
        for (const row of plan.turns) if (!held?.has(row)) turnStore.put(row);
        if (
          !same ||
          same.requestedRefs.length !== plan.meta.requestedRefs.length ||
          !same.requestedRefs.every((ref) => plan.meta.requestedRefs.includes(ref))
        ) {
          await this.#replaceRefs(transaction, plan.meta, now);
        }
        transaction
          .objectStore(SESSION_META_STORE)
          .put({ ...plan.meta, bodyBytes: same?.bodyBytes ?? 0, accessedAt: same?.accessedAt ?? now });
        await complete;
        if (!same || plan.meta.outlineBytes > same.outlineBytes) this.#scheduleHousekeeping();
        return "applied" as const;
      },
    ).catch(async (error: unknown) => {
      if (!this.#quotaFailure(error, write.cacheKey)) throw error;
      await this.#quotaCleanup;
      return "skipped" as const;
    });
    if (outcome === "applied") {
      this.#notify();
    }
    return outcome;
  }

  async getBodies(hubScope: string, cacheKey: string, keys: readonly string[]): Promise<Map<string, CachedItemBody>> {
    return this.#read(
      [ITEM_BODY_STORE, MESSAGE_TEXT_STORE, SESSION_META_STORE, OUTLINE_ITEM_STORE],
      async (transaction, complete) => {
        const bodyStore = transaction.objectStore(ITEM_BODY_STORE);
        const metaStore = transaction.objectStore(SESSION_META_STORE);
        const meta = (await requestResult(metaStore.get(cacheKey))) as CachedSessionMeta | undefined;
        const found = new Map<string, CachedItemBody>();
        for (const key of meta?.hubScope === hubScope ? keys : []) {
          const chat = await itemAt(transaction, cacheKey, key);
          if (chat && isTranscriptChat(chat.item)) {
            const text: string | undefined = isCompleteChat(chat)
              ? chat.item.text
              : await requestResult(transaction.objectStore(MESSAGE_TEXT_STORE).get(messageTextKey(chat)));
            if (text !== undefined)
              found.set(key, {
                transcriptKey: key,
                version: chat.version,
                item: { ...chat.item, text, bodyOmitted: false },
                encodedBytes: chat.item.bodyBytes ?? text.length * 2,
                accessedAt: meta?.accessedAt ?? 0,
              });
          } else {
            const row: TranscriptBodyRow | undefined = await requestResult(bodyStore.get([cacheKey, key]));
            if (row) found.set(key, row);
          }
        }
        await complete;
        return found;
      },
    );
  }

  async putBodies(
    hubScope: string,
    cacheKey: string,
    bodies: readonly CachedItemBody[],
    fence: CacheFence,
    requestedRefs: readonly string[],
  ): Promise<CacheWriteOutcome> {
    if (this.#now() < this.#skipOptionalUntil) {
      bodies = bodies.filter((body) => isTranscriptChat(body.item));
      if (bodies.length === 0) return "skipped";
    }
    try {
      const outcome = await this.#run(
        TRANSCRIPT_CACHE_STORES,
        "readwrite",
        TRANSCRIPT_CACHE_WRITE_DEADLINE_MS,
        async (transaction, complete) => {
          const durableFence = await this.#fenceIn(transaction, hubScope, requestedRefs);
          if (
            !transcriptFenceHolds(
              fence,
              durableFence.clearEpoch,
              requestedRefs,
              (ref) => durableFence.refGenerations[ref] ?? 0,
            )
          ) {
            await complete;
            return "stale-fence" as const;
          }
          const metaStore = transaction.objectStore(SESSION_META_STORE);
          const meta = (await requestResult(metaStore.get(cacheKey))) as CachedSessionMeta | undefined;
          if (meta?.hubScope !== hubScope) {
            await complete;
            return "session-missing" as const;
          }
          const bodyStore = transaction.objectStore(ITEM_BODY_STORE);
          let outlineBytes = meta.outlineBytes;
          let bodyBytes = meta.bodyBytes;
          let addedChat = false;
          for (const body of bodies) {
            if (isTranscriptChat(body.item)) {
              const chat = await itemAt(transaction, cacheKey, body.transcriptKey);
              if (
                !chat ||
                chat.version !== body.version ||
                chat.item.type !== body.item.type ||
                isCompleteChat(chat) ||
                body.item.bodyOmitted ||
                body.item.ephemeralFlush ||
                (body.item.position !== undefined && comparePositions(chat.position, body.item.position) !== 0) ||
                (body.item.transcriptKey !== undefined && body.item.transcriptKey !== body.transcriptKey)
              )
                continue;
              if (
                chat.item.bodyOmitted &&
                (await requestResult(transaction.objectStore(MESSAGE_TEXT_STORE).getKey(messageTextKey(chat)))) !==
                  undefined
              )
                continue;
              const { identityOnly: _identity, textOmitted: _omitted, ...row } = chat;
              const bytes = await this.#putItem(transaction, { ...row, item: body.item });
              addedChat = true;
              outlineBytes += bytes - (chat.item.bodyBytes ?? chat.item.text.length * 2);
            } else {
              const old = (await requestResult(bodyStore.get([cacheKey, body.transcriptKey]))) as
                | TranscriptBodyRow
                | undefined;
              if (old && old.version >= body.version) continue;
              bodyStore.put({ ...body, cacheKey });
              bodyBytes += body.encodedBytes - (old?.encodedBytes ?? 0);
            }
          }
          if (bodyBytes !== meta.bodyBytes || outlineBytes !== meta.outlineBytes)
            metaStore.put({ ...meta, bodyBytes, outlineBytes });
          await complete;
          if (addedChat || bodyBytes > meta.bodyBytes) this.#scheduleHousekeeping();
          return "applied" as const;
        },
      );
      if (outcome === "applied") {
        this.#notify();
      }
      return outcome;
    } catch (error) {
      this.#quotaFailure(error, cacheKey);
      // Optional body persistence never breaks the live transcript.
      return "skipped";
    }
  }

  async deleteSessionsByRefs(hubScope: string, refs: readonly string[]): Promise<void> {
    try {
      await this.#run(
        TRANSCRIPT_CACHE_STORES,
        "readwrite",
        TRANSCRIPT_CACHE_WRITE_DEADLINE_MS,
        async (transaction, complete) => {
          const refStore = transaction.objectStore(SESSION_REF_STORE);
          const cacheKeys = new Set<string>();
          for (const ref of refs) {
            const row = (await requestResult(refStore.get([hubScope, ref]))) as TranscriptSessionRefRow | undefined;
            if (row !== undefined) cacheKeys.add(row.cacheKey);
          }
          for (const key of cacheKeys) await this.#deleteSessionRows(transaction, key);
          const generationStore = transaction.objectStore(REF_GENERATION_STORE);
          for (const ref of refs) {
            const row = (await requestResult(generationStore.get([hubScope, ref]))) as
              | TranscriptRefGenerationRow
              | undefined;
            generationStore.put({ hubScope, ref, generation: (row?.generation ?? 0) + 1 });
          }
          await complete;
        },
      );
      this.#notify();
    } catch {
      // A deletion fault surfaces as a later miss; it must not throw into the UI.
    }
  }

  async setSessionArchived(hubScope: string, refs: readonly string[], archived: boolean): Promise<void> {
    const changed = await this.#run(
      [SESSION_REF_STORE, SESSION_META_STORE],
      "readwrite",
      TRANSCRIPT_CACHE_WRITE_DEADLINE_MS,
      async (transaction, complete) => {
        const refStore = transaction.objectStore(SESSION_REF_STORE);
        const metaStore = transaction.objectStore(SESSION_META_STORE);
        const cacheKeys = new Set<string>();
        for (const ref of refs) {
          const row = (await requestResult(refStore.get([hubScope, ref]))) as TranscriptSessionRefRow | undefined;
          if (row !== undefined) cacheKeys.add(row.cacheKey);
        }
        let changed = false;
        for (const cacheKey of cacheKeys) {
          const meta = (await requestResult(metaStore.get(cacheKey))) as CachedSessionMeta | undefined;
          if (meta !== undefined && meta.archived !== archived) {
            metaStore.put({ ...meta, archived });
            changed = true;
          }
        }
        await complete;
        return changed;
      },
    );
    if (changed) this.#notify();
  }

  async clear(hubScope: string): Promise<{ committed: boolean; epoch: number; cacheIntact?: boolean }> {
    const outcome: { cacheIntact?: boolean } = {};
    try {
      const epoch = await this.#run(
        TRANSCRIPT_CACHE_STORES,
        "readwrite",
        TRANSCRIPT_CACHE_WRITE_DEADLINE_MS,
        async (transaction, complete) => {
          const stateStore = transaction.objectStore(CACHE_STATE_STORE);
          const state = (await requestResult(stateStore.get(hubScope))) as TranscriptCacheStateRow | undefined;
          const next = (state?.clearEpoch ?? 0) + 1;
          stateStore.put({ hubScope, clearEpoch: next });
          const metas = (await requestResult(
            transaction.objectStore(SESSION_META_STORE).index(HUB_INDEX).getAll(this.#keyRange.only(hubScope)),
          )) as CachedSessionMeta[];
          for (const meta of metas) await this.#deleteSessionRows(transaction, meta.cacheKey);
          await complete;
          return next;
        },
        undefined,
        outcome,
      );
      this.#notify();
      return { committed: true, epoch };
    } catch {
      let epoch = 0;
      try {
        epoch = (await this.readFence(hubScope, [])).clearEpoch;
      } catch {
        // Storage is unreadable; epoch 0 is only a diagnostic fallback.
      }
      return { committed: false, epoch, cacheIntact: outcome.cacheIntact ?? true };
    }
  }

  async count(hubScope: string): Promise<number | undefined> {
    try {
      return await this.#read([SESSION_META_STORE], async (transaction, complete) => {
        const rows = (await requestResult(
          transaction.objectStore(SESSION_META_STORE).index(HUB_INDEX).getAll(this.#keyRange.only(hubScope)),
        )) as CachedSessionMeta[];
        await complete;
        return rows.length;
      });
    } catch {
      return undefined;
    }
  }

  subscribeWrites(listener: () => void): () => void {
    this.#listeners.add(listener);
    return () => this.#listeners.delete(listener);
  }

  close(): void {
    if (this.#housekeepingTimer !== undefined) {
      clearTimeout(this.#housekeepingTimer);
      this.#housekeepingTimer = undefined;
    }
    this.#listeners.clear();
    this.#connection.close();
  }
}

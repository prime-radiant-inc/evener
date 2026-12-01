// The durable iOS transcript cache: outline rows and hydrated item bodies in
// one SQLite database inside a directory excluded from iCloud backup. The
// server transcript stays authoritative, so every read can be refilled from
// the hub; this module only answers reads faster and survives WebKit eviction.
//
// Every operation runs through one serialized queue over one lazily opened
// database handle. Each mutation runs in an exclusive transaction that re-reads
// both durable fences and the stored source authority, so a write captured
// before a Clear, a ref deletion, an incarnation replacement, or an eviction
// can never land afterwards. The ordering rules match the web's
// IndexedDBTranscriptCachePort exactly.
import {
	type CachedItemBody,
	type CachedSessionMeta,
	type CachedSessionOutline,
	type CacheFence,
	type CacheWriteOutcome,
	type EvictionBody,
	type EvictionPlan,
	type EvictionSession,
	type OutlineCacheWrite,
	planBodyWrite,
	planEviction,
	planOutlineWrite,
	type TranscriptOutlineRow,
	type TranscriptTurnRow,
	transcriptFenceHolds,
} from "@evener/appwire-client";

/** One SQLite bind value. The store binds only text, integers, and nulls. */
export type SQLiteParam = string | number | null;

/**
 * The async SQLite surface this store needs. expo-sqlite's SQLiteDatabase
 * satisfies it in the app, and the tests wrap Node 22's node:sqlite in the same
 * shape so both run the identical SQL and transaction boundaries.
 */
export interface AsyncSQLiteDatabase {
	execAsync(source: string): Promise<void>;
	getAllAsync<T>(source: string, ...params: SQLiteParam[]): Promise<T[]>;
	getFirstAsync<T>(source: string, ...params: SQLiteParam[]): Promise<T | null>;
	runAsync(source: string, ...params: SQLiteParam[]): Promise<unknown>;
	withExclusiveTransactionAsync(task: (txn: AsyncSQLiteDatabase) => Promise<void>): Promise<void>;
	closeAsync(): Promise<void>;
}

/** iOS keeps at most this much cache across every hub (512 MiB). */
export const HUB_TRANSCRIPT_CACHE_MAX_BYTES = 512 * 1024 * 1024;
/** A session untouched for this long is evicted (30 days). */
export const HUB_TRANSCRIPT_CACHE_TTL_MS = 30 * 24 * 60 * 60 * 1000;

const DATABASE_NAME = "evener-transcript-cache.db";
const CLEAR_EPOCH_KEY = "clear_epoch";

const SCHEMA = `
CREATE TABLE IF NOT EXISTS cache_state (
	hub_id TEXT NOT NULL,
	key TEXT NOT NULL,
	value TEXT NOT NULL,
	PRIMARY KEY (hub_id, key)
);
CREATE TABLE IF NOT EXISTS ref_generations (
	hub_id TEXT NOT NULL,
	ref TEXT NOT NULL,
	generation INTEGER NOT NULL,
	PRIMARY KEY (hub_id, ref)
);
CREATE TABLE IF NOT EXISTS session_meta (
	hub_id TEXT NOT NULL,
	cache_key TEXT NOT NULL,
	host_id TEXT NOT NULL,
	session_id TEXT NOT NULL,
	incarnation TEXT NOT NULL,
	boot_generation TEXT NOT NULL,
	epoch INTEGER NOT NULL,
	snapshot_length INTEGER NOT NULL,
	outline_complete INTEGER NOT NULL,
	oldest_entry INTEGER,
	oldest_item INTEGER,
	oldest_sub INTEGER,
	meta_json TEXT NOT NULL,
	outline_bytes INTEGER NOT NULL,
	body_bytes INTEGER NOT NULL,
	saved_at INTEGER NOT NULL,
	accessed_at INTEGER NOT NULL,
	PRIMARY KEY (hub_id, cache_key)
);
CREATE INDEX IF NOT EXISTS session_meta_identity ON session_meta (hub_id, host_id, session_id);
CREATE TABLE IF NOT EXISTS session_refs (
	hub_id TEXT NOT NULL,
	ref TEXT NOT NULL,
	cache_key TEXT NOT NULL,
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (hub_id, ref, cache_key)
);
CREATE INDEX IF NOT EXISTS session_refs_cache_key ON session_refs (hub_id, cache_key);
CREATE TABLE IF NOT EXISTS outline_items (
	hub_id TEXT NOT NULL,
	cache_key TEXT NOT NULL,
	pos_entry INTEGER NOT NULL,
	pos_item INTEGER NOT NULL,
	pos_sub INTEGER NOT NULL,
	transcript_key TEXT NOT NULL,
	version INTEGER NOT NULL,
	body_omitted INTEGER NOT NULL,
	body_bytes INTEGER NOT NULL,
	item_json TEXT NOT NULL,
	PRIMARY KEY (hub_id, cache_key, pos_entry, pos_item, pos_sub)
);
CREATE INDEX IF NOT EXISTS outline_items_transcript_key ON outline_items (hub_id, cache_key, transcript_key);
CREATE TABLE IF NOT EXISTS turns (
	hub_id TEXT NOT NULL,
	cache_key TEXT NOT NULL,
	turn_id TEXT NOT NULL,
	version INTEGER NOT NULL,
	turn_json TEXT NOT NULL,
	PRIMARY KEY (hub_id, cache_key, turn_id)
);
CREATE TABLE IF NOT EXISTS item_bodies (
	hub_id TEXT NOT NULL,
	cache_key TEXT NOT NULL,
	transcript_key TEXT NOT NULL,
	version INTEGER NOT NULL,
	encoded_bytes INTEGER NOT NULL,
	accessed_at INTEGER NOT NULL,
	item_json TEXT NOT NULL,
	PRIMARY KEY (hub_id, cache_key, transcript_key)
);
CREATE INDEX IF NOT EXISTS item_bodies_accessed_at ON item_bodies (hub_id, accessed_at);
`;

interface SessionMetaRow {
	hub_id: string;
	cache_key: string;
	host_id: string;
	session_id: string;
	incarnation: string;
	boot_generation: string;
	epoch: number;
	snapshot_length: number;
	outline_complete: number;
	oldest_entry: number | null;
	oldest_item: number | null;
	oldest_sub: number | null;
	meta_json: string;
	outline_bytes: number;
	body_bytes: number;
	saved_at: number;
	accessed_at: number;
}

interface OutlineItemRow {
	cache_key: string;
	pos_entry: number;
	pos_item: number;
	pos_sub: number;
	transcript_key: string;
	version: number;
	body_omitted: number;
	body_bytes: number;
	item_json: string;
}

interface TurnRow {
	cache_key: string;
	turn_id: string;
	version: number;
	turn_json: string;
}

interface BodyRow {
	hub_id: string;
	cache_key: string;
	transcript_key: string;
	version: number;
	encoded_bytes: number;
	accessed_at: number;
	item_json: string;
}

interface BodyIndexRow {
	hub_id: string;
	cache_key: string;
	transcript_key: string;
	encoded_bytes: number;
	accessed_at: number;
}

interface SessionRefRow {
	cache_key: string;
}

export interface HubTranscriptCacheOptions {
	/** Opens the database. Production opens expo-sqlite in the native
	 * transcript cache directory; tests open node:sqlite in memory. */
	readonly open?: () => Promise<AsyncSQLiteDatabase>;
	readonly now?: () => number;
	readonly maxBytes?: number;
	readonly ttlMs?: number;
}

export interface CacheSessionRead {
	readonly fence: CacheFence;
	readonly session?: CachedSessionOutline;
}

/** Wire result for the "getBodies" bridge op: JSON pairs, requested order. */
export interface CacheBodyRead {
	readonly bodies: Array<[string, CachedItemBody]>;
}

/** Wire result for "putOutline" and "putBodies". */
export interface CacheWriteResult {
	readonly outcome: CacheWriteOutcome;
}

/** Wire result for "deleteSessionsByRefs". */
export interface CacheDeleteResult {
	readonly ok: true;
}

/** Wire result for "clear". */
export interface CacheClearResult {
	readonly committed: boolean;
	readonly epoch: number;
}

/** Wire result for "count"; null stands for undefined across JSON. */
export interface CacheCountResult {
	readonly count: number | null;
}

interface NativeEvictionSession extends EvictionSession<string> {
	readonly hubId: string;
	readonly cacheKey: string;
	readonly metaJson: string;
}

interface NativeEvictionBody extends EvictionBody<string> {
	readonly hubId: string;
	readonly cacheKey: string;
}

function sessionKey(hubId: string, cacheKey: string): string {
	return JSON.stringify([hubId, cacheKey]);
}

function parseMeta(row: SessionMetaRow): CachedSessionMeta {
	return JSON.parse(row.meta_json) as CachedSessionMeta;
}

interface NativeWebViewModule {
	transcriptCacheDirectory?: () => Promise<string>;
}

async function openNativeTranscriptCacheDatabase(): Promise<AsyncSQLiteDatabase> {
	const { default: web } = await import("react-native-webview/lib/NativeRNCWebViewModule");
	const native = web as unknown as NativeWebViewModule;
	const directory = await native.transcriptCacheDirectory?.();
	if (directory === undefined) throw new Error("The iPhone could not locate the transcript cache directory.");
	const { openDatabaseAsync } = await import("expo-sqlite");
	return (await openDatabaseAsync(DATABASE_NAME, {}, directory)) as unknown as AsyncSQLiteDatabase;
}

/**
 * The process-lifetime native cache. Every public operation is serialized
 * behind one queue so concurrent bridge calls cannot interleave transactions
 * on the shared handle.
 */
export class HubTranscriptCache {
	readonly #openDatabase: () => Promise<AsyncSQLiteDatabase>;
	readonly #now: () => number;
	readonly #maxBytes: number;
	readonly #ttlMs: number;
	#tail: Promise<unknown> = Promise.resolve();
	#opening: Promise<AsyncSQLiteDatabase> | undefined;

	constructor(options: HubTranscriptCacheOptions = {}) {
		this.#openDatabase = options.open ?? openNativeTranscriptCacheDatabase;
		this.#now = options.now ?? Date.now;
		this.#maxBytes = options.maxBytes ?? HUB_TRANSCRIPT_CACHE_MAX_BYTES;
		this.#ttlMs = options.ttlMs ?? HUB_TRANSCRIPT_CACHE_TTL_MS;
	}

	#enqueue<T>(task: () => Promise<T>): Promise<T> {
		const result = this.#tail.then(task, task);
		this.#tail = result.then(
			() => undefined,
			() => undefined,
		);
		return result;
	}

	#database(): Promise<AsyncSQLiteDatabase> {
		if (this.#opening === undefined) {
			const opening = this.#openDatabase().then(async (database) => {
				await database.execAsync(SCHEMA);
				return database;
			});
			this.#opening = opening;
			void opening.catch(() => {
				if (this.#opening === opening) this.#opening = undefined;
			});
		}
		return this.#opening;
	}

	async #clearEpoch(database: AsyncSQLiteDatabase, hubId: string): Promise<number> {
		const row = await database.getFirstAsync<{ value: string }>(
			"SELECT value FROM cache_state WHERE hub_id = ? AND key = ?",
			hubId,
			CLEAR_EPOCH_KEY,
		);
		const value = row === null ? 0 : Number.parseInt(row.value, 10);
		return Number.isFinite(value) && value > 0 ? value : 0;
	}

	async #generation(database: AsyncSQLiteDatabase, hubId: string, ref: string): Promise<number> {
		const row = await database.getFirstAsync<{ generation: number }>(
			"SELECT generation FROM ref_generations WHERE hub_id = ? AND ref = ?",
			hubId,
			ref,
		);
		return row?.generation ?? 0;
	}

	async #fenceIn(database: AsyncSQLiteDatabase, hubId: string, refs: readonly string[]): Promise<CacheFence> {
		const clearEpoch = await this.#clearEpoch(database, hubId);
		const refGenerations: Record<string, number> = {};
		for (const ref of refs) refGenerations[ref] = await this.#generation(database, hubId, ref);
		return { clearEpoch, refGenerations };
	}

	async #sessionMetaRow(
		database: AsyncSQLiteDatabase,
		hubId: string,
		cacheKey: string,
	): Promise<SessionMetaRow | undefined> {
		const row = await database.getFirstAsync<SessionMetaRow>(
			"SELECT * FROM session_meta WHERE hub_id = ? AND cache_key = ?",
			hubId,
			cacheKey,
		);
		return row ?? undefined;
	}

	async #findStoredMeta(
		database: AsyncSQLiteDatabase,
		hubId: string,
		hostId: string,
		sessionId: string,
	): Promise<SessionMetaRow | undefined> {
		const row = await database.getFirstAsync<SessionMetaRow>(
			"SELECT * FROM session_meta WHERE hub_id = ? AND host_id = ? AND session_id = ? ORDER BY cache_key ASC LIMIT 1",
			hubId,
			hostId,
			sessionId,
		);
		return row ?? undefined;
	}

	async #outlineRows(database: AsyncSQLiteDatabase, hubId: string, cacheKey: string): Promise<TranscriptOutlineRow[]> {
		const rows = await database.getAllAsync<OutlineItemRow>(
			"SELECT * FROM outline_items WHERE hub_id = ? AND cache_key = ? ORDER BY pos_entry, pos_item, pos_sub",
			hubId,
			cacheKey,
		);
		return rows.map((row) => {
			const stored = JSON.parse(row.item_json) as TranscriptOutlineRow;
			return { ...stored, cacheKey: row.cache_key, transcriptKey: row.transcript_key };
		});
	}

	async #turnRows(database: AsyncSQLiteDatabase, hubId: string, cacheKey: string): Promise<TranscriptTurnRow[]> {
		const rows = await database.getAllAsync<TurnRow>(
			"SELECT * FROM turns WHERE hub_id = ? AND cache_key = ? ORDER BY turn_id",
			hubId,
			cacheKey,
		);
		return rows.map((row) => JSON.parse(row.turn_json) as TranscriptTurnRow);
	}

	async #bodyRows(database: AsyncSQLiteDatabase, hubId: string, cacheKey: string): Promise<CachedItemBody[]> {
		const rows = await database.getAllAsync<BodyRow>(
			"SELECT * FROM item_bodies WHERE hub_id = ? AND cache_key = ?",
			hubId,
			cacheKey,
		);
		return rows.map((row) => {
			const stored = JSON.parse(row.item_json) as CachedItemBody;
			return {
				transcriptKey: row.transcript_key,
				version: row.version,
				item: stored.item,
				encodedBytes: row.encoded_bytes,
				accessedAt: row.accessed_at,
			};
		});
	}

	async #deleteSessionRows(database: AsyncSQLiteDatabase, hubId: string, cacheKey: string): Promise<void> {
		for (const table of ["outline_items", "turns", "item_bodies", "session_refs", "session_meta"])
			await database.runAsync(`DELETE FROM ${table} WHERE hub_id = ? AND cache_key = ?`, hubId, cacheKey);
	}

	async #replaceRefs(
		database: AsyncSQLiteDatabase,
		hubId: string,
		meta: CachedSessionMeta,
		now: number,
	): Promise<void> {
		await database.runAsync("DELETE FROM session_refs WHERE hub_id = ? AND cache_key = ?", hubId, meta.cacheKey);
		for (const ref of meta.requestedRefs) {
			await database.runAsync(
				"DELETE FROM session_refs WHERE hub_id = ? AND ref = ? AND cache_key <> ?",
				hubId,
				ref,
				meta.cacheKey,
			);
			await database.runAsync(
				"INSERT OR REPLACE INTO session_refs (hub_id, ref, cache_key, updated_at) VALUES (?, ?, ?, ?)",
				hubId,
				ref,
				meta.cacheKey,
				now,
			);
		}
	}

	async #sumBodyBytes(database: AsyncSQLiteDatabase, hubId: string, cacheKey: string): Promise<number> {
		const row = await database.getFirstAsync<{ total: number }>(
			"SELECT COALESCE(SUM(encoded_bytes), 0) AS total FROM item_bodies WHERE hub_id = ? AND cache_key = ?",
			hubId,
			cacheKey,
		);
		return row?.total ?? 0;
	}

	async #writeMeta(database: AsyncSQLiteDatabase, hubId: string, meta: CachedSessionMeta): Promise<void> {
		await database.runAsync(
			`INSERT OR REPLACE INTO session_meta (
				hub_id, cache_key, host_id, session_id, incarnation, boot_generation, epoch, snapshot_length,
				outline_complete, oldest_entry, oldest_item, oldest_sub, meta_json, outline_bytes, body_bytes,
				saved_at, accessed_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			hubId,
			meta.cacheKey,
			meta.hostId,
			meta.sessionId,
			meta.incarnation,
			meta.bootGeneration,
			meta.epoch,
			meta.snapshotLength,
			meta.outlineComplete ? 1 : 0,
			meta.oldestOutlinePosition?.entry ?? null,
			meta.oldestOutlinePosition?.item ?? null,
			meta.oldestOutlinePosition?.sub ?? null,
			JSON.stringify(meta),
			meta.outlineBytes,
			meta.bodyBytes,
			meta.savedAt,
			meta.accessedAt,
		);
	}

	async #updateMetaBody(
		database: AsyncSQLiteDatabase,
		hubId: string,
		meta: CachedSessionMeta,
		bodyBytes: number,
	): Promise<void> {
		const next = { ...meta, bodyBytes };
		await database.runAsync(
			"UPDATE session_meta SET body_bytes = ?, accessed_at = ?, meta_json = ? WHERE hub_id = ? AND cache_key = ?",
			bodyBytes,
			next.accessedAt,
			JSON.stringify(next),
			hubId,
			meta.cacheKey,
		);
	}

	async #applyEviction(
		database: AsyncSQLiteDatabase,
		activeHubId: string,
		activeCacheKey: string,
		incomingBytes: number,
		now: number,
		replacedBodies: readonly string[],
	): Promise<EvictionPlan<NativeEvictionSession, NativeEvictionBody>> {
		const metaRows = await database.getAllAsync<SessionMetaRow>("SELECT * FROM session_meta");
		const bodyRows = await database.getAllAsync<BodyIndexRow>(
			"SELECT hub_id, cache_key, transcript_key, encoded_bytes, accessed_at FROM item_bodies",
		);
		const sessions: NativeEvictionSession[] = metaRows.map((row) => ({
			key: sessionKey(row.hub_id, row.cache_key),
			hubId: row.hub_id,
			cacheKey: row.cache_key,
			metaJson: row.meta_json,
			outlineBytes: row.outline_bytes,
			bodyBytes: row.body_bytes,
			accessedAt: row.accessed_at,
		}));
		const bodies: NativeEvictionBody[] = bodyRows.map((row) => ({
			key: sessionKey(row.hub_id, row.cache_key),
			hubId: row.hub_id,
			cacheKey: row.cache_key,
			transcriptKey: row.transcript_key,
			encodedBytes: row.encoded_bytes,
			accessedAt: row.accessed_at,
		}));
		const plan = planEviction({
			sessions,
			bodies,
			activeKey: sessionKey(activeHubId, activeCacheKey),
			replacedBodies: replacedBodies.map((transcriptKey) => ({
				key: sessionKey(activeHubId, activeCacheKey),
				transcriptKey,
			})),
			incomingBytes,
			maxBytes: this.#maxBytes,
			ttlMs: this.#ttlMs,
			now,
		});
		for (const row of plan.deleteBodies) {
			await database.runAsync(
				"DELETE FROM item_bodies WHERE hub_id = ? AND cache_key = ? AND transcript_key = ?",
				row.hubId,
				row.cacheKey,
				row.transcriptKey,
			);
		}
		for (const session of plan.deleteSessions) await this.#deleteSessionRows(database, session.hubId, session.cacheKey);
		for (const [key, bodyBytes] of plan.bodyBytes) {
			const session = sessions.find((row) => row.key === key);
			if (session === undefined || session.bodyBytes === bodyBytes) continue;
			const meta = JSON.parse(session.metaJson) as CachedSessionMeta;
			await this.#updateMetaBody(database, session.hubId, meta, bodyBytes);
		}
		return plan;
	}

	async readFence(hubId: string, refs: readonly string[]): Promise<CacheFence> {
		return this.#enqueue(async () => {
			const database = await this.#database();
			return this.#fenceIn(database, hubId, refs);
		});
	}

	async getSessionByRef(hubId: string, ref: string): Promise<CacheSessionRead> {
		const now = this.#now();
		return this.#enqueue(async () => {
			const database = await this.#database();
			let result: CacheSessionRead | undefined;
			await database.withExclusiveTransactionAsync(async (txn) => {
				const refRow = await txn.getFirstAsync<SessionRefRow>(
					"SELECT cache_key FROM session_refs WHERE hub_id = ? AND ref = ? ORDER BY updated_at DESC, cache_key DESC LIMIT 1",
					hubId,
					ref,
				);
				const row = refRow === null ? undefined : await this.#sessionMetaRow(txn, hubId, refRow.cache_key);
				const meta = row === undefined ? undefined : parseMeta(row);
				const fence = await this.#fenceIn(txn, hubId, meta?.requestedRefs ?? [ref]);
				if (meta === undefined || row === undefined) {
					result = { fence };
					return;
				}
				const items = await this.#outlineRows(txn, hubId, meta.cacheKey);
				const turns = await this.#turnRows(txn, hubId, meta.cacheKey);
				const bumped = { ...meta, accessedAt: now };
				await this.#updateMetaBody(txn, hubId, bumped, bumped.bodyBytes);
				result = { fence, session: { meta: bumped, items, turns } };
			});
			if (result === undefined) throw new Error("transcript cache read did not complete");
			return result;
		});
	}

	async getSession(hubId: string, cacheKey: string): Promise<CacheSessionRead> {
		const now = this.#now();
		return this.#enqueue(async () => {
			const database = await this.#database();
			let result: CacheSessionRead | undefined;
			await database.withExclusiveTransactionAsync(async (txn) => {
				const row = await this.#sessionMetaRow(txn, hubId, cacheKey);
				const meta = row === undefined ? undefined : parseMeta(row);
				const fence = await this.#fenceIn(txn, hubId, meta?.requestedRefs ?? []);
				if (meta === undefined) {
					result = { fence };
					return;
				}
				const items = await this.#outlineRows(txn, hubId, cacheKey);
				const turns = await this.#turnRows(txn, hubId, cacheKey);
				const bumped = { ...meta, accessedAt: now };
				await this.#updateMetaBody(txn, hubId, bumped, bumped.bodyBytes);
				result = { fence, session: { meta: bumped, items, turns } };
			});
			if (result === undefined) throw new Error("transcript cache read did not complete");
			return result;
		});
	}

	async putOutline(hubId: string, write: OutlineCacheWrite): Promise<CacheWriteResult> {
		const now = this.#now();
		return this.#enqueue(async () => {
			const database = await this.#database();
			let outcome: CacheWriteOutcome | undefined;
			await database.withExclusiveTransactionAsync(async (txn) => {
				const refs = write.meta.requestedRefs;
				const fence = await this.#fenceIn(txn, hubId, refs);
				const storedRow = await this.#findStoredMeta(
					txn,
					hubId,
					write.meta.resolvedIdentity.hostId,
					write.meta.resolvedIdentity.sessionId,
				);
				const stored = storedRow === undefined ? undefined : parseMeta(storedRow);
				const storedItems = stored === undefined ? [] : await this.#outlineRows(txn, hubId, stored.cacheKey);
				const storedTurns = stored === undefined ? [] : await this.#turnRows(txn, hubId, stored.cacheKey);
				const plan = planOutlineWrite({
					write,
					stored,
					storedItems,
					storedTurns,
					clearEpoch: fence.clearEpoch,
					generations: fence.refGenerations,
					now,
				});
				if (plan.outcome !== "applied") {
					outcome = plan.outcome;
					return;
				}
				for (const cacheKey of plan.prunedCacheKeys) await this.#deleteSessionRows(txn, hubId, cacheKey);
				await txn.runAsync("DELETE FROM outline_items WHERE hub_id = ? AND cache_key = ?", hubId, plan.meta.cacheKey);
				await txn.runAsync("DELETE FROM turns WHERE hub_id = ? AND cache_key = ?", hubId, plan.meta.cacheKey);
				for (const item of plan.items) {
					await txn.runAsync(
						`INSERT OR REPLACE INTO outline_items (
							hub_id, cache_key, pos_entry, pos_item, pos_sub, transcript_key, version,
							body_omitted, body_bytes, item_json
						) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
						hubId,
						plan.meta.cacheKey,
						item.posEntry,
						item.posItem,
						item.posSub,
						item.transcriptKey,
						item.version,
						item.item.bodyOmitted === true ? 1 : 0,
						item.item.bodyBytes ?? 0,
						JSON.stringify(item),
					);
				}
				for (const turn of plan.turns) {
					await txn.runAsync(
						"INSERT OR REPLACE INTO turns (hub_id, cache_key, turn_id, version, turn_json) VALUES (?, ?, ?, ?, ?)",
						hubId,
						plan.meta.cacheKey,
						turn.turnId,
						turn.version ?? 0,
						JSON.stringify(turn),
					);
				}
				await this.#replaceRefs(txn, hubId, plan.meta, now);
				const bodyBytes = await this.#sumBodyBytes(txn, hubId, plan.meta.cacheKey);
				const meta = { ...plan.meta, bodyBytes };
				await this.#writeMeta(txn, hubId, meta);
				await this.#applyEviction(txn, hubId, meta.cacheKey, 0, now, []);
				outcome = "applied";
			});
			if (outcome === undefined) throw new Error("transcript cache write did not complete");
			return { outcome };
		});
	}

	async getBodies(hubId: string, cacheKey: string, keys: readonly string[]): Promise<CacheBodyRead> {
		const now = this.#now();
		return this.#enqueue(async () => {
			const database = await this.#database();
			let bodies: Array<[string, CachedItemBody]> = [];
			await database.withExclusiveTransactionAsync(async (txn) => {
				const row = await this.#sessionMetaRow(txn, hubId, cacheKey);
				const found: Array<[string, CachedItemBody]> = [];
				for (const key of keys) {
					const body = await txn.getFirstAsync<BodyRow>(
						"SELECT * FROM item_bodies WHERE hub_id = ? AND cache_key = ? AND transcript_key = ?",
						hubId,
						cacheKey,
						key,
					);
					if (body === null) continue;
					const stored = JSON.parse(body.item_json) as CachedItemBody;
					await txn.runAsync(
						"UPDATE item_bodies SET accessed_at = ? WHERE hub_id = ? AND cache_key = ? AND transcript_key = ?",
						now,
						hubId,
						cacheKey,
						key,
					);
					found.push([
						key,
						{
							transcriptKey: body.transcript_key,
							version: body.version,
							item: stored.item,
							encodedBytes: body.encoded_bytes,
							accessedAt: now,
						},
					]);
				}
				if (row !== undefined) {
					const meta = { ...parseMeta(row), accessedAt: now };
					await this.#updateMetaBody(txn, hubId, meta, meta.bodyBytes);
				}
				bodies = found;
			});
			return { bodies };
		});
	}

	async putBodies(
		hubId: string,
		cacheKey: string,
		bodies: readonly CachedItemBody[],
		fence: CacheFence,
		requestedRefs: readonly string[],
	): Promise<CacheWriteResult> {
		const now = this.#now();
		try {
			return await this.#enqueue(async () => {
				const database = await this.#database();
				let outcome: CacheWriteOutcome | undefined;
				await database.withExclusiveTransactionAsync(async (txn) => {
					const durableFence = await this.#fenceIn(txn, hubId, requestedRefs);
					if (
						!transcriptFenceHolds(
							fence,
							durableFence.clearEpoch,
							requestedRefs,
							(ref) => durableFence.refGenerations[ref] ?? 0,
						)
					) {
						outcome = "stale-fence";
						return;
					}
					const metaRow = await this.#sessionMetaRow(txn, hubId, cacheKey);
					if (metaRow === undefined) {
						outcome = "session-missing";
						return;
					}
					const meta = parseMeta(metaRow);
					const storedRows = await this.#bodyRows(txn, hubId, cacheKey);
					const stored = new Map<string, CachedItemBody>();
					for (const row of storedRows) stored.set(row.transcriptKey, row);
					const plan = planBodyWrite({ bodies, stored, maxBytes: this.#maxBytes });
					if (plan.outcome === "skipped") {
						outcome = "skipped";
						return;
					}
					if (plan.outcome === "noop") {
						outcome = "applied";
						return;
					}
					const eviction = await this.#applyEviction(
						txn,
						hubId,
						cacheKey,
						Math.max(0, plan.addedBytes),
						now,
						plan.replaced,
					);
					if (eviction.used + Math.max(0, plan.addedBytes) > this.#maxBytes) {
						outcome = "skipped";
						return;
					}
					for (const candidate of plan.effective) {
						await txn.runAsync(
							`INSERT OR REPLACE INTO item_bodies (
								hub_id, cache_key, transcript_key, version, encoded_bytes, accessed_at, item_json
							) VALUES (?, ?, ?, ?, ?, ?, ?)`,
							hubId,
							cacheKey,
							candidate.transcriptKey,
							candidate.version,
							candidate.encodedBytes,
							now,
							JSON.stringify({ ...candidate, accessedAt: now }),
						);
					}
					const bodyBytes = await this.#sumBodyBytes(txn, hubId, cacheKey);
					await this.#updateMetaBody(txn, hubId, meta, bodyBytes);
					outcome = "applied";
				});
				if (outcome === undefined) throw new Error("transcript cache body write did not complete");
				return { outcome };
			});
		} catch {
			// Optional body persistence never breaks the live transcript.
			return { outcome: "skipped" };
		}
	}

	async deleteSessionsByRefs(hubId: string, refs: readonly string[]): Promise<CacheDeleteResult> {
		try {
			await this.#enqueue(async () => {
				const database = await this.#database();
				await database.withExclusiveTransactionAsync(async (txn) => {
					const cacheKeys = new Set<string>();
					for (const ref of refs) {
						const rows = await txn.getAllAsync<SessionRefRow>(
							"SELECT cache_key FROM session_refs WHERE hub_id = ? AND ref = ?",
							hubId,
							ref,
						);
						for (const row of rows) cacheKeys.add(row.cache_key);
					}
					for (const cacheKey of cacheKeys) await this.#deleteSessionRows(txn, hubId, cacheKey);
					for (const ref of refs) {
						const generation = await this.#generation(txn, hubId, ref);
						await txn.runAsync(
							"INSERT OR REPLACE INTO ref_generations (hub_id, ref, generation) VALUES (?, ?, ?)",
							hubId,
							ref,
							generation + 1,
						);
					}
				});
			});
		} catch {
			// A deletion fault surfaces as a later miss; it must not throw into the UI.
		}
		return { ok: true };
	}

	async clear(hubId: string): Promise<CacheClearResult> {
		try {
			const epoch = await this.#enqueue(async () => {
				const database = await this.#database();
				let next = 0;
				await database.withExclusiveTransactionAsync(async (txn) => {
					next = (await this.#clearEpoch(txn, hubId)) + 1;
					await txn.runAsync(
						"INSERT OR REPLACE INTO cache_state (hub_id, key, value) VALUES (?, ?, ?)",
						hubId,
						CLEAR_EPOCH_KEY,
						String(next),
					);
					for (const table of ["outline_items", "turns", "item_bodies", "session_refs", "session_meta"])
						await txn.runAsync(`DELETE FROM ${table} WHERE hub_id = ?`, hubId);
				});
				return next;
			});
			return { committed: true, epoch };
		} catch {
			let epoch = 0;
			try {
				epoch = (await this.readFence(hubId, [])).clearEpoch;
			} catch {
				// Storage is unreadable; epoch 0 is only a diagnostic fallback.
			}
			return { committed: false, epoch };
		}
	}

	async count(hubId: string): Promise<CacheCountResult> {
		try {
			return await this.#enqueue(async () => {
				const database = await this.#database();
				const row = await database.getFirstAsync<{ total: number }>(
					"SELECT COUNT(*) AS total FROM session_meta WHERE hub_id = ? AND accessed_at >= ?",
					hubId,
					this.#now() - this.#ttlMs,
				);
				return { count: row?.total ?? 0 };
			});
		} catch {
			return { count: null };
		}
	}

	/** Deletes every durable row for one hub across all seven tables. */
	async deleteHub(hubId: string): Promise<void> {
		await this.#enqueue(async () => {
			const database = await this.#database();
			await database.withExclusiveTransactionAsync(async (txn) => {
				for (const table of [
					"outline_items",
					"turns",
					"item_bodies",
					"session_refs",
					"session_meta",
					"ref_generations",
					"cache_state",
				])
					await txn.runAsync(`DELETE FROM ${table} WHERE hub_id = ?`, hubId);
			});
		});
	}

	async close(): Promise<void> {
		await this.#enqueue(async () => {
			const opening = this.#opening;
			this.#opening = undefined;
			if (opening === undefined) return;
			const database = await opening.catch(() => undefined);
			if (database !== undefined) await database.closeAsync();
		});
	}
}

let sharedCache: HubTranscriptCache | undefined;

/** The app's one cache handle, shared by the bridge and hub deletion. */
export function sharedHubTranscriptCache(): HubTranscriptCache {
	sharedCache ??= new HubTranscriptCache();
	return sharedCache;
}

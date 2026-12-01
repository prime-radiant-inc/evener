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
	type CachedOutlineItem,
	type CachedSessionMeta,
	type CachedSessionOutline,
	type CachedTurnScalars,
	type CacheFence,
	type CacheSourceAuthority,
	type CacheWriteOutcome,
	compareBootGeneration,
	comparePositions,
	type OutlineCacheWrite,
	type ThreadItemPosition,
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
const encoder = new TextEncoder();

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

/** The row shape the web port stores: the shared item plus its store keys. */
interface StoredOutlineItem extends CachedOutlineItem {
	readonly cacheKey: string;
	readonly posEntry: number;
	readonly posItem: number;
	readonly posSub: number;
}

interface StoredTurn extends CachedTurnScalars {
	readonly cacheKey: string;
}

function positionKey(position: ThreadItemPosition): string {
	return `${position.entry}:${position.item}:${position.sub ?? 0}`;
}

function outlineRow(cacheKey: string, item: CachedOutlineItem): StoredOutlineItem {
	return {
		cacheKey,
		transcriptKey: item.transcriptKey,
		position: item.position,
		posEntry: item.position.entry,
		posItem: item.position.item,
		posSub: item.position.sub ?? 0,
		version: item.version,
		item: item.item,
	};
}

function turnRow(cacheKey: string, turn: CachedTurnScalars): StoredTurn {
	return { cacheKey, turnId: turn.turnId, version: turn.version, metadata: turn.metadata };
}

function outlineBytesOf(items: readonly StoredOutlineItem[], turns: readonly StoredTurn[]): number {
	return encoder.encode(JSON.stringify([items, turns])).byteLength;
}

function mergeOutlineItem(rows: Map<string, StoredOutlineItem>, row: StoredOutlineItem): void {
	const key = positionKey(row.position);
	const existing = rows.get(key);
	if (existing === undefined || row.version > existing.version) rows.set(key, row);
}

function mergeTurn(rows: Map<string, StoredTurn>, row: StoredTurn): void {
	const existing = rows.get(row.turnId);
	if (existing === undefined || (row.version ?? 0) > (existing.version ?? 0)) rows.set(row.turnId, row);
}

function unionRefs(left: readonly string[], right: readonly string[]): string[] {
	return [...new Set([...left, ...right])];
}

function oldestOf(rows: readonly StoredOutlineItem[]): ThreadItemPosition | undefined {
	let oldest: ThreadItemPosition | undefined;
	for (const row of rows) {
		if (oldest === undefined || comparePositions(row.position, oldest) < 0) oldest = row.position;
	}
	return oldest;
}

function compareOutlineRows(left: StoredOutlineItem, right: StoredOutlineItem): number {
	return comparePositions(left.position, right.position) || left.transcriptKey.localeCompare(right.transcriptKey);
}

function durableItems(write: OutlineCacheWrite): CachedOutlineItem[] {
	return write.items.filter((item) => item.item.ephemeralFlush !== true);
}

function authorityOutcome(
	stored: { bootGeneration: string; epoch: number; incarnation: string; snapshotLength: number } | undefined,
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
		)
			return "source-authority";
	}
	return "accept";
}

interface AppliedOutlineWrite {
	readonly outcome: "applied";
	readonly meta: CachedSessionMeta;
	readonly items: readonly StoredOutlineItem[];
	readonly turns: readonly StoredTurn[];
	readonly prunedCacheKeys: readonly string[];
}

type OutlineWritePlan = AppliedOutlineWrite | { readonly outcome: Exclude<CacheWriteOutcome, "applied"> };

interface OutlinePlanInput {
	readonly write: OutlineCacheWrite;
	readonly stored: CachedSessionMeta | undefined;
	readonly storedItems: readonly StoredOutlineItem[];
	readonly storedTurns: readonly StoredTurn[];
	readonly clearEpoch: number;
	readonly generations: Readonly<Record<string, number>>;
	readonly now: number;
}

function fenceHolds(
	fence: CacheFence,
	clearEpoch: number,
	refs: readonly string[],
	generation: (ref: string) => number,
): boolean {
	if (fence.clearEpoch !== clearEpoch) return false;
	return refs.every((ref) => (fence.refGenerations[ref] ?? 0) === generation(ref));
}

/**
 * Plans one outline write against the stored session, refusing stale fences,
 * older sources, holes, and prepend cut mismatches before any row mutates.
 * This is the same decision the web port's planOutlineWrite makes; both
 * adapters must accept and refuse exactly alike.
 */
function planOutlineWrite(input: OutlinePlanInput): OutlineWritePlan {
	const { write, stored, now } = input;
	const refs = write.meta.requestedRefs;
	if (!fenceHolds(write.fence, input.clearEpoch, refs, (ref) => input.generations[ref] ?? 0))
		return { outcome: "stale-fence" };
	const authority = authorityOutcome(stored, write.sourceAuthority);
	if (authority !== "accept") return { outcome: authority };

	const incoming = durableItems(write);
	let cacheKey: string;
	let items: Map<string, StoredOutlineItem>;
	let turns: Map<string, StoredTurn>;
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
			if (comparePositions(write.expectedOldestPosition, stored.oldestOutlinePosition) !== 0)
				return { outcome: "prepend-position" };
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

interface EvictionSession {
	readonly key: string;
	readonly hubId: string;
	readonly cacheKey: string;
	readonly metaJson: string;
	readonly outlineBytes: number;
	readonly bodyBytes: number;
	readonly accessedAt: number;
}

interface EvictionBody {
	readonly key: string;
	readonly hubId: string;
	readonly cacheKey: string;
	readonly transcriptKey: string;
	readonly encodedBytes: number;
	readonly accessedAt: number;
}

interface EvictionPlan {
	readonly deleteBodies: readonly EvictionBody[];
	readonly deleteSessions: readonly EvictionSession[];
	readonly bodyBytes: ReadonlyMap<string, number>;
	readonly used: number;
}

function sessionKey(hubId: string, cacheKey: string): string {
	return JSON.stringify([hubId, cacheKey]);
}

/**
 * Orders eviction for one write: expired sessions first, then non-active
 * bodies, then active bodies, then whole non-active sessions. It frees only as
 * much as the incoming bytes need, never the active session's outline, and
 * reports the resulting total so a caller can skip optional bytes that still
 * do not fit.
 */
function planEviction(input: {
	sessions: readonly EvictionSession[];
	bodies: readonly EvictionBody[];
	activeKey: string;
	replacedBodies: readonly string[];
	incomingBytes: number;
	maxBytes: number;
	ttlMs: number;
	now: number;
}): EvictionPlan {
	const states = new Map<string, { session: EvictionSession; bodyBytes: number; deleted: boolean }>();
	for (const session of input.sessions) {
		states.set(session.key, { session, bodyBytes: session.bodyBytes, deleted: false });
	}
	const deleteSessions: EvictionSession[] = [];
	for (const [key, state] of states) {
		if (key !== input.activeKey && input.now - state.session.accessedAt > input.ttlMs) {
			state.deleted = true;
			deleteSessions.push(state.session);
		}
	}
	let used = 0;
	for (const state of states.values()) {
		if (!state.deleted) used += state.session.outlineBytes + state.bodyBytes;
	}
	const deleteBodies: EvictionBody[] = [];
	const replaced = new Set(input.replacedBodies);
	if (used + input.incomingBytes > input.maxBytes) {
		const bodies = input.bodies
			.filter(
				(row) =>
					states.get(row.key)?.deleted === false && !(row.key === input.activeKey && replaced.has(row.transcriptKey)),
			)
			.sort((left, right) => {
				const leftActive = left.key === input.activeKey ? 1 : 0;
				const rightActive = right.key === input.activeKey ? 1 : 0;
				return (
					leftActive - rightActive ||
					left.accessedAt - right.accessedAt ||
					left.key.localeCompare(right.key) ||
					left.transcriptKey.localeCompare(right.transcriptKey)
				);
			});
		for (const row of bodies) {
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
			.map(([key, state]) => ({ key, state }))
			.filter(({ key, state }) => !state.deleted && key !== input.activeKey)
			.sort(
				(left, right) =>
					left.state.session.accessedAt - right.state.session.accessedAt || left.key.localeCompare(right.key),
			);
		for (const { state } of sessions) {
			if (used + input.incomingBytes <= input.maxBytes) break;
			state.deleted = true;
			deleteSessions.push(state.session);
			used -= state.session.outlineBytes + state.bodyBytes;
		}
	}
	const bodyBytes = new Map<string, number>();
	for (const [key, state] of states) if (!state.deleted) bodyBytes.set(key, state.bodyBytes);
	return { deleteBodies, deleteSessions, bodyBytes, used };
}

interface BodyWritePlanInput {
	readonly bodies: readonly CachedItemBody[];
	readonly stored: ReadonlyMap<string, CachedItemBody>;
	readonly maxBytes: number;
}

type BodyWritePlan =
	| { readonly outcome: "skipped" }
	| { readonly outcome: "noop" }
	| {
			readonly outcome: "write";
			readonly effective: readonly CachedItemBody[];
			readonly addedBytes: number;
			readonly replaced: readonly string[];
	  };

function planBodyWrite(input: BodyWritePlanInput): BodyWritePlan {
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

	async #outlineRows(database: AsyncSQLiteDatabase, hubId: string, cacheKey: string): Promise<StoredOutlineItem[]> {
		const rows = await database.getAllAsync<OutlineItemRow>(
			"SELECT * FROM outline_items WHERE hub_id = ? AND cache_key = ? ORDER BY pos_entry, pos_item, pos_sub",
			hubId,
			cacheKey,
		);
		return rows.map((row) => {
			const stored = JSON.parse(row.item_json) as StoredOutlineItem;
			return { ...stored, cacheKey: row.cache_key, transcriptKey: row.transcript_key };
		});
	}

	async #turnRows(database: AsyncSQLiteDatabase, hubId: string, cacheKey: string): Promise<StoredTurn[]> {
		const rows = await database.getAllAsync<TurnRow>(
			"SELECT * FROM turns WHERE hub_id = ? AND cache_key = ? ORDER BY turn_id",
			hubId,
			cacheKey,
		);
		return rows.map((row) => JSON.parse(row.turn_json) as StoredTurn);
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
	): Promise<EvictionPlan> {
		const metaRows = await database.getAllAsync<SessionMetaRow>("SELECT * FROM session_meta");
		const bodyRows = await database.getAllAsync<BodyIndexRow>(
			"SELECT hub_id, cache_key, transcript_key, encoded_bytes, accessed_at FROM item_bodies",
		);
		const sessions: EvictionSession[] = metaRows.map((row) => ({
			key: sessionKey(row.hub_id, row.cache_key),
			hubId: row.hub_id,
			cacheKey: row.cache_key,
			metaJson: row.meta_json,
			outlineBytes: row.outline_bytes,
			bodyBytes: row.body_bytes,
			accessedAt: row.accessed_at,
		}));
		const bodies: EvictionBody[] = bodyRows.map((row) => ({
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
			replacedBodies,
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
						!fenceHolds(fence, durableFence.clearEpoch, requestedRefs, (ref) => durableFence.refGenerations[ref] ?? 0)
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

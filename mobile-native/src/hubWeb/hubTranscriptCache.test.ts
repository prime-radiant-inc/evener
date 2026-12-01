// The iOS transcript cache persists outlines and hydrated bodies in SQLite.
// These tests run the store's real SQL over Node 22's built-in node:sqlite,
// behind the same async adapter expo-sqlite satisfies in the app, so the
// transaction boundaries, fences, authority ordering, and eviction order under
// test are the ones the phone runs.
import { DatabaseSync } from "node:sqlite";
import type {
	CachedItemBody,
	CachedOutlineItem,
	CachedSessionMeta,
	CachedTurnScalars,
	CacheFence,
	ItemModel,
	OutlineCacheWrite,
	OutlineWriteMode,
	ThreadItemPosition,
} from "@evener/appwire-client";
import { describe, expect, it } from "vitest";
import {
	type AsyncSQLiteDatabase,
	HUB_TRANSCRIPT_CACHE_MAX_BYTES,
	HUB_TRANSCRIPT_CACHE_TTL_MS,
	HubTranscriptCache,
	type SQLiteParam,
} from "./hubTranscriptCache";

interface TestDatabase {
	readonly adapter: AsyncSQLiteDatabase;
	readonly database: DatabaseSync;
	readonly statements: TestStatement[];
}

interface TestStatement {
	readonly operation: "exec" | "all" | "first" | "run";
	readonly source: string;
}

function openTestDatabase(): TestDatabase {
	const database = new DatabaseSync(":memory:");
	const statements: TestStatement[] = [];
	let closed = false;
	const adapter: AsyncSQLiteDatabase = {
		async execAsync(source: string): Promise<void> {
			statements.push({ operation: "exec", source });
			database.exec(source);
		},
		async getAllAsync<T>(source: string, ...params: SQLiteParam[]): Promise<T[]> {
			statements.push({ operation: "all", source });
			return database.prepare(source).all(...params) as T[];
		},
		async getFirstAsync<T>(source: string, ...params: SQLiteParam[]): Promise<T | null> {
			statements.push({ operation: "first", source });
			return (database.prepare(source).get(...params) ?? null) as T | null;
		},
		async runAsync(source: string, ...params: SQLiteParam[]): Promise<unknown> {
			statements.push({ operation: "run", source });
			return database.prepare(source).run(...params);
		},
		async withExclusiveTransactionAsync(task: (txn: AsyncSQLiteDatabase) => Promise<void>): Promise<void> {
			database.exec("BEGIN IMMEDIATE");
			try {
				await task(adapter);
				database.exec("COMMIT");
			} catch (error) {
				try {
					database.exec("ROLLBACK");
				} catch {
					// A failed rollback must not hide the original fault.
				}
				throw error;
			}
		},
		async closeAsync(): Promise<void> {
			if (closed) return;
			closed = true;
			database.close();
		},
	};
	return { adapter, database, statements };
}

interface Harness {
	database: DatabaseSync;
	cache: HubTranscriptCache;
	statements: readonly TestStatement[];
	now: number;
	reopen(options?: { maxBytes?: number; ttlMs?: number }): void;
	close(): Promise<void>;
}

function harness(options: { maxBytes?: number; ttlMs?: number } = {}): Harness {
	const { adapter, database, statements } = openTestDatabase();
	const state = { now: 1_000, maxBytes: options.maxBytes, ttlMs: options.ttlMs };
	const build = () =>
		new HubTranscriptCache({
			open: async () => adapter,
			now: () => state.now,
			maxBytes: state.maxBytes,
			ttlMs: state.ttlMs,
		});
	const test: Harness = {
		database,
		cache: build(),
		statements,
		get now() {
			return state.now;
		},
		set now(value: number) {
			state.now = value;
		},
		reopen(next = {}) {
			if (next.maxBytes !== undefined) state.maxBytes = next.maxBytes;
			if (next.ttlMs !== undefined) state.ttlMs = next.ttlMs;
			test.cache = build();
		},
		async close() {
			await test.cache.close();
		},
	};
	return test;
}

function itemModel(id: string, overrides: Partial<ItemModel> = {}): ItemModel {
	return { id, turnId: "turn_1", type: "agentMessage", text: `body of ${id}`, ...overrides };
}

function outlineItem(
	entry: number,
	item: number,
	version: number,
	overrides: Partial<CachedOutlineItem> & { bodyOmitted?: boolean; bodyBytes?: number } = {},
): CachedOutlineItem {
	const { bodyOmitted, bodyBytes, ...rest } = overrides;
	return {
		transcriptKey: `transcript-${entry}-${item}`,
		position: { entry, item },
		version,
		item: itemModel(`item-${entry}-${item}`, {
			turnId: `turn_${entry}`,
			...(bodyOmitted === undefined ? {} : { bodyOmitted }),
			...(bodyBytes === undefined ? {} : { bodyBytes }),
		}),
		...rest,
	};
}

function turnScalar(turnId: string, version?: number): CachedTurnScalars {
	return {
		turnId,
		...(version === undefined ? {} : { version }),
		metadata: { status: "completed" },
	};
}

function cacheKeyOf(incarnation: string, hostId = "host", sessionId = "session"): string {
	return JSON.stringify(["web-hub", hostId, sessionId, incarnation]);
}

function sessionMeta(input: {
	cacheKey: string;
	incarnation: string;
	hostId?: string;
	sessionId?: string;
	requestedRefs?: readonly string[];
	bootGeneration?: string;
	epoch?: number;
	snapshotLength?: number;
	outlineComplete?: boolean;
	oldestOutlinePosition?: ThreadItemPosition;
	savedAt?: number;
}): CachedSessionMeta {
	const hostId = input.hostId ?? "host";
	const sessionId = input.sessionId ?? "session";
	return {
		cacheKey: input.cacheKey,
		hubScope: "web-hub",
		hostId,
		sessionId,
		requestedRefs: input.requestedRefs ?? ["thread/1"],
		resolvedIdentity: { hubScope: "web-hub", hostId, sessionId, incarnation: input.incarnation },
		incarnation: input.incarnation,
		bootGeneration: input.bootGeneration ?? "1",
		epoch: input.epoch ?? 1,
		snapshotLength: input.snapshotLength ?? 5,
		outlineComplete: input.outlineComplete ?? true,
		...(input.oldestOutlinePosition === undefined ? {} : { oldestOutlinePosition: input.oldestOutlinePosition }),
		savedAt: input.savedAt ?? 1,
		accessedAt: 1,
		outlineBytes: 0,
		bodyBytes: 0,
	};
}

interface WriteInput {
	cacheKey?: string;
	incarnation?: string;
	hostId?: string;
	sessionId?: string;
	mode?: OutlineWriteMode;
	fence: CacheFence;
	bootGeneration?: string;
	epoch?: number;
	snapshotLength?: number;
	requestedRefs?: readonly string[];
	outlineComplete?: boolean;
	oldestOutlinePosition?: ThreadItemPosition;
	items?: readonly CachedOutlineItem[];
	turns?: readonly CachedTurnScalars[];
	baseSnapshotLength?: number;
	expectedOldestPosition?: ThreadItemPosition;
	pageSnapshotLength?: number;
	savedAt?: number;
}

function outlineWrite(input: WriteInput): OutlineCacheWrite {
	const incarnation = input.incarnation ?? "inc-1";
	const hostId = input.hostId ?? "host";
	const sessionId = input.sessionId ?? "session";
	const cacheKey = input.cacheKey ?? cacheKeyOf(incarnation, hostId, sessionId);
	const requestedRefs = input.requestedRefs ?? ["thread/1"];
	const authority = {
		bootGeneration: input.bootGeneration ?? "1",
		epoch: input.epoch ?? 1,
		incarnation,
		snapshotLength: input.snapshotLength ?? 5,
	};
	return {
		hubScope: "web-hub",
		cacheKey,
		mode: input.mode ?? "replace",
		fence: input.fence,
		sourceAuthority: authority,
		...(input.baseSnapshotLength === undefined ? {} : { baseSnapshotLength: input.baseSnapshotLength }),
		...(input.expectedOldestPosition === undefined ? {} : { expectedOldestPosition: input.expectedOldestPosition }),
		...(input.pageSnapshotLength === undefined ? {} : { pageSnapshotLength: input.pageSnapshotLength }),
		meta: sessionMeta({
			cacheKey,
			incarnation,
			hostId,
			sessionId,
			requestedRefs,
			bootGeneration: authority.bootGeneration,
			epoch: authority.epoch,
			snapshotLength: authority.snapshotLength,
			outlineComplete: input.outlineComplete ?? true,
			...(input.oldestOutlinePosition === undefined ? {} : { oldestOutlinePosition: input.oldestOutlinePosition }),
			...(input.savedAt === undefined ? {} : { savedAt: input.savedAt }),
		}),
		items: input.items ?? [],
		turns: input.turns ?? [],
	};
}

function body(transcriptKey: string, version: number, encodedBytes: number): CachedItemBody {
	return {
		transcriptKey,
		version,
		item: itemModel(transcriptKey),
		encodedBytes,
		accessedAt: 0,
	};
}

async function fenceFor(cache: HubTranscriptCache, hubId: string, refs: readonly string[]): Promise<CacheFence> {
	return cache.readFence(hubId, refs);
}

async function seedSession(
	cache: HubTranscriptCache,
	hubId: string,
	incarnation: string,
	options: {
		refs?: readonly string[];
		snapshotLength?: number;
		items?: readonly CachedOutlineItem[];
		outlineComplete?: boolean;
		oldestOutlinePosition?: ThreadItemPosition;
		hostId?: string;
		sessionId?: string;
	} = {},
) {
	const refs = options.refs ?? ["thread/1"];
	const fence = await fenceFor(cache, hubId, refs);
	return cache.putOutline(
		hubId,
		outlineWrite({
			fence,
			incarnation,
			hostId: options.hostId,
			sessionId: options.sessionId,
			requestedRefs: refs,
			snapshotLength: options.snapshotLength ?? 5,
			items: options.items ?? [outlineItem(1, 0, 1)],
			turns: [turnScalar("turn_1", 1)],
			outlineComplete: options.outlineComplete ?? true,
			oldestOutlinePosition: options.oldestOutlinePosition,
		}),
	);
}

function storedSessionCount(database: DatabaseSync, hubId: string): number {
	const row = database.prepare("SELECT COUNT(*) AS total FROM session_meta WHERE hub_id = ?").get(hubId) as
		| { total: number }
		| undefined;
	return row?.total ?? 0;
}

function tableExists(database: DatabaseSync, name: string): boolean {
	return database.prepare("SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?").get(name) !== undefined;
}

function indexExists(database: DatabaseSync, name: string): boolean {
	return database.prepare("SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?").get(name) !== undefined;
}

function usedBytes(database: DatabaseSync): number {
	const row = database.prepare("SELECT COALESCE(SUM(outline_bytes + body_bytes), 0) AS used FROM session_meta").get() as
		| { used: number }
		| undefined;
	return row?.used ?? 0;
}

describe("HubTranscriptCache schema and defaults", () => {
	it("creates all seven tables and their indexes", async () => {
		const test = harness();
		await test.cache.readFence("hub", []);
		expect(HUB_TRANSCRIPT_CACHE_MAX_BYTES).toBe(512 * 1024 * 1024);
		expect(HUB_TRANSCRIPT_CACHE_TTL_MS).toBe(30 * 24 * 60 * 60 * 1000);
		for (const name of [
			"cache_state",
			"ref_generations",
			"session_meta",
			"session_refs",
			"outline_items",
			"turns",
			"item_bodies",
		])
			expect(tableExists(test.database, name)).toBe(true);
		for (const name of [
			"session_meta_identity",
			"session_refs_cache_key",
			"outline_items_transcript_key",
			"item_bodies_accessed_at",
		])
			expect(indexExists(test.database, name)).toBe(true);
		await test.close();
	});

	it("writes every table for a complete outline and body flow", async () => {
		const test = harness();
		const fence = await fenceFor(test.cache, "hub", ["thread/1"]);
		const applied = await test.cache.putOutline(
			"hub",
			outlineWrite({
				fence,
				incarnation: "inc-1",
				items: [outlineItem(1, 0, 1, { bodyOmitted: true, bodyBytes: 900 })],
				turns: [turnScalar("turn_1", 1)],
			}),
		);
		expect(applied).toEqual({ outcome: "applied" });
		const written = await test.cache.putBodies("hub", cacheKeyOf("inc-1"), [body("transcript-1-0", 1, 10)], fence, [
			"thread/1",
		]);
		expect(written).toEqual({ outcome: "applied" });
		await test.cache.deleteSessionsByRefs("hub", ["thread/other"]);
		await test.cache.clear("other-hub");
		for (const name of [
			"cache_state",
			"ref_generations",
			"session_meta",
			"session_refs",
			"outline_items",
			"turns",
			"item_bodies",
		]) {
			const row = test.database.prepare(`SELECT COUNT(*) AS total FROM ${name}`).get() as { total: number };
			expect(row.total, name).toBeGreaterThan(0);
		}
		const row = test.database
			.prepare("SELECT body_omitted, body_bytes FROM outline_items WHERE hub_id = ? AND cache_key = ?")
			.get("hub", cacheKeyOf("inc-1")) as { body_omitted: number; body_bytes: number };
		expect(row).toEqual({ body_omitted: 1, body_bytes: 900 });
		await test.close();
	});

	it("waits for queued work before closing the database", async () => {
		let releaseRead!: () => void;
		const readGate = new Promise<void>((resolve) => {
			releaseRead = resolve;
		});
		const { adapter, database } = openTestDatabase();
		const order: string[] = [];
		const gated: AsyncSQLiteDatabase = {
			...adapter,
			async getFirstAsync<T>(source: string, ...params: SQLiteParam[]): Promise<T | null> {
				if (/\bcache_state\b/.test(source)) {
					await readGate;
					order.push("read");
				}
				return adapter.getFirstAsync<T>(source, ...params);
			},
			async closeAsync(): Promise<void> {
				order.push("close");
				await adapter.closeAsync();
			},
		};
		const cache = new HubTranscriptCache({ open: async () => gated });
		const reading = cache.readFence("hub", []);
		const closing = cache.close();
		releaseRead();
		await reading;
		await closing;
		expect(order).toEqual(["read", "close"]);
		expect(() => database.prepare("SELECT 1")).toThrow();
	});
});

describe("HubTranscriptCache fences", () => {
	it("defaults unseen refs to generation zero", async () => {
		const test = harness();
		expect(await test.cache.readFence("hub", ["a", "b"])).toEqual({
			clearEpoch: 0,
			refGenerations: { a: 0, b: 0 },
		});
		await test.close();
	});

	it("refuses a write captured before a clear", async () => {
		const test = harness();
		await seedSession(test.cache, "hub", "inc-1");
		const stale = await fenceFor(test.cache, "hub", ["thread/1"]);
		const cleared = await test.cache.clear("hub");
		expect(cleared).toEqual({ committed: true, epoch: 1 });
		const outcome = await test.cache.putOutline(
			"hub",
			outlineWrite({ fence: stale, incarnation: "inc-1", items: [outlineItem(1, 0, 1)] }),
		);
		expect(outcome).toEqual({ outcome: "stale-fence" });
		expect(await test.cache.readFence("hub", ["thread/1"])).toEqual({
			clearEpoch: 1,
			refGenerations: { "thread/1": 0 },
		});
		expect(await test.cache.getSession("hub", cacheKeyOf("inc-1"))).toEqual({
			fence: { clearEpoch: 1, refGenerations: {} },
		});
		await test.close();
	});

	it("refuses a write captured before a ref deletion and accepts the bumped fence", async () => {
		const test = harness();
		await seedSession(test.cache, "hub", "inc-1");
		const stale = await fenceFor(test.cache, "hub", ["thread/1"]);
		expect(await test.cache.deleteSessionsByRefs("hub", ["thread/1"])).toEqual({ ok: true });
		const refused = await test.cache.putOutline(
			"hub",
			outlineWrite({ fence: stale, incarnation: "inc-1", items: [outlineItem(1, 0, 1)] }),
		);
		expect(refused).toEqual({ outcome: "stale-fence" });
		const fresh = await fenceFor(test.cache, "hub", ["thread/1"]);
		expect(fresh.refGenerations["thread/1"]).toBe(1);
		expect(storedSessionCount(test.database, "hub")).toBe(0);
		const applied = await test.cache.putOutline(
			"hub",
			outlineWrite({ fence: fresh, incarnation: "inc-1", items: [outlineItem(1, 0, 1)] }),
		);
		expect(applied).toEqual({ outcome: "applied" });
		await test.close();
	});

	it("keeps ref generations through clear and eviction", async () => {
		const test = harness();
		await seedSession(test.cache, "hub", "inc-1");
		await test.cache.deleteSessionsByRefs("hub", ["thread/1"]);
		await test.cache.clear("hub");
		expect(await test.cache.readFence("hub", ["thread/1"])).toEqual({
			clearEpoch: 1,
			refGenerations: { "thread/1": 1 },
		});
		await test.close();
	});
});

describe("HubTranscriptCache source authority", () => {
	it("ignores a write from an older boot", async () => {
		const test = harness();
		await seedSession(test.cache, "hub", "inc-1");
		const fence = await fenceFor(test.cache, "hub", ["thread/1"]);
		const outcome = await test.cache.putOutline(
			"hub",
			outlineWrite({ fence, incarnation: "inc-1", mode: "replace", bootGeneration: "0", epoch: 9 }),
		);
		expect(outcome).toEqual({ outcome: "ignored" });
		await test.close();
	});

	it("refuses a strictly older epoch on the same boot", async () => {
		const test = harness();
		await seedSession(test.cache, "hub", "inc-1");
		const fence = await fenceFor(test.cache, "hub", ["thread/1"]);
		const outcome = await test.cache.putOutline(
			"hub",
			outlineWrite({ fence, incarnation: "inc-1", mode: "replace", epoch: 0 }),
		);
		expect(outcome).toEqual({ outcome: "source-authority" });
		await test.close();
	});

	it("refuses an older snapshot on the same epoch and incarnation", async () => {
		const test = harness();
		await seedSession(test.cache, "hub", "inc-1", { snapshotLength: 5 });
		const fence = await fenceFor(test.cache, "hub", ["thread/1"]);
		const outcome = await test.cache.putOutline(
			"hub",
			outlineWrite({ fence, incarnation: "inc-1", mode: "replace", snapshotLength: 4 }),
		);
		expect(outcome).toEqual({ outcome: "source-authority" });
		await test.close();
	});

	it("accepts a newer boot even when its epoch restarts lower", async () => {
		const test = harness();
		await seedSession(test.cache, "hub", "old-inc", { snapshotLength: 9 });
		const fence = await fenceFor(test.cache, "hub", ["thread/1"]);
		const outcome = await test.cache.putOutline(
			"hub",
			outlineWrite({
				fence,
				incarnation: "new-inc",
				mode: "replace",
				bootGeneration: "2",
				epoch: 1,
				snapshotLength: 2,
				items: [outlineItem(1, 0, 1)],
			}),
		);
		expect(outcome).toEqual({ outcome: "applied" });
		const read = await test.cache.getSession("hub", cacheKeyOf("new-inc"));
		expect(read.session?.meta.bootGeneration).toBe("2");
		expect(read.session?.meta.snapshotLength).toBe(2);
		expect(storedSessionCount(test.database, "hub")).toBe(1);
		await test.close();
	});

	it("accepts a different incarnation at the same epoch", async () => {
		const test = harness();
		await seedSession(test.cache, "hub", "inc-1");
		const fence = await fenceFor(test.cache, "hub", ["thread/1"]);
		const outcome = await test.cache.putOutline(
			"hub",
			outlineWrite({ fence, incarnation: "inc-2", mode: "replace", items: [outlineItem(1, 0, 1)] }),
		);
		expect(outcome).toEqual({ outcome: "applied" });
		expect(await test.cache.getSession("hub", cacheKeyOf("inc-1"))).toEqual({
			fence: expect.objectContaining({ clearEpoch: 0 }),
		});
		expect((await test.cache.getSession("hub", cacheKeyOf("inc-2"))).session?.meta.incarnation).toBe("inc-2");
		await test.close();
	});

	it("accepts a newer snapshot on the same incarnation", async () => {
		const test = harness();
		await seedSession(test.cache, "hub", "inc-1", { snapshotLength: 5 });
		const fence = await fenceFor(test.cache, "hub", ["thread/1"]);
		const outcome = await test.cache.putOutline(
			"hub",
			outlineWrite({
				fence,
				incarnation: "inc-1",
				mode: "replace",
				snapshotLength: 6,
				items: [outlineItem(1, 0, 1), outlineItem(2, 0, 1)],
			}),
		);
		expect(outcome).toEqual({ outcome: "applied" });
		expect((await test.cache.getSession("hub", cacheKeyOf("inc-1"))).session?.meta.snapshotLength).toBe(6);
		await test.close();
	});
});

describe("HubTranscriptCache replace", () => {
	it("prunes a superseded incarnation and its bodies", async () => {
		const test = harness();
		const fence = await fenceFor(test.cache, "hub", ["thread/1"]);
		await test.cache.putOutline("hub", outlineWrite({ fence, incarnation: "inc-1", items: [outlineItem(1, 0, 1)] }));
		await test.cache.putBodies("hub", cacheKeyOf("inc-1"), [body("transcript-1-0", 1, 10)], fence, ["thread/1"]);
		const replaced = await test.cache.putOutline(
			"hub",
			outlineWrite({ fence, incarnation: "inc-2", mode: "replace", items: [outlineItem(1, 0, 1)] }),
		);
		expect(replaced).toEqual({ outcome: "applied" });
		expect(storedSessionCount(test.database, "hub")).toBe(1);
		expect(await test.cache.getSession("hub", cacheKeyOf("inc-1"))).toEqual({
			fence: expect.objectContaining({ clearEpoch: 0 }),
		});
		const bodyRow = test.database
			.prepare("SELECT COUNT(*) AS total FROM item_bodies WHERE hub_id = ? AND cache_key = ?")
			.get("hub", cacheKeyOf("inc-1")) as { total: number };
		expect(bodyRow.total).toBe(0);
		const reads = await test.cache.getBodies("hub", cacheKeyOf("inc-1"), ["transcript-1-0"]);
		expect(reads.bodies).toEqual([]);
		await test.close();
	});

	it("preserves same-incarnation bodies across a replacement outline", async () => {
		const test = harness();
		const fence = await fenceFor(test.cache, "hub", ["thread/1"]);
		await test.cache.putOutline("hub", outlineWrite({ fence, incarnation: "inc-1", items: [outlineItem(1, 0, 1)] }));
		await test.cache.putBodies("hub", cacheKeyOf("inc-1"), [body("transcript-1-0", 1, 10)], fence, ["thread/1"]);
		const replaced = await test.cache.putOutline(
			"hub",
			outlineWrite({ fence, incarnation: "inc-1", mode: "replace", items: [outlineItem(1, 0, 2)] }),
		);
		expect(replaced).toEqual({ outcome: "applied" });
		const reads = await test.cache.getBodies("hub", cacheKeyOf("inc-1"), ["transcript-1-0"]);
		expect(reads.bodies.map(([key]) => key)).toEqual(["transcript-1-0"]);
		expect(reads.bodies[0]?.[1].encodedBytes).toBe(10);
		await test.close();
	});

	it("replaces refs so the identity resolves to the new cache key", async () => {
		const test = harness();
		const fence = await fenceFor(test.cache, "hub", ["thread/1"]);
		await test.cache.putOutline("hub", outlineWrite({ fence, incarnation: "inc-1", items: [outlineItem(1, 0, 1)] }));
		await test.cache.putOutline(
			"hub",
			outlineWrite({ fence, incarnation: "inc-2", mode: "replace", items: [outlineItem(1, 0, 1)] }),
		);
		const read = await test.cache.getSessionByRef("hub", "thread/1");
		expect(read.session?.meta.incarnation).toBe("inc-2");
		const staleRef = test.database
			.prepare("SELECT COUNT(*) AS total FROM session_refs WHERE hub_id = ? AND cache_key = ?")
			.get("hub", cacheKeyOf("inc-1")) as { total: number };
		expect(staleRef.total).toBe(0);
		await test.close();
	});
});

describe("HubTranscriptCache delta", () => {
	it("refuses a base past the stored snapshot as a predecessor gap", async () => {
		const test = harness();
		await seedSession(test.cache, "hub", "inc-1", { snapshotLength: 5 });
		const fence = await fenceFor(test.cache, "hub", ["thread/1"]);
		const outcome = await test.cache.putOutline(
			"hub",
			outlineWrite({
				fence,
				incarnation: "inc-1",
				mode: "delta",
				baseSnapshotLength: 6,
				snapshotLength: 8,
				items: [outlineItem(6, 0, 1)],
			}),
		);
		expect(outcome).toEqual({ outcome: "predecessor-gap" });
		await test.close();
	});

	it("accepts an overlapping base and merges the newer rows", async () => {
		const test = harness();
		await seedSession(test.cache, "hub", "inc-1", {
			snapshotLength: 5,
			items: [outlineItem(1, 0, 1), outlineItem(2, 0, 1)],
		});
		const fence = await fenceFor(test.cache, "hub", ["thread/1"]);
		const outcome = await test.cache.putOutline(
			"hub",
			outlineWrite({
				fence,
				incarnation: "inc-1",
				mode: "delta",
				baseSnapshotLength: 3,
				snapshotLength: 8,
				items: [outlineItem(2, 0, 2), outlineItem(7, 0, 1), outlineItem(8, 0, 1)],
				turns: [turnScalar("turn_2", 1)],
			}),
		);
		expect(outcome).toEqual({ outcome: "applied" });
		const read = await test.cache.getSession("hub", cacheKeyOf("inc-1"));
		expect(read.session?.meta.snapshotLength).toBe(8);
		expect(read.session?.items.map((item) => item.position.entry)).toEqual([1, 2, 7, 8]);
		expect(read.session?.items.find((item) => item.position.entry === 2)?.version).toBe(2);
		expect(read.session?.turns.map((turn) => turn.turnId)).toEqual(["turn_1", "turn_2"]);
		await test.close();
	});

	it("skips ephemeral rows and items older than an incomplete outline cut", async () => {
		const test = harness();
		const oldest = { entry: 5, item: 0 };
		await seedSession(test.cache, "hub", "inc-1", {
			snapshotLength: 10,
			outlineComplete: false,
			oldestOutlinePosition: oldest,
			items: [outlineItem(5, 0, 1), outlineItem(6, 0, 1)],
		});
		const fence = await fenceFor(test.cache, "hub", ["thread/1"]);
		const outcome = await test.cache.putOutline(
			"hub",
			outlineWrite({
				fence,
				incarnation: "inc-1",
				mode: "delta",
				baseSnapshotLength: 6,
				snapshotLength: 12,
				outlineComplete: false,
				items: [
					outlineItem(4, 0, 1),
					outlineItem(6, 0, 2),
					{ ...outlineItem(11, 0, 1), item: itemModel("ephemeral", { ephemeralFlush: true }) },
				],
			}),
		);
		expect(outcome).toEqual({ outcome: "applied" });
		const read = await test.cache.getSession("hub", cacheKeyOf("inc-1"));
		expect(read.session?.items.map((item) => item.position.entry)).toEqual([5, 6]);
		expect(read.session?.items.find((item) => item.position.entry === 6)?.version).toBe(2);
		await test.close();
	});

	it("refuses a delta with no stored session or a mismatched incarnation", async () => {
		const test = harness();
		let fence = await fenceFor(test.cache, "hub", ["thread/1"]);
		const missing = await test.cache.putOutline(
			"hub",
			outlineWrite({ fence, mode: "delta", baseSnapshotLength: 1, snapshotLength: 2 }),
		);
		expect(missing).toEqual({ outcome: "session-missing" });
		await seedSession(test.cache, "hub", "inc-1", { snapshotLength: 5 });
		fence = await fenceFor(test.cache, "hub", ["thread/1"]);
		const mismatch = await test.cache.putOutline(
			"hub",
			outlineWrite({ fence, incarnation: "inc-2", mode: "delta", baseSnapshotLength: 5, snapshotLength: 6 }),
		);
		expect(mismatch).toEqual({ outcome: "incarnation-mismatch" });
		await test.close();
	});

	it("refuses a delta whose source is older than the stored snapshot", async () => {
		const test = harness();
		await seedSession(test.cache, "hub", "inc-1", { snapshotLength: 5 });
		const fence = await fenceFor(test.cache, "hub", ["thread/1"]);
		const outcome = await test.cache.putOutline(
			"hub",
			outlineWrite({ fence, incarnation: "inc-1", mode: "delta", baseSnapshotLength: 4, snapshotLength: 4 }),
		);
		expect(outcome).toEqual({ outcome: "source-authority" });
		await test.close();
	});

	it("refuses a delta with no base snapshot", async () => {
		const test = harness();
		await seedSession(test.cache, "hub", "inc-1");
		const fence = await fenceFor(test.cache, "hub", ["thread/1"]);
		const outcome = await test.cache.putOutline(
			"hub",
			outlineWrite({ fence, incarnation: "inc-1", mode: "delta", snapshotLength: 6 }),
		);
		expect(outcome).toEqual({ outcome: "invalid" });
		await test.close();
	});
});

describe("HubTranscriptCache prepend", () => {
	it("refuses a prepend whose cut moved", async () => {
		const test = harness();
		await seedSession(test.cache, "hub", "inc-1", {
			snapshotLength: 10,
			outlineComplete: false,
			oldestOutlinePosition: { entry: 5, item: 0 },
			items: [outlineItem(5, 0, 1)],
		});
		const fence = await fenceFor(test.cache, "hub", ["thread/1"]);
		const outcome = await test.cache.putOutline(
			"hub",
			outlineWrite({
				fence,
				incarnation: "inc-1",
				mode: "prepend",
				expectedOldestPosition: { entry: 4, item: 0 },
				pageSnapshotLength: 10,
				snapshotLength: 10,
				items: [outlineItem(4, 0, 1)],
			}),
		);
		expect(outcome).toEqual({ outcome: "prepend-position" });
		await test.close();
	});

	it("refuses a page cut older than the stored snapshot", async () => {
		const test = harness();
		await seedSession(test.cache, "hub", "inc-1", {
			snapshotLength: 10,
			outlineComplete: false,
			oldestOutlinePosition: { entry: 5, item: 0 },
			items: [outlineItem(5, 0, 1)],
		});
		const fence = await fenceFor(test.cache, "hub", ["thread/1"]);
		const outcome = await test.cache.putOutline(
			"hub",
			outlineWrite({
				fence,
				incarnation: "inc-1",
				mode: "prepend",
				expectedOldestPosition: { entry: 5, item: 0 },
				pageSnapshotLength: 9,
				snapshotLength: 10,
				items: [outlineItem(4, 0, 1)],
			}),
		);
		expect(outcome).toEqual({ outcome: "page-authority" });
		await test.close();
	});

	it("adds older rows without advancing the stored snapshot", async () => {
		const test = harness();
		await seedSession(test.cache, "hub", "inc-1", {
			snapshotLength: 10,
			outlineComplete: false,
			oldestOutlinePosition: { entry: 5, item: 0 },
			items: [outlineItem(5, 0, 1), outlineItem(6, 0, 1)],
		});
		const fence = await fenceFor(test.cache, "hub", ["thread/1"]);
		const outcome = await test.cache.putOutline(
			"hub",
			outlineWrite({
				fence,
				incarnation: "inc-1",
				mode: "prepend",
				expectedOldestPosition: { entry: 5, item: 0 },
				pageSnapshotLength: 10,
				snapshotLength: 20,
				items: [outlineItem(3, 0, 1), outlineItem(4, 0, 1)],
			}),
		);
		expect(outcome).toEqual({ outcome: "applied" });
		const read = await test.cache.getSession("hub", cacheKeyOf("inc-1"));
		expect(read.session?.meta.snapshotLength).toBe(10);
		expect(read.session?.meta.oldestOutlinePosition).toEqual({ entry: 3, item: 0 });
		expect(read.session?.items.map((item) => item.position.entry)).toEqual([3, 4, 5, 6]);
		await test.close();
	});

	it("refuses a prepend with no page snapshot", async () => {
		const test = harness();
		await seedSession(test.cache, "hub", "inc-1", {
			snapshotLength: 10,
			outlineComplete: false,
			oldestOutlinePosition: { entry: 5, item: 0 },
			items: [outlineItem(5, 0, 1)],
		});
		const fence = await fenceFor(test.cache, "hub", ["thread/1"]);
		const outcome = await test.cache.putOutline(
			"hub",
			outlineWrite({
				fence,
				incarnation: "inc-1",
				mode: "prepend",
				expectedOldestPosition: { entry: 5, item: 0 },
				snapshotLength: 10,
				items: [outlineItem(4, 0, 1)],
			}),
		);
		expect(outcome).toEqual({ outcome: "invalid" });
		await test.close();
	});
});

describe("HubTranscriptCache reads and bodies", () => {
	it("returns the stored outline, bumps access, and resolves by ref", async () => {
		const test = harness();
		await test.cache.readFence("hub", []);
		test.now = 2_000;
		await seedSession(test.cache, "hub", "inc-1", {
			items: [outlineItem(1, 0, 1), outlineItem(2, 0, 1)],
		});
		test.now = 3_000;
		const byRef = await test.cache.getSessionByRef("hub", "thread/1");
		expect(byRef.fence).toEqual({ clearEpoch: 0, refGenerations: { "thread/1": 0 } });
		expect(byRef.session?.meta.accessedAt).toBe(3_000);
		expect(byRef.session?.items.map((item) => item.transcriptKey)).toEqual(["transcript-1-0", "transcript-2-0"]);
		expect(byRef.session?.turns.map((turn) => turn.turnId)).toEqual(["turn_1"]);
		const byKey = await test.cache.getSession("hub", cacheKeyOf("inc-1"));
		expect(byKey.session?.meta.cacheKey).toBe(cacheKeyOf("inc-1"));
		const missing = await test.cache.getSessionByRef("hub", "thread/missing");
		expect(missing).toEqual({ fence: { clearEpoch: 0, refGenerations: { "thread/missing": 0 } } });
		await test.close();
	});

	it("returns nothing for another hub's cache key", async () => {
		const test = harness();
		await seedSession(test.cache, "hub-a", "inc-1");
		const read = await test.cache.getSession("hub-b", cacheKeyOf("inc-1"));
		expect(read.session).toBeUndefined();
		await test.close();
	});

	it("refuses bodies with a stale fence or no session, and version-guards updates", async () => {
		const test = harness();
		const fence = await fenceFor(test.cache, "hub", ["thread/1"]);
		expect(
			await test.cache.putBodies("hub", cacheKeyOf("inc-1"), [body("transcript-1-0", 1, 10)], fence, ["thread/1"]),
		).toEqual({ outcome: "session-missing" });
		await seedSession(test.cache, "hub", "inc-1");
		const stale: CacheFence = { clearEpoch: 0, refGenerations: { "thread/1": 5 } };
		expect(
			await test.cache.putBodies("hub", cacheKeyOf("inc-1"), [body("transcript-1-0", 1, 10)], stale, ["thread/1"]),
		).toEqual({ outcome: "stale-fence" });
		const current = await fenceFor(test.cache, "hub", ["thread/1"]);
		expect(
			await test.cache.putBodies("hub", cacheKeyOf("inc-1"), [body("transcript-1-0", 1, 10)], current, ["thread/1"]),
		).toEqual({ outcome: "applied" });
		expect(
			await test.cache.putBodies(
				"hub",
				cacheKeyOf("inc-1"),
				[{ ...body("transcript-1-0", 1, 999), item: itemModel("newer-should-not-land") }],
				current,
				["thread/1"],
			),
		).toEqual({ outcome: "applied" });
		const equal = await test.cache.getBodies("hub", cacheKeyOf("inc-1"), ["transcript-1-0"]);
		expect(equal.bodies[0]?.[1].item.id).toBe("transcript-1-0");
		expect(equal.bodies[0]?.[1].encodedBytes).toBe(10);
		expect(
			await test.cache.putBodies(
				"hub",
				cacheKeyOf("inc-1"),
				[{ ...body("transcript-1-0", 2, 20), item: itemModel("newer") }],
				current,
				["thread/1"],
			),
		).toEqual({ outcome: "applied" });
		const updated = await test.cache.getBodies("hub", cacheKeyOf("inc-1"), ["transcript-1-0"]);
		expect(updated.bodies[0]?.[1].version).toBe(2);
		expect(updated.bodies[0]?.[1].item.id).toBe("newer");
		expect(updated.bodies[0]?.[1].encodedBytes).toBe(20);
		expect(updated.bodies[0]?.[1].accessedAt).toBe(test.now);
		await test.close();
	});

	it("skips a body larger than the whole budget and no-ops an empty batch", async () => {
		const test = harness({ maxBytes: 100 });
		const fence = await fenceFor(test.cache, "hub", ["thread/1"]);
		await seedSession(test.cache, "hub", "inc-1");
		expect(await test.cache.putBodies("hub", cacheKeyOf("inc-1"), [], fence, ["thread/1"])).toEqual({
			outcome: "skipped",
		});
		expect(await test.cache.putBodies("hub", cacheKeyOf("inc-1"), [body("huge", 1, 101)], fence, ["thread/1"])).toEqual(
			{ outcome: "skipped" },
		);
		expect(await test.cache.getBodies("hub", cacheKeyOf("inc-1"), ["huge"])).toEqual({ bodies: [] });
		await test.close();
	});

	it("counts only the hub's sessions inside the TTL", async () => {
		const test = harness({ ttlMs: 1_000 });
		test.now = 1_000;
		await seedSession(test.cache, "hub", "inc-1", { sessionId: "s1" });
		test.now = 2_500;
		await seedSession(test.cache, "hub", "inc-2", { sessionId: "s2" });
		test.now = 3_000;
		expect(await test.cache.count("hub")).toEqual({ count: 1 });
		expect(await test.cache.count("other")).toEqual({ count: 0 });
		await test.close();
	});
});

describe("HubTranscriptCache eviction", () => {
	it("plans eviction without reading item body JSON", async () => {
		const test = harness({ maxBytes: 1 });
		await seedSession(test.cache, "hub", "inc-1");
		const planningReads = test.statements.filter(
			(statement) => statement.operation === "all" && /\bitem_bodies\b/.test(statement.source),
		);
		expect(planningReads.length).toBeGreaterThan(0);
		for (const read of planningReads) {
			expect(read.source).not.toContain("item_json");
			expect(read.source).not.toContain("*");
		}
		await test.close();
	});

	it("plans a body write without reading stored item body JSON", async () => {
		const test = harness();
		await seedSession(test.cache, "hub", "inc-1");
		const fence = await fenceFor(test.cache, "hub", ["thread/1"]);
		const before = test.statements.length;
		await test.cache.putBodies("hub", cacheKeyOf("inc-1"), [body("transcript-1-0", 1, 10)], fence, ["thread/1"]);
		const bodyReads = test.statements
			.slice(before)
			.filter((statement) => statement.operation === "all" && /\bitem_bodies\b/.test(statement.source));
		expect(bodyReads.length).toBeGreaterThan(0);
		for (const read of bodyReads) {
			expect(read.source).not.toContain("item_json");
			expect(read.source).not.toMatch(/\bselect\s+\*/i);
		}
		await test.close();
	});

	it("refreshes the owning session timestamp on a hydrated body write", async () => {
		const test = harness({ ttlMs: 1_000 });
		test.now = 1_000;
		await seedSession(test.cache, "hub", "inc-1");
		const fence = await fenceFor(test.cache, "hub", ["thread/1"]);
		test.now = 1_900;
		expect(
			await test.cache.putBodies("hub", cacheKeyOf("inc-1"), [body("transcript-1-0", 1, 10)], fence, ["thread/1"]),
		).toEqual({ outcome: "applied" });
		// Without the body write's timestamp, the session is past the TTL here
		// and the next write's eviction sweep would delete it.
		test.now = 2_500;
		await seedSession(test.cache, "hub", "inc-2", { sessionId: "session-2" });
		expect((await test.cache.getSession("hub", cacheKeyOf("inc-1"))).session).toBeDefined();
		await test.close();
	});

	it("deletes expired non-active sessions before any held data", async () => {
		const test = harness({ ttlMs: 1_000 });
		test.now = 1_000;
		await seedSession(test.cache, "hub", "expired", { sessionId: "expired" });
		await seedSession(test.cache, "hub", "live", { sessionId: "live" });
		const fence = await fenceFor(test.cache, "hub", ["thread/1"]);
		await test.cache.putBodies("hub", cacheKeyOf("live", "host", "live"), [body("transcript-1-0", 1, 10)], fence, [
			"thread/1",
		]);
		expect(storedSessionCount(test.database, "hub")).toBe(2);
		const beforeLive = await test.cache.getSession("hub", cacheKeyOf("live", "host", "live"));
		expect(beforeLive.session).toBeDefined();
		// Both sessions are now past the TTL, but the session receiving the
		// write is active and must survive its own eviction pass.
		test.now = 2_500;
		await test.cache.putBodies("hub", cacheKeyOf("live", "host", "live"), [body("transcript-2-0", 1, 10)], fence, [
			"thread/1",
		]);
		expect(await test.cache.getSession("hub", cacheKeyOf("expired", "host", "expired"))).toEqual({
			fence: expect.objectContaining({ clearEpoch: 0 }),
		});
		expect(await test.cache.getSession("hub", cacheKeyOf("live", "host", "live"))).toHaveProperty("session");
		await test.close();
	});

	it("evicts non-active bodies before active bodies and whole sessions", async () => {
		const test = harness();
		test.now = 100;
		await seedSession(test.cache, "hub", "inc-c", { sessionId: "c" });
		test.now = 150;
		await seedSession(test.cache, "hub", "inc-a", { sessionId: "a" });
		test.now = 200;
		await seedSession(test.cache, "hub", "inc-b", { sessionId: "b" });
		test.now = 250;
		let fence = await fenceFor(test.cache, "hub", ["thread/1"]);
		await test.cache.putBodies("hub", cacheKeyOf("inc-a", "host", "a"), [body("a-old", 1, 100)], fence, ["thread/1"]);
		test.now = 260;
		await test.cache.putBodies("hub", cacheKeyOf("inc-a", "host", "a"), [body("a-new", 1, 200)], fence, ["thread/1"]);
		await test.cache.putBodies("hub", cacheKeyOf("inc-b", "host", "b"), [body("b-only", 1, 50)], fence, ["thread/1"]);
		const used = usedBytes(test.database);
		const incoming = 400;
		// Free exactly 100 bytes: the oldest non-active body is a-old.
		test.reopen({ maxBytes: used + incoming - 100 });
		fence = await fenceFor(test.cache, "hub", ["thread/1"]);
		expect(
			await test.cache.putBodies("hub", cacheKeyOf("inc-b", "host", "b"), [body("b-incoming", 1, incoming)], fence, [
				"thread/1",
			]),
		).toEqual({ outcome: "applied" });
		expect(await test.cache.getBodies("hub", cacheKeyOf("inc-a", "host", "a"), ["a-old", "a-new"])).toEqual({
			bodies: [expect.arrayContaining(["a-new", expect.objectContaining({ encodedBytes: 200 })])],
		});
		expect(await test.cache.getBodies("hub", cacheKeyOf("inc-b", "host", "b"), ["b-only"])).toEqual({
			bodies: [expect.arrayContaining(["b-only", expect.objectContaining({ encodedBytes: 50 })])],
		});
		await test.close();
	});

	it("never evicts the body row a larger replacement overwrites", async () => {
		const test = harness();
		await seedSession(test.cache, "hub", "inc-1");
		let fence = await fenceFor(test.cache, "hub", ["thread/1"]);
		test.now = 100;
		await test.cache.putBodies("hub", cacheKeyOf("inc-1"), [body("transcript-old", 1, 100)], fence, ["thread/1"]);
		test.now = 200;
		await test.cache.putBodies("hub", cacheKeyOf("inc-1"), [body("other", 1, 100)], fence, ["thread/1"]);
		const used = usedBytes(test.database);
		// The replacement adds 200 bytes net, so the budget must survive on the
		// other body. Evicting the overwritten row instead leaves the cache over
		// budget once the larger row lands.
		const maxBytes = used + 100;
		test.reopen({ maxBytes });
		fence = await fenceFor(test.cache, "hub", ["thread/1"]);
		test.now = 300;
		expect(
			await test.cache.putBodies("hub", cacheKeyOf("inc-1"), [body("transcript-old", 2, 300)], fence, ["thread/1"]),
		).toEqual({ outcome: "applied" });
		expect(usedBytes(test.database)).toBeLessThanOrEqual(maxBytes);
		expect(await test.cache.getBodies("hub", cacheKeyOf("inc-1"), ["other"])).toEqual({ bodies: [] });
		await test.close();
	});

	it("evicts active bodies before whole non-active sessions", async () => {
		const test = harness();
		test.now = 100;
		await seedSession(test.cache, "hub", "inc-c", { sessionId: "c" });
		test.now = 150;
		await seedSession(test.cache, "hub", "inc-a", { sessionId: "a" });
		test.now = 200;
		await seedSession(test.cache, "hub", "inc-b", { sessionId: "b" });
		test.now = 250;
		let fence = await fenceFor(test.cache, "hub", ["thread/1"]);
		await test.cache.putBodies("hub", cacheKeyOf("inc-a", "host", "a"), [body("a-old", 1, 100)], fence, ["thread/1"]);
		test.now = 260;
		await test.cache.putBodies("hub", cacheKeyOf("inc-a", "host", "a"), [body("a-new", 1, 200)], fence, ["thread/1"]);
		await test.cache.putBodies("hub", cacheKeyOf("inc-b", "host", "b"), [body("b-only", 1, 50)], fence, ["thread/1"]);
		const used = usedBytes(test.database);
		const incoming = 400;
		// Free 351: all non-active bodies (300) plus the active body (50), one
		// byte short, so a whole session must go only after both body tiers.
		test.reopen({ maxBytes: used + incoming - 351 });
		fence = await fenceFor(test.cache, "hub", ["thread/1"]);
		expect(
			await test.cache.putBodies("hub", cacheKeyOf("inc-b", "host", "b"), [body("b-incoming", 1, incoming)], fence, [
				"thread/1",
			]),
		).toEqual({ outcome: "applied" });
		expect(storedSessionCount(test.database, "hub")).toBe(2);
		expect((await test.cache.getSession("hub", cacheKeyOf("inc-a", "host", "a"))).session).toBeDefined();
		expect((await test.cache.getSession("hub", cacheKeyOf("inc-b", "host", "b"))).session).toBeDefined();
		expect((await test.cache.getSession("hub", cacheKeyOf("inc-c", "host", "c"))).session).toBeUndefined();
		expect((await test.cache.getBodies("hub", cacheKeyOf("inc-b", "host", "b"), ["b-only"])).bodies).toEqual([]);
		await test.close();
	});

	it("skips an optional body write that still cannot fit after all eviction", async () => {
		const test = harness();
		await seedSession(test.cache, "hub", "inc-1");
		const used = usedBytes(test.database);
		test.reopen({ maxBytes: used + 10 });
		const fence = await fenceFor(test.cache, "hub", ["thread/1"]);
		expect(
			await test.cache.putBodies("hub", cacheKeyOf("inc-1"), [body("too-new", 1, 500)], fence, ["thread/1"]),
		).toEqual({ outcome: "skipped" });
		expect((await test.cache.getSession("hub", cacheKeyOf("inc-1"))).session).toBeDefined();
		await test.close();
	});
});

describe("HubTranscriptCache hub deletion and clear", () => {
	it("deletes every row for one hub without touching another", async () => {
		const test = harness();
		const fence = await fenceFor(test.cache, "hub-a", ["thread/1"]);
		await test.cache.putOutline(
			"hub-a",
			outlineWrite({ fence, incarnation: "inc-a", items: [outlineItem(1, 0, 1)], turns: [turnScalar("turn_1", 1)] }),
		);
		await test.cache.putBodies("hub-a", cacheKeyOf("inc-a"), [body("transcript-1-0", 1, 10)], fence, ["thread/1"]);
		await test.cache.deleteSessionsByRefs("hub-a", ["thread/other"]);
		await test.cache.clear("hub-a");
		const hubB = await fenceFor(test.cache, "hub-b", ["thread/1"]);
		await seedSession(test.cache, "hub-b", "inc-b");
		await test.cache.putBodies("hub-b", cacheKeyOf("inc-b"), [body("transcript-1-0", 1, 10)], hubB, ["thread/1"]);
		const hubAFence = await fenceFor(test.cache, "hub-a", ["thread/1"]);
		await test.cache.putOutline(
			"hub-a",
			outlineWrite({ fence: hubAFence, incarnation: "inc-a", items: [outlineItem(1, 0, 1)] }),
		);
		await test.cache.deleteHub("hub-a");
		for (const table of [
			"cache_state",
			"ref_generations",
			"session_meta",
			"session_refs",
			"outline_items",
			"turns",
			"item_bodies",
		]) {
			const row = test.database.prepare(`SELECT COUNT(*) AS total FROM ${table} WHERE hub_id = ?`).get("hub-a") as {
				total: number;
			};
			expect(row.total, table).toBe(0);
		}
		expect((await test.cache.getSession("hub-b", cacheKeyOf("inc-b"))).session).toBeDefined();
		expect((await test.cache.getBodies("hub-b", cacheKeyOf("inc-b"), ["transcript-1-0"])).bodies).toHaveLength(1);
		expect(await test.cache.readFence("hub-a", ["thread/1"])).toEqual({
			clearEpoch: 0,
			refGenerations: { "thread/1": 0 },
		});
		await test.close();
	});

	it("clear advances the epoch and keeps ref generations", async () => {
		const test = harness();
		await seedSession(test.cache, "hub", "inc-1");
		await test.cache.deleteSessionsByRefs("hub", ["thread/1"]);
		expect(await test.cache.clear("hub")).toEqual({ committed: true, epoch: 1 });
		expect(await test.cache.clear("hub")).toEqual({ committed: true, epoch: 2 });
		expect(await test.cache.readFence("hub", ["thread/1"])).toEqual({
			clearEpoch: 2,
			refGenerations: { "thread/1": 1 },
		});
		expect(storedSessionCount(test.database, "hub")).toBe(0);
		await test.close();
	});
});

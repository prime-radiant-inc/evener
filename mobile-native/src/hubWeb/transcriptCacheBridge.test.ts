import type { CachedItemBody, CachedSessionMeta, CacheFence, OutlineCacheWrite } from "@evener/appwire-client";
import { DatabaseSync } from "node:sqlite";
import { expect, it, vi } from "vitest";
import { type AsyncSQLiteDatabase, HubTranscriptCache, type SQLiteParam } from "./hubTranscriptCache";
import {
	type HubTranscriptCacheBackend,
	type TranscriptCacheBridge,
	type TranscriptCacheBridgeOptions,
	createTranscriptCacheBridge,
} from "./transcriptCacheBridge";

const HUB = "hub-1";
const REF = "ref-1";
const HOST = "host-1";
const SESSION = "session-1";
const INCARNATION = "inc-1";
const NONCE = "doc-1";
const ID = "req-1";
const NOW = 1_000;
const encoder = new TextEncoder();

function fenceFor(refs: readonly string[]): CacheFence {
	return { clearEpoch: 0, refGenerations: Object.fromEntries(refs.map((ref) => [ref, 0])) };
}

function sessionMeta(): CachedSessionMeta {
	return {
		cacheKey: "cache-key",
		hubScope: HUB,
		hostId: HOST,
		sessionId: SESSION,
		requestedRefs: [REF],
		resolvedIdentity: { hubScope: HUB, hostId: HOST, sessionId: SESSION, incarnation: INCARNATION },
		incarnation: INCARNATION,
		bootGeneration: "1",
		epoch: 1,
		snapshotLength: 10,
		outlineComplete: false,
		oldestOutlinePosition: { entry: 1, item: 0 },
		savedAt: NOW,
		accessedAt: NOW,
		outlineBytes: 0,
		bodyBytes: 0,
	};
}

function outlineWrite(overrides: Partial<OutlineCacheWrite> = {}): OutlineCacheWrite {
	return {
		hubScope: HUB,
		cacheKey: "cache-key",
		mode: "replace",
		fence: fenceFor([REF]),
		sourceAuthority: { bootGeneration: "1", epoch: 1, incarnation: INCARNATION, snapshotLength: 10 },
		meta: sessionMeta(),
		items: [
			{
				transcriptKey: "t1",
				position: { entry: 1, item: 0 },
				version: 1,
				item: { id: "i1", turnId: "turn-1", type: "agentMessage", text: "hello" },
			},
		],
		turns: [],
		...overrides,
	};
}

function body(transcriptKey: string, text: string): CachedItemBody {
	return {
		transcriptKey,
		version: 1,
		encodedBytes: encoder.encode(text).byteLength,
		accessedAt: NOW,
		item: { id: transcriptKey, turnId: "turn-1", type: "agentMessage", text },
	};
}

function utf8Chunks(json: string, maxBytes: number): string[] {
	const chunks: string[] = [];
	let current = "";
	let size = 0;
	for (const char of json) {
		const bytes = encoder.encode(char).byteLength;
		if (size + bytes > maxBytes && current !== "") {
			chunks.push(current);
			current = "";
			size = 0;
		}
		current += char;
		size += bytes;
	}
	if (current !== "") chunks.push(current);
	return chunks;
}

function request(op: string, payload: unknown, docNonce = NONCE, id = ID): Record<string, unknown> {
	return { type: "transcriptCacheReq", docNonce, id, op, payload };
}

function requestChunks(
	op: string,
	payload: unknown,
	maxBytes: number,
	docNonce = NONCE,
	id = ID,
): Record<string, unknown>[] {
	const data = utf8Chunks(JSON.stringify({ op, payload }), maxBytes);
	return data.map((part, index) => ({
		type: "transcriptCacheReqChunk",
		docNonce,
		id,
		index,
		total: data.length,
		data: part,
	}));
}

function chunkFrame(docNonce: string, id: string, index: number, total: number, data: string): Record<string, unknown> {
	return { type: "transcriptCacheReqChunk", docNonce, id, index, total, data };
}

interface Call {
	readonly op: string;
	readonly hubId: string;
	readonly args: readonly unknown[];
}

interface Recorded {
	readonly backend: HubTranscriptCacheBackend;
	readonly calls: Call[];
}

function recorder(overrides: Partial<HubTranscriptCacheBackend> = {}): Recorded {
	const calls: Call[] = [];
	const backend: HubTranscriptCacheBackend = {
		async readFence(hubId, refs) {
			calls.push({ op: "readFence", hubId, args: [refs] });
			if (overrides.readFence) return overrides.readFence(hubId, refs);
			return fenceFor(refs);
		},
		async getSessionByRef(hubId, ref) {
			calls.push({ op: "getSessionByRef", hubId, args: [ref] });
			if (overrides.getSessionByRef) return overrides.getSessionByRef(hubId, ref);
			return { fence: fenceFor([ref]) };
		},
		async getSession(hubId, cacheKey) {
			calls.push({ op: "getSession", hubId, args: [cacheKey] });
			if (overrides.getSession) return overrides.getSession(hubId, cacheKey);
			return { fence: fenceFor([]) };
		},
		async putOutline(hubId, write) {
			calls.push({ op: "putOutline", hubId, args: [write] });
			if (overrides.putOutline) return overrides.putOutline(hubId, write);
			return { outcome: "applied" };
		},
		async getBodies(hubId, cacheKey, keys) {
			calls.push({ op: "getBodies", hubId, args: [cacheKey, keys] });
			if (overrides.getBodies) return overrides.getBodies(hubId, cacheKey, keys);
			return { bodies: [] };
		},
		async putBodies(hubId, cacheKey, bodies, fence, requestedRefs) {
			calls.push({ op: "putBodies", hubId, args: [cacheKey, bodies, fence, requestedRefs] });
			if (overrides.putBodies) return overrides.putBodies(hubId, cacheKey, bodies, fence, requestedRefs);
			return { outcome: "applied" };
		},
		async deleteSessionsByRefs(hubId, refs) {
			calls.push({ op: "deleteSessionsByRefs", hubId, args: [refs] });
			if (overrides.deleteSessionsByRefs) return overrides.deleteSessionsByRefs(hubId, refs);
			return { ok: true };
		},
		async clear(hubId) {
			calls.push({ op: "clear", hubId, args: [] });
			if (overrides.clear) return overrides.clear(hubId);
			return { committed: true, epoch: 1 };
		},
		async count(hubId) {
			calls.push({ op: "count", hubId, args: [] });
			if (overrides.count) return overrides.count(hubId);
			return { count: 0 };
		},
	};
	return { backend, calls };
}

interface Harness {
	readonly bridge: TranscriptCacheBridge;
	readonly posted: Record<string, unknown>[];
}

function harness(options: Partial<TranscriptCacheBridgeOptions> & { backend: HubTranscriptCacheBackend }): Harness {
	const posted: Record<string, unknown>[] = [];
	const bridge = createTranscriptCacheBridge({
		hubId: HUB,
		postMessage: (message) => posted.push(message),
		...options,
	});
	return { bridge, posted };
}

function envelopeOf(
	posted: readonly Record<string, unknown>[],
	docNonce = NONCE,
	id = ID,
): Record<string, unknown> | undefined {
	const relevant = posted.filter(
		(frame) =>
			(frame.type === "transcriptCacheRes" || frame.type === "transcriptCacheChunk") &&
			frame.docNonce === docNonce &&
			frame.id === id,
	);
	const chunks = relevant.filter((frame) => frame.type === "transcriptCacheChunk");
	if (chunks.length > 0) {
		const total = chunks[0]?.total as number;
		if (chunks.length !== total) return undefined;
		const ordered = [...chunks].sort((left, right) => (left.index as number) - (right.index as number));
		if (!ordered.every((frame, index) => frame.index === index)) return undefined;
		return JSON.parse(ordered.map((frame) => frame.data as string).join("")) as Record<string, unknown>;
	}
	const single = relevant.find((frame) => frame.type === "transcriptCacheRes");
	if (single === undefined) return undefined;
	const envelope: Record<string, unknown> = {};
	if (single.ok !== undefined) envelope.ok = single.ok;
	if (single.result !== undefined) envelope.result = single.result;
	if (single.error !== undefined) envelope.error = single.error;
	if (single.storageFailure !== undefined) envelope.storageFailure = single.storageFailure;
	return envelope;
}

async function waitForReply(
	posted: readonly Record<string, unknown>[],
	docNonce = NONCE,
	id = ID,
): Promise<Record<string, unknown>> {
	await vi.waitFor(() => expect(envelopeOf(posted, docNonce, id)).toBeDefined());
	const envelope = envelopeOf(posted, docNonce, id);
	if (envelope === undefined) throw new Error("missing reply");
	return envelope;
}

async function flush(): Promise<void> {
	await new Promise((resolve) => setTimeout(resolve, 0));
}

function openTestDatabase(): AsyncSQLiteDatabase {
	const database = new DatabaseSync(":memory:");
	const adapter: AsyncSQLiteDatabase = {
		async execAsync(source: string): Promise<void> {
			database.exec(source);
		},
		async getAllAsync<T>(source: string, ...params: SQLiteParam[]): Promise<T[]> {
			return database.prepare(source).all(...params) as T[];
		},
		async getFirstAsync<T>(source: string, ...params: SQLiteParam[]): Promise<T | null> {
			return (database.prepare(source).get(...params) ?? null) as T | null;
		},
		async runAsync(source: string, ...params: SQLiteParam[]): Promise<unknown> {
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
			database.close();
		},
	};
	return adapter;
}

it("handles only transcript cache frame types", () => {
	const { bridge } = harness({ backend: recorder().backend });
	expect(bridge.handleMessage({ type: "ready" })).toBe(false);
	expect(bridge.handleMessage({})).toBe(false);
	expect(bridge.handleMessage(request("readFence", { refs: [REF] }))).toBe(true);
	expect(bridge.handleMessage(chunkFrame(NONCE, "other", 0, 1, "{}"))).toBe(true);
});

it("dispatches a request through the bound hub id and replies with its result", async () => {
	const recorded = recorder();
	const { bridge, posted } = harness({ backend: recorded.backend });
	bridge.handleMessage(request("readFence", { refs: [REF] }));
	const reply = await waitForReply(posted);
	expect(reply).toEqual({ ok: true, result: { clearEpoch: 0, refGenerations: { [REF]: 0 } } });
	expect(posted[0]).toMatchObject({ type: "transcriptCacheRes", docNonce: NONCE, id: ID });
	expect(recorded.calls).toEqual([{ op: "readFence", hubId: HUB, args: [[REF]] }]);
});

it("binds the native hub id instead of the request's hub scope", async () => {
	const recorded = recorder();
	const { bridge, posted } = harness({ backend: recorded.backend });
	const write = outlineWrite({ hubScope: "attacker-scope" });
	bridge.handleMessage(request("putOutline", { write }));
	await waitForReply(posted);
	expect(recorded.calls).toHaveLength(1);
	expect(recorded.calls[0]).toMatchObject({ op: "putOutline", hubId: HUB });
	expect(recorded.calls[0]?.args[0]).toEqual(write);
});

it("reassembles a chunked request and dispatches it once", async () => {
	const recorded = recorder();
	const { bridge, posted } = harness({ backend: recorded.backend });
	const frames = requestChunks("putOutline", { write: outlineWrite() }, 64);
	expect(frames.length).toBeGreaterThan(1);
	for (const frame of frames) expect(bridge.handleMessage(frame)).toBe(true);
	const reply = await waitForReply(posted);
	expect(reply).toEqual({ ok: true, result: { outcome: "applied" } });
	expect(recorded.calls).toHaveLength(1);
	expect(recorded.calls[0]?.op).toBe("putOutline");
});

it("keeps chunks from two documents apart when they share a request id", async () => {
	const recorded = recorder();
	const { bridge, posted } = harness({ backend: recorded.backend });
	const first = requestChunks("getSessionByRef", { ref: "ref-a" }, 16, "doc-a", ID);
	const second = requestChunks("getSessionByRef", { ref: "ref-b" }, 16, "doc-b", ID);
	const rounds = Math.max(first.length, second.length);
	for (let index = 0; index < rounds; index += 1) {
		const left = first[index];
		const right = second[index];
		if (left) bridge.handleMessage(left);
		if (right) bridge.handleMessage(right);
	}
	const firstReply = await waitForReply(posted, "doc-a", ID);
	const secondReply = await waitForReply(posted, "doc-b", ID);
	expect(firstReply.ok).toBe(true);
	expect(secondReply.ok).toBe(true);
	expect(recorded.calls.map((call) => call.args[0]).sort()).toEqual(["ref-a", "ref-b"]);
});

it("splits a large reply into UTF-8 safe chunks that echo the document nonce", async () => {
	const text = "héllo-🙂-".repeat(400);
	const recorded = recorder({
		getBodies: async () => ({ bodies: [["big", body("big", text)]] }),
	});
	const { bridge, posted } = harness({ backend: recorded.backend, maxChunkBytes: 128 });
	bridge.handleMessage(request("getBodies", { cacheKey: "cache-key", keys: ["big"] }));
	const reply = await waitForReply(posted);
	expect(reply).toEqual({ ok: true, result: { bodies: [["big", body("big", text)]] } });
	const chunks = posted.filter((frame) => frame.type === "transcriptCacheChunk");
	expect(chunks.length).toBeGreaterThan(1);
	const totals = new Set(chunks.map((frame) => frame.total));
	expect(totals).toEqual(new Set([chunks.length]));
	for (const frame of chunks) {
		expect(frame.docNonce).toBe(NONCE);
		expect(frame.id).toBe(ID);
		expect(encoder.encode(frame.data as string).byteLength).toBeLessThanOrEqual(128);
	}
});

it("keeps every serialized reply frame within the byte cap", async () => {
	const recorded = recorder();
	const { bridge, posted } = harness({ backend: recorded.backend, maxChunkBytes: 110 });
	bridge.handleMessage(request("getSessionByRef", { ref: REF }));
	const reply = await waitForReply(posted);
	expect(reply).toEqual({ ok: true, result: { fence: fenceFor([REF]) } });
	expect(posted.some((frame) => frame.type === "transcriptCacheChunk")).toBe(true);
	for (const frame of posted) {
		expect(encoder.encode(JSON.stringify(frame)).byteLength).toBeLessThanOrEqual(110);
	}
});

it("drops a partial request after its chunk window expires", async () => {
	let now = NOW;
	const recorded = recorder();
	const { bridge, posted } = harness({
		backend: recorded.backend,
		chunkTtlMs: 50,
		now: () => now,
	});
	const frames = requestChunks("getSessionByRef", { ref: REF }, 16);
	expect(frames.length).toBeGreaterThan(1);
	const head = frames[0];
	if (head === undefined) throw new Error("missing head chunk");
	bridge.handleMessage(head);
	now += 51;
	for (const frame of frames.slice(1)) bridge.handleMessage(frame);
	await flush();
	expect(recorded.calls).toHaveLength(0);
	expect(posted).toHaveLength(0);
	for (const frame of frames) bridge.handleMessage(frame);
	const reply = await waitForReply(posted);
	expect(reply.ok).toBe(true);
	expect(recorded.calls).toHaveLength(1);
});

it("evicts the oldest partial request when buffered chunks exceed the cap", async () => {
	const recorded = recorder();
	const { bridge, posted } = harness({
		backend: recorded.backend,
		chunkTtlMs: 1_000,
		maxPendingChunkBytes: 200,
	});
	const firstJson = JSON.stringify({ op: "readFence", payload: { refs: ["a".repeat(80)] } });
	const secondJson = JSON.stringify({ op: "readFence", payload: { refs: ["b".repeat(80)] } });
	const firstHead = firstJson.slice(0, 120);
	const firstTail = firstJson.slice(120);
	const secondHead = secondJson.slice(0, 120);
	const secondTail = secondJson.slice(120);
	expect(encoder.encode(firstHead).byteLength).toBe(120);
	expect(encoder.encode(secondHead).byteLength).toBe(120);
	bridge.handleMessage(chunkFrame("doc-a", "req-a", 0, 2, firstHead));
	bridge.handleMessage(chunkFrame("doc-b", "req-b", 0, 2, secondHead));
	bridge.handleMessage(chunkFrame("doc-a", "req-a", 1, 2, firstTail));
	bridge.handleMessage(chunkFrame("doc-b", "req-b", 1, 2, secondTail));
	const secondReply = await waitForReply(posted, "doc-b", "req-b");
	expect(secondReply.ok).toBe(true);
	expect(recorded.calls.map((call) => (call.args[0] as string[])[0])).toEqual(["b".repeat(80)]);
	bridge.handleMessage(chunkFrame("doc-a", "req-a", 0, 2, firstHead));
	bridge.handleMessage(chunkFrame("doc-a", "req-a", 1, 2, firstTail));
	const firstReply = await waitForReply(posted, "doc-a", "req-a");
	expect(firstReply.ok).toBe(true);
	expect(recorded.calls.map((call) => (call.args[0] as string[])[0])).toEqual(["b".repeat(80), "a".repeat(80)]);
});

it("rejects a single chunk that cannot fit in the pending buffer", async () => {
	const recorded = recorder();
	const { bridge, posted } = harness({ backend: recorded.backend, maxPendingChunkBytes: 64 });
	bridge.handleMessage(chunkFrame(NONCE, ID, 0, 2, "x".repeat(100)));
	const reply = await waitForReply(posted);
	expect(reply).toMatchObject({ ok: false, storageFailure: true });
	expect(typeof reply.error).toBe("string");
	expect(recorded.calls).toHaveLength(0);
});

it("rejects a mismatched total, an out of range index, and invalid JSON", async () => {
	const recorded = recorder();
	const { bridge, posted } = harness({ backend: recorded.backend });
	bridge.handleMessage(chunkFrame(NONCE, "mismatch", 0, 2, '{"op":"readFence",'));
	bridge.handleMessage(chunkFrame(NONCE, "mismatch", 1, 3, '{"payload":{"refs":[]}}'));
	const mismatch = await waitForReply(posted, NONCE, "mismatch");
	expect(mismatch).toMatchObject({ ok: false, storageFailure: true });
	bridge.handleMessage(chunkFrame(NONCE, "range", 2, 2, "{}"));
	const range = await waitForReply(posted, NONCE, "range");
	expect(range).toMatchObject({ ok: false, storageFailure: true });
	bridge.handleMessage(chunkFrame(NONCE, "json", 0, 1, "not json"));
	const invalid = await waitForReply(posted, NONCE, "json");
	expect(invalid).toMatchObject({ ok: false, storageFailure: true });
	bridge.handleMessage(request("bogus", {}));
	const unknown = await waitForReply(posted, NONCE, ID);
	expect(unknown).toMatchObject({ ok: false, storageFailure: true });
	expect(recorded.calls).toHaveLength(0);
});

it("reports a backend failure as a non fatal storage envelope", async () => {
	const recorded = recorder({
		getBodies: async () => {
			throw new Error("sqlite is unavailable");
		},
	});
	const { bridge, posted } = harness({ backend: recorded.backend });
	bridge.handleMessage(request("getBodies", { cacheKey: "cache-key", keys: ["key"] }));
	const reply = await waitForReply(posted);
	expect(reply).toMatchObject({ ok: false, storageFailure: true, error: "sqlite is unavailable" });
});

it("drops partial requests on reset and stops replying after dispose", async () => {
	const recorded = recorder();
	const { bridge, posted } = harness({ backend: recorded.backend });
	const frames = requestChunks("getSessionByRef", { ref: REF }, 16);
	const head = frames[0];
	if (head === undefined) throw new Error("missing head chunk");
	bridge.handleMessage(head);
	bridge.reset();
	for (const frame of frames.slice(1)) bridge.handleMessage(frame);
	await flush();
	expect(recorded.calls).toHaveLength(0);
	for (const frame of frames) bridge.handleMessage(frame);
	await waitForReply(posted);
	expect(recorded.calls).toHaveLength(1);

	const disposed = harness({ backend: recorder().backend });
	const disposedHead = requestChunks("getSessionByRef", { ref: REF }, 16)[0];
	if (disposedHead === undefined) throw new Error("missing head chunk");
	disposed.bridge.handleMessage(disposedHead);
	disposed.bridge.dispose();
	disposed.bridge.handleMessage(request("readFence", { refs: [REF] }));
	await flush();
	expect(disposed.posted).toHaveLength(0);
});

it("round-trips through the real SQLite store", async () => {
	const cache = new HubTranscriptCache({ open: async () => openTestDatabase() });
	const { bridge, posted } = harness({ backend: cache });
	bridge.handleMessage(request("readFence", { refs: [REF] }));
	expect(await waitForReply(posted)).toEqual({ ok: true, result: fenceFor([REF]) });
	bridge.handleMessage(request("count", {}, NONCE, "req-2"));
	expect(await waitForReply(posted, NONCE, "req-2")).toEqual({ ok: true, result: { count: 0 } });
	await cache.close();
});

import type {
	CachedItemBody,
	CachedSessionOutline,
	CacheFence,
	CacheWriteOutcome,
	OutlineCacheWrite,
} from "@evener/appwire-client";

/** The largest UTF-8 byte length a single bridge frame may have. */
export const TRANSCRIPT_CACHE_MAX_CHUNK_BYTES = 256 * 1024;
/** How long a partial inbound chunk buffer survives without a new chunk. */
export const TRANSCRIPT_CACHE_CHUNK_TTL_MS = 30_000;
/** The most partial inbound request bytes the bridge buffers at once. */
export const TRANSCRIPT_CACHE_MAX_PENDING_CHUNK_BYTES = 8 * 1024 * 1024;

/** A protocol sanity bound on the frames one request may use. */
const MAX_CHUNKS_PER_REQUEST = 8_192;

const REQUEST_OPS: ReadonlySet<string> = new Set([
	"readFence",
	"getSessionByRef",
	"getSession",
	"putOutline",
	"getBodies",
	"putBodies",
	"deleteSessionsByRefs",
	"clear",
	"count",
]);

/**
 * The native SQLite store behind the bridge. Every operation takes the trusted
 * hub id first: the bridge binds it from the native profile, never from the
 * request payload.
 */
export interface HubTranscriptCacheBackend {
	readFence(hubId: string, refs: readonly string[]): Promise<CacheFence>;
	getSessionByRef(hubId: string, ref: string): Promise<{ fence: CacheFence; session?: CachedSessionOutline }>;
	getSession(hubId: string, cacheKey: string): Promise<{ fence: CacheFence; session?: CachedSessionOutline }>;
	putOutline(hubId: string, write: OutlineCacheWrite): Promise<{ outcome: CacheWriteOutcome }>;
	getBodies(
		hubId: string,
		cacheKey: string,
		keys: readonly string[],
	): Promise<{ bodies: Array<[string, CachedItemBody]> }>;
	putBodies(
		hubId: string,
		cacheKey: string,
		bodies: readonly CachedItemBody[],
		fence: CacheFence,
		requestedRefs: readonly string[],
	): Promise<{ outcome: CacheWriteOutcome }>;
	deleteSessionsByRefs(hubId: string, refs: readonly string[]): Promise<{ ok: true }>;
	clear(hubId: string): Promise<{ committed: boolean; epoch: number }>;
	count(hubId: string): Promise<{ count: number | null }>;
}

/** A ready backend, or a loader the bridge calls on the first request. */
export type HubTranscriptCacheBackendSource =
	| HubTranscriptCacheBackend
	| (() => Promise<HubTranscriptCacheBackend | undefined>);

export interface TranscriptCacheBridgeOptions {
	/** The trusted native hub id every backend call is bound to. */
	hubId: string;
	backend: HubTranscriptCacheBackendSource;
	postMessage(message: Record<string, unknown>): void;
	maxChunkBytes?: number;
	chunkTtlMs?: number;
	maxPendingChunkBytes?: number;
	now?: () => number;
}

export interface TranscriptCacheBridge {
	/** True when the frame is a transcript cache request this bridge handled. */
	handleMessage(data: Record<string, unknown>): boolean;
	/** Drops every partial inbound chunk buffer. */
	reset(): void;
	/** Drops every buffer and stops replying. */
	dispose(): void;
}

interface HubTranscriptCacheModule {
	HubTranscriptCache?: new () => HubTranscriptCacheBackend;
	createHubTranscriptCache?: () => HubTranscriptCacheBackend;
	default?: new () => HubTranscriptCacheBackend;
}

/**
 * Loads the native SQLite store on the first request. The store module ships in
 * the same slice; tolerating its absence keeps this bridge compilable and
 * testable on its own. A module exporting the class, a factory, or a default
 * class plugs in without an adapter.
 */
export async function loadHubTranscriptCacheBackend(): Promise<HubTranscriptCacheBackend | undefined> {
	try {
		// The native SQLite store module is added by the same slice, so the
		// specifier stays a runtime string: the bridge compiles and tests before
		// that module exists, and resolves it on the first request once it does.
		const specifier = "./hubTranscriptCache";
		const loaded = (await import(/* @vite-ignore */ specifier)) as HubTranscriptCacheModule;
		if (typeof loaded.createHubTranscriptCache === "function") return loaded.createHubTranscriptCache();
		const Constructor = loaded.HubTranscriptCache ?? loaded.default;
		return Constructor === undefined ? undefined : new Constructor();
	} catch {
		return undefined;
	}
}

interface InboundChunks {
	readonly docNonce: string;
	readonly id: string;
	readonly total: number;
	readonly data: Map<number, string>;
	bytes: number;
	touched: number;
	expiresAt: number;
}

interface ReplyEnvelope {
	readonly ok: boolean;
	readonly result?: unknown;
	readonly error?: string;
	readonly storageFailure?: boolean;
}

function isRecord(value: unknown): value is Record<string, unknown> {
	return typeof value === "object" && value !== null && !Array.isArray(value);
}

function requiredString(value: unknown, name: string): string {
	if (typeof value !== "string" || value === "") throw new Error(`invalid ${name}`);
	return value;
}

function stringArray(value: unknown): string[] {
	if (!Array.isArray(value)) throw new Error("invalid string list");
	for (const entry of value) {
		if (typeof entry !== "string") throw new Error("invalid string list");
	}
	return value as string[];
}

function bodyArray(value: unknown): CachedItemBody[] {
	if (!Array.isArray(value)) throw new Error("invalid body list");
	return value as CachedItemBody[];
}

function requiredFence(value: unknown): CacheFence {
	if (!isRecord(value) || typeof value.clearEpoch !== "number" || !isRecord(value.refGenerations)) {
		throw new Error("invalid fence");
	}
	return value as unknown as CacheFence;
}

function outcomeResult(value: unknown): { outcome: CacheWriteOutcome } {
	if (typeof value === "string") return { outcome: value as CacheWriteOutcome };
	if (isRecord(value) && typeof value.outcome === "string") {
		return { outcome: value.outcome as CacheWriteOutcome };
	}
	throw new Error("invalid write outcome");
}

function bodiesResult(value: unknown): { bodies: Array<[string, CachedItemBody]> } {
	if (value instanceof Map) {
		return { bodies: [...value.entries()] as Array<[string, CachedItemBody]> };
	}
	if (isRecord(value) && Array.isArray(value.bodies)) {
		return { bodies: value.bodies as Array<[string, CachedItemBody]> };
	}
	if (Array.isArray(value)) return { bodies: value as Array<[string, CachedItemBody]> };
	throw new Error("invalid body result");
}

function clearResult(value: unknown): { committed: boolean; epoch: number } {
	if (isRecord(value) && typeof value.committed === "boolean" && typeof value.epoch === "number") {
		return { committed: value.committed, epoch: value.epoch };
	}
	throw new Error("invalid clear result");
}

function countResult(value: unknown): { count: number | null } {
	if (value === undefined || value === null) return { count: null };
	if (typeof value === "number") return { count: value };
	if (isRecord(value) && (value.count === null || typeof value.count === "number")) {
		return { count: value.count as number | null };
	}
	throw new Error("invalid count result");
}

/** The UTF-8 byte length of `text`, without allocating an encoded copy. */
function utf8Length(text: string): number {
	let bytes = 0;
	for (let index = 0; index < text.length; ) {
		const codePoint = text.codePointAt(index) ?? 0;
		bytes += codePoint <= 0x7f ? 1 : codePoint <= 0x7ff ? 2 : codePoint <= 0xffff ? 3 : 4;
		index += codePoint > 0xffff ? 2 : 1;
	}
	return bytes;
}

/** Splits a string into pieces whose UTF-8 encoding fits `maxBytes`. */
function splitUtf8(text: string, maxBytes: number): string[] {
	const chunks: string[] = [];
	let start = 0;
	let bytes = 0;
	for (let index = 0; index < text.length; ) {
		const codePoint = text.codePointAt(index) ?? 0;
		const size = codePoint <= 0x7f ? 1 : codePoint <= 0x7ff ? 2 : codePoint <= 0xffff ? 3 : 4;
		if (index > start && bytes + size > maxBytes) {
			chunks.push(text.slice(start, index));
			start = index;
			bytes = 0;
		}
		bytes += size;
		index += codePoint > 0xffff ? 2 : 1;
	}
	if (start < text.length) chunks.push(text.slice(start));
	return chunks;
}

/** Builds chunk frames whose serialized UTF-8 bytes each fit `maxBytes`. */
function chunkFrames(
	text: string,
	maxBytes: number,
	frame: (data: string, index: number, total: number) => Record<string, unknown>,
): Record<string, unknown>[] {
	let budget = maxBytes;
	for (;;) {
		const pieces = splitUtf8(text, budget);
		const frames = pieces.map((data, index) => frame(data, index, pieces.length));
		if (frames.every((value) => utf8Length(JSON.stringify(value)) <= maxBytes)) return frames;
		budget = Math.floor(budget / 2);
		if (budget < 1) throw new Error("transcript cache frame budget exhausted");
	}
}

function chunkKey(docNonce: string, id: string): string {
	return JSON.stringify([docNonce, id]);
}

function messageOf(error: unknown): string {
	return error instanceof Error ? error.message : "cache request failed";
}

async function dispatchOp(
	backend: HubTranscriptCacheBackend,
	hubId: string,
	op: string,
	payload: Record<string, unknown>,
): Promise<unknown> {
	switch (op) {
		case "readFence":
			return backend.readFence(hubId, stringArray(payload.refs));
		case "getSessionByRef":
			return backend.getSessionByRef(hubId, requiredString(payload.ref, "ref"));
		case "getSession":
			return backend.getSession(hubId, requiredString(payload.cacheKey, "cacheKey"));
		case "putOutline":
			if (!isRecord(payload.write)) throw new Error("invalid write");
			return outcomeResult(await backend.putOutline(hubId, payload.write as unknown as OutlineCacheWrite));
		case "getBodies":
			return bodiesResult(
				await backend.getBodies(hubId, requiredString(payload.cacheKey, "cacheKey"), stringArray(payload.keys)),
			);
		case "putBodies":
			return outcomeResult(
				await backend.putBodies(
					hubId,
					requiredString(payload.cacheKey, "cacheKey"),
					bodyArray(payload.bodies),
					requiredFence(payload.fence),
					stringArray(payload.requestedRefs),
				),
			);
		case "deleteSessionsByRefs":
			await backend.deleteSessionsByRefs(hubId, stringArray(payload.refs));
			return { ok: true };
		case "clear":
			return clearResult(await backend.clear(hubId));
		case "count":
			return countResult(await backend.count(hubId));
		default:
			throw new Error("unknown operation");
	}
}

class Bridge implements TranscriptCacheBridge {
	readonly #hubId: string;
	readonly #source: HubTranscriptCacheBackendSource;
	readonly #postMessage: (message: Record<string, unknown>) => void;
	readonly #maxChunkBytes: number;
	readonly #chunkTtlMs: number;
	readonly #maxPendingChunkBytes: number;
	readonly #now: () => number;
	readonly #chunks = new Map<string, InboundChunks>();
	#pendingBytes = 0;
	#backendValue: HubTranscriptCacheBackend | undefined;
	#backendPromise: Promise<HubTranscriptCacheBackend | undefined> | undefined;
	#disposed = false;

	constructor(options: TranscriptCacheBridgeOptions) {
		this.#hubId = options.hubId;
		this.#source = options.backend;
		this.#postMessage = options.postMessage;
		this.#maxChunkBytes = options.maxChunkBytes ?? TRANSCRIPT_CACHE_MAX_CHUNK_BYTES;
		this.#chunkTtlMs = options.chunkTtlMs ?? TRANSCRIPT_CACHE_CHUNK_TTL_MS;
		this.#maxPendingChunkBytes = options.maxPendingChunkBytes ?? TRANSCRIPT_CACHE_MAX_PENDING_CHUNK_BYTES;
		this.#now = options.now ?? Date.now;
	}

	handleMessage(data: Record<string, unknown>): boolean {
		const type = data.type;
		if (type !== "transcriptCacheReq" && type !== "transcriptCacheReqChunk") return false;
		if (this.#disposed) return true;
		if (type === "transcriptCacheReq") this.#acceptRequest(data);
		else this.#acceptChunk(data);
		return true;
	}

	reset(): void {
		this.#chunks.clear();
		this.#pendingBytes = 0;
	}

	dispose(): void {
		this.reset();
		this.#disposed = true;
	}

	#acceptRequest(data: Record<string, unknown>): void {
		const docNonce = data.docNonce;
		const id = data.id;
		if (typeof docNonce !== "string" || docNonce === "" || typeof id !== "string" || id === "") return;
		const op = data.op;
		if (typeof op !== "string" || !REQUEST_OPS.has(op)) {
			this.#sendError(docNonce, id, "unknown operation");
			return;
		}
		const payload = data.payload;
		if (!isRecord(payload)) {
			this.#sendError(docNonce, id, "invalid operation payload");
			return;
		}
		void this.#dispatch(docNonce, id, op, payload);
	}

	#acceptChunk(data: Record<string, unknown>): void {
		const docNonce = data.docNonce;
		const id = data.id;
		if (typeof docNonce !== "string" || docNonce === "" || typeof id !== "string" || id === "") return;
		const index = data.index;
		const total = data.total;
		const part = data.data;
		if (
			typeof part !== "string" ||
			typeof index !== "number" ||
			typeof total !== "number" ||
			!Number.isInteger(index) ||
			!Number.isInteger(total) ||
			total <= 0 ||
			index < 0 ||
			index >= total
		) {
			this.#sendError(docNonce, id, "invalid chunk");
			return;
		}
		if (total > MAX_CHUNKS_PER_REQUEST) {
			this.#sendError(docNonce, id, "invalid chunk count");
			return;
		}
		const now = this.#now();
		this.#sweepExpired(now);
		const key = chunkKey(docNonce, id);
		const bytes = utf8Length(part);
		let buffer = this.#chunks.get(key);
		if (buffer !== undefined && buffer.total !== total) {
			this.#drop(key);
			this.#sendError(docNonce, id, "chunk total mismatch");
			return;
		}
		if (buffer === undefined) {
			if (!this.#makeRoom(bytes, now)) {
				this.#sendError(docNonce, id, "chunk buffer full");
				return;
			}
			buffer = {
				docNonce,
				id,
				total,
				data: new Map(),
				bytes: 0,
				touched: now,
				expiresAt: now + this.#chunkTtlMs,
			};
			this.#chunks.set(key, buffer);
		} else if (!this.#makeRoom(bytes, now, key)) {
			this.#drop(key);
			this.#sendError(docNonce, id, "chunk buffer full");
			return;
		}
		const prior = buffer.data.get(index);
		if (prior !== undefined) {
			const priorBytes = utf8Length(prior);
			buffer.bytes -= priorBytes;
			this.#pendingBytes -= priorBytes;
		}
		buffer.data.set(index, part);
		buffer.bytes += bytes;
		this.#pendingBytes += bytes;
		buffer.touched = now;
		buffer.expiresAt = now + this.#chunkTtlMs;
		if (buffer.data.size < buffer.total) return;
		const ordered: string[] = [];
		for (let position = 0; position < buffer.total; position += 1) {
			const piece = buffer.data.get(position);
			if (piece === undefined) return;
			ordered.push(piece);
		}
		this.#drop(key);
		this.#complete(docNonce, id, ordered.join(""));
	}

	#complete(docNonce: string, id: string, json: string): void {
		let parsed: unknown;
		try {
			parsed = JSON.parse(json);
		} catch {
			this.#sendError(docNonce, id, "invalid chunk payload");
			return;
		}
		if (
			!isRecord(parsed) ||
			typeof parsed.op !== "string" ||
			!REQUEST_OPS.has(parsed.op) ||
			!isRecord(parsed.payload)
		) {
			this.#sendError(docNonce, id, "invalid chunk payload");
			return;
		}
		void this.#dispatch(docNonce, id, parsed.op, parsed.payload);
	}

	async #dispatch(docNonce: string, id: string, op: string, payload: Record<string, unknown>): Promise<void> {
		const backend = await this.#backend();
		if (backend === undefined) {
			this.#sendError(docNonce, id, "cache backend unavailable");
			return;
		}
		try {
			const result = await dispatchOp(backend, this.#hubId, op, payload);
			this.#send(docNonce, id, { ok: true, result });
		} catch (error) {
			this.#sendError(docNonce, id, messageOf(error));
		}
	}

	async #backend(): Promise<HubTranscriptCacheBackend | undefined> {
		if (this.#backendValue !== undefined) return this.#backendValue;
		if (typeof this.#source !== "function") {
			this.#backendValue = this.#source;
			return this.#source;
		}
		this.#backendPromise ??= this.#source();
		const value = await this.#backendPromise;
		if (value === undefined) {
			this.#backendPromise = undefined;
			return undefined;
		}
		this.#backendValue = value;
		return value;
	}

	#send(docNonce: string, id: string, envelope: ReplyEnvelope): void {
		if (this.#disposed) return;
		const single = { type: "transcriptCacheRes", docNonce, id, ...envelope };
		if (utf8Length(JSON.stringify(single)) <= this.#maxChunkBytes) {
			this.#postMessage(single);
			return;
		}
		const json = JSON.stringify({ ...envelope });
		const frames = chunkFrames(json, this.#maxChunkBytes, (data, index, total) => ({
			type: "transcriptCacheChunk",
			docNonce,
			id,
			index,
			total,
			data,
		}));
		for (const frame of frames) {
			this.#postMessage(frame);
		}
	}

	#sendError(docNonce: string, id: string, message: string): void {
		this.#send(docNonce, id, { ok: false, error: message, storageFailure: true });
	}

	#sweepExpired(now: number): void {
		for (const [key, buffer] of [...this.#chunks]) {
			if (buffer.expiresAt <= now) this.#drop(key);
		}
	}

	#oldest(exceptKey: string | undefined): string | undefined {
		let oldestKey: string | undefined;
		let oldestTouched = Number.POSITIVE_INFINITY;
		for (const [key, buffer] of this.#chunks) {
			if (key === exceptKey) continue;
			if (buffer.touched < oldestTouched) {
				oldestTouched = buffer.touched;
				oldestKey = key;
			}
		}
		return oldestKey;
	}

	#makeRoom(bytes: number, now: number, exceptKey?: string): boolean {
		this.#sweepExpired(now);
		while (this.#pendingBytes + bytes > this.#maxPendingChunkBytes) {
			const victim = this.#oldest(exceptKey);
			if (victim === undefined) return false;
			this.#drop(victim);
		}
		return true;
	}

	#drop(key: string): void {
		const buffer = this.#chunks.get(key);
		if (buffer === undefined) return;
		this.#chunks.delete(key);
		this.#pendingBytes = Math.max(0, this.#pendingBytes - buffer.bytes);
	}
}

export function createTranscriptCacheBridge(options: TranscriptCacheBridgeOptions): TranscriptCacheBridge {
	return new Bridge(options);
}

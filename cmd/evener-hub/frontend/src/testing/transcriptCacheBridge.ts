// The host half of the `EvenerSQLiteCache/1` protocol, as installed iPhone
// builds that wrap this web app speak it. Tests drive the web half
// (stores/iosSQLiteTranscriptCache.ts) through it; no page bundles it.
import {
  type CachedItemBody,
  type CachedSessionOutline,
  type CacheFence,
  type CacheWriteOutcome,
  chunkFrames,
  chunkKey,
  isRecord,
  type OutlineCacheWrite,
  TRANSCRIPT_CACHE_MAX_CHUNK_BYTES,
  utf8Length,
} from "@evener/appwire-client";

/** How long a partial inbound chunk buffer survives without a new chunk. */
export const TRANSCRIPT_CACHE_CHUNK_TTL_MS = 30_000;
/** The most partial inbound request bytes the bridge buffers at once. */
export const TRANSCRIPT_CACHE_MAX_PENDING_CHUNK_BYTES = 8 * 1024 * 1024;

/** A protocol sanity bound on the frames one request may use. */
const MAX_CHUNKS_PER_REQUEST = 8_192;

/**
 * The native SQLite store behind the bridge. Every operation takes the trusted
 * hub id first: the bridge binds it from the native profile, never from the
 * request payload.
 */
export interface HubTranscriptCacheBackend {
  readFence(hubId: string, refs: readonly string[]): Promise<CacheFence>;
  getSessionByRef(hubId: string, ref: string): Promise<{ fence: CacheFence; session?: CachedSessionOutline }>;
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

export interface TranscriptCacheBridgeOptions {
  /** The trusted native hub id every backend call is bound to. */
  hubId: string;
  backend: HubTranscriptCacheBackend;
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

interface InboundChunks {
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
    case "putOutline":
      if (!isRecord(payload.write)) throw new Error("invalid write");
      return backend.putOutline(hubId, payload.write as unknown as OutlineCacheWrite);
    case "getBodies":
      return backend.getBodies(hubId, requiredString(payload.cacheKey, "cacheKey"), stringArray(payload.keys));
    case "putBodies":
      return backend.putBodies(
        hubId,
        requiredString(payload.cacheKey, "cacheKey"),
        bodyArray(payload.bodies),
        requiredFence(payload.fence),
        stringArray(payload.requestedRefs),
      );
    case "deleteSessionsByRefs":
      return backend.deleteSessionsByRefs(hubId, stringArray(payload.refs));
    case "clear":
      return backend.clear(hubId);
    case "count":
      return backend.count(hubId);
    default:
      throw new Error("unknown operation");
  }
}

class Bridge implements TranscriptCacheBridge {
  readonly #hubId: string;
  readonly #backend: HubTranscriptCacheBackend;
  readonly #postMessage: (message: Record<string, unknown>) => void;
  readonly #maxChunkBytes: number;
  readonly #chunkTtlMs: number;
  readonly #maxPendingChunkBytes: number;
  readonly #now: () => number;
  readonly #chunks = new Map<string, InboundChunks>();
  #pendingBytes = 0;
  #disposed = false;

  constructor(options: TranscriptCacheBridgeOptions) {
    this.#hubId = options.hubId;
    this.#backend = options.backend;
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
    if (typeof op !== "string") {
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
    if (!isRecord(parsed) || typeof parsed.op !== "string" || !isRecord(parsed.payload)) {
      this.#sendError(docNonce, id, "invalid chunk payload");
      return;
    }
    void this.#dispatch(docNonce, id, parsed.op, parsed.payload);
  }

  async #dispatch(docNonce: string, id: string, op: string, payload: Record<string, unknown>): Promise<void> {
    try {
      const result = await dispatchOp(this.#backend, this.#hubId, op, payload);
      this.#send(docNonce, id, { ok: true, result });
    } catch (error) {
      this.#sendError(docNonce, id, messageOf(error));
    }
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
    this.#send(docNonce, id, { ok: false, error: message });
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

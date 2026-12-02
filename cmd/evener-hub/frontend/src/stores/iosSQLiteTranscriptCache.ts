import type {
  CachedItemBody,
  CachedSessionOutline,
  CacheFence,
  CacheWriteOutcome,
  OutlineCacheWrite,
} from "@evener/appwire-client";
import { iPhoneCommand, iPhoneHost } from "../shell/iPhoneHost";
import { createSecureUUID } from "./secureUUID";
import type { TranscriptCachePort } from "./transcriptCachePort";

/** The bridge reply deadline before a cache request becomes a miss. */
export const IOS_SQLITE_TRANSCRIPT_CACHE_TIMEOUT_MS = 5_000;
/** The largest UTF-8 byte length a single bridge frame may have. */
export const IOS_SQLITE_TRANSCRIPT_CACHE_MAX_CHUNK_BYTES = 256 * 1024;

export interface IOSQLiteTranscriptCachePortOptions {
  timeoutMs?: number;
  maxChunkBytes?: number;
  /** Test seam: the document nonce generator. Defaults to `createSecureUUID`. */
  createDocNonce?: () => string;
  /** Test seam: the request id generator. Defaults to `createSecureUUID`. */
  createRequestId?: () => string;
  /** Test seam: the native post function. Defaults to the iPhone host channel. */
  postMessage?: (json: string) => void;
}

type FailureKind = "timeout" | "storage" | "restored" | "closed";

class CacheBridgeFailure extends Error {
  readonly kind: FailureKind;

  constructor(message: string, kind: FailureKind) {
    super(message);
    this.kind = kind;
  }
}

interface PendingRequest {
  readonly docNonce: string;
  readonly timer: ReturnType<typeof setTimeout>;
  resolve(value: unknown): void;
  reject(reason: unknown): void;
}

interface ResponseChunks {
  readonly total: number;
  readonly data: Map<number, string>;
}

const WRITE_OUTCOMES: ReadonlySet<string> = new Set<CacheWriteOutcome>([
  "applied",
  "ignored",
  "stale-fence",
  "source-authority",
  "incarnation-mismatch",
  "predecessor-gap",
  "prepend-position",
  "page-authority",
  "session-missing",
  "invalid",
  "skipped",
]);

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function fenceFor(refs: readonly string[]): CacheFence {
  return { clearEpoch: 0, refGenerations: Object.fromEntries(refs.map((ref) => [ref, 0])) };
}

function isFence(value: unknown): value is CacheFence {
  if (!isRecord(value) || typeof value.clearEpoch !== "number" || !isRecord(value.refGenerations)) return false;
  return Object.values(value.refGenerations).every((generation) => typeof generation === "number");
}

function isSessionResult(value: unknown): value is { fence: CacheFence; session?: CachedSessionOutline } {
  if (!isRecord(value) || !isFence(value.fence)) return false;
  return value.session === undefined || (isRecord(value.session) && isRecord(value.session.meta));
}

function isWriteOutcome(value: unknown): value is CacheWriteOutcome {
  return typeof value === "string" && WRITE_OUTCOMES.has(value);
}

function isWriteResult(value: unknown): value is { outcome: CacheWriteOutcome } {
  return isRecord(value) && isWriteOutcome(value.outcome);
}

function isBodiesResult(value: unknown): value is { bodies: Array<[string, CachedItemBody]> } {
  if (!isRecord(value) || !Array.isArray(value.bodies)) return false;
  return value.bodies.every((entry) => Array.isArray(entry) && entry.length === 2 && typeof entry[0] === "string");
}

function isDeleteResult(value: unknown): value is { ok: boolean } {
  return isRecord(value) && typeof value.ok === "boolean";
}

function isClearResult(value: unknown): value is { committed: boolean; epoch: number } {
  return isRecord(value) && typeof value.committed === "boolean" && typeof value.epoch === "number";
}

function isCountResult(value: unknown): value is { count: number | null } {
  return isRecord(value) && (value.count === null || typeof value.count === "number");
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

/**
 * The durable iOS SQLite cache behind `HubWebView`. Every request is bound to
 * the native hub profile, so the web hub scope argument is deliberately not
 * sent. A failed fence read, body read, or write degrades to a clean miss so
 * the live transcript stays readable. A session lookup rejects at the 5 s
 * deadline so the open path falls back to live hydration after one wait
 * instead of spending a second deadline; a bfcache restore rotates the
 * document nonce and rejects whatever was still in flight.
 */
export class IOSQLiteTranscriptCachePort implements TranscriptCachePort {
  readonly kind = "ios-sqlite" as const;
  readonly #timeoutMs: number;
  readonly #maxChunkBytes: number;
  readonly #createDocNonce: () => string;
  readonly #createRequestId: () => string;
  readonly #postJson: ((json: string) => void) | undefined;
  readonly #window: Window | undefined;
  readonly #listeners = new Set<() => void>();
  readonly #pending = new Map<string, PendingRequest>();
  readonly #chunks = new Map<string, ResponseChunks>();
  #docNonce: string | undefined;
  #closed = false;

  constructor(options: IOSQLiteTranscriptCachePortOptions = {}) {
    this.#timeoutMs = options.timeoutMs ?? IOS_SQLITE_TRANSCRIPT_CACHE_TIMEOUT_MS;
    this.#maxChunkBytes = options.maxChunkBytes ?? IOS_SQLITE_TRANSCRIPT_CACHE_MAX_CHUNK_BYTES;
    this.#createDocNonce = options.createDocNonce ?? createSecureUUID;
    this.#createRequestId = options.createRequestId ?? createSecureUUID;
    this.#postJson = options.postMessage;
    this.#window = typeof window === "undefined" ? undefined : window;
    this.#window?.addEventListener("message", this.#receive);
    this.#window?.addEventListener("pageshow", this.#pageShow);
  }

  readonly #receive = (event: MessageEvent): void => {
    if (this.#closed) return;
    const command = iPhoneCommand(event);
    if (command === null) return;
    const data = command as unknown as Record<string, unknown>;
    const type = data.type;
    if (type !== "transcriptCacheRes" && type !== "transcriptCacheChunk") return;
    const docNonce = data.docNonce;
    const id = data.id;
    if (typeof docNonce !== "string" || docNonce === "" || typeof id !== "string" || id === "") return;
    if (this.#docNonce === undefined || docNonce !== this.#docNonce) return;
    const pending = this.#pending.get(id);
    if (pending === undefined || pending.docNonce !== docNonce) return;
    if (type === "transcriptCacheRes") this.#settle(pending, id, data);
    else this.#acceptChunk(pending, id, data, docNonce);
  };

  readonly #pageShow = (event: Event): void => {
    if (this.#closed || (event as PageTransitionEvent).persisted !== true) return;
    this.#docNonce = this.#createDocNonce();
    this.#chunks.clear();
    this.#rejectAll("transcript cache document restored", "restored");
  };

  #settle(pending: PendingRequest, id: string, data: Record<string, unknown>): void {
    this.#pending.delete(id);
    clearTimeout(pending.timer);
    if (data.ok !== true) {
      const message =
        typeof data.error === "string" && data.error !== "" ? data.error : "transcript cache request refused";
      pending.reject(new CacheBridgeFailure(message, "storage"));
      return;
    }
    pending.resolve(data.result);
  }

  #acceptChunk(pending: PendingRequest, id: string, data: Record<string, unknown>, docNonce: string): void {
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
      this.#fail(pending, id, docNonce, "invalid transcript cache response chunk");
      return;
    }
    const key = chunkKey(docNonce, id);
    let chunks = this.#chunks.get(key);
    if (chunks !== undefined && chunks.total !== total) {
      this.#fail(pending, id, docNonce, "transcript cache response chunk total mismatch");
      return;
    }
    if (chunks === undefined) {
      chunks = { total, data: new Map() };
      this.#chunks.set(key, chunks);
    }
    chunks.data.set(index, part);
    if (chunks.data.size < total) return;
    const ordered: string[] = [];
    for (let position = 0; position < total; position += 1) {
      const piece = chunks.data.get(position);
      if (piece === undefined) return;
      ordered.push(piece);
    }
    this.#chunks.delete(key);
    let parsed: unknown;
    try {
      parsed = JSON.parse(ordered.join(""));
    } catch {
      this.#fail(pending, id, docNonce, "invalid transcript cache response payload");
      return;
    }
    if (!isRecord(parsed)) {
      this.#fail(pending, id, docNonce, "invalid transcript cache response payload");
      return;
    }
    this.#settle(pending, id, parsed);
  }

  #fail(pending: PendingRequest, id: string, docNonce: string, message: string): void {
    this.#chunks.delete(chunkKey(docNonce, id));
    if (this.#pending.get(id) !== pending) return;
    this.#pending.delete(id);
    clearTimeout(pending.timer);
    pending.reject(new CacheBridgeFailure(message, "storage"));
  }

  #rejectAll(message: string, kind: FailureKind): void {
    for (const pending of [...this.#pending.values()]) {
      clearTimeout(pending.timer);
      pending.reject(new CacheBridgeFailure(message, kind));
    }
    this.#pending.clear();
  }

  #request(op: string, payload: Record<string, unknown>): Promise<unknown> {
    if (this.#closed) {
      return Promise.reject(new CacheBridgeFailure("transcript cache port closed", "closed"));
    }
    if (this.#docNonce === undefined) this.#docNonce = this.#createDocNonce();
    const docNonce = this.#docNonce;
    const id = this.#createRequestId();
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => {
        const pending = this.#pending.get(id);
        if (pending === undefined) return;
        this.#pending.delete(id);
        this.#chunks.delete(chunkKey(pending.docNonce, id));
        reject(new CacheBridgeFailure("transcript cache bridge timed out", "timeout"));
      }, this.#timeoutMs);
      const pending: PendingRequest = { docNonce, timer, resolve, reject };
      this.#pending.set(id, pending);
      try {
        this.#sendRequest(docNonce, id, op, payload);
      } catch (error) {
        if (this.#pending.get(id) === pending) this.#pending.delete(id);
        clearTimeout(timer);
        reject(
          new CacheBridgeFailure(
            error instanceof Error ? error.message : "transcript cache bridge unavailable",
            "storage",
          ),
        );
      }
    });
  }

  #sendRequest(docNonce: string, id: string, op: string, payload: Record<string, unknown>): void {
    const single = JSON.stringify({ type: "transcriptCacheReq", docNonce, id, op, payload });
    if (utf8Length(single) <= this.#maxChunkBytes) {
      this.#post(single);
      return;
    }
    const json = JSON.stringify({ op, payload });
    const frames = chunkFrames(json, this.#maxChunkBytes, (data, index, total) => ({
      type: "transcriptCacheReqChunk",
      docNonce,
      id,
      index,
      total,
      data,
    }));
    for (const frame of frames) {
      this.#post(JSON.stringify(frame));
    }
  }

  #post(json: string): void {
    if (this.#postJson !== undefined) {
      this.#postJson(json);
      return;
    }
    const host = iPhoneHost();
    if (host === undefined) throw new Error("no iPhone host");
    host.postMessage(json);
  }

  async #attempt<T>(
    op: string,
    payload: Record<string, unknown>,
    fallback: () => T,
    valid: (value: unknown) => value is T,
  ): Promise<T> {
    let value: unknown;
    try {
      value = await this.#request(op, payload);
    } catch (error) {
      if (error instanceof CacheBridgeFailure && (error.kind === "timeout" || error.kind === "storage")) {
        return fallback();
      }
      throw error;
    }
    return valid(value) ? value : fallback();
  }

  async readFence(_hubScope: string, refs: readonly string[]): Promise<CacheFence> {
    return this.#attempt<CacheFence>("readFence", { refs: [...refs] }, () => fenceFor(refs), isFence);
  }

  async getSessionByRef(
    _hubScope: string,
    ref: string,
  ): Promise<{ fence: CacheFence; session?: CachedSessionOutline }> {
    const result = await this.#request("getSessionByRef", { ref });
    if (!isSessionResult(result)) {
      throw new CacheBridgeFailure("invalid transcript cache response", "storage");
    }
    return result;
  }

  async getSession(
    _hubScope: string,
    cacheKey: string,
  ): Promise<{ fence: CacheFence; session?: CachedSessionOutline }> {
    return this.#attempt<{ fence: CacheFence; session?: CachedSessionOutline }>(
      "getSession",
      { cacheKey },
      () => ({ fence: fenceFor([]) }),
      isSessionResult,
    );
  }

  async putOutline(write: OutlineCacheWrite): Promise<CacheWriteOutcome> {
    const result = await this.#attempt<{ outcome: CacheWriteOutcome }>(
      "putOutline",
      { write },
      () => ({ outcome: "skipped" }),
      isWriteResult,
    );
    if (result.outcome === "applied") this.#notify();
    return result.outcome;
  }

  async getBodies(_hubScope: string, cacheKey: string, keys: readonly string[]): Promise<Map<string, CachedItemBody>> {
    const result = await this.#attempt<{ bodies: Array<[string, CachedItemBody]> }>(
      "getBodies",
      { cacheKey, keys: [...keys] },
      () => ({ bodies: [] }),
      isBodiesResult,
    );
    return new Map(result.bodies);
  }

  async putBodies(
    _hubScope: string,
    cacheKey: string,
    bodies: readonly CachedItemBody[],
    fence: CacheFence,
    requestedRefs: readonly string[],
  ): Promise<CacheWriteOutcome> {
    const result = await this.#attempt<{ outcome: CacheWriteOutcome }>(
      "putBodies",
      { cacheKey, bodies: [...bodies], fence, requestedRefs: [...requestedRefs] },
      () => ({ outcome: "skipped" }),
      isWriteResult,
    );
    if (result.outcome === "applied") this.#notify();
    return result.outcome;
  }

  async deleteSessionsByRefs(_hubScope: string, refs: readonly string[]): Promise<void> {
    const result = await this.#attempt<{ ok: boolean }>(
      "deleteSessionsByRefs",
      { refs: [...refs] },
      () => ({ ok: false }),
      isDeleteResult,
    );
    if (result.ok) this.#notify();
  }

  async clear(_hubScope: string): Promise<{ committed: boolean; epoch: number }> {
    const result = await this.#attempt<{ committed: boolean; epoch: number }>(
      "clear",
      {},
      () => ({ committed: false, epoch: 0 }),
      isClearResult,
    );
    if (result.committed) this.#notify();
    return result;
  }

  async count(_hubScope: string): Promise<number | undefined> {
    const result = await this.#attempt<{ count: number | null }>("count", {}, () => ({ count: null }), isCountResult);
    return result.count ?? undefined;
  }

  subscribeWrites(listener: () => void): () => void {
    this.#listeners.add(listener);
    return () => {
      this.#listeners.delete(listener);
    };
  }

  close(): void {
    if (this.#closed) return;
    this.#closed = true;
    this.#window?.removeEventListener("message", this.#receive);
    this.#window?.removeEventListener("pageshow", this.#pageShow);
    this.#chunks.clear();
    this.#listeners.clear();
    this.#rejectAll("transcript cache port closed", "closed");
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
}

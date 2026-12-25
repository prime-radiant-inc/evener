// BodyHydrator owns the in-memory item bodies an outline transcript leaves
// behind. Outline rows carry identity plus collapsed-row metadata; a body is
// only fetched when a reader asks for one - a disclosure opening, a Find hit,
// a live write, or a row inside the viewport window that has no disclosure to
// open. It never writes into the thread model: callers layer resident bodies
// over outline items at render/projection time.
//
// The wire transcript stays authoritative and every cache operation is
// opportunistic. A cache read may save a network fetch; a cache write may
// avoid the next one; neither can fail hydration.
import type {
  AppwireClientLike,
  CachedItemBody,
  CacheWriteOutcome,
  ItemModel,
  ThreadHistoryItemsFetchResponse,
  ThreadItemOutlineMeta,
  ThreadItemPosition,
  TurnModel,
} from "@evener/appwire-client";
import {
  backgroundReceiptOf,
  copyItemTextPresence,
  htmlDisplayID,
  itemIsIdentityOnly,
  liveCodeCallRaw,
  markItemIdentityOnly,
  memoryFileTarget,
  noteLeft,
  OUTLINE_COMMAND_OUTPUT_LIMIT,
  parseArgs,
  shellCommand,
  skillDocPath,
  skillName,
  taskMutationSummary,
  toolFamily,
  wireItemToModel,
} from "@evener/appwire-client";
import { lastMeaningfulThoughtLine, plainThoughtLine } from "../panes/session/transcript/messages/reasoningFormat";
import type { EntryWriteAdmission } from "./entryWriteAdmission";
import { positionKey, type TranscriptCachePort } from "./transcriptCachePort";

/** RAM cap: hydrated bodies resident per session. */
export const BODY_HYDRATOR_MAX_ITEMS = 200;
/** RAM cap: encoded bytes resident per session. */
export const BODY_HYDRATOR_MAX_BYTES = 16 * 1024 * 1024;
/** A request waits this long so nearby requests share one RPC. */
export const BODY_HYDRATOR_BATCH_MS = 16;
/** The hub accepts at most this many positions in one bounded read. */
export const BODY_HYDRATOR_MAX_BATCH = 64;
export const BODY_HYDRATOR_MAX_CONCURRENT = 2;
/** Body reads in flight per connection, across sessions. The hub runs at most
 * 16 slow reads at a time on one connection (slowReadDispatchCap in
 * internal/appserver/config.go); half stay free for thread and activity reads. */
export const BODY_HYDRATOR_MAX_PER_CONNECTION = 8;
/** An open row's failed read repeats after this pause, doubling up to the cap. */
export const BODY_HYDRATOR_RETRY_MS = 1_000;
export const BODY_HYDRATOR_RETRY_MAX_MS = 30_000;

const STORAGE_STALL_MS = 2_000;
const PREVIEW_LIMIT = 512;
const MESSAGE_INLINE_LIMIT = 16 << 10;
const SYSTEM_INLINE_LIMIT = 2 << 10;
const COMMAND_ARGS_LIMIT = 2 << 10;
const ASK_USER_ARGS_LIMIT = 16 << 10;
const COMMAND_OUTPUT_LIMIT = OUTLINE_COMMAND_OUTPUT_LIMIT;
const COMMAND_RAW_LIMIT = 2 << 10;
const REASONING_INLINE_LIMIT = 512;
const FIRST_LINE_LIMIT = 256;
const THOUGHT_PREVIEW_LIMIT = 120;
const SUMMARY_TARGET_LIMIT = 120;
const TASK_SUMMARY_LIMIT = 160;
// The classifier fields a stripped systemMessage raw must keep so clients can
// still tell what kind of event it was.
const ESSENTIAL_RAW_FIELDS = ["warning", "compaction", "pluginLoaded", "approvalDecision", "roundTimings"] as const;
const NOTIFICATION_BODY =
  /<(?:job|delegate|watch|watch-send)-notification\s+[^>]*>.*?<\/(?:job|delegate|watch|watch-send)-notification>/gs;
const LEGACY_EXIT_FOOTER = /\[exit (-?\d+)(?:[^\]\n]*)\]\s*$/;

export type BodyHydrationPriority = "visible" | "disclosure" | "overscan";
export type BodyPinCategory = "disclosure" | "find" | "liveWrite";

export interface BodyHydrationRequest {
  position: ThreadItemPosition;
  transcriptKey?: string;
  version?: number;
}

interface PendingBodyRequest {
  position: ThreadItemPosition;
  transcriptKey?: string;
  /** The item version this request must satisfy; older cached bodies miss. */
  version?: number;
  priority: BodyHydrationPriority;
  sequence: number;
  /** Earliest performance.now() at which a deferred position may be asked for. */
  notBefore: number;
  /** Reads that failed since the row opened or the connection came back. */
  failures: number;
  /** Only an open disclosure wants this body, so closing it ends the request. */
  openRow: boolean;
  waiters: Array<(body: ItemModel | undefined) => void>;
}

interface ResidentBody {
  item: ItemModel;
  bytes: number;
  token: number;
  layers?: WeakMap<ItemModel, ItemModel>;
}

interface BodyLayerDependency {
  transcriptKey: string;
  token: number | undefined;
}

interface TurnLayer {
  layered: WeakRef<TurnModel>;
  revision: number;
  bodies: readonly (BodyLayerDependency | undefined)[];
}

interface ListLayer {
  layered: WeakRef<TurnModel[]>;
  revision: number;
  turns: readonly TurnLayer[];
}

interface LayeredTurn {
  layer: TurnLayer;
  layered: TurnModel;
}

type BodyClient = Pick<AppwireClientLike, "threadHistoryItemsFetch"> & Partial<Pick<AppwireClientLike, "onReady">>;

interface ConnectionReads {
  inFlight: number;
  /** Hydrators with a ready batch and no room on the connection. */
  waiting: Set<BodyHydrator>;
}

export interface BodyHydratorOptions {
  client?: BodyClient;
  incarnation: string;
  threadId?: string;
  ref?: string;
  port?: TranscriptCachePort;
  hubScope?: string;
  cacheKey?: string;
  requestedRefs?: readonly string[];
  admission?: EntryWriteAdmission;
  admissionOwner?: object;
  maxItems?: number;
  maxBytes?: number;
  batchMs?: number;
  maxBatch?: number;
  maxConcurrent?: number;
  storageStallMs?: number;
  now?: () => number;
}

const PRIORITY_RANK: Record<BodyHydrationPriority, number> = {
  visible: 0,
  disclosure: 0,
  overscan: 1,
};

const encoder = new TextEncoder();
const STALLED = Symbol("stalled");

function byteLength(text: string): number {
  return encoder.encode(text).byteLength;
}

/** Truncates at a UTF-8 boundary, matching the producer's own preview rule. */
function truncateUTF8(text: string, limit: number): string {
  if (byteLength(text) <= limit) return text;
  let used = 0;
  let out = "";
  for (const rune of text) {
    const size = byteLength(rune);
    if (used + size > limit) break;
    used += size;
    out += rune;
  }
  return out;
}

function firstSubstantiveLine(text: string): string {
  for (const raw of text.split("\n")) {
    const line = raw.trim();
    if (line === "" || line.startsWith("#")) continue;
    const plain = plainThoughtLine(line);
    if (plain === "") continue;
    return truncateUTF8(plain, FIRST_LINE_LIMIT);
  }
  return "";
}

function jsonByteLength(value: unknown): number {
  if (value === undefined) return 0;
  try {
    return byteLength(JSON.stringify(value));
  } catch {
    return 0;
  }
}

function parseJSON(value: string | undefined): Record<string, unknown> | undefined {
  if (value === undefined || value === "") return undefined;
  try {
    const parsed: unknown = JSON.parse(value);
    return typeof parsed === "object" && parsed !== null && !Array.isArray(parsed)
      ? (parsed as Record<string, unknown>)
      : undefined;
  } catch {
    return undefined;
  }
}

function stringField(object: Record<string, unknown>, key: string): string | undefined {
  const value = object[key];
  return typeof value === "string" && value !== "" ? value : undefined;
}

// essentialRaw keeps the classifier subfields clients still need after an
// oversized systemMessage raw is cleared, mirroring the Go producer.
function essentialRaw(raw: unknown): Record<string, unknown> | undefined {
  const object =
    typeof raw === "object" && raw !== null && !Array.isArray(raw) ? (raw as Record<string, unknown>) : undefined;
  if (object === undefined) return undefined;
  const memoryContext = object.memoryContext;
  if (memoryContext !== undefined && memoryContext !== null) {
    if (typeof memoryContext !== "object" || Array.isArray(memoryContext)) return undefined;
    const source = memoryContext as Record<string, unknown>;
    const essential = {
      memoryContext: {
        scope: typeof source.scope === "string" ? source.scope : "",
        state: typeof source.state === "string" ? source.state : "",
        truncated: source.truncated === true,
        content: "",
      },
    };
    if (jsonByteLength(essential) <= SYSTEM_INLINE_LIMIT) return essential;
  }
  for (const key of ESSENTIAL_RAW_FIELDS) {
    const value = object[key];
    if (value === undefined || value === null) continue;
    const essential = { [key]: value };
    if (jsonByteLength(essential) <= SYSTEM_INLINE_LIMIT) return essential;
  }
  return undefined;
}

function legacyExitCode(output: string | undefined): number | undefined {
  const text = (output ?? "").trim();
  const line = text.slice(text.lastIndexOf("\n") + 1);
  const match = LEGACY_EXIT_FOOTER.exec(line);
  if (match === null) return undefined;
  const code = Number.parseInt(match[1] ?? "", 10);
  return Number.isNaN(code) ? undefined : code;
}

function outlineDelegate(output: string | undefined): ThreadItemOutlineMeta["delegate"] {
  const parsed = parseJSON(output);
  const delegateId = parsed === undefined ? undefined : stringField(parsed, "delegate_id");
  if (parsed === undefined || delegateId === undefined) return undefined;
  return {
    delegateId,
    transcriptRef: stringField(parsed, "transcript_ref"),
    status: stringField(parsed, "status"),
    reason: stringField(parsed, "reason"),
    error: stringField(parsed, "error"),
    exhaustionBudget: stringField(parsed, "exhaustion_budget"),
    exhaustionLimit: typeof parsed.exhaustion_limit === "number" ? parsed.exhaustion_limit : undefined,
    action: stringField(parsed, "action"),
    runningInBackground: parsed.running_in_background === true,
  };
}

export function hasCompleteBody(item: ItemModel): boolean {
  return item.bodyOmitted !== true && !itemIsIdentityOnly(item);
}

/**
 * Applies the wire's display thresholds or omits tool payloads for storage.
 * The result is a shallow copy; nested values are replaced rather than
 * mutated, so a caller can keep rendering the full item.
 */
export function normalizeItemToOutline(item: ItemModel, toolDetail: "inline" | "on-demand" = "inline"): ItemModel {
  // The clone must keep the omitted-text and identity-only markers: without
  // them a bodyless background item would read as an authoritative empty
  // settle and block the page that later brings its text. The markers are
  // non-enumerable, so the spread alone drops both.
  const outline: ItemModel = copyItemTextPresence(item, { ...item });
  if (itemIsIdentityOnly(item)) markItemIdentityOnly(outline);
  const meta: ThreadItemOutlineMeta = { ...(item.outlineMeta ?? {}) };
  let metaChanged = false;
  const textBytes = byteLength(item.text);

  switch (item.type) {
    case "agentMessage":
    case "userMessage": {
      if (textBytes > MESSAGE_INLINE_LIMIT) {
        if (
          item.type === "agentMessage" &&
          (meta.firstSubstantiveLine === undefined || meta.firstSubstantiveLine === "")
        ) {
          meta.firstSubstantiveLine = firstSubstantiveLine(item.text);
          metaChanged = true;
        }
        outline.text = truncateUTF8(item.text, PREVIEW_LIMIT);
        outline.bodyOmitted = true;
        outline.bodyBytes = textBytes;
      }
      break;
    }
    case "steering": {
      if (textBytes > MESSAGE_INLINE_LIMIT) {
        // Go clears header-carrying steering bodies outright; otherwise it
        // strips the notification blocks before keeping a preview.
        outline.text =
          (meta.notificationHeaders?.length ?? 0) > 0
            ? ""
            : truncateUTF8(item.text.replace(NOTIFICATION_BODY, "").trim(), PREVIEW_LIMIT);
        outline.bodyOmitted = true;
        outline.bodyBytes = textBytes;
      }
      break;
    }
    case "systemMessage": {
      const rawBytes = jsonByteLength(item.raw);
      let stripped = false;
      if (textBytes > SYSTEM_INLINE_LIMIT) {
        outline.text = SCAFFOLD_EVENT_KINDS.has(item.eventKind ?? "") ? "" : truncateUTF8(item.text, PREVIEW_LIMIT);
        stripped = true;
      }
      if (rawBytes > SYSTEM_INLINE_LIMIT) {
        outline.raw = essentialRaw(item.raw);
        stripped = true;
      }
      if (stripped) {
        outline.bodyOmitted = true;
        outline.bodyBytes = Math.max(textBytes, rawBytes);
      }
      break;
    }
    case "commandExecution": {
      const display = htmlDisplayID(item);
      const isShell = toolFamily(item.toolName ?? "") === "shell";
      const argsBytes = byteLength(item.argumentsJSON ?? "");
      const outputBytes = byteLength(item.output ?? "");
      const rawBytes = jsonByteLength(item.raw);
      const argsLimit = item.toolName === "ask_user" ? ASK_USER_ARGS_LIMIT : COMMAND_ARGS_LIMIT;
      if (item.exitCode === undefined && item.toolName === "shell") {
        const promoted = legacyExitCode(item.output);
        if (promoted !== undefined) outline.exitCode = promoted;
      }
      // The task summary reads the request and the task rows; earn it in the
      // pass that strips either input from a complete body, unless a slim row
      // already earned one. A row already marked body-omitted is missing part
      // of that body, so its remaining input cannot re-derive the summary.
      const taskSummarySource =
        item.toolName === "task_list" &&
        item.bodyOmitted !== true &&
        (argsBytes > (toolDetail === "on-demand" ? 0 : argsLimit) ||
          rawBytes > (toolDetail === "on-demand" ? 0 : COMMAND_RAW_LIMIT)) &&
        (meta.summaryDetail === undefined || (argsBytes > 0 && item.raw !== undefined));
      if (taskSummarySource) {
        meta.summaryDetail = truncateUTF8(taskMutationSummary(item, "statusless"), TASK_SUMMARY_LIMIT);
        metaChanged = true;
      }
      let stripped = false;
      if (argsBytes > (toolDetail === "on-demand" ? 0 : argsLimit)) {
        // A legacy outline's tool-name fallback is not the value the row names.
        const targetMissing = !meta.summaryTarget;
        const placeholderTarget = meta.summaryTarget === item.toolName;
        if (targetMissing && isShell) {
          const line = shellCommand(parseArgs(item.argumentsJSON)).split("\n", 1)[0] ?? "";
          meta.summaryTarget = truncateUTF8(line.trim(), SUMMARY_TARGET_LIMIT);
          metaChanged = true;
        } else if ((targetMissing || placeholderTarget) && item.toolName === "use_skill") {
          const name = skillName(item);
          const doc = skillDocPath(item);
          if (name !== "") meta.summaryTarget = truncateUTF8(name, SUMMARY_TARGET_LIMIT);
          if (doc !== "") meta.summaryDetail = truncateUTF8(doc, SUMMARY_TARGET_LIMIT);
          if (name !== "" || doc !== "") metaChanged = true;
        } else if ((targetMissing || placeholderTarget) && item.toolName === "memory_read") {
          const target = memoryFileTarget(parseArgs(item.argumentsJSON));
          if (target !== undefined) {
            meta.summaryTarget = truncateUTF8(target, SUMMARY_TARGET_LIMIT);
            metaChanged = true;
          }
        }
        outline.argumentsJSON = "";
        stripped = true;
      }
      if (outputBytes > (toolDetail === "on-demand" ? 0 : COMMAND_OUTPUT_LIMIT)) {
        outline.output = isShell ? (backgroundReceiptOf(item.output) ?? "") : "";
        stripped = true;
      }
      if (rawBytes > (toolDetail === "on-demand" && !display ? 0 : COMMAND_RAW_LIMIT)) {
        // The row's words tell a cleared note from a written one by the stored
        // empty note, so that marker stays with the row.
        const clearedNote = item.toolName === "notes_agent_set" && noteLeft(item)?.trim() === "";
        outline.raw = display ? { version: 1, display_id: display } : clearedNote ? { agentNote: "" } : undefined;
        stripped = true;
      }
      // A pruned skeleton reaches this function with its body already gone;
      // re-normalizing it must not turn that absence into an authoritative
      // inline body.
      outline.bodyOmitted = stripped || item.bodyOmitted === true;
      if (stripped) outline.bodyBytes = Math.max(item.bodyBytes ?? 0, argsBytes, outputBytes, rawBytes);
      outline.argumentsJSON = outline.argumentsJSON ?? "";
      // The hub owns outlineMeta. Only a live row that has not been through
      // the Go stripper needs the delegate fallback from its own output.
      const delegate = meta.delegate ?? outlineDelegate(item.output);
      if (delegate !== undefined && meta.delegate === undefined) {
        meta.delegate = delegate;
        metaChanged = true;
      }
      break;
    }
    case "reasoning": {
      if (textBytes > REASONING_INLINE_LIMIT) {
        if (meta.thoughtCharCount === undefined || meta.thoughtCharCount === 0) {
          meta.thoughtCharCount = Array.from(item.text).length;
          metaChanged = true;
        }
        if (meta.thoughtPreview === undefined || meta.thoughtPreview === "") {
          meta.thoughtPreview = lastMeaningfulThoughtLine([item.text], THOUGHT_PREVIEW_LIMIT);
          metaChanged = true;
        }
        outline.text = "";
        // wireItemToModel also seeds reasoningSummaries from text; leaving it
        // would keep the full thought in the outline.
        outline.reasoningSummaries = [];
        outline.bodyOmitted = true;
        outline.bodyBytes = textBytes;
      }
      break;
    }
    default:
      break;
  }
  if (metaChanged) outline.outlineMeta = meta;
  return outline;
}

const SCAFFOLD_EVENT_KINDS = new Set([
  "system_prompt",
  "compaction",
  "context_compaction",
  "notes-context",
  "memory-context",
]);

/** Layers a full body over its outline item without mutating either. The
 * outline's identity and position stay authoritative; a running tool overlay
 * keeps its live output, status, images, and a running code cell's live phase
 * raw instead of the recorded snapshot. */
export function layerBodyOverOutline(item: ItemModel, body: ItemModel): ItemModel {
  const layered: ItemModel = {
    ...body,
    id: item.id,
    turnId: item.turnId,
    transcriptKey: item.transcriptKey ?? body.transcriptKey,
    position: item.position ?? body.position,
    version: item.version ?? body.version,
    outlineMeta: item.outlineMeta ?? body.outlineMeta,
    bodyOmitted: false,
  };
  // The display can settle a row past its recorded status (a call cut off with
  // its daemon). Only a newer record of the row says otherwise.
  if (item.status !== undefined && (body.version ?? 0) <= (item.version ?? 0)) layered.status = item.status;
  // A running tool overlay lays live output, status, and images over the
  // recorded call row; layering a resident body keeps those overlay-owned
  // fields instead of reverting them to the recorded snapshot.
  if (item.overlayKey !== undefined) {
    layered.overlayKey = item.overlayKey;
    const liveRaw = liveCodeCallRaw({ toolName: item.toolName ?? body.toolName, raw: item.raw });
    if (liveRaw !== undefined) layered.raw = liveRaw;
    if (item.output !== undefined) layered.output = item.output;
    if (item.status !== undefined) layered.status = item.status;
    if (item.outputImages !== undefined) layered.outputImages = item.outputImages;
  }
  return layered;
}

/** Layers a resident body over an outline item without mutating either. */
export function layerHydratedItem(item: ItemModel, hydrator: BodyHydrator | undefined): ItemModel {
  return hydrator?.layerItem(item) ?? item;
}

/** Layers resident bodies over a whole turn list, preserving untouched turns. */
export function layerHydratedTurns(turns: readonly TurnModel[], hydrator: BodyHydrator | undefined): TurnModel[] {
  return hydrator?.layerTurns(turns) ?? (turns as TurnModel[]);
}

function layerRows<T>(rows: readonly T[], layer: (row: T, index: number) => T): T[] {
  let next: T[] | undefined;
  rows.forEach((row, index) => {
    const layered = layer(row, index);
    if (layered !== row) {
      next ??= rows.slice();
      next[index] = layered;
    }
  });
  return next ?? (rows as T[]);
}

/**
 * Per-session body store and fetch scheduler. One instance serves one
 * incarnation of one session; a new incarnation starts a new instance.
 */
export class BodyHydrator {
  static readonly #connections = new WeakMap<BodyClient, ConnectionReads>();
  readonly #client: BodyClient | undefined;
  readonly #connection: ConnectionReads | undefined;
  readonly #stopReady: (() => void) | undefined;
  readonly #incarnation: string;
  readonly #threadId: string | undefined;
  readonly #ref: string | undefined;
  readonly #port: TranscriptCachePort | undefined;
  readonly #hubScope: string | undefined;
  readonly #cacheKey: string | undefined;
  readonly #requestedRefs: readonly string[];
  readonly #admission: EntryWriteAdmission | undefined;
  readonly #admissionOwner: object;
  readonly #maxItems: number;
  readonly #maxBytes: number;
  readonly #batchMs: number;
  readonly #maxBatch: number;
  readonly #maxConcurrent: number;
  readonly #storageStallMs: number;
  readonly #now: () => number;
  readonly #bodies = new Map<string, ResidentBody>();
  // Layered views are cached under weak source keys, and their derived outputs
  // are weak references so rooted source outlines cannot retain evicted or
  // replaced bodies. A body mutation bumps #bodyRevision; a cached turn stays
  // reusable while the resident bodies it was layered from still match its
  // recorded dependencies.
  #view?: {
    lists: WeakMap<readonly TurnModel[], ListLayer>;
    turns: WeakMap<TurnModel, TurnLayer>;
    lastTurn?: WeakRef<TurnModel>;
  };
  #bodyRevision = 0;
  readonly #bodyBytes = new WeakMap<ItemModel, number>();
  readonly #pending = new Map<string, PendingBodyRequest>();
  /** Versions the hub said it does not hold, by position. Within one
   * incarnation only a newer version of the row can bring a body. */
  readonly #missing = new Map<string, number>();
  // Two panes can open the same row, so a disclosure counts its holders.
  readonly #pins = new Map<BodyPinCategory, Map<string, number>>();
  readonly #offered = new WeakSet<ItemModel>();
  readonly #listeners = new Set<() => void>();
  // While a Find typing landing owns the view, every automatic body read stays
  // local. Only an explicit step, gesture, or Find close releases them. See
  // holdFetches.
  #held = false;
  #bytes = 0;
  #inFlight = 0;
  #sequence = 0;
  #revision = 0;
  #timer: ReturnType<typeof setTimeout> | undefined;
  #timerDue = 0;
  #closed = false;

  constructor(options: BodyHydratorOptions) {
    this.#client = options.client;
    this.#incarnation = options.incarnation;
    this.#threadId = options.threadId;
    this.#ref = options.ref;
    this.#port = options.port;
    this.#hubScope = options.hubScope;
    this.#cacheKey = options.cacheKey;
    this.#requestedRefs = options.requestedRefs ?? [];
    this.#admission = options.admission;
    this.#admissionOwner = options.admissionOwner ?? {};
    this.#maxItems = options.maxItems ?? BODY_HYDRATOR_MAX_ITEMS;
    this.#maxBytes = options.maxBytes ?? BODY_HYDRATOR_MAX_BYTES;
    this.#batchMs = options.batchMs ?? BODY_HYDRATOR_BATCH_MS;
    this.#maxBatch = options.maxBatch ?? BODY_HYDRATOR_MAX_BATCH;
    this.#maxConcurrent = options.maxConcurrent ?? BODY_HYDRATOR_MAX_CONCURRENT;
    this.#storageStallMs = options.storageStallMs ?? STORAGE_STALL_MS;
    this.#now = options.now ?? Date.now;
    if (this.#client !== undefined) {
      this.#connection = BodyHydrator.#connections.get(this.#client) ?? { inFlight: 0, waiting: new Set() };
      BodyHydrator.#connections.set(this.#client, this.#connection);
      this.#stopReady = this.#client.onReady?.(() => this.#retryNow());
    }
  }

  get revision(): number {
    return this.#revision;
  }

  get remainingPositions(): readonly ThreadItemPosition[] {
    return [...this.#pending.values()].sort((a, b) => a.sequence - b.sequence).map((pending) => pending.position);
  }

  subscribe(listener: () => void): () => void {
    this.#listeners.add(listener);
    return () => {
      this.#listeners.delete(listener);
    };
  }

  /** A resident body for this item, or undefined when it must be fetched. */
  bodyFor(item: Pick<ItemModel, "transcriptKey" | "version">): ItemModel | undefined {
    return this.#resident(item.transcriptKey, item.version, true)?.item;
  }

  #resident(transcriptKey: string | undefined, version: number | undefined, touch: boolean): ResidentBody | undefined {
    if (transcriptKey === undefined) return undefined;
    const resident = this.#bodies.get(transcriptKey);
    if (resident === undefined || (resident.item.version ?? 0) < (version ?? 0)) return undefined;
    if (touch) {
      // Map insertion order is the LRU order.
      this.#bodies.delete(transcriptKey);
      this.#bodies.set(transcriptKey, resident);
    }
    return resident;
  }

  /** Whether the hub said it holds no body for this version of the row. A
   * failed or lost read says nothing and leaves this false. */
  isMissing(item: Pick<ItemModel, "position" | "version">): boolean {
    return item.position !== undefined && this.#holdsNoBody(positionKey(item.position), item.version);
  }

  #holdsNoBody(key: string, version: number | undefined): boolean {
    return (this.#missing.get(key) ?? -1) >= (version ?? 0);
  }

  layerItem(item: ItemModel, touch = true): ItemModel {
    const resident = this.#resident(item.transcriptKey, item.version, touch);
    if (!resident) return item;
    resident.layers ??= new WeakMap();
    const layers = resident.layers;
    const cached = layers.get(item);
    if (cached) return cached;
    const layered = layerBodyOverOutline(item, resident.item);
    layers.set(item, layered);
    // A mounted row can receive the already layered item from the transcript.
    layers.set(layered, layered);
    return layered;
  }

  layerTurns(turns: readonly TurnModel[]): TurnModel[] {
    if (this.#bodies.size === 0) return turns as TurnModel[];
    this.#view ??= { lists: new WeakMap(), turns: new WeakMap() };
    const view = this.#view;
    const cached = view.lists.get(turns);
    if (cached !== undefined) {
      const layered = this.#currentListLayer(cached);
      if (layered !== undefined) return layered;
    }
    const layers: TurnLayer[] = [];
    let lastFresh: TurnModel | undefined;
    const next = layerRows(turns, (turn) => {
      const held = view.turns.get(turn);
      if (held !== undefined) {
        const layered = this.#currentTurnLayer(held);
        if (layered !== undefined) {
          layers.push(held);
          return layered;
        }
      }
      const fresh = this.#layerTurn(turn);
      view.turns.set(turn, fresh.layer);
      lastFresh = turn;
      layers.push(fresh.layer);
      return fresh.layered;
    });
    if (lastFresh) view.lastTurn = new WeakRef(lastFresh);
    view.lists.set(turns, { layered: new WeakRef(next), revision: this.#bodyRevision, turns: layers });
    return next;
  }

  #currentListLayer(layer: ListLayer): TurnModel[] | undefined {
    const layered = layer.layered.deref();
    if (layered === undefined) return undefined;
    if (layer.revision !== this.#bodyRevision) {
      for (const turn of layer.turns) {
        if (this.#currentTurnLayer(turn) === undefined) return undefined;
      }
      layer.revision = this.#bodyRevision;
    }
    return layered;
  }

  #currentTurnLayer(layer: TurnLayer): TurnModel | undefined {
    const layered = layer.layered.deref();
    if (layered === undefined) return undefined;
    if (layer.revision !== this.#bodyRevision) {
      for (const dependency of layer.bodies) {
        if (!this.#bodyMatches(dependency)) return undefined;
      }
      layer.revision = this.#bodyRevision;
    }
    return layered;
  }

  #bodyMatches(dependency: BodyLayerDependency | undefined): boolean {
    return dependency === undefined || this.#bodies.get(dependency.transcriptKey)?.token === dependency.token;
  }

  #layerTurn(turn: TurnModel): LayeredTurn {
    // A streaming turn is a new object even when only its final item changed.
    // Keep dependencies aligned with the source slots, including unkeyed rows.
    const source = this.#view?.lastTurn?.deref();
    const prior = source && this.#view?.turns.get(source);
    const rendered = prior?.layered.deref();
    const bodies: (BodyLayerDependency | undefined)[] = [];
    const items = layerRows(turn.items, (item, index) => {
      if (prior && rendered && source?.items[index] === item) {
        const dependency = prior.bodies[index];
        if (prior.revision === this.#bodyRevision || this.#bodyMatches(dependency)) {
          bodies[index] = dependency;
          return rendered.items[index] ?? item;
        }
      }
      const transcriptKey = item.transcriptKey;
      bodies[index] =
        transcriptKey === undefined ? undefined : { transcriptKey, token: this.#bodies.get(transcriptKey)?.token };
      return this.layerItem(item, false);
    });
    const layered = items === turn.items ? turn : { ...turn, items };
    return {
      layer: { layered: new WeakRef(layered), revision: this.#bodyRevision, bodies },
      layered,
    };
  }

  pin(category: BodyPinCategory, transcriptKey: string): void {
    let keys = this.#pins.get(category);
    if (keys === undefined) {
      keys = new Map();
      this.#pins.set(category, keys);
    }
    keys.set(transcriptKey, category === "disclosure" ? (keys.get(transcriptKey) ?? 0) + 1 : 1);
  }

  unpin(category: BodyPinCategory, transcriptKey: string): void {
    const keys = this.#pins.get(category);
    if (keys === undefined) return;
    const holders = keys.get(transcriptKey) ?? 0;
    if (holders > 1) {
      keys.set(transcriptKey, holders - 1);
      return;
    }
    keys.delete(transcriptKey);
    if (keys.size === 0) this.#pins.delete(category);
    // A row that renders a new item lets go and pins again in the same commit;
    // that is still one open row, with its pause running.
    if (category === "disclosure" && this.#pending.size > 0) queueMicrotask(() => this.#dropClosedRows());
  }

  isPinned(category: BodyPinCategory, transcriptKey: string): boolean {
    return this.#pins.get(category)?.has(transcriptKey) === true;
  }

  /** While a Find keystroke lands, every automatic body read stays local: the
   * outline preview shows and no items read fires. Explicit reader input
   * releases the hold before its disclosure asks. */
  holdFetches(): void {
    this.#held = true;
  }

  releaseFetchHold(): void {
    this.#held = false;
    if (this.#pending.size > 0) this.#schedule();
  }

  request(
    requests: readonly BodyHydrationRequest[],
    priority: BodyHydrationPriority = "visible",
    immediate = false,
  ): void {
    if (this.#closed || requests.length === 0) return;
    // A mounted row whose disclosure opens by default asks at mount time, not
    // from reader input. While a typing landing settles, those asks wait for
    // the hold to expire instead of being dropped: the row would otherwise
    // stay on its loading placeholder until it is remounted. A real disclosure
    // action releases the hold first.
    const held = this.#held;
    const admitted = requests;
    if (priority !== "disclosure") this.#dropQueuedOverscan();
    let added = false;
    for (const request of admitted) {
      const key = positionKey(request.position);
      if (this.#holdsNoBody(key, request.version)) continue;
      const openRow = priority !== "visible" && this.#rowOpen(request.transcriptKey);
      const existing = this.#pending.get(key);
      if (existing !== undefined) {
        if (priority === "visible") existing.openRow = false;
        else if (openRow && existing.priority === "overscan") existing.openRow = true;
        if (PRIORITY_RANK[priority] < PRIORITY_RANK[existing.priority]) existing.priority = priority;
        if ((request.version ?? 0) > (existing.version ?? 0)) existing.version = request.version;
        continue;
      }
      const resident = priority === "disclosure" ? this.bodyFor(request) : undefined;
      if (resident !== undefined) this.offerToCache([resident]);
      if (this.residentCovers(request.transcriptKey, request.version)) continue;
      this.#pending.set(key, {
        position: request.position,
        transcriptKey: request.transcriptKey,
        version: request.version,
        priority,
        sequence: this.#sequence++,
        notBefore: 0,
        failures: 0,
        openRow,
        waiters: [],
      });
      added = true;
    }
    if (!added) return;
    if (held) return;
    if (immediate) this.#flush();
    else this.#schedule();
  }

  requestItems(
    items: readonly Pick<ItemModel, "position" | "transcriptKey" | "version">[],
    priority: BodyHydrationPriority = "visible",
    immediate = false,
  ): void {
    const requests = items.flatMap((item): BodyHydrationRequest[] =>
      item.position === undefined
        ? []
        : [{ position: item.position, transcriptKey: item.transcriptKey, version: item.version }],
    );
    this.request(requests, priority, immediate);
  }

  /** Resolves with the full body, or undefined when the position is gone. */
  ensureBody(item: Pick<ItemModel, "position" | "transcriptKey" | "version">): Promise<ItemModel | undefined> {
    const resident = this.bodyFor(item);
    if (resident !== undefined) return Promise.resolve(resident);
    if (item.position === undefined) return Promise.resolve(undefined);
    const key = positionKey(item.position);
    const existing = this.#pending.get(key);
    if (existing !== undefined) {
      return new Promise((resolve) => {
        existing.waiters.push(resolve);
      });
    }
    return new Promise((resolve) => {
      this.request(
        [{ position: item.position as ThreadItemPosition, transcriptKey: item.transcriptKey, version: item.version }],
        "visible",
      );
      const pending = this.#pending.get(key);
      if (pending === undefined) {
        resolve(this.bodyFor(item));
        return;
      }
      pending.waiters.push(resolve);
    });
  }

  /** Adopts already-full items (live writes, complete tool results). */
  remember(items: readonly ItemModel[], options: { pin?: "liveWrite" } = {}): void {
    let changed = false;
    for (const item of items) {
      if (item.transcriptKey === undefined) continue;
      if (this.#admit(item)) changed = true;
      if (options.pin === "liveWrite") this.pin("liveWrite", item.transcriptKey);
    }
    if (changed) this.#notify();
  }

  /** Writes scanned bodies to the shared cache without adopting them, so a
   * caller does not build its own encoding, fence, and write-admission path. */
  offerToCache(items: readonly ItemModel[]): void {
    this.#persist(items.filter((item) => !this.#offered.has(item)));
  }

  /** Reclaims resident bodies not pinned by an active write or disclosure. */
  evictUnpinned(): void {
    let changed = false;
    for (const [key, resident] of [...this.#bodies]) {
      if (this.pinnedKey(key)) continue;
      this.#bytes -= resident.bytes;
      this.#bodies.delete(key);
      changed = true;
    }
    if (changed) {
      this.#bodyRevision += 1;
      // A turn can mix pinned and evicted bodies, so reclaim drops every
      // cached derivation rather than only the evicted bodies' layers.
      this.#view = undefined;
      this.#notify();
    }
  }

  close(): void {
    this.#closed = true;
    this.#stopReady?.();
    this.#connection?.waiting.delete(this);
    this.#clearTimer();
    for (const pending of this.#pending.values()) {
      for (const resolve of pending.waiters) resolve(undefined);
    }
    this.#pending.clear();
    this.#bodies.clear();
    this.#view = undefined;
    this.#bytes = 0;
    this.#listeners.clear();
  }

  /** Checks coverage without counting an unchanged history row as a reader access. */
  residentCovers(transcriptKey: string | undefined, version: number | undefined): boolean {
    return this.#resident(transcriptKey, version, false) !== undefined;
  }

  #dropQueuedOverscan(): void {
    for (const [key, pending] of [...this.#pending]) {
      if (pending.priority !== "overscan") continue;
      this.#pending.delete(key);
      for (const resolve of pending.waiters) resolve(undefined);
    }
  }

  #rowOpen(transcriptKey: string | undefined): boolean {
    return transcriptKey !== undefined && this.isPinned("disclosure", transcriptKey);
  }

  #dropClosedRows(): void {
    for (const [key, pending] of [...this.#pending]) {
      if (!pending.openRow || this.#rowOpen(pending.transcriptKey)) continue;
      this.#pending.delete(key);
      this.#resolve(pending, undefined);
    }
    if (this.#pending.size === 0) this.#clearTimer();
  }

  /** A new connection owes nothing to the old one's failures. */
  #retryNow(): void {
    for (const pending of this.#pending.values()) {
      if (pending.failures === 0) continue;
      pending.failures = 0;
      pending.notBefore = 0;
    }
    this.#flush();
  }

  #clearTimer(): void {
    if (this.#timer !== undefined) clearTimeout(this.#timer);
    this.#timer = undefined;
  }

  /** Arms the one timer for the earliest pending position. */
  #schedule(): void {
    if (this.#closed || this.#pending.size === 0) return;
    let notBefore = Number.POSITIVE_INFINITY;
    for (const pending of this.#pending.values()) notBefore = Math.min(notBefore, pending.notBefore);
    const now = performance.now();
    const due = Math.max(now + this.#batchMs, notBefore);
    if (this.#timer !== undefined && this.#timerDue <= due) return;
    this.#clearTimer();
    this.#timerDue = due;
    this.#timer = setTimeout(() => {
      this.#timer = undefined;
      this.#flush();
    }, due - now);
  }

  #flush(): void {
    if (this.#closed) return;
    if (this.#held) return;
    const connection = this.#connection;
    while (this.#inFlight < this.#maxConcurrent) {
      if (connection !== undefined && connection.inFlight >= BODY_HYDRATOR_MAX_PER_CONNECTION) {
        if (this.#pending.size > 0) connection.waiting.add(this);
        return;
      }
      const batch = this.#takeBatch();
      if (batch.length === 0) {
        this.#schedule();
        return;
      }
      this.#inFlight += 1;
      if (connection !== undefined) connection.inFlight += 1;
      void this.#runBatch(batch).finally(() => {
        this.#inFlight -= 1;
        if (connection !== undefined) {
          connection.inFlight -= 1;
          const waiting = [...connection.waiting];
          connection.waiting.clear();
          for (const hydrator of waiting) hydrator.#flush();
        }
        this.#flush();
      });
    }
  }

  #takeBatch(): PendingBodyRequest[] {
    const now = performance.now();
    const ready = [...this.#pending.entries()]
      .filter(([, pending]) => pending.notBefore <= now)
      .sort(
        ([, left], [, right]) =>
          PRIORITY_RANK[left.priority] - PRIORITY_RANK[right.priority] || left.sequence - right.sequence,
      )
      .slice(0, this.#maxBatch);
    for (const [key] of ready) this.#pending.delete(key);
    return ready.map(([, pending]) => pending);
  }

  async #runBatch(batch: PendingBodyRequest[]): Promise<void> {
    let misses = batch;
    const residentChanged = new Set<ItemModel>();
    if (this.#port !== undefined && this.#hubScope !== undefined && this.#cacheKey !== undefined) {
      const keys = batch.flatMap((pending) => (pending.transcriptKey === undefined ? [] : [pending.transcriptKey]));
      if (keys.length > 0) {
        try {
          const found = await this.#port.getBodies(this.#hubScope, this.#cacheKey, keys);
          const resolved = new Set<string>();
          for (const pending of batch) {
            if (pending.transcriptKey === undefined) continue;
            const cached = found.get(pending.transcriptKey);
            if (cached === undefined) continue;
            if ((cached.item.version ?? 0) < (pending.version ?? 0)) continue;
            if (!hasCompleteBody(cached.item)) continue;
            if (this.#admit(cached.item)) residentChanged.add(cached.item);
            this.#offered.add(cached.item);
            resolved.add(positionKey(pending.position));
            this.#resolve(pending, cached.item);
          }
          if (resolved.size > 0) misses = batch.filter((pending) => !resolved.has(positionKey(pending.position)));
        } catch {
          // A cache fault leaves every position to the authoritative read.
        }
      }
    }
    misses = misses.filter((pending) => {
      const closed = this.#closed || (pending.openRow && !this.#rowOpen(pending.transcriptKey));
      if (!closed && !this.residentCovers(pending.transcriptKey, pending.version)) return true;
      this.#resolve(pending, this.bodyFor(pending));
      return false;
    });
    if (misses.length > 0) {
      if (this.#client === undefined) {
        for (const pending of misses) this.#resolve(pending, undefined);
      } else {
        await this.#fetchBatch(this.#client, misses, residentChanged);
      }
    }
    if (residentChanged.size > 0) this.#notify();
  }

  async #fetchBatch(client: BodyClient, batch: PendingBodyRequest[], residentChanged: Set<ItemModel>): Promise<void> {
    let response: ThreadHistoryItemsFetchResponse;
    try {
      response = await client.threadHistoryItemsFetch({
        ...(this.#threadId === undefined ? {} : { threadId: this.#threadId }),
        ...(this.#ref === undefined ? {} : { ref: this.#ref }),
        incarnation: this.#incarnation,
        positions: batch.map((pending) => pending.position),
      });
    } catch {
      for (const pending of batch) this.#retryLater(pending);
      return;
    }
    const byPosition = new Map<string, ItemModel>();
    const byKey = new Map<string, ItemModel>();
    const fetched: ItemModel[] = [];
    for (const wire of response.items ?? []) {
      const item = wireItemToModel(wire);
      if (item.transcriptKey !== undefined) byKey.set(item.transcriptKey, item);
      if (item.position !== undefined) byPosition.set(positionKey(item.position), item);
      if (this.#admit(item)) residentChanged.add(item);
      fetched.push(item);
    }
    const missing = new Set((response.missingPositions ?? []).map(positionKey));
    const resolved = new Set<string>();
    let learnedMissing = false;
    for (const pending of batch) {
      const key = positionKey(pending.position);
      const body =
        byPosition.get(key) ?? (pending.transcriptKey === undefined ? undefined : byKey.get(pending.transcriptKey));
      if (body !== undefined) {
        resolved.add(key);
        this.#resolve(pending, body);
        // A server that is behind can answer with an older body than the row shows.
        if (!this.residentCovers(pending.transcriptKey, pending.version)) this.#retryLater(pending);
        continue;
      }
      if (missing.has(key)) {
        resolved.add(key);
        this.#missing.set(key, pending.version ?? 0);
        learnedMissing = true;
        this.#resolve(pending, undefined);
      }
    }
    for (const pending of batch) {
      if (resolved.has(positionKey(pending.position))) continue;
      this.#requeue(pending);
    }
    if (fetched.length > 0) this.#persist(fetched);
    if (learnedMissing) this.#notify();
  }

  #requeue(pending: PendingBodyRequest): void {
    if (this.#closed) {
      this.#resolve(pending, undefined);
      return;
    }
    // A continuation waits for the next coalescing window so a burst of
    // deferrals cannot spin the hydrator in a tight fetch loop.
    pending.notBefore = performance.now() + this.#batchMs;
    this.#pending.set(positionKey(pending.position), pending);
    this.#schedule();
  }

  /** An open row keeps its failed request, after a growing pause; any other
   * demand ends here and may ask again. */
  #retryLater(pending: PendingBodyRequest): void {
    this.#resolve(pending, undefined);
    if (this.#closed || !this.#rowOpen(pending.transcriptKey)) return;
    const key = positionKey(pending.position);
    // A redraw during the failed read may have queued the same position; it
    // waits out this pause too.
    const queued = this.#pending.get(key);
    const pause = Math.min(BODY_HYDRATOR_RETRY_MS * 2 ** Math.min(pending.failures, 5), BODY_HYDRATOR_RETRY_MAX_MS);
    this.#pending.set(key, {
      ...pending,
      version: Math.max(pending.version ?? 0, queued?.version ?? 0),
      priority: "disclosure",
      failures: pending.failures + 1,
      notBefore: performance.now() + pause,
      openRow: queued?.openRow ?? true,
      waiters: queued?.waiters ?? [],
    });
  }

  #resolve(pending: PendingBodyRequest, body: ItemModel | undefined): void {
    for (const resolve of pending.waiters) resolve(body);
    pending.waiters = [];
  }

  #admit(item: ItemModel): boolean {
    const transcriptKey = item.transcriptKey;
    if (transcriptKey === undefined) return false;
    if (!hasCompleteBody(item)) return false;
    const existing = this.#bodies.get(transcriptKey);
    if (existing !== undefined && (existing.item.version ?? 0) > (item.version ?? 0)) return false;
    let bytes = this.#bodyBytes.get(item);
    if (bytes === undefined) {
      bytes = byteLength(JSON.stringify(item));
      this.#bodyBytes.set(item, bytes);
    }
    this.#bodyRevision += 1;
    const token = this.#bodyRevision;
    if (existing !== undefined) {
      this.#bytes -= existing.bytes;
      this.#bodies.delete(transcriptKey);
    }
    this.#bodies.set(transcriptKey, { item, bytes, token });
    this.#bytes += bytes;
    this.#enforceCaps();
    return true;
  }

  #enforceCaps(): void {
    while (this.#bodies.size > this.#maxItems || this.#bytes > this.#maxBytes) {
      let victim: string | undefined;
      for (const key of this.#bodies.keys()) {
        if (!this.pinnedKey(key)) {
          victim = key;
          break;
        }
      }
      if (victim === undefined) return;
      const resident = this.#bodies.get(victim);
      if (resident !== undefined) this.#bytes -= resident.bytes;
      this.#bodies.delete(victim);
    }
  }

  pinnedKey(transcriptKey: string): boolean {
    for (const keys of this.#pins.values()) {
      if (keys.has(transcriptKey)) return true;
    }
    return false;
  }

  #persist(items: readonly ItemModel[]): void {
    if (this.#port === undefined || this.#hubScope === undefined || this.#cacheKey === undefined) return;
    const persistable = items.filter((item) => item.transcriptKey !== undefined && item.ephemeralFlush !== true);
    if (persistable.length === 0) return;
    for (const item of persistable) {
      this.#offered.add(item);
      if (item.transcriptKey !== undefined) this.pin("liveWrite", item.transcriptKey);
    }
    void this.#writeBodies(persistable);
  }

  async #writeBodies(items: readonly ItemModel[]): Promise<void> {
    const port = this.#port;
    const hubScope = this.#hubScope;
    const cacheKey = this.#cacheKey;
    if (port === undefined || hubScope === undefined || cacheKey === undefined) return;
    const entries = items.map((item) => ({
      key: item as object,
      bytes: byteLength(JSON.stringify(item)),
    }));
    if (this.#admission !== undefined) {
      const retained = this.#admission.retain(entries, this.#admissionOwner, "writing");
      if (!retained) {
        this.#releaseWritePins(items);
        return;
      }
    }
    try {
      const fence = await port.readFence(hubScope, this.#requestedRefs);
      const bodies: CachedItemBody[] = items.flatMap((item) =>
        item.transcriptKey === undefined
          ? []
          : [
              {
                transcriptKey: item.transcriptKey,
                version: item.version ?? 0,
                item,
                encodedBytes: byteLength(JSON.stringify(item)),
                accessedAt: this.#now(),
              },
            ],
      );
      const outcome = await this.#withStall(port.putBodies(hubScope, cacheKey, bodies, fence, this.#requestedRefs));
      if (outcome === STALLED) return;
    } catch {
      // Storage is opportunistic; the resident body already hydrated the reader.
    } finally {
      if (this.#admission !== undefined) this.#admission.release(entries, this.#admissionOwner);
      this.#releaseWritePins(items);
    }
  }

  async #withStall(promise: Promise<CacheWriteOutcome>): Promise<CacheWriteOutcome | typeof STALLED> {
    let timer: ReturnType<typeof setTimeout> | undefined;
    try {
      return await Promise.race([
        promise,
        new Promise<typeof STALLED>((resolve) => {
          timer = setTimeout(() => resolve(STALLED), this.#storageStallMs);
        }),
      ]);
    } finally {
      if (timer !== undefined) clearTimeout(timer);
    }
  }

  #releaseWritePins(items: readonly ItemModel[]): void {
    for (const item of items) {
      if (item.transcriptKey !== undefined) this.unpin("liveWrite", item.transcriptKey);
    }
  }

  #notify(): void {
    this.#revision += 1;
    for (const listener of [...this.#listeners]) {
      try {
        listener();
      } catch {
        // A subscriber fault must not fail the hydration that committed.
      }
    }
  }
}

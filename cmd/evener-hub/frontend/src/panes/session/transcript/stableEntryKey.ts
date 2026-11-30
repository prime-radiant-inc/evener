// The identity a transcript row keeps across a round's recording. A recorded
// item's own id never changes, but the key a renderer used while the item was
// streaming does: the projector hands the round's FIRST reply and FIRST
// thought a `round:<roundId>:<type>` display key, and that key transfers to a
// different item when an older reply of the same round is prepended into the
// loaded window. Anchors, disclosure state, Find hits, and the quiet-yield
// group key must survive that prepend, so they read `transcriptKey` (the
// recorded transcript's own immutable key) and fall back to the item id.
//
// Streaming overlays are still keyed `stream:<round>/<attempt>:<type>` while
// they are mounted. `StreamSettlementMap` is the one place that remembers
// which recorded item replaced a mounted stream, so the React wrapper key can
// stay on the stream id for that mount while anchors and disclosure state
// migrate to the recorded stable key.
import type { ItemModel, ProjectedEntry } from "@evener/appwire-client";

/** An item's immutable recorded identity. Shared by every row shape that
 * names a disclosure, an anchor, or a Find hit. */
export function stableItemKey(item: Pick<ItemModel, "id" | "transcriptKey">): string {
  return item.transcriptKey ?? item.id;
}

export function stableEntryKey(entry: ProjectedEntry): string {
  return entry.kind === "intent" ? entry.id : stableItemKey(entry.item);
}

/** The source item an entry stands for. A recorded item's own id, or the
 * intent entry's source item; stable across views that name it by different
 * ids, so focus restoration can follow it through a detail change. */
export function sourceItemIdFor(entry: ProjectedEntry): string {
  return entry.kind === "intent" ? entry.sourceItemId : entry.item.id;
}

export interface StreamIdParts {
  readonly roundId: string;
  readonly attempt: number;
  readonly itemType: string;
}

const STREAM_ID = /^stream:([^/]+)\/(\d+):(.+)$/;

export function parseStreamId(streamId: string): StreamIdParts | undefined {
  const match = STREAM_ID.exec(streamId);
  if (match === null) return undefined;
  const roundId = match[1];
  const attemptText = match[2];
  const itemType = match[3];
  if (roundId === undefined || attemptText === undefined || itemType === undefined) return undefined;
  const attempt = Number(attemptText);
  if (!Number.isInteger(attempt) || attempt < 0) return undefined;
  return { roundId, attempt, itemType };
}

/** The item type a mounted stream slot carries, or undefined for any other id. */
export function parseStreamItemType(streamId: string): string | undefined {
  return parseStreamId(streamId)?.itemType;
}

export interface StreamSettlement {
  readonly from: string;
  readonly to: string;
}

export interface StreamSettlementResult {
  readonly migratedDisclosures: ReadonlyArray<StreamSettlement>;
}

export interface StreamSettlementMap {
  /**
   * Called once per projection: notices mounted streams that left the
   * projection and binds each to the recorded item that replaced it.
   */
  reconcile(entries: readonly ProjectedEntry[]): StreamSettlementResult;
  /** The React wrapper key for a rendered entry: the mounted stream id when
   * that entry is the stream's settled counterpart, else the stable key. */
  reactKeyFor(entry: ProjectedEntry): string;
  /** Maps a pre-settlement stream anchor id to the recorded stable key. */
  resolveAnchorId(id: string): string;
  reset(): void;
}

interface PendingStream {
  readonly streamId: string;
  readonly roundId: string;
  readonly attempt: number;
  readonly itemType: string;
  /** The turn the streamed item belonged to, so an interruption notice can
   * retire the slot when the round ends without recording it. */
  readonly turnId: string;
}

/** Every projected entry that carries an item: the shapes a stream settles
 * into. A compact thought row is a `thinking` entry, and a redacted one is a
 * `critical` entry, so a settlement that only watched `item` entries would
 * miss the row the reader expanded while it streamed. */
type ItemBearingEntry = Exclude<ProjectedEntry, { kind: "intent" }>;

// Overlay endRound collapses a round whose streamed content was never recorded
// into this notice (internal/appoverlay's interruptedAnnouncement). Seeing it
// for a slot's own turn means no record of that round can ever bind the slot.
const INTERRUPTED_EVENT_KIND = "interrupted";

function interruptedTurnIds(entries: readonly ProjectedEntry[]): Set<string> {
  const turns = new Set<string>();
  for (const entry of entries) {
    if (entry.kind === "intent") continue;
    if (entry.item.type === "systemMessage" && entry.item.eventKind === INTERRUPTED_EVENT_KIND) {
      turns.add(entry.item.turnId);
    }
  }
  return turns;
}

function streamSlots(entries: readonly ProjectedEntry[]): Map<string, PendingStream> {
  const slots = new Map<string, PendingStream>();
  for (const entry of entries) {
    if (entry.kind === "intent") continue;
    const parts = parseStreamId(entry.item.id);
    if (parts === undefined) continue;
    slots.set(entry.item.id, { streamId: entry.item.id, ...parts, turnId: entry.item.turnId });
  }
  return slots;
}

/**
 * The recorded item a settled stream becomes: the first not-yet-bound recorded
 * item of the stream's own round and type. A call-bearing communicate preview
 * records with no round id and renders its own card, so it never stands in for
 * a streamed reply; excluding it keeps a preview from stealing the binding.
 */
function recordedCandidate(
  pending: PendingStream,
  entries: readonly ProjectedEntry[],
  boundStableKeys: { has(key: string): boolean },
): ProjectedEntry | undefined {
  let candidate: ItemBearingEntry | undefined;
  for (const entry of entries) {
    if (entry.kind === "intent") continue;
    if (parseStreamId(entry.item.id) !== undefined) continue;
    if (entry.item.roundId !== pending.roundId) continue;
    if (entry.item.type !== pending.itemType) continue;
    if (entry.item.callId !== undefined) continue;
    if (boundStableKeys.has(stableEntryKey(entry))) continue;
    // Earliest source index wins; a tie keeps the earlier entry in `entries`,
    // matching the stable sort this scan replaces.
    if (candidate === undefined || entry.sourceIndex < candidate.sourceIndex) candidate = entry;
  }
  return candidate;
}

export function createStreamSettlementMap(): StreamSettlementMap {
  // streamId -> recorded stable key.
  const bindings = new Map<string, string>();
  // recorded stable key -> streamId, so one record never binds two streams.
  const reverse = new Map<string, string>();
  // Streams seen mounted on the previous reconcile.
  let active = new Map<string, PendingStream>();
  // Streams that left the projection without a recorded counterpart yet.
  const pending = new Map<string, PendingStream>();
  // The last reconcile's input and result, so a caller that re-runs the same
  // projection does not lose the migrations already bound in that pass.
  let lastEntries: readonly ProjectedEntry[] | undefined;
  let lastResult: StreamSettlementResult | undefined;

  return {
    reconcile(entries) {
      if (entries === lastEntries && lastResult !== undefined) return lastResult;
      const present = streamSlots(entries);
      const departed: PendingStream[] = [];
      for (const [streamId, slot] of active) {
        if (!present.has(streamId) && !bindings.has(streamId)) departed.push(slot);
      }
      // overlay/reset discards a retried attempt under a new stream id, so an
      // attempt that left the projection in an earlier reconcile can never be
      // the counterpart of the record its retry produces.
      for (const slot of departed) {
        for (const [streamId, waiting] of pending) {
          if (
            waiting.roundId === slot.roundId &&
            waiting.itemType === slot.itemType &&
            waiting.attempt < slot.attempt
          ) {
            pending.delete(streamId);
          }
        }
      }
      for (const slot of departed) {
        pending.set(slot.streamId, slot);
      }
      active = present;

      const migrations: StreamSettlement[] = [];
      const ordered = [...pending.values()].sort(
        (left, right) =>
          left.roundId.localeCompare(right.roundId) ||
          left.attempt - right.attempt ||
          left.streamId.localeCompare(right.streamId),
      );
      for (const slot of ordered) {
        const candidate = recordedCandidate(slot, entries, reverse);
        if (candidate === undefined) continue;
        const stableKey = stableEntryKey(candidate);
        bindings.set(slot.streamId, stableKey);
        reverse.set(stableKey, slot.streamId);
        pending.delete(slot.streamId);
        migrations.push({ from: slot.streamId, to: stableKey });
      }
      // A round that ended unrecorded will never produce a record to bind, and
      // its interrupted notice is the definitive signal. Drop those slots so
      // every later reconcile stops scanning the transcript for them. Binding
      // runs first, so a round that did record still hands off.
      const interrupted = interruptedTurnIds(entries);
      for (const [streamId, waiting] of pending) {
        if (interrupted.has(waiting.turnId)) pending.delete(streamId);
      }
      lastEntries = entries;
      lastResult = { migratedDisclosures: migrations };
      return lastResult;
    },
    reactKeyFor(entry) {
      const stableKey = stableEntryKey(entry);
      return reverse.get(stableKey) ?? stableKey;
    },
    resolveAnchorId(id) {
      return bindings.get(id) ?? id;
    },
    reset() {
      bindings.clear();
      reverse.clear();
      pending.clear();
      lastEntries = undefined;
      lastResult = undefined;
      active = new Map();
    },
  };
}

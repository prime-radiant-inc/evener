// Versioned history and the live overlay: history state, versioned item and
// turn merges, overlay display derivation, and read dispositions. Imports
// `turnHistoryMerge` and `transcriptItems`; the notification folds that drive
// these live in `reducer.ts`.

import { compareBootGeneration, liveBootGeneration } from "./bootGeneration";
import { historyFallback, historyReplacesWindow, historyServingFacts } from "./historyServing";
import { isInProgressStatus } from "./itemFailure";
import type { HistoryState, ItemModel, OlderFrontier, QuotaRetryOutputBaseline, ThreadModel, TurnModel } from "./model";
import { comparePositions, SYSTEM_PRELUDE_TURN_ID } from "./model";
import {
  earliestPosition,
  frontierFromCursor,
  heldOlderPaging,
  type OlderPaging,
  olderFrontierOf,
  olderHistoryExhausted,
  olderPagingAfterPage,
  olderPagingAfterRead,
  withOlderFrontier,
} from "./olderFrontier";
import { isQuietYield } from "./quietYield";
import { SHUT_DOWN_STATUSES } from "./submitRouting";
import { parseArgs, str } from "./toolCallText";
import { liveCodeCallRaw } from "./toolEvidence";

export { comparePositions } from "./model";
export {
  frontierFromCursor,
  olderFrontierOf,
  olderHistoryExhausted,
  olderPageBefore,
  oldestConnectedPosition,
  refuseOlderCursor,
  withOlderFrontier,
} from "./olderFrontier";

import {
  copyItemTextPresence,
  imageSessionRouteForSession,
  itemIsIdentityOnly,
  itemTextPresence,
  markItemIdentityOnly,
  markItemTextOmitted,
  outputImagesToItemImages,
  threadFields,
  wireImageSessionId,
  wireItemToModel,
  wireToTurnModel,
  wireToTurnScalars,
} from "./transcriptItems";
import { mergeOlderItemPageWithFolds, mergeToolCallsByCallId, mergeTurnHistory } from "./turnHistoryMerge";
import type {
  OverlayItem,
  Thread,
  ThreadItem,
  ThreadItemPosition,
  ThreadReadResponse,
  ThreadTurnsListResponse,
  Turn,
} from "./types.gen";

// A page from the saved projection merges its content into the held
// transcript without speaking for the live history: it cannot replace or
// remove held turns, advance the identity, or adopt its own continuation. The
// live continuation stays available for recovery while the saved view pages.
export function mergeSavedViewPage(model: ThreadModel, resp: ThreadTurnsListResponse): ThreadModel {
  const fragment = splitWireTurns(resp.data ?? [], imageSessionRouteForSession(model.imageSessionId ?? model.threadId));
  // A saved page may not resurrect an identity a newer observation omitted.
  const kept = withoutNewerPageOmissions(model.history ?? EMPTY_HISTORY, fragment, resp.snapshot?.length ?? 0);
  const turns = mergeHistory(model.history?.turns ?? model.turns, kept);
  const merged = model.history
    ? withDisplay(model, { ...model.history, turns }, model.overlay ?? {})
    : { ...model, turns };
  return olderPagingAfterPage(model, merged, resp.data ?? [], false);
}

// mergeOlderItemPage folds one thread/turns/list backfill page into the model.
// A v6 page into a model holding versioned history merges by version under
// the snapshot rules below; anything else takes the unversioned merge.
export function mergeOlderItemPage(model: ThreadModel, resp: ThreadTurnsListResponse): ThreadModel {
  const merged =
    model.history && resp.snapshot
      ? mergeVersionedPage(model, model.history, resp, true)
      : mergeOlderItemPageWithFolds(model, resp).model;
  // A page that was discarded, or waits for a replacement, moved nothing.
  if (merged === model || merged.history?.invalidatedAtGeneration !== undefined) return merged;
  return olderPagingAfterPage(model, merged, resp.data ?? [], resp.nextCursor === undefined);
}

// ---------------------------------------------------------------------------
// Versioned history and the live overlay (evener-appwire-v6; spec
// docs/superpowers/specs/2026-09-25-transcript-read-model-design.md: "Recorded
// length", "Reads", "Live history notifications", "The live overlay").
//
// model.history.turns holds the recorded turns; model.overlay holds the live
// overlay; model.turns is derived from both (withDisplay). Recorded items
// merge by version and are identified by transcriptKey; a merge never removes
// one. Only a replacement does: another boot generation, a newer epoch or
// incarnation, a read after invalidation, or an authoritative daemonless read
// for the position range it returned.
// ---------------------------------------------------------------------------

export const EMPTY_HISTORY: HistoryState = {
  bootGeneration: "",
  epoch: 0,
  length: 0,
  appliedGeneration: 0,
  issuedGeneration: 0,
  deferredPages: [],
  turns: [],
};

type ReadIdentity = Pick<HistoryState, "bootGeneration" | "epoch" | "incarnation" | "length">;

// Carry only active identity, never recovery state a successful read resolved.
function retainedReadIdentity(
  identity: ReadIdentity | undefined,
  held: Pick<HistoryState, "bootGeneration" | "epoch" | "incarnation" | "length" | "readLength" | "wholeLength">,
): ReadIdentity & Pick<HistoryState, "readLength" | "wholeLength"> {
  return {
    bootGeneration: identity?.bootGeneration ?? held.bootGeneration,
    epoch: identity?.epoch ?? held.epoch,
    incarnation: identity?.incarnation ?? held.incarnation,
    length: identity?.length ?? held.length,
    ...(identity === undefined && held.readLength !== undefined ? { readLength: held.readLength } : {}),
    ...(identity === undefined && held.wholeLength !== undefined ? { wholeLength: held.wholeLength } : {}),
  };
}

export function readIdentity(resp: {
  bootGeneration?: string;
  epoch?: number;
  snapshot?: { incarnation: string; length: number };
}): ReadIdentity {
  return {
    bootGeneration: resp.bootGeneration ?? "",
    epoch: resp.epoch ?? 0,
    incarnation: resp.snapshot?.incarnation,
    length: resp.snapshot?.length ?? 0,
  };
}

// The running turn a read names. Only evener.activeTurnId counts: a turn the
// snapshot merely records as inProgress (a crash left it open) is not running.
export function runningTurn(thread: Thread): Pick<ThreadModel, "runningTurnId"> {
  return thread.evener.activeTurnId ? { runningTurnId: thread.evener.activeTurnId } : {};
}

export function overlayRecord(items: readonly OverlayItem[] | undefined): Record<string, OverlayItem> {
  const record: Record<string, OverlayItem> = {};
  for (const item of items ?? []) record[item.key] = item;
  return record;
}

function itemIdentity(item: Pick<ItemModel, "id" | "transcriptKey">): string {
  return item.transcriptKey ?? item.id;
}

// An item list's [identity, version] pairs: the recorded form of what a model
// holds, for version novelty and for the baseline that records what a LIVE
// observation held (QuotaRetryOutputBaseline). A missing version stays
// undefined, which the novelty comparison reads as the lowest.
function identityVersions(items: readonly ItemModel[]): ReadonlyArray<readonly [string, number | undefined]> {
  return items.map((item) => [itemIdentity(item), item.version] as const);
}

// Payload fields whose ABSENCE on a wire item means "this entry said nothing
// new here", not "cleared" — appwire's own nil/non-nil-empty/non-empty rule
// (imagesToItemImagesForSession, outputImagesToItemImages): an omitted field
// (undefined) leaves the held value standing, an explicit empty list or
// string is authoritative like any other value. mergeReplacedItem applies it
// to a live history/updated frame, since mergeHistory otherwise replaces an
// item wholesale on every higher-version re-issue; the phone store's
// rehydrate reconciliation reads the same list for the fresh-read merge.
export const ITEM_OMISSION_TOLERANT_FIELDS = [
  "images",
  "outputImages",
  "files",
  "output",
  "error",
  "raw",
  "prevalOnly",
  "exitCode",
  "argumentsJSON",
  "description",
  "toolName",
  "callId",
  "eventKind",
  "steeringKind",
  "source",
  "actor",
] as const;

// A version-superseding item replacement: incoming is authoritative for
// every field it explicitly carries, but an omitted (undefined)
// omission-tolerant field, or an omitted text field (itemTextPresence),
// falls back to the held item's value instead of clearing it.
function mergeReplacedItem(held: ItemModel | undefined, incoming: ItemModel): ItemModel {
  if (held === undefined) return incoming;
  // A row whose body this view stripped carries a preview body and summary
  // metadata, not the tool arguments or output a held full row recorded:
  // grafting those back would present stripped data as if the view delivered
  // it. The absence the strip encodes is authoritative for the whole item.
  if (incoming.bodyOmitted === true) return incoming;
  let merged = incoming;
  for (const field of ITEM_OMISSION_TOLERANT_FIELDS) {
    const heldValue = (held as unknown as Record<string, unknown>)[field];
    if (heldValue === undefined || (incoming as unknown as Record<string, unknown>)[field] !== undefined) continue;
    if (merged === incoming) merged = { ...incoming };
    (merged as unknown as Record<string, unknown>)[field] = heldValue;
  }
  if (itemTextPresence(incoming) === "omitted" && itemTextPresence(held) === "provided") {
    merged = copyItemTextPresence(
      incoming,
      merged === incoming ? { ...incoming, text: held.text } : { ...merged, text: held.text },
    );
  }
  return merged;
}

/** Applies the recorded history version precedence to one keyed entry row. */
export function mergeTranscriptItemVersioned(
  held: ItemModel | undefined,
  heldVersion: number | undefined,
  incoming: ItemModel,
  incomingVersion: number,
  fullBodyView = true,
): ItemModel {
  // An identity-only placeholder carries no body at all, so any real row of
  // the same version is strictly richer and replaces it whatever view
  // delivered it. A real outline row otherwise only gains a full body from a
  // full-body view: both projections share the item version, so the version
  // rule alone would keep the preview. A newer held version still wins.
  const incomingFillsHeld =
    held !== undefined &&
    heldVersion === incomingVersion &&
    !itemIsIdentityOnly(incoming) &&
    (itemIsIdentityOnly(held) || (fullBodyView && incoming.bodyOmitted !== true && held.bodyOmitted === true));
  if (held !== undefined && !supersedes(heldVersion, incomingVersion) && !incomingFillsHeld) {
    return heldVersion === incomingVersion ? withAskEvidence(held, incoming) : held;
  }
  return mergeReplacedItem(held, incoming);
}

// fillsAskEvidence reports whether incoming supplies an ask-resolution field
// the held row lacks. The two fields arrive independently — a bounded read can
// carry the legacy count while omitting the call list — so each is tested on
// its own. Gating on both being absent let a held count block the call list
// that a later refresh of the SAME item version supplies (#6323).
function fillsAskEvidence(held: ItemModel, incoming: ItemModel): boolean {
  const missingCalls = held.resolvedAskCalls === undefined && incoming.resolvedAskCalls !== undefined;
  const missingCount = held.resolvedAskLegacyCount === undefined && incoming.resolvedAskLegacyCount !== undefined;
  return missingCalls || missingCount;
}

// withAskEvidence returns the held row plus only the evidence it lacks. Text,
// identity and every other field stay the held row's: this exists to fill an
// absence, not to replace a row the version rule chose to keep. The text
// presence marker is non-enumerable, so a spread drops it; without
// copyItemTextPresence the held row would come back reading as an
// authoritative empty settle and block the local text reconciliation that is
// still owed for it.
export function withAskEvidence(held: ItemModel, incoming: ItemModel): ItemModel {
  if (!fillsAskEvidence(held, incoming)) return held;
  const filled: ItemModel = copyItemTextPresence(held, { ...held });
  if (held.resolvedAskCalls === undefined && incoming.resolvedAskCalls !== undefined) {
    filled.resolvedAskCalls = incoming.resolvedAskCalls.map((call) => ({ ...call }));
  }
  if (held.resolvedAskLegacyCount === undefined && incoming.resolvedAskLegacyCount !== undefined) {
    filled.resolvedAskLegacyCount = incoming.resolvedAskLegacyCount;
  }
  // The identity-only marker is non-enumerable too, so the spread drops it.
  // A placeholder that gains evidence must stay a placeholder: without the
  // marker a later same-version refresh can no longer take the upgrade path
  // that would restore its body, so the fill would destroy the evidence that
  // fixes the row.
  return itemIsIdentityOnly(held) ? markItemIdentityOnly(filled) : filled;
}

/** Applies the recorded turn-version precedence while keeping hydrated items owned by history. */
export function mergeTranscriptTurnVersioned(held: TurnModel | undefined, incoming: TurnModel): TurnModel {
  if (held !== undefined && !supersedes(held.version, incoming.version)) return held;
  return { ...incoming, items: held?.items ?? [] };
}

/** Merges genuine local reader rows into versioned history using the reducer's normal fold rules. */
export function mergeTranscriptReaderWindow<M extends ThreadModel>(
  model: M,
  turns: readonly TurnModel[],
): ThreadModel & ModelExtras<M> {
  if (!model.history || turns.length === 0) return publicModel<M>(model);
  const fragment: HistoryFragment = {
    turns: turns.map(({ items: _items, ...turn }) => ({ ...turn, items: [] })),
    items: turns.flatMap((turn) => turn.items),
  };
  const history = { ...model.history, turns: mergeHistory(model.history.turns, fragment) };
  return publicModel<M>(withDisplay(model, history, model.overlay ?? {}));
}

// Where a turn sits: its first item's position, or, for a turn that holds no
// item yet, the entry its version names.
function turnPosition(turn: TurnModel): ThreadItemPosition | undefined {
  return turn.items[0]?.position ?? (turn.version === undefined ? undefined : { entry: turn.version, item: 0 });
}

// The number of items that sort before position: the index a new item at
// position is inserted at, and one past the last item preceding it. An
// upper-bound search (<=, not <): a new arrival whose position TIES an
// already-held item's — including the common case of two items that both
// carry no position at all, where comparePositions reads every such pair as
// equal — inserts after every item already at that position, preserving
// arrival order, rather than jumping to the front of the tied run.
function itemsBefore(
  items: readonly ItemModel[],
  position: ThreadItemPosition | undefined,
  order?: readonly number[],
): number {
  let low = 0;
  let high = items.length;
  while (low < high) {
    const mid = (low + high) >>> 1;
    if (comparePositions(items[order?.[mid] ?? mid]?.position, position) <= 0) low = mid + 1;
    else high = mid;
  }
  return low;
}

// The higher version wins; a held item or turn without a version (an older
// read's) always yields.
function supersedes(held: number | undefined, incoming: number | undefined): boolean {
  return held === undefined || (incoming !== undefined && incoming > held);
}

interface HistoryFragment {
  turns: TurnModel[]; // turn scalars, items empty
  items: ItemModel[];
}

// Flattens wire turns into turn scalars and the items they carry. An item
// without its own turnId belongs to the turn that carried it.
export function splitWireTurns(turns: readonly Turn[], imageSessionRoute: string | undefined): HistoryFragment {
  const fragment: HistoryFragment = { turns: [], items: [] };
  for (const turn of turns) {
    fragment.turns.push({ ...wireToTurnScalars(turn), items: [] });
    for (const wire of turn.items ?? []) {
      const item = wireItemToModel(wire, imageSessionRoute);
      if (item.turnId === "") item.turnId = turn.id;
      fragment.items.push(item);
    }
  }
  return fragment;
}

export function wireFragment(
  turns: readonly Turn[] | undefined,
  items: readonly ThreadItem[] | undefined,
  imageSessionRoute: string | undefined,
): HistoryFragment {
  return {
    turns: (turns ?? []).map((turn) => ({ ...wireToTurnScalars(turn), items: [] })),
    items: (items ?? []).map((item) => wireItemToModel(item, imageSessionRoute)),
  };
}

// Slots stay stable through inserts. Only a middle insert needs a separate
// order, so an ordered read can append directly to the turn's items.
interface TurnItemMerge {
  slots?: Map<string, number>;
  order?: number[];
  writable?: TurnModel;
}

// Merges a fragment into recorded turns by version. A turn or item history
// does not hold is added, unless heldOnly (a daemonless read's `changes`,
// which refresh held items and never add pages the client did not load).
// Returns turns itself when nothing changed, and keeps every untouched turn
// by reference.
export function mergeHistory(
  turns: TurnModel[],
  fragment: HistoryFragment,
  heldOnly = false,
  fullBodyView = true,
): TurnModel[] {
  const byId = new Map(turns.map((turn) => [turn.id, turn]));
  const itemMerges = new Map<string, TurnItemMerge>();
  let changed = false;
  for (const incoming of fragment.turns) {
    if (incoming.id === "") continue;
    const held = byId.get(incoming.id);
    if (held ? !supersedes(held.version, incoming.version) : heldOnly) continue;
    byId.set(incoming.id, { ...incoming, items: held?.items ?? [] });
    changed = true;
  }
  for (const incoming of fragment.items) {
    // A recorded item always names its turn; one that does not has none to join.
    if (incoming.turnId === "") continue;
    const held = byId.get(incoming.turnId);
    if (!held && heldOnly) continue;
    const turn = held ?? { id: incoming.turnId, status: "inProgress", items: [] };
    let edit = itemMerges.get(turn.id);
    // A single update can stop at the first match. Index only on a second lookup.
    if (!edit) {
      edit = {};
      itemMerges.set(turn.id, edit);
    } else if (!edit.slots) {
      const slots = new Map<string, number>();
      turn.items.forEach((item, index) => {
        const key = itemIdentity(item);
        if (!slots.has(key)) slots.set(key, index);
      });
      edit.slots = slots;
    }
    const identity = itemIdentity(incoming);
    const slots = edit.slots;
    const slotOf = (key: string): number =>
      slots ? (slots.get(key) ?? -1) : turn.items.findIndex((item) => itemIdentity(item) === key);
    let index = slotOf(identity);
    // A row held without a transcript key is the row an update names by its key.
    if (index === -1 && incoming.transcriptKey !== undefined) {
      const bare = slotOf(incoming.id);
      if (bare !== -1 && turn.items[bare]?.transcriptKey === undefined) index = bare;
    }
    const heldItem = turn.items[index];
    // One decision, not two. The same function the entry-cache merge uses
    // resolves version precedence, an identity upgrade and the same-version
    // ask-evidence fill (#6323) together; re-deriving any of them here is how
    // the upgrade and the fill came to disagree, with a pruned placeholder
    // gaining evidence but keeping an empty body the refresh supplied.
    // A held row with no recorded version must still pass through the merge:
    // `supersedes` already gives the incoming row precedence there, and the
    // omission-tolerant merge is what stops a sparse tool update from erasing
    // output or images the reader already has, or a text-omitting update from
    // blanking the row.
    const merged =
      index === -1 || heldItem === undefined
        ? incoming
        : mergeTranscriptItemVersioned(heldItem, heldItem.version, incoming, incoming.version ?? 0, fullBodyView);
    if (index === -1 ? heldOnly : merged === heldItem) continue;
    // Copy a turn's items once per merge, then edit the copy in place.
    if (!edit.writable) {
      edit.writable = { ...turn, items: [...turn.items] };
      byId.set(turn.id, edit.writable);
      changed = true;
    }
    const items = edit.writable.items;
    if (index === -1) {
      const slot = items.length;
      const at = itemsBefore(items, incoming.position, edit.order);
      if (!edit.slots) {
        items.splice(at, 0, incoming);
        continue;
      }
      if (at !== slot) edit.order ??= [...items.keys()];
      edit.order?.splice(at, 0, slot);
      edit.slots.set(identity, slot);
      items.push(incoming);
    } else {
      items[index] = merged;
      edit.slots?.set(identity, index);
    }
  }
  if (!changed) return turns;
  for (const { writable, order } of itemMerges.values()) {
    if (writable && order) writable.items = order.map((slot) => writable.items[slot] as ItemModel);
  }
  return [...byId.values()].sort((left, right) => comparePositions(turnPosition(left), turnPosition(right)));
}

// Whether a fragment is an outline view. Stripped body rows are the only
// signal: a full-body window keeps the equal-version identity upgrade.
function fragmentHasOutlineRows(fragment: HistoryFragment): boolean {
  return fragment.items.some((item) => item.bodyOmitted === true);
}

// History merges replace any item list they edit, so an item list cleanup has
// inspected stays clean by reference.
const cleanItemArrays = new WeakSet<ItemModel[]>();

// Drops the items a predicate rejects, removing a turn left with no items and
// preserving the reference of every untouched turn. Returns turns itself when
// it drops nothing. When cleanItems is given, item lists already inspected are
// skipped and inspected lists are remembered.
function filterTurnItems(
  turns: TurnModel[],
  keep: (item: ItemModel) => boolean | undefined,
  cleanItems?: WeakSet<ItemModel[]>,
): TurnModel[] {
  let changed = false;
  const kept: TurnModel[] = [];
  for (const turn of turns) {
    if (cleanItems?.has(turn.items)) {
      kept.push(turn);
      continue;
    }
    const items = turn.items.filter(keep);
    if (items.length === turn.items.length) {
      cleanItems?.add(turn.items);
      kept.push(turn);
      continue;
    }
    changed = true;
    if (items.length > 0) {
      cleanItems?.add(items);
      kept.push({ ...turn, items });
    }
  }
  return changed ? kept : turns;
}

// Drops rows a previous read marked ephemeralFlush. Every read re-delivers a
// live flush row while it is still ephemeral, so a read whose snapshot grew
// past held history supersedes the copy held until then.
export function withoutEphemeralFlushRows(turns: TurnModel[]): TurnModel[] {
  return filterTurnItems(turns, (item) => item.ephemeralFlush !== true, cleanItemArrays);
}

// A delta answers changes against the held snapshot, so it can name rows the
// client never loaded: appends past the held window, and in-place updates to
// older rows outside it. Only rows at or after the oldest held position extend
// the loaded range; inserting an older one would leave a hole between it and
// the page the client holds. A row with no position cannot be placed, so the
// merge inserts it as a full read would.
function withinLoadedRange(fragment: HistoryFragment, oldest: ThreadItemPosition | undefined): HistoryFragment {
  if (oldest === undefined) return fragment;
  const atOrAfter = (position: ThreadItemPosition | undefined) =>
    position === undefined || comparePositions(position, oldest) >= 0;
  const turns = fragment.turns.filter((turn) => atOrAfter(turnPosition(turn)));
  const items = fragment.items.filter((item) => atOrAfter(item.position));
  return turns.length === fragment.turns.length && items.length === fragment.items.length ? fragment : { turns, items };
}

export function fragmentRange(items: readonly ItemModel[]): [ThreadItemPosition, ThreadItemPosition] | undefined {
  let first: ThreadItemPosition | undefined;
  let last: ThreadItemPosition | undefined;
  for (const item of items) {
    if (!item.position) continue;
    if (!first || comparePositions(item.position, first) < 0) first = item.position;
    if (!last || comparePositions(item.position, last) > 0) last = item.position;
  }
  return first && last ? [first, last] : undefined;
}

// An authoritative read replaces what it returned: held items in [from, to]
// (to undefined: through the end of history) are dropped before the read's
// own items merge in, and a turn left with no items goes with them.
function dropItemsInRange(
  turns: TurnModel[],
  from: ThreadItemPosition,
  to?: ThreadItemPosition,
  keep?: (item: ItemModel) => boolean,
): TurnModel[] {
  const inRange = (position: ThreadItemPosition | undefined) =>
    position !== undefined &&
    comparePositions(position, from) >= 0 &&
    (to === undefined || comparePositions(position, to) <= 0);
  return filterTurnItems(turns, (item) => !inRange(item.position) || keep?.(item));
}

function newerPageObservation(
  history: HistoryState,
  position: ThreadItemPosition | undefined,
  snapshot: number,
): boolean {
  return (
    position !== undefined &&
    (history.replacementScopes ?? []).some(
      (scope) =>
        scope.representedSnapshot > snapshot &&
        comparePositions(position, scope.from) >= 0 &&
        comparePositions(position, scope.to) <= 0,
    )
  );
}

// The highest entry ordinal a response reported: the boundary of the entries
// its replacement can have omitted. Item and turn versions use that ordinal
// scale, while a snapshot length counts transcript bytes.
function servedCutOrdinal(fresh: HistoryFragment): number {
  let highest = 0;
  for (const item of fresh.items) highest = Math.max(highest, item.version ?? 0);
  for (const turn of fresh.turns) highest = Math.max(highest, turn.version ?? 0);
  return highest;
}

// A response or notification that is not authoritative for the range it
// covers cannot re-add an identity a newer page observation has already
// omitted.
export function withoutNewerPageOmissions(
  history: HistoryState,
  fragment: HistoryFragment,
  snapshot: number,
): HistoryFragment {
  const items = fragment.items.filter((item) => !newerPageObservation(history, item.position, snapshot));
  return items.length === fragment.items.length ? fragment : { ...fragment, items };
}

// Replacement removes omitted identities, not the held version of an identity
// the response still names, nor an item recorded after the entries it
// returned. An older observation cannot undo a newer range.
function replaceObservedWindow(
  history: HistoryState,
  fresh: HistoryFragment,
  from: ThreadItemPosition,
  to: ThreadItemPosition | undefined,
  snapshot: number,
  fullBodyView: boolean,
): TurnModel[] {
  // Whatever the shape, the highest ordinal the response reported bounds what
  // its replacement can have omitted: a held item recorded after it survives.
  const cutOrdinal = servedCutOrdinal(fresh);
  const key = (item: ItemModel) => JSON.stringify([item.turnId, itemIdentity(item)]);
  const heldKeys = new Set(history.turns.flatMap((turn) => turn.items.map(key)));
  const items = fresh.items.filter(
    (item) => heldKeys.has(key(item)) || !newerPageObservation(history, item.position, snapshot),
  );
  const returnedKeys = new Set(items.map(key));
  const returnedTurns = new Set(items.map((item) => item.turnId));
  const originalTurns = new Set(fresh.items.map((item) => item.turnId));
  const heldTurns = new Set(history.turns.map((turn) => turn.id));
  const turns = dropItemsInRange(
    history.turns,
    from,
    to,
    (item) =>
      returnedKeys.has(key(item)) ||
      (item.version ?? 0) > cutOrdinal ||
      newerPageObservation(history, item.position, snapshot),
  );
  return mergeHistory(
    turns,
    {
      items,
      turns: fresh.turns.filter(
        (turn) => !originalTurns.has(turn.id) || returnedTurns.has(turn.id) || heldTurns.has(turn.id),
      ),
    },
    false,
    fullBodyView,
  );
}

function observePageRange(
  scopes: HistoryState["replacementScopes"],
  from: ThreadItemPosition,
  to: ThreadItemPosition,
  representedSnapshot: number,
  representedOrdinal: number,
): NonNullable<HistoryState["replacementScopes"]> {
  const held = scopes ?? [];
  if (
    held.some(
      (scope) =>
        scope.representedSnapshot >= representedSnapshot &&
        comparePositions(scope.from, from) <= 0 &&
        comparePositions(scope.to, to) >= 0,
    )
  )
    return held;
  return [
    ...held.filter(
      (scope) =>
        !(
          representedSnapshot >= scope.representedSnapshot &&
          comparePositions(from, scope.from) <= 0 &&
          comparePositions(to, scope.to) >= 0
        ),
    ),
    { from, to, representedSnapshot, representedOrdinal },
  ];
}

// Drops the overlay state history now covers: a stream once history holds an
// item of its round, a preview once history holds the agentMessage of its
// communicate call, and a tool's execution state once its history item carries
// the completing TOOL_RESULTS entry. A notice already laid into history owns
// its row there, so its live copy goes too. Returns overlay itself when
// nothing is covered.
export function pruneCoveredOverlay(
  turns: readonly TurnModel[],
  overlay: Record<string, OverlayItem>,
): Record<string, OverlayItem> {
  if (Object.keys(overlay).length === 0) return overlay;
  const rounds = new Set<string>();
  const communicated = new Set<string>();
  const completed = new Set<string>();
  const unrecordedNotices = new Set(
    Object.values(overlay)
      .filter((item) => item.kind === "notice")
      .map((item) => itemIdentity(item.item)),
  );
  for (const turn of turns) {
    for (const item of turn.items) {
      if (unrecordedNotices.size > 0) unrecordedNotices.delete(itemIdentity(item));
      if (item.roundId) rounds.add(item.roundId);
      if ((item.type === "agentMessage" || isQuietYield(item)) && item.callId) communicated.add(item.callId);
      if (item.completedAtEntry && item.transcriptKey) completed.add(item.transcriptKey);
    }
  }
  const covered = (item: OverlayItem): boolean => {
    switch (item.kind) {
      case "stream":
        return item.roundId !== undefined && rounds.has(item.roundId);
      case "preview":
        return item.callId !== undefined && communicated.has(item.callId);
      case "tool":
        return item.historyKey !== undefined && completed.has(item.historyKey);
      case "notice":
        return !unrecordedNotices.has(itemIdentity(item.item));
      default:
        return false;
    }
  };
  return filterOverlay(overlay, covered);
}

// Drops the overlay items drop names; returns overlay itself when none go.
export function filterOverlay(
  overlay: Record<string, OverlayItem>,
  drop: (item: OverlayItem) => boolean,
): Record<string, OverlayItem> {
  const entries = Object.entries(overlay);
  const kept = entries.filter(([, item]) => !drop(item));
  return kept.length === entries.length ? overlay : Object.fromEntries(kept);
}

// A new stream fragment replaces its overlay object. Rebuilding that turn
// can keep its other items, such as anchored notices, in the settled prefix.
const displayedOverlayItems = new WeakMap<OverlayItem, { route: string | undefined; item: ItemModel }>();

// A display item the overlay contributes on its own: a stream, preview,
// notice, or a tool whose history item is not held.
function overlayDisplayItem(overlayItem: OverlayItem, imageSessionRoute: string | undefined): ItemModel {
  const held = displayedOverlayItems.get(overlayItem);
  if (held && held.route === imageSessionRoute) return held.item;
  const item = wireItemToModel(overlayItem.item, imageSessionRoute);
  item.overlayKey = overlayItem.key;
  if (item.turnId === "" && overlayItem.turnId) item.turnId = overlayItem.turnId;
  if (overlayItem.anchor) item.position = { ...overlayItem.anchor };
  // A live (status inProgress) agentMessage/reasoning item renders only from
  // pendingText (AgentMessageItem.tsx, RawItemView.tsx) - pendingText has no
  // wire counterpart (types.gen.ts's ThreadItem carries none), so it never
  // survives wireItemToModel. Each new overlay fragment supplies the
  // accumulated text for its display item.
  if (item.status === "inProgress" && item.text) item.pendingText = [item.text];
  displayedOverlayItems.set(overlayItem, { route: imageSessionRoute, item });
  return item;
}

// A tool's execution state laid over its in-progress history item: running
// output, status, held images, and a running code cell's live phase raw. The
// item keeps its id and version.
function layOverHistoryItem(item: ItemModel, overlayItem: OverlayItem): ItemModel {
  const source = settledWriteArguments(overlayItem);
  const liveRaw = liveCodeCallRaw({ toolName: item.toolName, raw: overlayItem.item.raw });
  return copyItemTextPresence(item, {
    ...item,
    ...(source === undefined ? {} : { argumentsJSON: source }),
    ...(liveRaw === undefined ? {} : { raw: liveRaw }),
    output: overlayItem.item.output ?? item.output,
    status: overlayItem.item.status ?? item.status,
    outputImages: outputImagesToItemImages(overlayItem.item.outputImages) ?? item.outputImages,
    overlayKey: overlayItem.key,
  });
}

// A settled successful write_file's overlay carries the literal source the hub
// recovered; the recorded opener still holds the model's bytes.
function settledWriteArguments(overlayItem: OverlayItem): string | undefined {
  const item = overlayItem.item;
  if (item.toolName !== "write_file" || item.status !== "completed") return undefined;
  return str(parseArgs(item.argumentsJson), "content") === undefined ? undefined : item.argumentsJson;
}

// What produced a display turn that carries overlay items: its recorded turn
// (undefined for a placeholder) and the overlay items laid into it. A display
// turn whose inputs are unchanged is reused, so a delta on one turn leaves
// every other turn's reference alone. A turn with no overlay item is its
// recorded turn itself and needs no entry.
interface DisplayTurnSource {
  recorded: TurnModel | undefined;
  overlay: readonly OverlayItem[];
}

export const displayTurnSources = new WeakMap<TurnModel, DisplayTurnSource>();

function sameOverlayItems(left: readonly OverlayItem[], right: readonly OverlayItem[]): boolean {
  return left.length === right.length && left.every((item, index) => item === right[index]);
}

// The turn holding the recorded item a tool's execution state lays over.
function toolHistoryTurn(overlayItem: OverlayItem, turns: readonly TurnModel[]): TurnModel | undefined {
  const holds = (turn: TurnModel) => turn.items.some((item) => item.transcriptKey === overlayItem.historyKey);
  const hinted = turns.find((turn) => turn.id === overlayItem.turnId);
  return hinted && holds(hinted) ? hinted : turns.find(holds);
}

// The turn holding the recorded item that precedes a notice's anchor across
// every turn (turns can interleave), or undefined when nothing precedes it.
function noticeHistoryTurn(anchor: ThreadItemPosition, turns: readonly TurnModel[]): TurnModel | undefined {
  let found: TurnModel | undefined;
  let preceding: ThreadItemPosition | undefined;
  for (const turn of turns) {
    const position = turn.items[itemsBefore(turn.items, anchor) - 1]?.position;
    if (position && (!preceding || comparePositions(position, preceding) > 0)) {
      found = turn;
      preceding = position;
    }
  }
  return found;
}

// The display turn that shows an overlay item: "" when it names no turn and
// none is running, and it is not shown.
function overlayTurnId(
  overlayItem: OverlayItem,
  turns: readonly TurnModel[],
  runningTurnId: string | undefined,
  transcriptStartLoaded: boolean,
): string {
  const fallback = overlayItem.turnId || overlayItem.item.turnId || runningTurnId || "";
  if (overlayItem.kind === "tool" && overlayItem.historyKey) {
    return toolHistoryTurn(overlayItem, turns)?.id ?? fallback;
  }
  if (overlayItem.kind === "notice" && overlayItem.anchor) {
    const held = noticeHistoryTurn(overlayItem.anchor, turns);
    if (held) return held.id;
    // The notice's own turn is the id its producer stamped on it. The running
    // turn is not: a notice emitted while no turn ran names no turn, and a
    // newer unrelated turn must not adopt it.
    const ownTurnId = overlayItem.turnId || overlayItem.item.turnId || "";
    if (turns.length === 0) return ownTurnId || SYSTEM_PRELUDE_TURN_ID;
    // Nothing loaded precedes the anchor. Entries missing before the first
    // visible item may be the notice's true owner, so the first visible turn
    // is not evidence. Show the notice only where its own turn places it: a
    // not-yet-loaded own turn, or the transcript's start once the source has
    // named the end of older history. Otherwise keep it in the overlay until a
    // page supplies its predecessor.
    if (ownTurnId !== "" && (ownTurnId === runningTurnId || turns.some((turn) => turn.id === ownTurnId))) {
      return ownTurnId;
    }
    const earliest = earliestPosition(turns);
    if (earliest === undefined) return turns[0]?.id ?? (ownTurnId || SYSTEM_PRELUDE_TURN_ID);
    return earliest.entry <= 1 && transcriptStartLoaded ? (turns[0]?.id ?? "") : "";
  }
  return fallback;
}

export function buildDisplayTurn(
  id: string,
  source: DisplayTurnSource,
  imageSessionRoute: string | undefined,
): TurnModel {
  const laid = new Map<string, OverlayItem>();
  const trailing: ItemModel[] = [];
  let items = source.recorded?.items ?? [];
  let notices: ItemModel[] | undefined;
  for (const overlayItem of source.overlay) {
    if (overlayItem.kind === "notice") {
      notices ??= [];
      notices.push(overlayDisplayItem(overlayItem, imageSessionRoute));
    } else if (
      overlayItem.kind === "tool" &&
      overlayItem.historyKey &&
      source.recorded?.items.some((item) => item.transcriptKey === overlayItem.historyKey)
    ) {
      laid.set(overlayItem.historyKey, overlayItem);
    } else {
      trailing.push(overlayDisplayItem(overlayItem, imageSessionRoute));
    }
  }
  if (laid.size > 0) {
    items = items.map((item) => {
      const overlayItem = item.transcriptKey === undefined ? undefined : laid.get(item.transcriptKey);
      return overlayItem && !item.completedAtEntry ? layOverHistoryItem(item, overlayItem) : item;
    });
  }
  // Identity-only rows are versioned placeholders whose bodies a background
  // pass reclaimed; they exist for history merging, never for the screen.
  // Filtering here, before the turn is registered, keeps displayTurnSources
  // pointing at the exact object a reader renders.
  items = withoutIdentityOnly(items);
  if (notices) {
    items = [...items];
    for (const notice of notices) items.splice(itemsBefore(items, notice.position), 0, notice);
  }
  const turn: TurnModel = {
    ...(source.recorded ?? { id, status: "inProgress" }),
    items: trailing.length > 0 ? [...items, ...trailing] : items,
  };
  displayTurnSources.set(turn, source);
  return turn;
}

// History merges and body reclamation replace the items array. A streaming
// reply can reuse its recorded rows without inspecting every tool again.
const visibleItems = new WeakMap<ItemModel[], ItemModel[]>();

function withoutIdentityOnly(items: ItemModel[]): ItemModel[] {
  if (items.length === 0) return items;
  const cached = visibleItems.get(items);
  if (cached) return cached;
  const shown = items.some(itemIsIdentityOnly) ? items.filter((item) => !itemIsIdentityOnly(item)) : items;
  visibleItems.set(items, shown);
  return shown;
}

// The display turns for recorded turns and an overlay: recorded turns in
// order, then a placeholder turn for each turn the overlay shows that history
// does not hold yet. previous is the model's current display, reused where a
// turn's inputs did not change.
function displayTurns(
  recorded: TurnModel[],
  overlay: Record<string, OverlayItem>,
  previous: readonly TurnModel[],
  imageSessionRoute: string | undefined,
  runningTurnId: string | undefined,
  transcriptStartLoaded: boolean,
): TurnModel[] {
  const visible = (turn: TurnModel): TurnModel => {
    const items = withoutIdentityOnly(turn.items);
    return items === turn.items ? turn : { ...turn, items };
  };
  const byTurn = new Map<string, OverlayItem[]>();
  for (const overlayItem of Object.values(overlay)) {
    const id = overlayTurnId(overlayItem, recorded, runningTurnId, transcriptStartLoaded);
    if (id === "") continue;
    const list = byTurn.get(id);
    if (list) list.push(overlayItem);
    else byTurn.set(id, [overlayItem]);
  }
  if (byTurn.size === 0) return visibleTurns(recorded, visible);
  const previousById = new Map(previous.map((turn) => [turn.id, turn]));
  const display = (id: string, recordedTurn: TurnModel | undefined): TurnModel => {
    const overlayItems = byTurn.get(id);
    if (!overlayItems && recordedTurn) return visible(recordedTurn);
    const source: DisplayTurnSource = { recorded: recordedTurn, overlay: overlayItems ?? [] };
    const prior = previousById.get(id);
    const priorSource = prior && displayTurnSources.get(prior);
    if (
      prior &&
      priorSource &&
      priorSource.recorded === recordedTurn &&
      sameOverlayItems(priorSource.overlay, source.overlay)
    ) {
      return prior;
    }
    return buildDisplayTurn(id, source, imageSessionRoute);
  };
  const turns = recorded.map((turn) => display(turn.id, turn));
  const held = new Set(recorded.map((turn) => turn.id));
  for (const id of byTurn.keys()) {
    if (!held.has(id)) turns.push(display(id, undefined));
  }
  return turns;
}

// Applies a display rule to every turn, keeping the array's identity when it
// changed none, so unchanged turns stay referentially stable for readers.
function visibleTurns(turns: TurnModel[], visible: (turn: TurnModel) => TurnModel): TurnModel[] {
  let changed = false;
  const shown = turns.map((turn) => {
    const next = visible(turn);
    if (next !== turn) changed = true;
    return next;
  });
  return changed ? shown : turns;
}

// Whether no daemon can finish a call this model shows as running: the session
// is shut down, on the word of a read its owner's absence backs. A saved read
// that stands in for an unanswered daemon says nothing about that daemon, and
// neither does a model put together without a read, which has no status.
function callsAreCutOff(model: ThreadModel): boolean {
  return SHUT_DOWN_STATUSES.has(model.status?.type) && !historyFallback(model.servingFacts);
}

// Each turn is read once and keeps one settled object, itself when nothing in
// it was cut off, so readers do not re-render unchanged turns.
const cutOffTurns = new WeakMap<TurnModel, TurnModel>();

// A cut-off call shows the status its interruption is recorded with once the
// session is restored. History keeps the call as recorded: a client compares
// versions, not statuses, and only the session's records settle it.
function withCutOffCalls(turn: TurnModel): TurnModel {
  let settled = cutOffTurns.get(turn);
  if (!settled) {
    const running = (item: ItemModel) => item.type === "commandExecution" && isInProgressStatus(item.status);
    settled = turn.items.some(running)
      ? {
          ...turn,
          items: turn.items.map((item) =>
            running(item) ? copyItemTextPresence(item, { ...item, status: "interrupted" }) : item,
          ),
        }
      : turn;
    cutOffTurns.set(turn, settled);
  }
  return settled;
}

export function modelImageSessionRoute(model: ThreadModel): string | undefined {
  return imageSessionRouteForSession(model.imageSessionId ?? model.threadId);
}

// Sets a model's history and overlay and derives its display turns. The
// overlay first loses whatever the history now covers.
//
// Cost: coverage and placement scan every held item (and toolHistoryTurn once
// per tool overlay not laid over a held item), so each history/updated, read
// and overlay upsert is O(held items x tool overlays). Deltas skip this
// (applyOverlayDelta). If long transcripts get sluggish, start here.
export function withDisplay<M extends ThreadModel>(
  model: M,
  history: HistoryState,
  overlay: Record<string, OverlayItem>,
): M & { history: HistoryState } {
  const shown = pruneCoveredOverlay(history.turns, overlay);
  const turns = displayTurns(
    history.turns,
    shown,
    model.turns,
    modelImageSessionRoute(model),
    model.runningTurnId,
    olderHistoryExhausted(model),
  );
  return {
    ...model,
    history,
    overlay: shown,
    turns: callsAreCutOff(model) ? visibleTurns(turns, withCutOffCalls) : turns,
  };
}

/**
 * Drops completed item payloads from an idle background model while retaining
 * identities needed for versioned upserts and overlay handoff pruning.
 * Mounted readers keep their own full model; active overlay items are rebuilt
 * through the same display projection used by ordinary notifications.
 */
export function pruneBackgroundHistoryBodies<M extends ThreadModel>(model: M): ThreadModel & ModelExtras<M> {
  if (!model.history) return publicModel<M>(model);
  const history = {
    ...model.history,
    turns: model.history.turns.map((turn) => ({
      ...turn,
      items: turn.items.map((item) =>
        markItemIdentityOnly(
          markItemTextOmitted({
            id: item.id,
            turnId: item.turnId,
            type: item.type,
            text: "",
            // The body is absent, so the row must hydrate like any other
            // omitted body before its text can be shown.
            bodyOmitted: true,
            // Pending-question owners still need resolution boundaries when
            // the body is absent, including the non-resolving human-note case.
            ...(item.type === "steering" && item.source !== undefined ? { source: item.source } : {}),
            ...(item.type === "steering" && item.steeringKind !== undefined ? { steeringKind: item.steeringKind } : {}),
            ...(item.transcriptKey === undefined ? {} : { transcriptKey: item.transcriptKey }),
            ...(item.position === undefined ? {} : { position: { ...item.position } }),
            ...(item.version === undefined ? {} : { version: item.version }),
            ...(item.roundId === undefined ? {} : { roundId: item.roundId }),
            ...(item.callId === undefined ? {} : { callId: item.callId }),
            ...(item.completedAtEntry === undefined ? {} : { completedAtEntry: item.completedAtEntry }),
            ...(item.transcriptEntryIndex === undefined ? {} : { transcriptEntryIndex: item.transcriptEntryIndex }),
          }),
        ),
      ),
    })),
  };
  return publicModel<M>(withDisplay(model, history, model.overlay ?? {}));
}

// The read identity a history update, resync push or page names. A resync the
// hub pushes itself names no epoch.
export interface HistorySignal {
  bootGeneration?: string;
  epoch?: number;
  incarnation?: string;
}

// What a signal does to held history. It compares against what an invalid
// thread awaits (the newest generation and epoch that invalidated it), so a
// signal re-arms an invalid thread only when it is newer still, and repeated
// updates from the awaited generation do not. "apply" on an invalid thread
// still means nothing merges.
export function classifySignal(held: HistoryState, signal: HistorySignal): "ignore" | "apply" | "invalidate" {
  const awaited = held.awaited ?? { bootGeneration: held.bootGeneration, epoch: held.epoch };
  const action =
    signal.bootGeneration === undefined
      ? "apply"
      : compareBootGeneration(awaited.bootGeneration, signal.bootGeneration);
  if (action === "ignore") return "ignore";
  if (action === "replace" || signal.epoch === undefined || signal.epoch > awaited.epoch) return "invalidate";
  if (signal.epoch < awaited.epoch) return "ignore";
  // Another incarnation invalidates a live thread. An invalid thread already
  // awaits a replacement, and pages from any incarnation but the pending one
  // are discarded.
  const live = held.invalidatedAtGeneration === undefined;
  return live && signal.incarnation !== undefined && signal.incarnation !== held.incarnation ? "invalidate" : "apply";
}

// Marks a thread invalid, or re-arms an invalid one: nothing merges until a
// latest-window response to a generation issued after this point replaces its
// whole history. Every invalidation moves the threshold to the newest issued
// generation, so a read in flight across a second resync is dropped too.
export function invalidated(history: HistoryState, signal: HistorySignal = {}): HistoryState {
  const awaited = history.awaited ?? { bootGeneration: history.bootGeneration, epoch: history.epoch };
  const bootGeneration = signal.bootGeneration ?? awaited.bootGeneration;
  // Epochs count again from zero in each boot generation.
  const sameBoot = compareBootGeneration(awaited.bootGeneration, bootGeneration) === "apply";
  const newIncarnation = signal.incarnation !== undefined && signal.incarnation !== history.incarnation;
  return {
    ...history,
    invalidatedAtGeneration: history.issuedGeneration,
    awaited: { bootGeneration, epoch: signal.epoch ?? (sameBoot ? awaited.epoch : 0) },
    ...(newIncarnation ? { pendingIncarnation: signal.incarnation } : {}),
  };
}

/**
 * Marks the thread invalid so the next latest-window response (one issued
 * after this call) replaces its whole history instead of merging. A store
 * calls it on reconnect, then issues that read. The model's own extras and any
 * deferred pages are kept.
 */
export function invalidateHistory<M extends ThreadModel>(model: M): ThreadModel & ModelExtras<M> {
  return publicModel<M>({ ...model, history: invalidated(model.history ?? EMPTY_HISTORY) });
}

export function historyIsLive(history: HistoryState | undefined): history is HistoryState {
  return history !== undefined && history.invalidatedAtGeneration === undefined;
}

/**
 * Records a new latest-window thread/read for the thread and returns the
 * request generation it carries (ThreadReadParams.requestGeneration). The
 * counter is per thread and never resets. A store keeps one latest-window read
 * per thread in flight; applyReadResponse drops any response to a generation
 * older than the newest issued, or issued before the thread was invalidated.
 * Backfill pages (thread/turns/list) carry no generation.
 */
export function issueLatestWindowRead<M extends ThreadModel>(
  model: M,
): { model: ThreadModel & ModelExtras<M>; requestGeneration: number } {
  const history = model.history ?? EMPTY_HISTORY;
  const requestGeneration = history.issuedGeneration + 1;
  return {
    model: publicModel<M>({ ...model, history: { ...history, issuedGeneration: requestGeneration } }),
    requestGeneration,
  };
}

/**
 * Records that the latest-window read issued as requestGeneration failed with
 * ErrorTranscriptHistoryFailed (errors.ts's isTranscriptHistoryFailedError).
 * The held history stays as it is and `history.failed` carries the one
 * diagnostic to show; nothing merges or replaces until a latest-window read
 * succeeds, while the overlay keeps updating. The error's generation and epoch
 * are never adopted. A failure that applies ends the thread's invalid state
 * (and what it awaited), so a store does not re-issue the read in a loop; the
 * next read comes from the next event (a resync, a reconnect, the user).
 * A failure of a superseded read (older than the newest issued, or issued
 * before the thread was last invalidated) is ignored and returns model itself,
 * so the read a later invalidation asked for is still issued.
 */
export function applyHistoryReadFailure<M extends ThreadModel>(
  model: M,
  diagnostic: string,
  requestGeneration: number,
): ThreadModel & ModelExtras<M> {
  const held = model.history ?? EMPTY_HISTORY;
  const superseded =
    requestGeneration < held.issuedGeneration ||
    (held.invalidatedAtGeneration !== undefined && requestGeneration <= held.invalidatedAtGeneration);
  if (superseded) return publicModel<M>(model);
  const { invalidatedAtGeneration: _ended, awaited: _awaited, ...history } = held;
  return publicModel<M>({ ...model, history: { ...history, failed: diagnostic } });
}

type ReadDisposition = "discard" | "replace" | "merge" | "delta-merge";

// The read identity fields readDisposition needs, structurally — satisfied by
// a wire ThreadReadResponse and, for applyReadModel below (a caller whose own
// service layer hydrates the wire response before the merge boundary), by a
// HistoryState the caller already holds.
interface ReadDispositionSignal {
  requestGeneration?: number;
  bootGeneration?: string;
  epoch?: number;
  snapshot?: { incarnation: string; length: number };
  deltaOnly?: boolean;
  replacedHeldHistory?: boolean;
}

// The identity-only half of readDisposition: replace/merge/discard from boot
// generation, epoch, incarnation and length alone, with no request-generation
// ordering at all. Shared by readDisposition (which layers request-generation
// ordering on top, for a caller that tracks one — issueLatestWindowRead) and
// applyReadModel (whose caller has no such generation to supply, so this is
// its own disposition outright — see that function's own doc comment for why
// a generation gate would misfire there).
function identityDisposition(held: HistoryState, identity: ReadIdentity): ReadDisposition {
  if (staleRead(held, identity)) return "discard";
  if (held.invalidatedAtGeneration !== undefined) return "replace";
  const action = compareBootGeneration(held.bootGeneration, identity.bootGeneration);
  if (action !== "apply") return "replace";
  // A restarted daemon can have lost the unsynced end of the same record, so
  // held rows and lengths count only within one epoch.
  if (identity.epoch !== held.epoch || identity.incarnation !== held.incarnation) return "replace";
  return identity.length < held.length ? "discard" : "merge";
}

// Whether an identity is stale relative to held history (what an invalid
// thread awaits, or what a live one holds), shared by both read dispositions.
// The boot-generation verdict always runs first: a restarted daemon's newer
// boot is applied even when its epoch restarts at zero, while a read from an
// older boot is stale no matter what epoch it names. Only an applied boot
// compares epochs; length and incarnation stay each disposition's own rule.
//
// Two absent boot generations compare equal without naming a boot. Within one
// boot epochs only grow, and the caller has already dropped every answer that a
// newer request or an invalidation superseded, so a lower epoch between them is
// a restarted count, not an old read. A read that names no record proves
// neither. A push has no request to order it, so classifySignal keeps ordering
// live updates and pages by epoch.
function staleRead(held: HistoryState, identity: ReadIdentity): boolean {
  const { bootGeneration, epoch } = held.awaited ?? held;
  const action = compareBootGeneration(bootGeneration, identity.bootGeneration);
  if (action !== "apply") return action === "ignore";
  if (identity.epoch >= epoch) return false;
  const bootsNamed = bootGeneration !== "" || identity.bootGeneration !== "";
  return bootsNamed || identity.incarnation === undefined;
}

// What a latest-window response does to held history. Request generations
// decide whether it applies at all; then the generation token, the epoch and
// the incarnation decide between replacing the whole history and merging.
export function readDisposition(held: HistoryState, resp: ReadDispositionSignal): ReadDisposition {
  const generation = resp.requestGeneration ?? 0;
  if (generation < held.issuedGeneration) return "discard";
  if (held.invalidatedAtGeneration !== undefined && generation <= held.invalidatedAtGeneration) return "discard";
  const identity = readIdentity(resp);
  if (historyFallback(resp)) return "merge";
  if (resp.replacedHeldHistory === true) return staleRead(held, identity) ? "discard" : "replace";
  if (resp.deltaOnly === true) {
    // A delta applies only against history the client still holds for the
    // same incarnation and epoch. Anything else is a stale response the
    // wire's heldSnapshot named, not a page to apply; a later full read
    // resynchronizes it.
    if (
      staleRead(held, identity) ||
      identity.epoch !== held.epoch ||
      identity.incarnation !== held.incarnation ||
      identity.length < held.length
    ) {
      return "discard";
    }
    return "delta-merge";
  }
  return identityDisposition(held, identity);
}

/**
 * Applies a latest-window thread/read response (one issued through
 * issueLatestWindowRead) to a model holding versioned history:
 * - a response to an older request generation than the newest issued, or to one
 *   issued before the thread was invalidated, is discarded;
 * - a lower boot generation, an older epoch of a named boot, or the same
 *   incarnation and epoch with a shorter length is discarded;
 * - an invalid thread, another generation token, another epoch or another
 *   incarnation replaces the whole history, then applies any pages deferred
 *   for that incarnation;
 * - otherwise it merges by version; an authoritative (daemonless) response
 *   first drops every held item from its first position on; `changes` (held
 *   items and turns outside the window whose version grew) merge into held
 *   history only.
 * The thread's own fields, the overlay (resp.overlay) and the running turn are
 * always the response's, and a successful read ends a failed-history state.
 * A discarded response returns model itself.
 */
export function applyReadResponse<M extends ThreadModel>(
  model: M,
  resp: ThreadReadResponse,
  now: number,
  // The caller's frontier verdict. A read that did not ask for history (the
  // hub omits OlderCursor and Snapshot for includeTurns:false) must pass
  // "unknown": its absent cursor is not a source-named end of history.
  frontier: OlderFrontier = frontierFromCursor(resp),
  // Wait stamps the caller's post-cut tail already installed live (finding:
  // a start accepted after this read's cut must survive the read's own
  // wait-free reconciliation). Absent for every ordinary caller.
  postCutWaitStamps?: ReadonlySet<number>,
): ThreadModel & ModelExtras<M> {
  const held = model.history ?? EMPTY_HISTORY;
  const disposition = readDisposition(held, resp);
  if (disposition === "discard") return publicModel<M>(model);
  const fallback = historyFallback(resp);
  const fields = withHeldWaitingInput(threadFields(resp, model.ref, now), model);
  const imageSessionRoute = imageSessionRouteForSession(fields.imageSessionId ?? fields.threadId);
  const fresh = splitWireTurns(resp.thread.turns ?? [], imageSessionRoute);
  let turns: TurnModel[];
  const readPaging = { olderCursor: resp.olderCursor, olderFrontier: frontier };
  let olderPaging: OlderPaging = readPaging;
  if (disposition === "replace") {
    turns = mergeHistory([], fresh);
  } else if (disposition === "delta-merge") {
    // A delta names only what changed: held rows stay, minus the previous
    // read's ephemeral flush rows the next read re-delivers. Its changes can
    // append rows recorded since the held snapshot, which the client has never
    // loaded; a change before the loaded range belongs to a page it did not
    // load. The delta's window is not a page range and says nothing about
    // older history.
    turns = withoutEphemeralFlushRows(held.turns);
    if (resp.changes) {
      const changes = wireFragment(resp.changes.turns, resp.changes.items, imageSessionRoute);
      turns = mergeHistory(turns, withinLoadedRange(changes, earliestPosition(turns)), false, false);
    }
    olderPaging = heldOlderPaging(model);
  } else {
    const window = fragmentRange(fresh.items);
    const observed = historyReplacesWindow(resp) && historyServingFacts(resp)?.servedFrom !== undefined;
    turns = observed
      ? replaceObservedWindow(
          held,
          fresh,
          window?.[0] ?? { entry: 0, item: 0 },
          undefined,
          resp.snapshot?.length ?? 0,
          !fragmentHasOutlineRows(fresh),
        )
      : historyReplacesWindow(resp)
        ? dropItemsInRange(held.turns, window?.[0] ?? { entry: 0, item: 0 })
        : held.turns;
    olderPaging = olderPagingAfterRead(model, turns, window, readPaging, fallback);
    if (!observed)
      turns = mergeHistory(
        turns,
        fallback ? withoutNewerPageOmissions(held, fresh, resp.snapshot?.length ?? 0) : fresh,
        false,
        !fragmentHasOutlineRows(fresh),
      );
    if (resp.changes) {
      turns = mergeHistory(turns, wireFragment(resp.changes.turns, resp.changes.items, imageSessionRoute), true, false);
    }
  }
  const generation = resp.requestGeneration ?? 0;
  const history: HistoryState = {
    ...(historyFallback(resp) ? retainedReadIdentity(undefined, held) : readIdentity(resp)),
    appliedGeneration: generation,
    issuedGeneration: Math.max(held.issuedGeneration, generation),
    deferredPages: [],
    ...((disposition === "merge" || disposition === "delta-merge") && held.replacementScopes
      ? { replacementScopes: held.replacementScopes }
      : {}),
    turns,
  };
  const {
    runningTurnId: _previous,
    servingFacts: _previousFacts,
    pendingAcpPermissions: _previousPermissions,
    harness: _previousHarness,
    // Fresh-authoritative with the harness identity: a read without the
    // title means the serving owner no longer reports a failed generation.
    failureTitle: _previousFailureTitle,
    harnessFailure: _previousHarnessFailure,
    waitingInputUnknown: _previousWaitingInputUnknown,
    startsDue: _previousStartsDue,
    ...base
  } = model;
  // The spread keeps any field this read omits. A snapshot that no longer
  // advertises a served root (artifacts, scratch) must clear the previous
  // one, or link actions stay aimed at a directory the hub no longer serves.
  const clearedArtifacts = fields.artifactsDir === undefined ? { artifactsDir: undefined } : {};
  const clearedScratch = fields.scratchDir === undefined ? { scratchDir: undefined } : {};
  // A read is the authority on whether a wait is still running, and it omits
  // what has ended: the spread below keeps any field a read does not name, so a
  // quota retry retained through a disconnect would survive a read that shows
  // the call resumed (another client switched models, the turn went on to a
  // long tool). Thread.evener is required on the wire (types.gen.ts), so a
  // snapshot naming no resume time genuinely means no wait, not "not asked".
  // Retire the retry here rather than leaving it to the frame clock or to the
  // next model-output notification; a live evener/thread/modelRetry arriving
  // AFTER this read still speaks, which is the pane-open-when-the-limit-hits
  // case this fix must keep working.
  // The read's failure summary is the authority on which wait stands; its
  // stamp orders that authority against the wait the model still holds. See
  // reconcileQuotaWait for the dispositions. Only its explicit retireChip
  // verdict may drop the held chip: the equal-stamp refresh keeps the chip
  // and its receipt time, an ordinary retry is not this reconciliation's to
  // retire, and the wait-free clear below keeps its own long-standing rule.
  const quotaWait = reconcileQuotaWait(
    model,
    {
      ...fields,
      bootGeneration: resp.bootGeneration,
      runningTurnId: resp.thread.evener.activeTurnId,
      turns,
      fallback,
    },
    postCutWaitStamps,
  );
  const retireQuotaRetry = quotaWait.retireChip === true;
  const { modelRetry: _retainedRetry, ...baseWithoutRetry } = base;
  const carried = retireQuotaRetry ? baseWithoutRetry : base;
  let next = withRetryOutputBaseline(
    model,
    withDisplay(
      {
        ...carried,
        ...fields,
        ...quotaWait,
        ...clearedArtifacts,
        ...clearedScratch,
        ...runningTurn(resp.thread),
        olderRebase: undefined,
        olderGap: undefined,
        ...olderPaging,
      },
      history,
      overlayRecord(resp.overlay),
    ),
    readIsNonLive({ bootGeneration: resp.bootGeneration, fallback }),
  );
  for (const deferred of held.deferredPages) {
    if (deferred.snapshot?.incarnation === history.incarnation) {
      next = mergeVersionedPage(next, next.history, deferred, false);
    }
  }
  return publicModel<M>(next);
}

// Splits turns already merged into TurnModel[] back into a HistoryFragment
// (turn scalars, items) — the shape mergeHistory folds in applyReadModel
// below, mirroring splitWireTurns for a caller whose input is an
// already-hydrated model rather than a wire response.
function turnModelsToFragment(turns: readonly TurnModel[]): HistoryFragment {
  return {
    turns: turns.map((turn) => ({ ...turn, items: [] })),
    // mergeHistory joins each item to its turn by item.turnId alone (never by
    // array nesting) — splitWireTurns backfills a blank one from the
    // containing wire turn for exactly this reason. A model hydrated outside
    // this package's own versioned path (a caller's pre-v6 display model, or
    // a legacy hydrate with no snapshot) can carry items whose turnId was
    // never stamped at all — nesting was the only membership signal there —
    // so the same backfill runs here, or every such item joins the same
    // synthetic turnId-"" turn instead of the one that actually holds it.
    items: turns.flatMap((turn) => turn.items.map((item) => (item.turnId ? item : { ...item, turnId: turn.id }))),
  };
}

interface ReadModelSignal {
  readonly deltaOnly?: boolean;
  readonly replacedHeldHistory?: boolean;
  /** The read was requested after the held history was last invalidated. */
  readonly issuedAfterInvalidation?: boolean;
}

// readDisposition for a caller with no request-generation protocol of its
// own (see applyReadModel's doc comment: no issueLatestWindowRead, no
// requestGeneration on the wire request, so appliedGeneration is always the
// held value and never advances). readDisposition's own generation gates
// (`generation < held.issuedGeneration`, `generation <= held.invalidatedAtGeneration`)
// assume a caller that bumps issuedGeneration BEFORE every read and echoes it
// back — exactly the thing this caller cannot do, so gating discard/replace
// on it would silently freeze an invalidated thread forever (a resync sets
// invalidatedAtGeneration to whatever is currently held, and every later read
// arrives at that SAME value, never a higher one, so `generation <=
// invalidatedAtGeneration` never clears). Once invalidated, this instead
// classifies the fresh read's own identity directly: an ignorable boot
// generation/epoch (older or equal to what invalidated it) still discards,
// but anything else — the fresh read's own snapshot, whatever it is —
// resolves the invalidation, since it is the only signal this caller has.
// A lower epoch without boot generations is the one identity that needs the
// caller's word: only a read issued after the invalidation can come from a
// later boot than the invalidating signal. A live thread needs none, because
// its epoch came from a read and the caller drops answers older than that one.
function readModelDisposition(
  held: HistoryState,
  freshHistory: HistoryState | undefined,
  readSignal?: ReadModelSignal,
): ReadDisposition {
  if (freshHistory === undefined) return "merge";
  if (held.invalidatedAtGeneration !== undefined && readSignal?.issuedAfterInvalidation !== true) {
    const { bootGeneration, epoch } = freshHistory;
    if (classifySignal(held, { bootGeneration, epoch }) === "ignore") return "discard";
  }
  if (readSignal?.replacedHeldHistory === true) {
    // A read that replaced the held history is the authority on its window;
    // an older identity is still a response the wire disowned.
    return staleRead(held, freshHistory) ? "discard" : "replace";
  }
  if (readSignal?.deltaOnly === true) {
    // Same rule as readDisposition: a delta applies only against history the
    // client still holds for the same incarnation and epoch. Anything else is
    // a stale response the wire's heldSnapshot named, not a page to replace
    // held history with; a later full read resynchronizes it.
    if (
      staleRead(held, freshHistory) ||
      freshHistory.epoch !== held.epoch ||
      freshHistory.incarnation !== held.incarnation ||
      freshHistory.length < held.length
    ) {
      return "discard";
    }
    return "delta-merge";
  }
  return identityDisposition(held, freshHistory);
}

// The wait facts a read merge reconciles: what the fresh side says the daemon
// is waiting out (deadline and stamp from the failure summary) against what
// the held model still holds from live frames or an earlier read. A read is
// the authority on which wait stands — the server refreshes the failure
// facet before the cut — but its stamp ordering decides how that authority
// meets a held wait:
// - a read naming a NEWER wait adopts the new wait whole and retires the
//   held one's chip with it: the read carries no chip metadata, and the old
//   wait's model tag must not answer for the new wait;
// - a read naming the SAME stamp refreshes its instant and keeps the chip:
//   an equal-stamp announcement fills metadata, it never replaces the wait;
// - a read naming an OLDER (or ended) wait is not news — an early wake
//   cleared the pane while this read was in flight and its cut still held
//   the wait — so the ended stamp refuses the resurrection;
// - a read naming no wait at all ends whatever the model held, recording the
//   held stamp as ended so a later frame still naming it cannot restamp it.
// Turn ids never decide: one turn can wait twice.
// The result is the FINAL state of the wait fields after the merge — the
// caller spreads it over the read's own fields, so a disposition that keeps
// what the model held restates it rather than returning nothing.
interface QuotaWaitFields {
  quotaResumesAt?: string;
  quotaWaitStartedAt?: number;
  quotaWaitEndedStamp?: number;
  /** Whether the held chip dies with this merge: only a wait the read
   * actually retires or replaces takes its chip; an equal-stamp refresh and
   * every not-news disposition keep it, and no rule here may retire an
   * ordinary (non-quota) retry the read says nothing about. */
  retireChip?: boolean;
}

// item/completed kinds that count as the model actually producing something
// (design doc Component 1): assistant message, reasoning, tool call. A
// systemMessage or userMessage item (a steer "are you stuck?" completing its
// own systemMessage item, say) arrives mid-grind and must not be mistaken for
// the retry's wait being over. Defined here, not in reducer.ts, because
// reducer.ts imports this module and the live fold and the read merge must
// agree on the set.
export const MODEL_OUTPUT_ITEM_TYPES = new Set(["agentMessage", "reasoning", "commandExecution"]);

// Whether the read's merge shows the retried call producing model output. The
// wake's zero-delay chip is the retry's PROGRESS state, so a read naming the
// retrying turn running is not news about the call only while it shows nothing
// new from the model in that turn. An item the held model does not have, or
// has only at a lower version, is new output: the chip has stopped describing
// anything and the read retires it. Versions are daemon-issued ordinals, so
// this needs no clock and no receipt time, and the merge's own turns are
// compared, so a version raised through `changes` counts too. Undefined
// versions (pre-v6 reads, overlay items) fall back to identity novelty — a new
// identity is still news, an unchanged one is not. That is deliberately not
// `supersedes`, which calls two unversioned items a supersession.
function readCarriesNewModelOutput(held: ThreadModel, turns: readonly TurnModel[], turnId: string): boolean {
  const turn = turns.find((candidate) => candidate.id === turnId);
  if (turn === undefined) return false;
  // Recorded history is the baseline when the model has it: a pruned
  // background model keeps identities and versions there while its display
  // turns drop the rows (pruneBackgroundHistoryBodies), so comparing against
  // the display would call a restored, unchanged row new output.
  const recorded = held.history?.turns ?? held.turns;
  // A fallback merge may have enriched recorded history with this read's own
  // post-wake output (#7391); the baseline it captured names what the last
  // LIVE observation held instead.
  const observed = held.quotaRetryOutputBaseline;
  const baseline =
    observed !== undefined && observed.turnId === turnId && observed.waitStamp === (held.quotaWaitEndedStamp ?? 0)
      ? observed
      : undefined;
  const heldVersions =
    baseline !== undefined
      ? new Map(baseline.versions)
      : new Map(identityVersions(recorded.find((candidate) => candidate.id === turnId)?.items ?? []));
  return turn.items.some((item) => {
    if (!MODEL_OUTPUT_ITEM_TYPES.has(item.type)) return false;
    const identity = itemIdentity(item);
    const before = heldVersions.get(identity);
    return !heldVersions.has(identity) || (item.version ?? 0) > (before ?? 0);
  });
}

// The baseline one read leaves behind for the wake chip's novelty check
// (#7391; see QuotaRetryOutputBaseline). While the zero-delay chip stands, a
// non-live read captures what held history said BEFORE its merge — unless an
// earlier fallback already captured this same wait, since the earliest capture
// is the last live observation. Any other read keeps the matching baseline,
// and a model without the chip drops it.
function retryOutputBaselineAfterRead(
  model: ThreadModel,
  next: ThreadModel,
  nonLive: boolean,
): QuotaRetryOutputBaseline | undefined {
  const chip = next.modelRetry;
  if (chip === undefined || chip.delayMs !== 0 || chip.errorClass !== "quota_exceeded") return undefined;
  const retryingTurn = chip.turnId ?? next.runningTurnId;
  if (retryingTurn === undefined) return undefined;
  const waitStamp = next.quotaWaitEndedStamp ?? 0;
  // Only a stamped wake leaves an ended stamp for the novelty check to key on;
  // without one nothing ever consults a baseline, so leave none behind.
  if (waitStamp === 0) return undefined;
  // A baseline naming another wait or turn is a previous chip's evidence, not
  // this one's: carry it no further (and never let a restart's stamp reuse
  // read it).
  const existing = model.quotaRetryOutputBaseline;
  const matching =
    existing !== undefined && existing.waitStamp === waitStamp && existing.turnId === retryingTurn
      ? existing
      : undefined;
  if (!nonLive || matching !== undefined) return matching;
  const recorded = model.history?.turns ?? model.turns;
  const retrying = recorded.find((candidate) => candidate.id === retryingTurn);
  return {
    waitStamp,
    turnId: retryingTurn,
    versions: identityVersions(retrying?.items ?? []),
  };
}

// The read merge's baseline is not part of the read: install it on the applied
// model, deleting it rather than assigning undefined so spreads never carry a
// named-but-empty field.
function withRetryOutputBaseline<M extends ThreadModel>(model: ThreadModel, next: M, nonLive: boolean): M {
  const baseline = retryOutputBaselineAfterRead(model, next, nonLive);
  if (baseline === undefined) delete next.quotaRetryOutputBaseline;
  else next.quotaRetryOutputBaseline = baseline;
  return next;
}

// Whether a read carries no live generation: a saved-index success, or a
// failed-live fallback. Neither says anything about whether the live daemon
// still serves a held wait (see reconcileQuotaWait), and neither is a live
// observation of the retrying call's output.
function readIsNonLive(read: { bootGeneration?: string; fallback?: boolean }): boolean {
  return read.bootGeneration === undefined
    ? read.fallback === true
    : liveBootGeneration(read.bootGeneration) === undefined;
}

function reconcileQuotaWait(
  held: ThreadModel,
  fresh: {
    instanceId?: string;
    bootGeneration?: string;
    quotaResumesAt?: string;
    quotaWaitStartedAt?: number;
    runningTurnId?: string;
    // The read's merged turns, for the wait-free branch's output check.
    turns: readonly TurnModel[];
    // The read was served from the saved history index because its live read
    // failed. A fallback's wait fields are not authority (see the early
    // return below).
    fallback?: boolean;
  },
  postCutWaitStamps?: ReadonlySet<number>,
): QuotaWaitFields {
  // A read that names no live generation is not a runtime change: a saved
  // index success carries a daemonless token, and so does a failed-live
  // fallback. Neither says anything about whether the live daemon still
  // serves the held wait, so neither may retire or replace what the live
  // daemon published. A read that DOES name a live generation reconciles
  // even when its window came from saved history (a live read that returned
  // no items): the hub keeps the live token and thread metadata, so that
  // read is a witness to the runtime. Absent tokens (an older peer) keep the
  // unscoped behavior below.
  if (readIsNonLive(fresh)) {
    return {
      quotaResumesAt: held.quotaResumesAt,
      quotaWaitStartedAt: held.quotaWaitStartedAt,
      ...(held.quotaWaitEndedStamp !== undefined && held.quotaWaitEndedStamp > 0
        ? { quotaWaitEndedStamp: held.quotaWaitEndedStamp }
        : {}),
      retireChip: false,
    };
  }
  // A start the POST-CUT tail already installed: the read's cut predates it,
  // so the read speaks for a moment before the wait began and may neither
  // retire the wait nor record its stamp as ended — the tail re-publishes the
  // wait after the read applies.
  const postCutStart =
    postCutWaitStamps !== undefined &&
    (fresh.quotaWaitStartedAt ?? 0) === 0 &&
    postCutWaitStamps.has(held.quotaWaitStartedAt ?? 0);
  // Wait stamps are a per-runtime sequence: a cold-restored daemon mints them
  // from 1 again, so a fresh runtime's stamp must never be compared against
  // the previous runtime's. The read names the runtime two ways: a changed
  // instance id (a restored delegate behind a new runtime) or a changed boot
  // generation (a daemon restart resuming the same session keeps its
  // instanceId but restarts the numbering — issue #6933's companion). Either
  // change voids every stamp the previous runtime left before any comparison
  // runs. Absent values (an older daemon, or a hand-built model) keep the
  // unscoped behavior.
  const runtimeChanged =
    (fresh.instanceId !== undefined && held.instanceId !== undefined && fresh.instanceId !== held.instanceId) ||
    (fresh.bootGeneration !== undefined &&
      held.history?.bootGeneration !== undefined &&
      fresh.bootGeneration !== held.history.bootGeneration);
  // The held wait's own stamp, read before a runtime change zeroes `heldStamp`
  // for the stamp comparisons below. The wait-free guard must still see it: a
  // wait-free read after a restart retires the previous runtime's wait whole,
  // and against the zeroed value the guard would miss a held wait that has no
  // retirement marker yet and carry its deadline and chip into the new turn.
  const heldWaitStamp = held.quotaWaitStartedAt ?? 0;
  const heldStamp = runtimeChanged ? 0 : heldWaitStamp;
  const readStamp = fresh.quotaWaitStartedAt ?? 0;
  const endedStamp = runtimeChanged ? 0 : (held.quotaWaitEndedStamp ?? 0);
  // A changed runtime must say "no marker" explicitly: the caller spreads
  // these fields over the held model, so an omitted marker would carry the
  // previous runtime's retirement marker across the restart.
  const endedFields: QuotaWaitFields = {};
  if (runtimeChanged) endedFields.quotaWaitEndedStamp = undefined;
  else if (endedStamp > 0) endedFields.quotaWaitEndedStamp = endedStamp;
  if (readStamp > 0) {
    // The same wait the model holds: refresh its instant, keep the chip. An
    // equal-stamp announcement fills metadata, never replaces the wait.
    if (readStamp === heldStamp) {
      return {
        quotaResumesAt: fresh.quotaResumesAt,
        quotaWaitStartedAt: readStamp,
        ...endedFields,
        retireChip: false,
      };
    }
    // A stamp the wake already ended is not news even though it compares
    // greater than the (now absent) held stamp: the read's cut captured the
    // wait while it still stood, and the wake that reached this client first
    // is the later observation. Otherwise, newer than held: the held wait
    // goes whole — its chip too, for the read carries no chip metadata and
    // the old wait's model tag must not answer for the new wait.
    if (readStamp > heldStamp && readStamp > endedStamp) {
      return {
        quotaResumesAt: fresh.quotaResumesAt,
        quotaWaitStartedAt: readStamp,
        ...endedFields,
        retireChip: held.modelRetry?.errorClass === "quota_exceeded",
      };
    }
    // Older than held, or one the wake already ended: not news. The held
    // wait stands exactly as it was; a read that captured an ended wait
    // while it still stood installs nothing.
    return {
      quotaResumesAt: held.quotaResumesAt,
      quotaWaitStartedAt: held.quotaWaitStartedAt,
      ...(endedStamp > 0 || readStamp > 0 ? { quotaWaitEndedStamp: Math.max(endedStamp, readStamp) } : {}),
    };
  }
  if (postCutStart) {
    // The read's word covers only the pre-tail state: keep the tail's wait
    // exactly as its own frame installed it. Checked after the readStamp
    // branches — a read that names a wait of its own is the later word about
    // presence — and before every wait-free retirement below.
    return {
      quotaResumesAt: held.quotaResumesAt,
      quotaWaitStartedAt: held.quotaWaitStartedAt,
      ...endedFields,
      retireChip: false,
    };
  }
  // The read names no STAMPED wait. A read that still carries an unstamped
  // deadline (a daemon that predates the stamp) installs nothing — threadFields
  // refused its instant at the hydrate, so `fresh` cannot even reach here
  // with one — and it is not a clear either: an unstamped frame never
  // installs, and a read's silence about a wait it cannot name retires
  // nothing. A read naming no wait at all ends a held stamped wait here, its
  // stamp surviving as the retirement marker, chip and all. A model holding
  // no quota wait keeps every chip it has: an ordinary provider retry is not
  // this reconciliation's to retire.
  if (runtimeChanged && (heldWaitStamp > 0 || held.quotaWaitEndedStamp !== undefined)) {
    // The previous runtime's stamps die with it — held and ended alike: the
    // restored daemon's sequence starts over, so no old stamp may outlive
    // the runtime that minted it to refuse the new one's waits. Its quota
    // chip goes with the wait it described; an ordinary provider retry's
    // chip is not this reconciliation's to retire, not even across a restart.
    return {
      quotaResumesAt: undefined,
      quotaWaitStartedAt: undefined,
      quotaWaitEndedStamp: undefined,
      retireChip: held.modelRetry?.errorClass === "quota_exceeded",
    };
  }
  if (heldStamp > 0) {
    return {
      quotaResumesAt: undefined,
      quotaWaitStartedAt: undefined,
      quotaWaitEndedStamp: Math.max(endedStamp, heldStamp),
      retireChip: true,
    };
  }
  // The wait is gone from the model — the wake ended it and left its ended
  // stamp behind — and the read names none. A leftover quota chip is the last
  // artifact of that ended wait, and the read is the authority on presence:
  // keeping it would show stale wait metadata with nothing behind it. The
  // exception is the wake's own zero-delay chip, which is the retry's
  // PROGRESS rather than the wait's metadata: when the read still names that
  // retrying call's turn running (same runtime — runtimeChanged above zeroed
  // endedStamp), the read is not news about the call and the chip stands. An
  // ordinary provider retry (no quota state anywhere) keeps its chip too:
  // this reconciliation never retires what is not quota.
  // The read stops being not-news once its merge carries model output the
  // model does not hold (readCarriesNewModelOutput).
  const retryingTurn = held.modelRetry?.turnId ?? held.runningTurnId;
  const liveZeroDelayRetry =
    held.modelRetry?.delayMs === 0 &&
    retryingTurn !== undefined &&
    fresh.runningTurnId === retryingTurn &&
    !readCarriesNewModelOutput(held, fresh.turns, retryingTurn);
  const endedQuotaChip =
    heldStamp === 0 &&
    endedStamp > 0 &&
    held.modelRetry !== undefined &&
    held.modelRetry.errorClass === "quota_exceeded" &&
    !liveZeroDelayRetry;
  return {
    // The held model's wait fields (a stamped daemon's ordinary read): a
    // read naming no wait and no held stamp has nothing to change here.
    quotaResumesAt: held.quotaResumesAt,
    quotaWaitStartedAt: undefined,
    ...endedFields,
    ...(endedQuotaChip ? { retireChip: true } : {}),
  };
}

/**
 * applyReadResponse for a caller whose own service layer hydrates the wire
 * ThreadReadResponse into a ThreadModel (hydrateThread) before the merge
 * boundary reaches this package — mobile's ConversationService is exactly
 * this shape, and its existing test suite scripts fixtures at the
 * hydrated-model level throughout, so requiring the raw wire response here
 * would force rewriting it wholesale. Disposition rules mirror
 * applyReadResponse (read from `fresh.history`, which hydrateThread already
 * stamps, instead of a wire response's own fields) with one difference:
 * this caller has no request-generation protocol of its own (see
 * readModelDisposition's doc comment) — invalidation recovery classifies the
 * fresh read's identity directly instead of gating on a generation this
 * caller cannot supply. A fresh read that carries no snapshot identity at
 * all (fresh.history undefined — a legacy hydrate, or a daemon that answered
 * with no history support) always merges by identity (a version-less item,
 * held or incoming, always yields — see `supersedes` — so this degrades to
 * the same content-wins-on-reissue behavior an unversioned merge always
 * had), never discarded or replaced outright: with no generation/epoch/
 * incarnation of its own to compare, discarding or replacing would be a
 * guess this entry point has no basis for. A service can carry the wire's
 * `changes` alongside its hydrated model, updating held content outside the
 * latest window after the same identity admission as applyReadResponse.
 * The wire-only `authoritative` range replacement policy does not apply here.
 */
export function applyReadModel<M extends ThreadModel>(
  model: M,
  fresh: ThreadModel,
  changes?: ThreadReadResponse["changes"],
  postCutWaitStamps?: ReadonlySet<number>,
  // The wire disposition flags the caller's hydration dropped. A delta
  // response names only what changed and replaces nothing; a stale-snapshot
  // recovery replaces the held window. Without them a delta carrying a new
  // epoch/incarnation would replace held pages with an empty slice.
  readSignal?: ReadModelSignal,
): ThreadModel & ModelExtras<M> {
  const held = model.history ?? EMPTY_HISTORY;
  const freshHistory = fresh.history;
  const fallback = historyFallback(fresh.servingFacts);
  const disposition = fallback ? "merge" : readModelDisposition(held, freshHistory, readSignal);
  if (disposition === "discard") return publicModel<M>(model);
  const fragment = turnModelsToFragment(freshHistory?.turns ?? fresh.turns);
  let turns: TurnModel[];
  const readPaging = { olderCursor: fresh.olderCursor, olderFrontier: olderFrontierOf(fresh) };
  let olderPaging: OlderPaging = readPaging;
  if (disposition === "replace") {
    turns = mergeHistory([], fragment);
  } else if (disposition === "delta-merge") {
    // A delta names only what changed: held rows stay, minus the previous
    // read's ephemeral flush rows the next read re-delivers. The delta's
    // window is not a page range and says nothing about older history. Its
    // changes are the only copy of a row the tab missed live, so they add
    // rows the held model lacks instead of refreshing held rows alone.
    turns = withoutEphemeralFlushRows(held.turns);
    if (changes) {
      const imageSessionRoute = imageSessionRouteForSession(fresh.imageSessionId ?? fresh.threadId);
      turns = mergeHistory(turns, wireFragment(changes.turns, changes.items, imageSessionRoute), false, false);
    }
    olderPaging = heldOlderPaging(model);
  } else {
    const window = fragmentRange(fragment.items);
    const observed = fresh.servingFacts && historyReplacesWindow(fresh.servingFacts);
    turns = observed
      ? replaceObservedWindow(
          held,
          fragment,
          window?.[0] ?? { entry: 0, item: 0 },
          undefined,
          freshHistory?.length ?? 0,
          !fragmentHasOutlineRows(fragment),
        )
      : held.turns;
    olderPaging = olderPagingAfterRead(model, turns, window, readPaging, fallback);
    if (!observed)
      turns = mergeHistory(
        turns,
        fallback ? withoutNewerPageOmissions(held, fragment, freshHistory?.length ?? 0) : fragment,
        false,
        !fragmentHasOutlineRows(fragment),
      );
    if (changes) {
      const imageSessionRoute = imageSessionRouteForSession(fresh.imageSessionId ?? fresh.threadId);
      turns = mergeHistory(turns, wireFragment(changes.turns, changes.items, imageSessionRoute), true, false);
    }
  }
  // A caller here never tracks a request generation of its own (no
  // issueLatestWindowRead, no requestGeneration on the wire request — see
  // readModelDisposition's own doc comment), so there is no meaningful
  // appliedGeneration/issuedGeneration to advance past what is already
  // held; carrying held's forward (rather than always 0) at least survives
  // a real one arriving from elsewhere (a page response's own snapshot).
  const identity = fallback ? undefined : freshHistory;
  const history: HistoryState = {
    // freshHistory undefined (a caller with no snapshot support, or one
    // hydrated on the legacy branch) has no identity of its own to
    // supersede held's with — keep held's exactly, or the next genuinely
    // versioned read reads a real incarnation against a blanked-out one and
    // replaces wholesale, discarding the very history this merge just
    // preserved. Only the four identity fields carry over — never
    // invalidatedAtGeneration/awaited/pendingIncarnation/failed, which this
    // merge (a non-discard disposition) already resolved.
    ...retainedReadIdentity(identity, held),
    appliedGeneration: held.appliedGeneration,
    issuedGeneration: held.issuedGeneration,
    deferredPages: [],
    ...((disposition === "merge" || disposition === "delta-merge") && held.replacementScopes
      ? { replacementScopes: held.replacementScopes }
      : {}),
    turns,
  };
  const {
    turns: _freshTurns,
    history: _freshHistoryField,
    overlay: freshOverlay,
    runningTurnId: freshRunningTurnId,
    ...fields
  } = withHeldWaitingInput(fresh, model);
  const {
    runningTurnId: _previous,
    servingFacts: _previousFacts,
    pendingAcpPermissions: _previousPermissions,
    harness: _previousHarness,
    // Fresh-authoritative with the harness identity: a read without the
    // title means the serving owner no longer reports a failed generation.
    failureTitle: _previousFailureTitle,
    harnessFailure: _previousHarnessFailure,
    waitingInputUnknown: _previousWaitingInputUnknown,
    startsDue: _previousStartsDue,
    ...base
  } = model;
  // Same rule as applyReadResponse: a freshly hydrated model that carries no
  // served root (artifacts, scratch) must clear the previous one, or the
  // spread keeps it and link actions stay aimed at a directory the snapshot
  // no longer names.
  const clearedArtifacts =
    fresh.artifactsDir === undefined && model.artifactsDir !== undefined ? { artifactsDir: undefined } : {};
  const clearedScratch =
    fresh.scratchDir === undefined && model.scratchDir !== undefined ? { scratchDir: undefined } : {};
  // Same wait authority as applyReadResponse: the fresh side's failure
  // summary, ordered by stamp against what the model holds. Only the
  // helper's explicit retireChip verdict may drop the held chip — an
  // equal-stamp refresh keeps it, and an ordinary retry is untouched.
  const quotaWait = reconcileQuotaWait(
    model,
    {
      ...fresh,
      bootGeneration: fresh.history?.bootGeneration,
      turns,
      fallback,
    },
    postCutWaitStamps,
  );
  const retireQuotaRetry = quotaWait.retireChip === true;
  const { modelRetry: _retainedRetry, ...baseWithoutRetry } = base;
  const carried = retireQuotaRetry ? baseWithoutRetry : base;
  let next = withRetryOutputBaseline(
    model,
    withDisplay(
      {
        ...carried,
        ...fields,
        ...quotaWait,
        ...clearedArtifacts,
        ...clearedScratch,
        ...(freshRunningTurnId ? { runningTurnId: freshRunningTurnId } : {}),
        olderRebase: undefined,
        olderGap: undefined,
        ...olderPaging,
      },
      history,
      freshOverlay ?? {},
    ),
    readIsNonLive({ bootGeneration: fresh.history?.bootGeneration, fallback }),
  );
  for (const deferred of held.deferredPages) {
    if (deferred.snapshot?.incarnation === history.incarnation) {
      next = mergeVersionedPage(next, next.history, deferred, false);
    }
  }
  return publicModel<M>(next);
}

type PageDisposition = "discard" | "defer" | "invalidate" | "merge";

// What a backfill page does to held history. Pages carry no request
// generation: they accumulate within their snapshot in any order, and never
// replace anything.
function pageDisposition(held: HistoryState, resp: ThreadTurnsListResponse): PageDisposition {
  if (held.failed !== undefined) return "discard";
  if (historyFallback(resp)) return "merge";
  const identity = readIdentity(resp);
  const signal = classifySignal(held, identity);
  if (signal !== "apply") return signal === "ignore" ? "discard" : "invalidate";
  if (held.invalidatedAtGeneration !== undefined) {
    return identity.incarnation === held.pendingIncarnation ? "defer" : "discard";
  }
  return identity.length < (held.readLength ?? held.length) ? "discard" : "merge";
}

function mergeVersionedPage<M extends ThreadModel>(
  model: M,
  held: HistoryState,
  resp: ThreadTurnsListResponse,
  takeCursor: boolean,
): M {
  switch (pageDisposition(held, resp)) {
    case "discard":
      return model;
    case "defer":
      return { ...model, history: { ...held, deferredPages: [...held.deferredPages, resp] } };
    case "invalidate": {
      // A page of the incarnation it just announced waits for that
      // incarnation's latest window.
      const history = invalidated(held, readIdentity(resp));
      const deferred = history.pendingIncarnation === resp.snapshot?.incarnation;
      return {
        ...model,
        history: deferred ? { ...history, deferredPages: [...history.deferredPages, resp] } : history,
      };
    }
    case "merge": {
      const fresh = splitWireTurns(resp.data ?? [], modelImageSessionRoute(model));
      const range = historyReplacesWindow(resp) ? fragmentRange(fresh.items) : undefined;
      const servingFacts = historyServingFacts(resp);
      const snapshot = resp.snapshot?.length ?? held.length;
      const observed = range !== undefined && servingFacts !== undefined;
      const turns = observed
        ? replaceObservedWindow(held, fresh, range[0], range[1], snapshot, !fragmentHasOutlineRows(fresh))
        : mergeHistory(
            range ? dropItemsInRange(held.turns, range[0], range[1]) : held.turns,
            withoutNewerPageOmissions(held, fresh, snapshot),
            false,
            !fragmentHasOutlineRows(fresh),
          );
      // A page that names no successor cursor names the end of older history
      // for the range it serves (#5585).
      const next = {
        ...(takeCursor ? withOlderFrontier(model, resp.nextCursor) : model),
        ...(servingFacts ? { servingFacts } : {}),
      };
      // The held length never advances from a page: a page's snapshot length
      // is the transcript length the index had at read time, not a promise
      // that everything through it was delivered - Before only returns items
      // older than the cursor, so a page can carry a longer length than held
      // without carrying the live items created in between. Advancing held
      // to it would make the next latest-window read's heldSnapshot claim
      // completeness through a length whose in-between changes it never
      // saw, and LatestSince's ChangedSince(held.length) would then skip
      // them silently. Only a latest-window read (and its accompanying
      // changes) verifies completeness up to a length, so only that advances
      // held. pageDisposition still requires a page's length to be at least
      // held's to merge, comparing against that one true, latest-window
      // watermark - never one a page pushed forward.
      return withDisplay(
        next,
        {
          ...held,
          ...(observed
            ? {
                replacementScopes: observePageRange(
                  held.replacementScopes,
                  range[0],
                  range[1],
                  snapshot,
                  servedCutOrdinal(fresh),
                ),
              }
            : {}),
          turns,
        },
        model.overlay ?? {},
      );
    }
  }
}

// The fields a caller adds on top of ThreadModel, and ONLY those. ThreadModel's
// own fields are deliberately taken from ThreadModel, not from M: the reducer
// owns and rewrites them (clearing modelRetry, restamping lastFrameAt,
// replacing status), so a caller that intersects one to a narrower type gets
// ThreadModel's type back rather than a contract the fold is about to break.
//
// The conditional distributes over a union M: a plain Omit collapses a union to
// its members' COMMON keys and drops each member's own extras, so a caller
// whose model is a union would lose the field it distinguishes the members by.
export type ModelExtras<M extends ThreadModel> = M extends unknown ? Omit<M, keyof ThreadModel> : never;

// Re-attaches ModelExtras at the exported boundary. The fold works on the
// concrete model M — every case spreads it, so the runtime value already
// carries the caller's extras — but TS cannot prove a bare generic M assignable
// to the conditional type above, so the public entry points convert here.
export function publicModel<M extends ThreadModel>(value: unknown): ThreadModel & ModelExtras<M> {
  return value as ThreadModel & ModelExtras<M>;
}

// hydrateThread builds a thread's whole model from one read. A v6 read (one
// that names its snapshot) builds versioned history and the overlay; a pre-v6
// read keeps the unversioned turns it always had.
export function hydrateThread(
  resp: ThreadReadResponse,
  ref: string,
  now: number,
  frontier: OlderFrontier = frontierFromCursor(resp),
): ThreadModel {
  const fields = threadFields(resp, ref, now);
  const olderFrontier = frontier;
  const imageSessionRoute = imageSessionRouteForSession(fields.imageSessionId ?? fields.threadId);
  if (!resp.snapshot) {
    return {
      ...fields,
      olderFrontier,
      turns: mergeToolCallsByCallId((resp.thread.turns ?? []).map((turn) => wireToTurnModel(turn, imageSessionRoute))),
    };
  }
  const fresh = splitWireTurns(resp.thread.turns ?? [], imageSessionRoute);
  const generation = resp.requestGeneration ?? 0;
  const history: HistoryState = {
    ...readIdentity(resp),
    appliedGeneration: generation,
    issuedGeneration: generation,
    deferredPages: [],
    turns: mergeHistory([], fresh),
  };
  return withDisplay(
    { ...fields, olderFrontier, turns: [], ...runningTurn(resp.thread) },
    history,
    overlayRecord(resp.overlay),
  );
}

/** A read that could not tell what waits (`waitingInputUnknown`) leaves the
 * waiting input `held` shows for the same thread as it was. A read that could
 * keeps the starts `held` knows to be due while all of them still wait: a turn
 * that began since would have taken the first.
 * A read that does not know when the thread started or was last written leaves
 * the times `held` knows. */
export function withHeldWaitingInput<F extends Omit<ThreadModel, "turns">>(
  read: F,
  held: ThreadModel | null | undefined,
): F {
  if (held?.threadId !== read.threadId) return read;
  const fresh = {
    ...read,
    createdAt: read.createdAt ?? held.createdAt,
    updatedAt: read.updatedAt ?? held.updatedAt,
  };
  if (!fresh.waitingInputUnknown) {
    const { startsDue } = held;
    const waits = (id: string) =>
      fresh.pendingMutations?.some((row) => row.clientMutationId === id && row.executionState === "accepted");
    return startsDue?.length && fresh.status.type !== "active" && startsDue.every(waits)
      ? { ...fresh, startsDue }
      : fresh;
  }
  return {
    ...fresh,
    queue: held.queue,
    pendingMutations: held.pendingMutations ?? [],
    ...(held.startsDue ? { startsDue: held.startsDue } : {}),
  };
}

/** The first and last item positions of a read response's fresh window: the
 * bounds the store's shell seam compares against the captured anchor and the
 * model's current newest (spec, "The two serving paths, the live gap, and
 * its rule"). Pure record data; no disposition logic lives here. */
export function readWindowBounds(resp: ThreadReadResponse): {
  start: ThreadItemPosition | undefined;
  end: ThreadItemPosition | undefined;
} {
  // threadFields' own session-id derivation (the wire sessionId, falling back
  // to the thread id, trimmed), shared here so the bounds read the same
  // image session route the read itself would.
  const fresh = splitWireTurns(resp.thread.turns ?? [], imageSessionRouteForSession(wireImageSessionId(resp.thread)));
  const range = fragmentRange(fresh.items);
  return { start: range?.[0], end: range?.[1] };
}

/** Merges a fold tail (the pre-replacement model's turns positioned above the
 * replacement window's end) onto a model whose history hydrateThread just
 * built. The replay's result is the window plus exactly the folds that
 * arrived (spec: "the rule therefore still replaces, then replays"). */
export function mergeTailTurns<M extends ThreadModel>(model: M, tail: TurnModel[]): ThreadModel & ModelExtras<M> {
  if (tail.length === 0 || model.history === undefined) return publicModel<M>(model);
  const merged = mergeTurnHistory(model.history.turns, tail);
  const history: HistoryState = { ...model.history, turns: merged.turns };
  // model.overlay is set on every model withDisplay built (hydrateThread's v6
  // branch included); the ?? {} is for the type, whose field is optional.
  return publicModel<M>(withDisplay({ ...model, history }, history, model.overlay ?? {}));
}

export function collectAuthoritativeMutationIds(resp: ThreadReadResponse): Set<string> {
  const identities = new Set<string>();
  for (const pending of resp.thread.evener.pendingMutations ?? []) identities.add(pending.clientMutationId);
  for (const clientMutationId of resp.thread.evener.queue.clientMutationIds ?? []) identities.add(clientMutationId);
  for (const turn of resp.thread.turns ?? []) {
    for (const item of turn.items ?? []) {
      if (item.clientMutationId) identities.add(item.clientMutationId);
    }
  }
  // A delta or held-only changes payload is authoritative for the rows it
  // refreshes too: an entry that only appears there is present, not absent,
  // and treating it as absent would resurrect a settled local copy.
  for (const item of resp.changes?.items ?? []) {
    if (item.clientMutationId) identities.add(item.clientMutationId);
  }
  for (const turn of resp.changes?.turns ?? []) {
    for (const item of turn.items ?? []) {
      if (item.clientMutationId) identities.add(item.clientMutationId);
    }
  }
  return identities;
}

export function prependOlderTurns(model: ThreadModel, resp: ThreadTurnsListResponse): ThreadModel {
  return mergeOlderItemPage(model, resp);
}

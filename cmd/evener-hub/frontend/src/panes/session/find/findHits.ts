// Which entries hold the words being looked for: a message's words, a
// thought's summaries, an action row's rationale, a steer's visible text and
// notification cards, a memory refresh's index, and a system notice's or
// warning's words as its row paints them, and a tool call's own lines. A hit is
// one projected entry, and its words are on screen once its row mounts: a
// message never folds, a thought's, an action's, a steer's, a refresh's or a
// notice's words sit behind a disclosure Find opens before it lands, and so do
// a folded tool run's and a call's summary line or body. Text a tool body folds
// or clips away is shown by the row's own excerpt (toolCallHits.ts), never
// counted and left unseen.

import {
  findNeedle,
  findReadable,
  hidesThinkingTraces,
  type ItemModel,
  isLiveCurrentReasoning,
  isParentSteer,
  isSuppressedSteeringKind,
  MEMORY_CONTEXT_EVENT_KIND,
  memoryContextEmptyText,
  type ProjectedEntry,
  parseMemoryContext,
  projectThread,
  steeringNotificationFragments,
  stripSystemReminder,
  type ThreadModel,
  type TranscriptDisplayConfigV1,
  type TurnModel,
} from "@evener/appwire-client";
import { layerBodyOverOutline } from "../../../stores/bodyHydrator";
import { mermaidRenderVersion } from "../../../widgets/mermaid/renderState";
import {
  notificationDisclosureId,
  notificationRendersBody,
  rawDisclosureId,
} from "../transcript/messages/notificationText";
import { SUMMARY_RATE_LIMITED, shortenedApprovalPath } from "../transcript/messages/systemGrouping";
import { parseStreamItemType, stableEntryKey } from "../transcript/stableEntryKey";
import { displayedIntentOf } from "../transcript/ToolCallItem";
import { toolRendererFor } from "../transcript/toolRenderers";
import { type TranscriptBodyRow, transcriptRowsForProjection } from "../transcript/transcriptRows";
import { markdownAsRead, messageAsShown, reasoningSummariesAsRead } from "./messageText";
import { notificationCardsFor, notificationShownTexts } from "./notificationHits";
import {
  groupedSystemNoticePlacement,
  type SystemNoticePlacement,
  standaloneSystemNoticePlacement,
  systemMessageTexts,
  warningTexts,
} from "./systemNoticeHits";
import { holdsNeedle, toolCallTexts } from "./toolCallHits";

export interface FindHit {
  /** The entry's immutable recorded key: its identity across paging and
   * re-projection, and the id its transcript anchor carries. */
  readonly key: string;
  /** The source item, which is how a caller outside the transcript names it. */
  readonly itemId: string;
  /** The item type, so a stream handoff can tell a reply from a thought that
   * shares its round. */
  readonly itemType?: string;
  /** The virtual row that renders it. */
  readonly rowIndex: number;
  /** The call that delivered the message, for one said through a tool call. */
  readonly callId?: string;
  /** The model round the message came from, when it has one. */
  readonly roundId?: string;
  /** The view-scoped disclosures that hide the matching words, omitted for a
   * message: a thought names its own, an action row its group, and a steer
   * names the card(s) that hold the words - plus a card's raw frame when that
   * is the only place they sit. */
  readonly opens?: readonly string[];
  /** The disclosure ignores the expand-all baseline (a notes snapshot), so
   * Find must open it explicitly even when the baseline reads open. */
  readonly opensIgnoreBaseline?: boolean;
  /** The session-scoped dividers that hide the matching words: a steer's and a
   * memory refresh's body folds by the session ref plus its own id
   * (SteeringDivider's key), not by the view's disclosure scope. */
  readonly opensSession?: readonly string[];
}

/** What the view shows, which decides what Find counts: one that hides
 * thinking traces has no thought summary to land on. */
export interface FindView {
  readonly config?: TranscriptDisplayConfigV1;
  /** The diagram render state the text is read at. */
  readonly version?: number;
  /** The session the entries belong to: a notification card's disclosure is
   * keyed by it, so Find opens the one the card mounted. */
  readonly sessionRef?: string;
  /** The session's working directory, which a tool call's summary reads at. */
  readonly cwd?: string;
  /** A full body for an item whose outline row omitted it, or undefined while
   * it has not been read. The caller supplies its resident and scanned
   * layers; Find never fetches from here. */
  readonly bodyFor?: (item: ItemModel) => ItemModel | undefined;
  /** Whether a body scan at the item's current version already found no
   * match, so the outline row's stripped text is not searched again. */
  readonly scannedFor?: (item: ItemModel) => boolean;
}

// A reply still arriving is an overlay item until it is recorded: a streamed
// reply under "stream:<id>:<type>", one being said through a call under
// "preview:<callId>" (the wire's overlay slot keys).
const STREAM = "stream:";
const PREVIEW = "preview:";

/** Whether an item id names an overlay slot: live state no refresh can bring
 * back, because it was never recorded. */
export function isOverlay(itemId: string): boolean {
  return itemId.startsWith(STREAM) || itemId.startsWith(PREVIEW);
}

/** Where the chosen match is among `hits`, or -1. A match is a message, named
 * by its source item; its display key is not its identity, because a round's
 * first loaded reply takes the round's key and so the key passes between
 * replies as the loaded window changes. The one time the item itself changes
 * is a reply being recorded: a streamed reply keeps its key, or, for a later
 * text run of the stream, only its round; a previewed one is the recorded
 * message of the same call. */
export function indexOfMatch(
  hits: readonly FindHit[],
  chosen: { key: string | null; itemId: string; roundId?: string | null },
): number {
  const same = hits.findIndex((hit) => hit.itemId === chosen.itemId);
  if (same >= 0) return same;
  if (chosen.itemId.startsWith(STREAM)) {
    const keyed = hits.findIndex((hit) => hit.key === chosen.key && !isOverlay(hit.itemId));
    if (keyed >= 0 || !chosen.roundId) return keyed;
    // A round holds a thought and its replies, so the round alone is not an
    // identity: settling a streamed reply must never land on the thought.
    const itemType = parseStreamItemType(chosen.itemId);
    return hits.findIndex(
      (hit) =>
        hit.roundId === chosen.roundId &&
        !isOverlay(hit.itemId) &&
        (itemType === undefined || hit.itemType === itemType),
    );
  }
  if (chosen.itemId.startsWith(PREVIEW)) {
    const callId = chosen.itemId.slice(PREVIEW.length);
    return hits.findIndex((hit) => hit.callId === callId && !isOverlay(hit.itemId));
  }
  return -1;
}

// A message's searchable text, rendered once. Settled items keep their
// identity across re-projection, so while a reply streams only the growing
// item is rendered again.
const haystacks = new WeakMap<ItemModel, { version: number; text: string | null }>();
// A thought's summaries are immutable per item, so they are rendered once per
// reading: a live stream closes an unclosed marker at its tail, a settled one
// keeps it literal. A diagram inside the Markdown can fail after the first
// read and show its source, so the render version is part of the key.
const thoughtHaystacks = new WeakMap<ItemModel, { version: number; live: boolean; text: readonly string[] }>();

function readable(text: string): string {
  return findReadable(text).toLowerCase();
}

function haystack(item: ItemModel, version: number): string | null {
  // A diagram renders asynchronously, so one can fail after this message was
  // first read; the version changes then and the text is read again.
  const cached = haystacks.get(item);
  if (cached === undefined || cached.version !== version) {
    const shown = messageAsShown(item);
    haystacks.set(item, { version, text: shown });
    return shown;
  }
  return cached.text;
}

function thoughtHaystack(item: ItemModel, version: number, live: boolean): readonly string[] {
  const cached = thoughtHaystacks.get(item);
  if (cached !== undefined && cached.version === version && cached.live === live) return cached.text;
  const text = reasoningSummariesAsRead(item, live);
  thoughtHaystacks.set(item, { version, live, text });
  return text;
}

/** One span of a steer's or a memory refresh's row: the exact words it puts on
 * screen, and the session-scoped divider that folds them (absent for a steer
 * the human typed, which is a prompt bubble). */
interface ShownSpan {
  readonly text: string;
  readonly divider?: string;
}

// What a steer's or a memory refresh's row shows, read through the same
// helpers its renderer routes with (SteeringItem's source/kind order and
// MemoryContextItem's body), so Find, the palette and the row cannot disagree.
// Null for any other entry. Cached per item and diagram render version, matching
// haystacks/thoughtHaystacks, so keystrokes do not re-lex Markdown.
const dividerSpanCache = new WeakMap<ItemModel, { version: number; spans: readonly ShownSpan[] | null }>();

function computeDividerSpans(item: ItemModel): readonly ShownSpan[] | null {
  if (item.type === "steering") {
    // The human-note kind routes before source: it renders the labeled divider.
    if (item.steeringKind === "human-note") return item.text ? [{ text: item.text, divider: item.id }] : [];
    // A steer the human typed renders as a Markdown prompt bubble.
    if (item.source === "user") return item.text ? [{ text: markdownAsRead(item.text, false, true) }] : [];
    if (!item.text || isSuppressedSteeringKind(item.steeringKind)) return [];
    // A parent's message is conversation: quoted notification tags in it are
    // text, never cards. Any other steer renders one divider per interstitial
    // text span, and its cards render no words of their own.
    const parent = isParentSteer(item.source);
    const fragments = parent ? null : steeringNotificationFragments(item.text);
    if (fragments === null) {
      return [{ text: parent ? item.text : stripSystemReminder(item.text), divider: item.id }];
    }
    return fragments.flatMap((fragment, index) =>
      fragment.kind === "notification" ? [] : [{ text: fragment.text, divider: `${item.id}:${index}` }],
    );
  }
  if (item.type === "systemMessage" && item.eventKind === MEMORY_CONTEXT_EVENT_KIND) {
    const observation = parseMemoryContext(item.raw);
    // A raw that did not decode shows its complete original Text; a decoded one
    // shows its index as Markdown, or the state's own note for an empty one.
    // The meta line and the folded Source are chrome the row keeps out of the
    // body, so neither is text a match could land on.
    if (observation === undefined) return item.text === "" ? [] : [{ text: item.text, divider: item.id }];
    const text =
      observation.content.trim() === ""
        ? memoryContextEmptyText(observation.state)
        : markdownAsRead(observation.content);
    return text === "" ? [] : [{ text, divider: item.id }];
  }
  return null;
}

function dividerSpans(item: ItemModel, version: number): readonly ShownSpan[] | null {
  const cached = dividerSpanCache.get(item);
  if (cached !== undefined && cached.version === version) return cached.spans;
  const spans = computeDividerSpans(item);
  dividerSpanCache.set(item, { version, spans });
  return spans;
}

/** Whether a row decides what its words are, so its raw `text` is never one of
 * them: a steer's and a memory refresh's body fold behind a divider, a system
 * notice or warning paints its own line, scaffold body or warning block, and a
 * tool call's lines come from its descriptor and body. Other rows show their
 * own text. */
export function rowShowsOwnText(item: ItemModel): boolean {
  return (
    item.type === "steering" ||
    item.type === "warning" ||
    item.type === "systemMessage" ||
    item.type === "commandExecution"
  );
}

// What an action row actually says: the same intent line ToolCallItem paints
// (a delegate's clipped brief included), and nothing where the row renders
// none. The projector's neutral rationale is a fallback for rows whose
// descriptor has no summary of its own, and a suppressed descriptor renders no
// row at all, so neither is text a match could land on.
function intentText(entry: Extract<ProjectedEntry, { kind: "intent" }>): string | null {
  const descriptor = toolRendererFor(entry.item.toolName ?? "");
  if (descriptor.suppress?.(entry.item)) return null;
  return displayedIntentOf(entry.item) ?? null;
}

// A tool call's own lines, as its row paints them: the intent line, the
// descriptor's summary, and what only the body holds. The intent is the same
// rule ToolCallItem paints (a delegate's clipped brief included).
function toolCall(
  entry: Extract<ProjectedEntry, { kind: "item" | "critical" }>,
  cwd: string | undefined,
  config: TranscriptDisplayConfigV1 | undefined,
  turn?: TurnModel,
) {
  return toolCallTexts(entry.item, { config, intent: displayedIntentOf(entry.item), cwd, turn });
}

/** Where a tool call holds the needle, and what hides that text - or null
 * where it holds none. A summary-line match opens that line; a body match
 * opens the body, and the row shows an excerpt of it where the body's own fold
 * or clip keeps the words off screen. */
function toolCallOpens(
  entry: Extract<ProjectedEntry, { kind: "item" | "critical" }>,
  needle: string,
  view: FindView,
  turn?: TurnModel,
): readonly string[] | null {
  const texts = toolCall(entry, view.cwd, view.config, turn);
  if (texts === null) return null;
  if (holdsNeedle(texts.intent, needle)) return [];
  if (holdsNeedle(texts.summary, needle)) return [`summary:${entry.item.id}`];
  if (texts.body.some((text) => holdsNeedle(text, needle))) return [entry.item.id];
  return null;
}

/** The text an entry shows that Find searches, as written: empty where the view
 * shows none of it. Find and the palette read every entry through this one
 * rule, so neither can offer text the other would not land on. `turn` is the
 * entry's own turn where the row knows it: a thought inside a group needs the
 * turn's tail to decide whether its Markdown is still live. */
function shownTexts(
  entry: ProjectedEntry,
  turn: TurnModel | undefined,
  config: TranscriptDisplayConfigV1 | undefined,
  version: number,
  cwd: string | undefined,
): readonly string[] {
  if (entry.kind === "intent") {
    const text = intentText(entry);
    return text === null ? [] : [text];
  }
  // A steer's or a memory refresh's row decides its words (its body folds
  // behind a session-scoped divider), so it never reads its raw text.
  const spans = dividerSpans(entry.item, version);
  // A steer paints its interstitial text as dividers and its notification
  // cards beside them; both are words a match can land on.
  if (spans !== null) return [...spans.map((span) => span.text), ...notificationShownTexts(entry.item, version)];
  if (entry.item.type === "warning") return warningTexts(entry.item);
  if (entry.item.type === "systemMessage") {
    return config === undefined ? [] : systemMessageTexts(entry.item, turn, version);
  }
  if ((entry.kind === "item" || entry.kind === "critical") && entry.item.type === "commandExecution") {
    const texts = toolCall(entry, cwd, config, turn);
    return texts === null ? [] : [texts.intent, texts.summary, ...texts.body].filter((text) => text !== "");
  }
  if (entry.item.type === "reasoning") {
    // Find also accepts hand-built rows; a compact thought paired with Chat
    // has no visible text even if an upstream projector would have filtered it.
    if (entry.kind === "thinking" && config !== undefined && hidesThinkingTraces(config.content)) return [];
    const texts: string[] = [];
    // A redacted thought shows its neutral label verbatim; what it can unfold
    // is its Markdown summaries, never its raw text.
    if (entry.kind === "critical" && entry.redacted) texts.push(entry.summary);
    // A thought reads live only while it is the turn's current tail, as
    // ThinkBlock decides it: the wire never completes a reasoning item, so a
    // later item in the same in-progress turn settles the thought.
    const live = turn !== undefined && isLiveCurrentReasoning(entry.item, turn);
    texts.push(...thoughtHaystack(entry.item, version, live));
    return texts;
  }
  const text = entry.kind === "item" && entry.isMessage ? haystack(entry.item, version) : null;
  return text === null ? [] : [text];
}

/** One searchable entry and the row it paints on. The traversal order is the
 * transcript's reading order: oldest first. */
interface SearchEntry {
  readonly entry: ProjectedEntry;
  readonly turn: TurnModel | undefined;
  readonly rowIndex: number;
  readonly groupId: string | undefined;
  readonly ignoreGroupBaseline: boolean;
  readonly keyOverride: string | undefined;
}

function* searchEntries(rows: readonly TranscriptBodyRow[]): Generator<SearchEntry> {
  for (const [rowIndex, row] of rows.entries()) {
    switch (row.kind) {
      case "intentGroup":
        for (const [idx, entry] of row.entries.entries()) {
          const turn = row.turns[idx];
          if (turn === undefined) throw new Error(`intent group entry ${idx} has no turn`);
          yield {
            entry,
            turn,
            rowIndex,
            groupId: row.id,
            ignoreGroupBaseline: false,
            keyOverride: undefined,
          };
        }
        break;
      case "quietYieldGroup":
        for (const [idx, entry] of row.entries.entries()) {
          const projectedTurn = row.turns[idx];
          if (projectedTurn === undefined) throw new Error(`quiet-yield group entry ${idx} has no turn`);
          yield {
            entry,
            turn: projectedTurn.source,
            rowIndex,
            groupId: row.id,
            ignoreGroupBaseline: true,
            keyOverride: undefined,
          };
        }
        break;
      case "toolRun":
        for (const entry of row.run.entries) {
          yield {
            entry,
            turn: row.turn,
            rowIndex,
            groupId: row.id,
            ignoreGroupBaseline: false,
            keyOverride: undefined,
          };
        }
        break;
      case "systemGroup": {
        // Every absorbed notice shares the group's row and disclosure; the
        // group's stable leader key is what Full's baseline and Find open.
        if (row.entries[0] === undefined) break;
        for (const entry of row.entries) {
          yield {
            entry,
            turn: row.turn,
            rowIndex,
            groupId: row.disclosureKey,
            ignoreGroupBaseline: false,
            keyOverride: row.disclosureKey,
          };
        }
        break;
      }
      case "item":
        yield {
          entry: row.entry,
          turn: row.turn,
          rowIndex,
          groupId: undefined,
          ignoreGroupBaseline: false,
          keyOverride: undefined,
        };
        break;
      default:
        break;
    }
  }
}

/** The reading order of every searchable entry, by the item id Find names it
 * with. A sweep uses it to tell which bodies sit between two hits. */
export function entrySearchOrder(rows: readonly TranscriptBodyRow[]): Map<string, number> {
  const order = new Map<string, number>();
  let index = 0;
  for (const { entry } of searchEntries(rows)) {
    const itemId = entry.kind === "intent" ? entry.sourceItemId : entry.item.id;
    order.set(itemId, index);
    index += 1;
  }
  return order;
}

/** Whether an outline body the hub left out holds words `config` shows. A row
 * whose renderer paints none of its item - a suppressed steer or action - is
 * not a body a match could land on, so reading it would claim nothing. */
function bodyIsSearchable(item: ItemModel, config: TranscriptDisplayConfigV1): boolean {
  switch (item.type) {
    case "agentMessage":
    case "userMessage":
      return true;
    case "steering":
      return !isSuppressedSteeringKind(item.steeringKind);
    case "systemMessage":
      return true;
    case "commandExecution": {
      const descriptor = toolRendererFor(item.toolName ?? "");
      return descriptor.suppress?.(item) !== true;
    }
    case "reasoning":
      return !hidesThinkingTraces(config.content);
    default:
      return false;
  }
}

/** One outline body the reader could land on but no layer has read yet. */
export interface UnsearchedBodyItem {
  readonly itemId: string;
  readonly key: string;
  readonly rowIndex: number;
  /** The entry's reading-order index, oldest at the low end. */
  readonly order: number;
  readonly item: ItemModel;
}

/** Whether `body` speaks for `item` at the row's current version. A body read
 * at an older version, or under a different transcript key, cannot answer for
 * the row any more. */
export function bodyAnswersFor(item: ItemModel, body: ItemModel): boolean {
  if (body.version !== undefined && item.version !== undefined && body.version < item.version) return false;
  if (
    body.transcriptKey !== undefined &&
    item.transcriptKey !== undefined &&
    body.transcriptKey !== item.transcriptKey
  ) {
    return false;
  }
  return true;
}

/** Whether the outline entry's current version was already scanned and
 * answered no match. A body that answers for the item still wins: a newer
 * recording is searched even when an older scan found nothing there. */
function scanSkips(entry: ProjectedEntry, view: FindView): boolean {
  if (view.scannedFor?.(entry.item) !== true) return false;
  const body = view.bodyFor?.(entry.item);
  return body === undefined || body === entry.item || !bodyAnswersFor(entry.item, body);
}

/** The items whose bodies the outline left out and no supplied layer holds:
 * the bodies a Phase 1 scan has not searched. Only items the view actually
 * shows count, so a hidden thought or a suppressed row is never "unsearched". */
export function unsearchedBodyItems(
  rows: readonly TranscriptBodyRow[],
  config: TranscriptDisplayConfigV1,
  bodyFor?: (item: ItemModel) => ItemModel | undefined,
  scannedFor?: (item: ItemModel) => boolean,
): UnsearchedBodyItem[] {
  const pending: UnsearchedBodyItem[] = [];
  let order = 0;
  for (const { entry, keyOverride, rowIndex } of searchEntries(rows)) {
    const item = entry.item;
    // An intent row searches only the description the outline preserves, so a
    // stripped output body adds no words to Find. A delegate's brief lives in
    // omitted arguments, so that row still reads its body.
    const needsBodyForIntent = entry.kind !== "intent" || item.toolName === "delegate";
    const held = bodyFor?.(item);
    const unread =
      needsBodyForIntent &&
      item.bodyOmitted === true &&
      bodyIsSearchable(item, config) &&
      scannedFor?.(item) !== true &&
      (held === undefined || !bodyAnswersFor(item, held));
    if (unread) {
      pending.push({
        itemId: entry.kind === "intent" ? entry.sourceItemId : item.id,
        key: keyOverride ?? stableEntryKey(entry),
        rowIndex,
        order,
        item,
      });
    }
    order += 1;
  }
  return pending;
}

/** What `config` shows, per source item: the texts Find searches there. The
 * palette lists only these, so every row it offers is one Find can land on. */
export function projectedSearchTexts(
  model: ThreadModel,
  config: TranscriptDisplayConfigV1,
): Map<string, readonly string[]> {
  const version = mermaidRenderVersion();
  const shown = new Map<string, readonly string[]>();
  for (const { entry, turn } of searchEntries(
    transcriptRowsForProjection(projectThread(model, config), undefined, config),
  )) {
    const texts = shownTexts(entry, turn, config, version, model.cwd);
    if (texts.length > 0) shown.set(entry.item.id, texts);
  }
  return shown;
}

/** The entries holding `query`, oldest first. `view.version` is the diagram
 * render state the text is read at: a caller that must react when a diagram
 * fails passes the version it subscribed to, so the search is redone then. */
export function findHits(rows: readonly TranscriptBodyRow[], query: string, view: FindView = {}): FindHit[] {
  const needle = findNeedle(query);
  if (needle === "") return [];
  const version = view.version ?? mermaidRenderVersion();
  const hits: FindHit[] = [];
  const withBody = (entry: ProjectedEntry): ProjectedEntry => {
    if (view.bodyFor === undefined) return entry;
    // A row the outline already carries whole is the current recording: a
    // body read earlier must not put its older text back on the row.
    if (entry.item.bodyOmitted !== true) return entry;
    const body = view.bodyFor(entry.item);
    if (body === undefined || body === entry.item) return entry;
    // A scanned body speaks only for the version it was read at. A newer row
    // version, or a different transcript key, means the body cannot answer
    // for this row any more.
    if (!bodyAnswersFor(entry.item, body)) return entry;
    const layered = layerBodyOverOutline(entry.item, body);
    return { ...entry, item: layered } as ProjectedEntry;
  };
  const add = (
    entry: ProjectedEntry,
    rowIndex: number,
    turn: TurnModel | undefined,
    groupId?: string,
    ignoreGroupBaseline = false,
    keyOverride?: string,
  ) => {
    // The row's own immutable identity: the same key its view anchor and its
    // disclosure carry, so a hit opens the row it names and `markTranscript`
    // finds the mounted anchor.
    const key = keyOverride ?? stableEntryKey(entry);
    if ((entry.kind === "item" || entry.kind === "critical") && entry.item.type === "commandExecution") {
      // A tool call's own lines are classified by where they sit (its intent
      // line, its summary line, its body).
      const own = toolCallOpens(entry, needle, view, turn);
      if (own === null) return;
      const opens = [...(groupId !== undefined ? [groupId] : []), ...own];
      hits.push({
        key,
        itemId: entry.item.id,
        itemType: entry.item.type,
        rowIndex,
        ...(entry.item.callId ? { callId: entry.item.callId } : {}),
        ...(entry.item.roundId ? { roundId: entry.item.roundId } : {}),
        ...(opens.length > 0 ? { opens } : {}),
      });
      return;
    }
    const texts = shownTexts(entry, turn, view.config, version, view.cwd);
    const shownHere = texts.some((text) => readable(text).includes(needle));
    // A steer's cards open one by one: only a card whose painted words hold
    // the needle opens, and a card's raw frame opens only when its face does
    // not - two matches in one card open the one disclosure that shows them.
    const cards = notificationCardsFor(entry.item, version) ?? [];
    const disclosures: string[] = [];
    if (
      (entry.item.type === "warning" || entry.item.type === "systemMessage") &&
      texts[0] === SUMMARY_RATE_LIMITED &&
      texts.slice(1).some((text) => readable(text).includes(needle))
    ) {
      disclosures.push(key);
    }
    for (const card of cards) {
      if (!card.shown.some((text) => readable(text).includes(needle))) continue;
      // A static head has no disclosure to open; its words are the row.
      if (!notificationRendersBody(card.notification)) continue;
      const disclosure = notificationDisclosureId(card.notification, view.sessionRef, `${entry.item.id}:${card.index}`);
      disclosures.push(disclosure);
    }
    if (!shownHere) {
      // Nothing on a card's face holds the words: a raw frame may, and then it
      // is the one place they are - open the card and that frame.
      for (const card of cards) {
        if (card.raw === undefined || !readable(card.raw).includes(needle)) continue;
        const disclosure = notificationDisclosureId(
          card.notification,
          view.sessionRef,
          `${entry.item.id}:${card.index}`,
        );
        disclosures.push(disclosure, rawDisclosureId(disclosure));
      }
      if (disclosures.length === 0) return;
    }
    // Where the words sit is read only for a matched row: grouping a notice
    // run costs a scan, and Find runs on every keystroke.
    let placement: SystemNoticePlacement | null = null;
    if (entry.item.type === "reasoning") {
      placement =
        groupId !== undefined
          ? {
              opens: [groupId, key],
              ...(ignoreGroupBaseline ? { opensIgnoreBaseline: true } : {}),
            }
          : { opens: [key] };
    } else if (groupId !== undefined)
      placement = groupedSystemNoticePlacement(entry.item, groupId, ignoreGroupBaseline);
    // A thought opens its own row; no other rule applies to it. The row plan
    // has already decided this notice's grouping, so a standalone notice's
    // disclosure is read off the item the row renders.
    else {
      const short = shortenedApprovalPath(entry.item);
      placement =
        short && ![short.prefix, short.leaf].some((part) => readable(part).includes(needle))
          ? { opens: [key] }
          : standaloneSystemNoticePlacement(entry.item);
    }
    const { id, callId, roundId } = entry.item;
    const itemId = entry.kind === "intent" ? entry.sourceItemId : id;
    const opensSession = dividerSpans(entry.item, version)?.flatMap((span) =>
      span.divider !== undefined && readable(span.text).includes(needle) ? [span.divider] : [],
    );
    hits.push({
      key,
      itemId,
      itemType: entry.item.type,
      rowIndex,
      ...(callId ? { callId } : {}),
      ...(roundId ? { roundId } : {}),
      ...(placement?.opens !== undefined || disclosures.length > 0
        ? { opens: [...(placement?.opens ?? []), ...disclosures] }
        : {}),
      ...(placement?.opensIgnoreBaseline ? { opensIgnoreBaseline: true } : {}),
      ...(opensSession?.length ? { opensSession } : {}),
    });
  };
  // The rows ARE the rendered transcript, so a hit's rowIndex is the virtual
  // row that will paint it - including every member absorbed into a
  // systemGroup or a folded tool run.
  for (const entry of searchEntries(rows)) {
    const projected = withBody(entry.entry);
    if (!scanSkips(projected, view))
      add(projected, entry.rowIndex, entry.turn, entry.groupId, entry.ignoreGroupBaseline, entry.keyOverride);
  }
  return hits;
}

/** The source items of `model` that hold `query` in an entry `config` shows:
 * the items a caller outside the transcript can send Find to. */
export function findableItemIds(model: ThreadModel, config: TranscriptDisplayConfigV1, query: string): Set<string> {
  const rows = transcriptRowsForProjection(projectThread(model, config), undefined, config);
  return new Set(findHits(rows, query, { config, cwd: model.cwd }).map((found) => found.itemId));
}

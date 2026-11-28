// A row's first-paint height, before the browser has measured it. Turn-level
// virtualization used one 96 px estimate for every turn, so scrolling into
// unmeasured rows corrected scrollTop by hundreds of pixels at a time. Every
// row here is one item (or one coalesced group), so a content-aware estimate
// lands within a screenful of the truth and the estimate-to-measure correction
// stays small.
//
// The measured-height cache is the other half: a row the browser has already
// measured offscreen re-enters at its real height instead of re-estimating.
// Its key carries the session, the row, the width bucket, the display config,
// and the row's disclosure state, because each of those changes the height of
// the same row.
import { type ItemModel, joinedReasoningParagraphs } from "@evener/appwire-client";
import { createRecencyMap } from "../../../widgets/internal/recencyMap";
import { widthBucketFor } from "../../../widgets/internal/widthBucket";
import type { TranscriptBodyRow } from "./transcriptRows";

export interface RowHeightEstimateContext {
  /** The scroll port's width, which decides how many characters fit a line. */
  readonly viewportWidth: number;
  /** The logical session the rows belong to. A prelude transcriptKey repeats
   * across sessions, so measurements cannot be shared between them. */
  readonly sessionKey: string;
  readonly configFingerprint: string;
  /** "open" while the row's own disclosure is expanded, "closed" otherwise.
   * Omitted for a row whose geometry does not depend on a disclosure. */
  readonly disclosureSignature?: string;
}

export interface RowHeightCacheKey {
  readonly sessionKey: string;
  readonly rowKey: string;
  readonly widthBucket: number;
  readonly configFingerprint: string;
  readonly disclosureSignature: string;
}

const MIN_MESSAGE_HEIGHT = 48;
const MAX_MESSAGE_HEIGHT = 2400;
const MESSAGE_CHROME_HEIGHT = 48;
const LINE_HEIGHT = 22;
// A group's summary line plus its outer margin, and the per-member height of
// an expanded body. Values sit inside the compact band the transcript's own
// CSS tokens use for a collapsed coalesced row.
const COMPACT_GROUP_HEIGHT = 44;
const EXPANDED_MEMBER_HEIGHT = 40;
const COLLAPSED_INTENT_HEIGHT = 52;
const FOOTER_HEIGHT = 28;
const FAILURE_FOOTER_HEIGHT = 44;
const DIVIDER_HEIGHT = 44;
const FENCE_BONUS = 24;
const TABLE_ROW_BONUS = 4;
const SMALL_ITEM_HEIGHT = 36;

// The widths a transcript line is read at. 7.2 px per character approximates
// the app's 13 px reading face including its average word gap; the floor keeps
// a pathological narrow port from dividing by zero.
function charsPerLine(viewportWidth: number): number {
  return Math.max(16, Math.floor(viewportWidth / 7.2));
}

/** The characters a message row will paint. Spec 2 replaces the text length
 * with the omitted body's byte count once the transcript serves bodies
 * separately; every estimator caller goes through this one helper. */
export function estimatedMessageCharLength(item: ItemModel): number {
  const text = item.pendingText ?? item.text ?? "";
  return typeof text === "string" ? text.length : text.join("").length;
}

function countMatches(text: string, pattern: RegExp): number {
  pattern.lastIndex = 0;
  let count = 0;
  while (pattern.exec(text) !== null) count += 1;
  return count;
}

function estimateMessageHeight(item: ItemModel, viewportWidth: number): number {
  const raw = item.pendingText ?? item.text ?? "";
  const text = typeof raw === "string" ? raw : raw.join("\n");
  const perLine = charsPerLine(viewportWidth);
  const wrapped = Math.max(1, Math.ceil(estimatedMessageCharLength(item) / perLine));
  // A newline starts a new painted line whatever the wrap arithmetic said.
  const breaks = countMatches(text, /\n/g);
  const fences = countMatches(text, /```/g);
  // A table's rows are one line each at the narrowest width, plus the header
  // rule; count only lines that look like table rows.
  const tableRows = countMatches(text, /^\s*\|.*\|\s*$/gm);
  const estimated =
    MESSAGE_CHROME_HEIGHT + (wrapped + breaks) * LINE_HEIGHT + fences * FENCE_BONUS + tableRows * TABLE_ROW_BONUS;
  return Math.min(MAX_MESSAGE_HEIGHT, Math.max(MIN_MESSAGE_HEIGHT, estimated));
}

function isExpanded(context: RowHeightEstimateContext): boolean {
  return context.disclosureSignature === "open";
}

function estimateItemHeight(item: ItemModel, context: RowHeightEstimateContext): number {
  switch (item.type) {
    case "userMessage":
    case "agentMessage":
      return estimateMessageHeight(item, context.viewportWidth);
    case "steering":
      // Only a human's own steer (never a human-note) paints the full user
      // bubble; every daemon steer renders as a one-line divider or a
      // notification card.
      return item.source === "user" && item.steeringKind !== "human-note"
        ? estimateMessageHeight(item, context.viewportWidth)
        : COMPACT_GROUP_HEIGHT;
    case "reasoning": {
      if (!isExpanded(context)) return COMPACT_GROUP_HEIGHT;
      // An expanded thought paints its summaries as Markdown paragraphs.
      const text = joinedReasoningParagraphs(item.reasoningSummaries).join("\n\n");
      return estimateMessageHeight({ ...item, text, pendingText: undefined }, context.viewportWidth);
    }
    case "commandExecution":
      return isExpanded(context) ? COMPACT_GROUP_HEIGHT + EXPANDED_MEMBER_HEIGHT : COMPACT_GROUP_HEIGHT;
    case "systemMessage":
      return item.eventKind === "system_prompt" || item.eventKind === "compaction"
        ? COMPACT_GROUP_HEIGHT
        : SMALL_ITEM_HEIGHT;
    default:
      return COMPACT_GROUP_HEIGHT;
  }
}

export function estimateTranscriptRowHeight(row: TranscriptBodyRow, context: RowHeightEstimateContext): number {
  switch (row.kind) {
    case "item":
      return estimateItemHeight(row.item, context);
    case "toolRun":
      return isExpanded(context)
        ? COMPACT_GROUP_HEIGHT + row.run.entries.length * EXPANDED_MEMBER_HEIGHT
        : COMPACT_GROUP_HEIGHT;
    case "systemGroup":
      return isExpanded(context) ? COMPACT_GROUP_HEIGHT + row.items.length * SMALL_ITEM_HEIGHT : COMPACT_GROUP_HEIGHT;
    case "intentGroup":
      return isExpanded(context)
        ? COLLAPSED_INTENT_HEIGHT + row.entries.length * EXPANDED_MEMBER_HEIGHT
        : COLLAPSED_INTENT_HEIGHT;
    case "quietYieldGroup":
      return isExpanded(context)
        ? COMPACT_GROUP_HEIGHT + row.entries.length * EXPANDED_MEMBER_HEIGHT
        : COMPACT_GROUP_HEIGHT;
    case "turnFooter":
      return row.showFailureEndCap ? FAILURE_FOOTER_HEIGHT : FOOTER_HEIGHT;
    case "seenDivider":
      return DIVIDER_HEIGHT;
  }
}

/** The cache key for one row in one context. `rowKey` is the row's immutable
 * id, never a transferable display key. */
export function rowHeightCacheKey(row: TranscriptBodyRow, context: RowHeightEstimateContext): RowHeightCacheKey {
  return {
    sessionKey: context.sessionKey,
    rowKey: row.id,
    widthBucket: widthBucketFor(context.viewportWidth),
    configFingerprint: context.configFingerprint,
    disclosureSignature: context.disclosureSignature ?? "",
  };
}

function keyString(key: RowHeightCacheKey): string {
  return [key.sessionKey, key.rowKey, String(key.widthBucket), key.configFingerprint, key.disclosureSignature].join(
    "\0",
  );
}

export interface RowHeightCache {
  get(key: RowHeightCacheKey): number | undefined;
  set(key: RowHeightCacheKey, height: number): void;
  readonly size: number;
  clear(): void;
}

/** A least-recently-used map of measured row heights. A re-read counts as a
 * use, so rows a reader scrolls back over keep their measurements while the
 * ones they left behind fall out. */
export function createRowHeightCache(maxEntries = 1000): RowHeightCache {
  const entries = createRecencyMap<string, number>(maxEntries);
  return {
    get(key) {
      return entries.get(keyString(key));
    },
    set(key, height) {
      entries.set(keyString(key), height);
    },
    get size() {
      return entries.size;
    },
    clear() {
      entries.clear();
    },
  };
}

// Shared @file mention token parsing, plain-text splicing, path-aware fuzzy
// ranking, and debounced search state for browser and native composers.

import type { AppwireClientLike } from "./clientLike";
import { createFrameworkFreeStore, type FrameworkFreeStore } from "./frameworkFreeStore";
import { hostRequest, normalizeHost } from "./hostRouting";
import type { FileSearchItem, FilesSearchParams } from "./types.gen";

export const FILE_MENTION_DEBOUNCE_MS = 80;
export const FILE_MENTION_MAX_QUERY_LENGTH = 256;
export const FILE_MENTION_DEFAULT_LIMIT = 25;

const FILE_MENTION_MAX_LIMIT = 50;
const FILE_MENTION_DP_MAX_LEN = 512;
const NEG_INF = -1_000_000_000;

const VALID_AT_BOUNDARY_RE = /^[\s([{<"'`]$/u;
const PUNCTUATION_OR_SPACE_HEAD_RE = /^(?:[\s.,;:!?)\]}'"])/u;
const UNQUOTED_STOP_RE = /[\s",;:!?]/u;
const UNQUOTED_TRAILING_PUNCT_RE = /[.,;:!?)}'"]/u;

export interface FileMentionToken {
  start: number;
  end: number;
  query: string;
  quoted: boolean;
}

export interface FileMentionSpliceResult {
  text: string;
  caret: number;
  keepOpen: boolean;
}

export interface FileMentionMatch {
  score: number;
  positions: number[];
}

export type FileMentionTarget =
  | { kind: "session"; ref: string }
  | { kind: "cwd"; host: string | null | undefined; cwd: string };

export interface FileMentionSearchInputs {
  client: Pick<AppwireClientLike, "request"> | null;
  target: FileMentionTarget | null;
  query: string;
  enabled: boolean;
  immediate?: boolean;
  limit?: number;
}

export interface FileMentionSnapshot {
  items: FileSearchItem[];
  loading: boolean;
  truncated: boolean;
  settledQuery: string | null;
}

export interface FileMentionStore extends FrameworkFreeStore<FileMentionSnapshot> {
  search(inputs: FileMentionSearchInputs): () => void;
  clear(): void;
}

export function parseFileMentionToken(
  text: string,
  caret: number,
  protectedRanges?: readonly { start: number; end: number }[],
): FileMentionToken | null {
  if (caret <= 0 || caret > text.length) return null;

  let i = 0;
  while (i < caret) {
    if (text.charAt(i) !== "@" || (i > 0 && !VALID_AT_BOUNDARY_RE.test(text.charAt(i - 1)))) {
      i += 1;
      continue;
    }

    const openPos = i + 1;
    if (openPos < caret && text.charAt(openPos) === '"') {
      let query = "";
      let escaped = false;
      let abortedAt = -1;
      for (let j = openPos + 1; j < caret; j += 1) {
        const ch = text.charAt(j);
        if (ch === "\r" || ch === "\n") {
          abortedAt = j;
          break;
        }
        if (escaped) {
          escaped = false;
          query += ch === '"' || ch === "\\" ? ch : `\\${ch}`;
          continue;
        }
        if (ch === "\\") {
          escaped = true;
          if (j + 1 === caret) {
            query += "\\";
          }
          continue;
        }
        if (ch === '"') {
          abortedAt = j;
          break;
        }
        query += ch;
      }
      if (abortedAt >= 0) {
        i = abortedAt + 1;
        continue;
      }
      if (query.length > FILE_MENTION_MAX_QUERY_LENGTH) return null;
      const end = !escaped && text.charAt(caret) === '"' ? caret + 1 : caret;
      return { start: i, end, query, quoted: true };
    }

    if (openPos < caret && text.charAt(openPos) === "@") {
      i += 1;
      continue;
    }

    let breakAt = -1;
    let bracketDepth = 0;
    for (let j = openPos; j < caret; j += 1) {
      const ch = text.charAt(j);
      if (ch === '"' || /\s/u.test(ch)) {
        breakAt = j;
        break;
      }
      if (ch === "[") bracketDepth += 1;
      else if (ch === "]" && bracketDepth > 0) bracketDepth -= 1;
    }
    if (breakAt >= 0) {
      i = breakAt + 1;
      continue;
    }

    const query = text.slice(openPos, caret);
    if (query.length > FILE_MENTION_MAX_QUERY_LENGTH) return null;
    let maxEnd = text.length;
    if (protectedRanges) {
      for (const range of protectedRanges) {
        if (range.start >= caret && range.start < maxEnd) {
          maxEnd = range.start;
        }
      }
    }
    const end = unquotedMentionEnd(text, caret, maxEnd, bracketDepth);
    return { start: i, end, query, quoted: false };
  }

  return null;
}

/** Net bracket depth of a mention's own query text, by the token parser's
 * own rule: `[` opens, `]` closes only while a `[` is open. */
function mentionBracketDepth(query: string): number {
  let depth = 0;
  for (const ch of query) {
    if (ch === "[") depth += 1;
    else if (ch === "]" && depth > 0) depth -= 1;
  }
  return depth;
}

/** The unquoted mention end the token parser chooses from `caret`: scan
 * forward to the next stop character (an unmatched `]` stops it too), then
 * strip trailing punctuation back no further than the caret. `bracketDepth`
 * carries the query's own open brackets, so a label like `@docs/[0` keeps
 * consuming `]` past it exactly as the parser's forward extension does. */
function unquotedMentionEnd(text: string, caret: number, maxEnd: number, bracketDepth: number): number {
  let end = caret;
  while (end < maxEnd) {
    const ch = text.charAt(end);
    if (UNQUOTED_STOP_RE.test(ch)) break;
    if (ch === "[") {
      bracketDepth += 1;
    } else if (ch === "]") {
      if (bracketDepth === 0) break;
      bracketDepth -= 1;
    }
    end += 1;
  }
  while (end > caret && UNQUOTED_TRAILING_PUNCT_RE.test(text.charAt(end - 1))) {
    end -= 1;
  }
  return end;
}

/** The mention text one path serializes to: `@path`, or `@"path"` when the
 * path contains whitespace or quotes or starts with its own `@`. */
export function formatFileMention(path: string): string {
  const needsQuotes = path.startsWith("@") || /[\s"]/u.test(path);
  return needsQuotes ? `@"${path.replace(/\\/g, "\\\\").replace(/"/g, '\\"')}"` : `@${path}`;
}

/** Whether a character may directly precede an `@` mention start: the token
 * parser's own boundary class (whitespace and open punctuation). */
export function isValidFileMentionBoundary(character: string): boolean {
  return VALID_AT_BOUNDARY_RE.test(character);
}

/** Whether a character directly after a committed mention bounds it, so no
 * separator is needed: the splice's own trailing-space rule, which skips the
 * space before whitespace or closing punctuation. */
export function isFileMentionSuffixBoundary(character: string): boolean {
  return PUNCTUATION_OR_SPACE_HEAD_RE.test(character);
}

/** Whether `label` at `offset` still reads as one whole mention, judged
 * locally on the mention's own span so surrounding prose cannot derail the
 * answer: the label must match, the preceding character (if any) must be a
 * valid `@` boundary, and the text after an unquoted label must not extend
 * the path (the token parser's stop and trailing-punctuation rules, applied
 * from the label's end). A quoted label is bounded by its closing quote, so
 * nothing after it can extend the mention. Suffix-rule punctuation directly
 * after a bracket-free label bounds it, so a pick inside prose like
 * `(@pick)—then` or `@pick...then` stays byte-identical to the plain splice
 * and a saved draft restores it as a pill; text the person later types
 * against the label answers fileMentionExtendsAt instead, so an extension
 * like `.bak` separates while a sentence-ending period bounds by the
 * parser's trailing strip. A label carrying its own open brackets keeps the
 * parser's bracket grammar, where a `]` that closes one belongs to the
 * label. Locality matters: delegating to the whole-text token scan would
 * let an earlier abandoned `@"` query swallow the check and drive a
 * separator into a whole chip on every edit. */
export function completeFileMentionAt(text: string, offset: number, label: string): boolean {
  if (offset < 0 || !text.startsWith(label, offset)) return false;
  if (offset > 0 && !isValidFileMentionBoundary(text.charAt(offset - 1))) return false;
  if (label.startsWith('@"') && label.endsWith('"')) return true;
  const caret = offset + label.length;
  const depth = mentionBracketDepth(label.slice(1));
  if (depth === 0 && isFileMentionSuffixBoundary(text.charAt(caret))) return true;
  const end = unquotedMentionEnd(text, caret, text.length, depth);
  return end === caret;
}

/** The text the token parser's own forward scan reads past an unquoted
 * label's end: empty when something bounds the label, the would-be
 * extension otherwise. The integrity rule compares this region across an
 * edit: a region that changed is text the person just shaped against the
 * pill and answers the scan, while an unchanged region keeps the judgment
 * the edit that produced it already earned. */
export function fileMentionConsumedSuffix(text: string, offset: number, label: string): string {
  if (label.startsWith('@"') && label.endsWith('"')) return "";
  const caret = offset + label.length;
  const depth = mentionBracketDepth(label.slice(1));
  return text.slice(caret, unquotedMentionEnd(text, caret, text.length, depth));
}

/** Whether the token parser's own forward scan reads past an unquoted
 * label's end, with no suffix-boundary shortcut. The integrity rule applies
 * this only to text the person just typed against an existing pill: a fresh
 * pick answers the splice's suffix rule instead (completeFileMentionAt), so
 * the commit stays byte-identical to the plain splice, while typed
 * extensions separate and a sentence-ending period bounds by the scan's
 * own trailing-punctuation strip. */
export function fileMentionExtendsAt(text: string, offset: number, label: string): boolean {
  return fileMentionConsumedSuffix(text, offset, label) !== "";
}

export function spliceFileMention(
  text: string,
  token: FileMentionToken,
  item: FileSearchItem,
): FileMentionSpliceResult {
  const before = text.slice(0, token.start);
  const suffix = text.slice(token.end);

  const isDir = item.kind === "dir";
  const rawPath = isDir ? `${item.path.replace(/\/+$/, "")}/` : item.path;
  const formatted = formatFileMention(rawPath);

  if (isDir) {
    const caretOffset = formatted.startsWith('@"') ? formatted.length - 1 : formatted.length;
    return {
      text: before + formatted + suffix,
      caret: before.length + caretOffset,
      keepOpen: true,
    };
  }

  const inserted = PUNCTUATION_OR_SPACE_HEAD_RE.test(suffix) ? formatted : `${formatted} `;
  return {
    text: before + inserted + suffix,
    caret: before.length + inserted.length,
    keepOpen: false,
  };
}

function normalizeQuery(query: string): string {
  let q = query;
  while (q.startsWith("./")) q = q.slice(2);
  return q;
}

function queryIncludesDotfiles(normalized: string): boolean {
  const q = normalizeQuery(normalized);
  return q.startsWith(".") || q.includes("/.");
}

function foldCharCode(ch: string, code: number): string {
  if (code < 128) {
    return code >= 65 && code <= 90 ? String.fromCharCode(code + 32) : ch;
  }
  return ch.toLowerCase();
}

function isLowerChar(ch: string, code: number): boolean {
  if (code < 128) return code >= 97 && code <= 122;
  const lower = ch.toLowerCase();
  return lower !== ch.toUpperCase() && ch === lower;
}

function isUpperChar(ch: string, code: number): boolean {
  if (code < 128) return code >= 65 && code <= 90;
  const upper = ch.toUpperCase();
  return ch.toLowerCase() !== upper && ch === upper;
}

function isSubsequenceFold(path: string, query: string): boolean {
  if (query.length === 0) return true;
  let qi = 0;
  let qFold = foldCharCode(query.charAt(0), query.charCodeAt(0));
  for (let j = 0; j < path.length; j += 1) {
    const pFold = foldCharCode(path.charAt(j), path.charCodeAt(j));
    if (pFold === qFold) {
      qi += 1;
      if (qi >= query.length) return true;
      qFold = foldCharCode(query.charAt(qi), query.charCodeAt(qi));
    }
  }
  return false;
}

function splitDirPrefixQuery(norm: string): { prefix: string; dirNoSlash: string; frag: string } | null {
  const lastSlash = norm.lastIndexOf("/");
  if (lastSlash < 0) return null;
  return {
    prefix: norm.slice(0, lastSlash + 1),
    dirNoSlash: norm.slice(0, lastSlash),
    frag: norm.slice(lastSlash + 1),
  };
}

function hasExactDirPrefixScope(
  items: readonly FileSearchItem[],
  norm: string,
): { prefix: string; frag: string } | null {
  const split = splitDirPrefixQuery(norm);
  if (!split) return null;
  for (const item of items) {
    if (
      item.path.startsWith(split.prefix) ||
      (split.dirNoSlash !== "" && item.kind === "dir" && item.path === split.dirNoSlash)
    ) {
      return { prefix: split.prefix, frag: split.frag };
    }
  }
  return null;
}

export function scoreFileMention(path: string, query: string): FileMentionMatch | null {
  const norm = normalizeQuery(query);
  if (norm.length === 0) {
    return { score: 0, positions: [] };
  }
  const split = splitDirPrefixQuery(norm);
  if (split && path.startsWith(split.prefix)) {
    const prefixPositions = Array.from({ length: split.prefix.length }, (_, k) => k);
    if (split.frag === "") {
      return { score: 0, positions: prefixPositions };
    }
    const relMatch = scoreNormalizedFileMention(path.slice(split.prefix.length), split.frag);
    if (!relMatch) return null;
    return {
      score: relMatch.score,
      positions: [...prefixPositions, ...relMatch.positions.map((pos) => split.prefix.length + pos)],
    };
  }
  return scoreNormalizedFileMention(path, norm);
}

function scoreNormalizedFileMention(path: string, norm: string): FileMentionMatch | null {
  if (norm.length === 0) {
    return { score: 0, positions: [] };
  }
  if (norm.length > path.length || !isSubsequenceFold(path, norm)) {
    return null;
  }

  const n = path.length;
  const m = norm.length;
  const pFold = new Array<string>(n);
  let slashCount = 0;
  let basenameStart = 0;
  for (let j = 0; j < n; j += 1) {
    const ch = path.charAt(j);
    const code = path.charCodeAt(j);
    pFold[j] = foldCharCode(ch, code);
    if (code === 47) {
      slashCount += 1;
      basenameStart = j + 1;
    }
  }

  const qFold = new Array<string>(m);
  for (let i = 0; i < m; i += 1) {
    qFold[i] = foldCharCode(norm.charAt(i), norm.charCodeAt(i));
  }

  const posBonus = new Int32Array(n);
  for (let j = 0; j < n; j += 1) {
    let b = 1;
    if (j === 0) {
      b += 24;
    } else {
      const prevCode = path.charCodeAt(j - 1);
      if (prevCode === 47) {
        b += 24;
      } else if (
        prevCode === 95 ||
        prevCode === 45 ||
        prevCode === 46 ||
        prevCode === 32 ||
        (isLowerChar(path.charAt(j - 1), prevCode) && isUpperChar(path.charAt(j), path.charCodeAt(j)))
      ) {
        b += 14;
      }
    }
    if (j >= basenameStart) {
      b += 12;
    }
    posBonus[j] = b;
  }

  let positions: number[];
  let alignScore: number;

  if (n > FILE_MENTION_DP_MAX_LEN) {
    positions = [];
    let qi = 0;
    for (let j = 0; j < n && qi < m; j += 1) {
      if (pFold[j] === qFold[qi]) {
        positions.push(j);
        qi += 1;
      }
    }
    if (positions.length !== m) return null;
    alignScore = scoreAlignmentPositions(path, norm, posBonus, positions);
  } else {
    const dp = alignFileMentionDP(path, pFold, norm, qFold, posBonus);
    if (!dp) return null;
    positions = dp.positions;
    alignScore = dp.alignScore;
  }

  const baseFold = pFold.slice(basenameStart).join("");
  const lowerQuery = qFold.join("");
  const exactBase = baseFold === lowerQuery;
  const basePrefix = baseFold.startsWith(lowerQuery);
  const fullPrefix = pFold.join("").startsWith(lowerQuery);
  const hasQuerySlash = norm.includes("/");
  const firstPos = positions[0];
  const allInBase = !hasQuerySlash && firstPos !== undefined && firstPos >= basenameStart;

  let score = alignScore;
  if (exactBase) score += 200;
  if (basePrefix) score += 100;
  if (fullPrefix) score += 80;
  if (allInBase) score += 60;
  score -= 2 * slashCount;
  score -= Math.floor(n / 8);
  return { score, positions };
}

function alignFileMentionDP(
  path: string,
  pFold: readonly string[],
  query: string,
  qFold: readonly string[],
  posBonus: Int32Array,
): { positions: number[]; alignScore: number } | null {
  const m = query.length;
  const n = path.length;

  let prevScore = new Int32Array(n);
  let currScore = new Int32Array(n);
  const back = new Int16Array(m * n);

  const q0 = query.charAt(0);
  const qFold0 = qFold[0] ?? "";
  for (let j = 0; j < n; j += 1) {
    if (pFold[j] === qFold0) {
      let s = posBonus[j] ?? 0;
      if (path.charAt(j) === q0) s += 2;
      prevScore[j] = s;
    } else {
      prevScore[j] = NEG_INF;
    }
  }

  for (let i = 1; i < m; i += 1) {
    let bestGapScore = NEG_INF;
    let bestGapIdx = -1;
    const qi = query.charAt(i);
    const qFoldI = qFold[i] ?? "";
    const rowOffset = i * n;

    for (let j = 0; j < n; j += 1) {
      currScore[j] = NEG_INF;
      back[rowOffset + j] = -1;

      if (j >= 2) {
        const prevIdx = j - 2;
        const prevVal = prevScore[prevIdx] ?? NEG_INF;
        if (prevVal > NEG_INF / 2) {
          const cand = prevVal + prevIdx;
          if (cand > bestGapScore) {
            bestGapScore = cand;
            bestGapIdx = prevIdx;
          }
        }
      }

      if (j < i || pFold[j] !== qFoldI) continue;

      let bestPrevScore = NEG_INF;
      let bestPrev = -1;
      if (bestGapIdx >= 0) {
        bestPrevScore = bestGapScore - j - 1;
        bestPrev = bestGapIdx;
      }

      const adjVal = prevScore[j - 1] ?? NEG_INF;
      if (adjVal > NEG_INF / 2) {
        const consecScore = adjVal + 16;
        if (consecScore > bestPrevScore) {
          bestPrevScore = consecScore;
          bestPrev = j - 1;
        }
      }
      if (bestPrev < 0) continue;

      let s = bestPrevScore + (posBonus[j] ?? 0);
      if (path.charAt(j) === qi) s += 2;
      currScore[j] = s;
      back[rowOffset + j] = bestPrev;
    }

    const tmp = prevScore;
    prevScore = currScore;
    currScore = tmp;
  }

  let bestAlignScore = NEG_INF;
  let endJ = -1;
  for (let j = m - 1; j < n; j += 1) {
    const val = prevScore[j] ?? NEG_INF;
    if (val > bestAlignScore) {
      bestAlignScore = val;
      endJ = j;
    }
  }
  if (endJ < 0) return null;

  const positions = new Array<number>(m);
  let cur = endJ;
  for (let i = m - 1; i >= 0; i -= 1) {
    positions[i] = cur;
    if (i > 0) {
      cur = back[i * n + cur] ?? -1;
    }
  }
  return { positions, alignScore: bestAlignScore };
}

function scoreAlignmentPositions(
  path: string,
  query: string,
  posBonus: Int32Array,
  positions: readonly number[],
): number {
  let score = 0;
  for (let i = 0; i < positions.length; i += 1) {
    const j = positions[i] ?? 0;
    score += posBonus[j] ?? 0;
    if (path.charAt(j) === query.charAt(i)) {
      score += 2;
    }
    if (i > 0) {
      const prev = positions[i - 1] ?? 0;
      if (j === prev + 1) {
        score += 16;
      } else {
        const skipped = j - prev - 1;
        score -= 3 + (skipped - 1);
      }
    }
  }
  return score;
}

export function matchFileMentionPositions(path: string, query: string): number[] {
  return scoreFileMention(path, query)?.positions ?? [];
}

function countSlashes(path: string): number {
  let count = 0;
  for (let i = 0; i < path.length; i += 1) {
    if (path.charCodeAt(i) === 47) count += 1;
  }
  return count;
}

function kindRank(kind: string): number {
  return kind === "file" ? 0 : 1;
}

function compareStringsLexical(a: string, b: string): number {
  return a < b ? -1 : a > b ? 1 : 0;
}

function rankEmptyFileMentions(items: readonly FileSearchItem[], limit?: number): FileSearchItem[] {
  const out = [...items].sort((a, b) => {
    const segDiff = countSlashes(a.path) - countSlashes(b.path);
    if (segDiff !== 0) return segDiff;
    const kDiff = kindRank(a.kind) - kindRank(b.kind);
    if (kDiff !== 0) return kDiff;
    return compareStringsLexical(a.path, b.path);
  });
  return limit !== undefined && limit > 0 ? out.slice(0, limit) : out;
}

export function rankFileMentions(items: readonly FileSearchItem[], query: string, limit?: number): FileSearchItem[] {
  const norm = normalizeQuery(query);
  if (norm === "") {
    return rankEmptyFileMentions(items, limit);
  }
  const dirScope = hasExactDirPrefixScope(items, norm);
  if (dirScope && dirScope.frag === "") {
    const underDir = items.filter((item) => item.path.startsWith(dirScope.prefix));
    return rankEmptyFileMentions(underDir, limit);
  }

  const scored: Array<{ item: FileSearchItem; score: number; segments: number }> = [];
  for (const item of items) {
    if (dirScope && !item.path.startsWith(dirScope.prefix)) {
      continue;
    }
    const match = scoreFileMention(item.path, norm);
    if (!match) continue;
    scored.push({
      item,
      score: match.score,
      segments: countSlashes(item.path),
    });
  }
  scored.sort((a, b) => {
    if (a.score !== b.score) return b.score - a.score;
    const kDiff = kindRank(a.item.kind) - kindRank(b.item.kind);
    if (kDiff !== 0) return kDiff;
    if (a.segments !== b.segments) return a.segments - b.segments;
    if (a.item.path.length !== b.item.path.length) return a.item.path.length - b.item.path.length;
    return compareStringsLexical(a.item.path, b.item.path);
  });

  const sortedItems = scored.map((entry) => entry.item);
  return limit !== undefined && limit > 0 ? sortedItems.slice(0, limit) : sortedItems;
}

function scopeKeyOfTarget(target: FileMentionTarget): string {
  if (target.kind === "session") {
    return `session\u0000${target.ref}`;
  }
  return `cwd\u0000${normalizeHost(target.host ?? null)}\u0000${target.cwd.trim()}`;
}

export function createFileMentionStore(): FileMentionStore {
  const store = createFrameworkFreeStore<FileMentionSnapshot>(() => ({
    items: [],
    loading: false,
    truncated: false,
    settledQuery: null,
  }));

  let requestSeq = 0;
  let pendingTimer: ReturnType<typeof setTimeout> | null = null;
  let lastCache: {
    client: object;
    scopeKey: string;
    query: string;
    items: FileSearchItem[];
    truncated: boolean;
  } | null = null;

  const cancelPendingTimer = () => {
    if (pendingTimer !== null) {
      clearTimeout(pendingTimer);
      pendingTimer = null;
    }
  };

  return {
    ...store,
    clear() {
      cancelPendingTimer();
      requestSeq += 1;
      lastCache = null;
      const cur = store.getState();
      if (cur.items.length > 0 || cur.loading || cur.truncated || cur.settledQuery !== null) {
        store.setState({ items: [], loading: false, truncated: false, settledQuery: null });
      }
    },
    search(inputs) {
      cancelPendingTimer();
      requestSeq += 1;
      const seq = requestSeq;

      const { client, target, query, enabled, immediate = false, limit } = inputs;
      if (!enabled || client === null || target === null) {
        lastCache = null;
        store.setState({ items: [], loading: false, truncated: false, settledQuery: null });
        return () => {};
      }

      const normQuery = normalizeQuery(query);
      if (normQuery.length > FILE_MENTION_MAX_QUERY_LENGTH) {
        lastCache = null;
        store.setState({ items: [], loading: false, truncated: false, settledQuery: normQuery });
        return () => {};
      }

      const resolvedLimit =
        limit !== undefined && limit > 0 ? Math.min(limit, FILE_MENTION_MAX_LIMIT) : FILE_MENTION_DEFAULT_LIMIT;
      const scopeKey = scopeKeyOfTarget(target);

      let optimisticItems: FileSearchItem[] = [];
      let optimisticTruncated = false;
      if (
        lastCache &&
        lastCache.client === client &&
        lastCache.scopeKey === scopeKey &&
        queryIncludesDotfiles(lastCache.query) === queryIncludesDotfiles(normQuery) &&
        normQuery.toLowerCase().startsWith(lastCache.query.toLowerCase())
      ) {
        optimisticItems = rankFileMentions(lastCache.items, normQuery, resolvedLimit);
        optimisticTruncated = lastCache.truncated;
      } else if (lastCache && (lastCache.client !== client || lastCache.scopeKey !== scopeKey)) {
        lastCache = null;
      }

      store.setState({
        items: optimisticItems,
        loading: true,
        truncated: optimisticTruncated,
        settledQuery: null,
      });

      let active = true;
      const delayMs = immediate ? 0 : FILE_MENTION_DEBOUNCE_MS;
      const timer = setTimeout(() => {
        if (pendingTimer === timer) pendingTimer = null;
        if (!active || seq !== requestSeq) return;

        const params: FilesSearchParams =
          target.kind === "session"
            ? { ref: target.ref, query: normQuery, limit: resolvedLimit }
            : { cwd: target.cwd, query: normQuery, limit: resolvedLimit };

        const req =
          target.kind === "session"
            ? client.request("evener/files/search", params)
            : hostRequest(client, target.host, "evener/files/search", params);

        void req.then(
          (resp) => {
            if (!active || seq !== requestSeq) return;
            const items = Array.isArray(resp?.items) ? resp.items : [];
            const truncated = Boolean(resp?.truncated);
            lastCache = { client, scopeKey, query: normQuery, items, truncated };
            store.setState({ items, loading: false, truncated, settledQuery: normQuery });
          },
          () => {
            if (!active || seq !== requestSeq) return;
            lastCache = null;
            store.setState({ items: [], loading: false, truncated: false, settledQuery: normQuery });
          },
        );
      }, delayMs);
      pendingTimer = timer;

      return () => {
        active = false;
        clearTimeout(timer);
        if (pendingTimer === timer) pendingTimer = null;
      };
    },
  };
}

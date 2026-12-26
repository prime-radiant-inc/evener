// Search mode: the palette's default mode (query is empty or doesn't start
// with "/"). Three concerns, all ported from search.js's search-mode block:
//   - fetchSearch: the backend session search over the typed AppWire method.
//   - findInSessionMatches: the "In session · N" section, scanning the focused
//     session's loaded ThreadModel (turns -> items -> text). Choosing a
//     message, thought or action row opens the session's own Find on it
//     (panes/session/find).
//   - buildSnippet / highlightParts: the <mark>-highlighted context strings.
//     Returned as structured parts (not HTML) so the React overlay renders
//     <mark> without dangerouslySetInnerHTML - React escapes for us, so the
//     legacy's escapeHtml has no successor here.

//   - messageMatchRows / messageSnippets: the "Found in messages" section,
//     the sessions the hub matched by message text that have no live or
//     past row, one row per session in the hub's order.
import {
  type AppwireClientLike,
  findIndexIn,
  findNeedle,
  type ItemModel,
  type SearchResponse,
  type SearchResult,
  type ThreadModel,
  type TranscriptDisplayConfigV1,
} from "@evener/appwire-client";
import { projectedSearchTexts, rowShowsOwnText } from "../../panes/session/find/findHits";
import { messageAsShown } from "../../panes/session/find/messageText";

// One text run of a highlighted string: `mark` true means it is the matched
// substring (rendered inside <mark>), false means surrounding context.
export interface HighlightPart {
  text: string;
  mark: boolean;
}

export interface InSessionMatch {
  turn: number; // 1-based turn number, for the "turn N" row label
  itemId: string;
  snippet: HighlightPart[];
}

export function fetchSearch(query: string, client: AppwireClientLike): Promise<SearchResponse> {
  return client.request("evener/search", { query });
}

// normalizeWhitespace collapses runs of whitespace to a single space and
// trims, matching the legacy's `(el.textContent||"").replace(/\s+/g," ").trim()`
// so a match spanning a newline in the model's item text still resolves.
function normalizeWhitespace(text: string): string {
  return text.replace(/\s+/g, " ").trim();
}

// itemSearchTexts gathers every user-VISIBLE text an item renders in the
// transcript, so search finds what the user can see (reviewer adjudication
// I2), not just the settled message text. What the view shows is read from
// projectedSearchTexts, the same rule the session's own Find counts, so a
// tool call is offered by its summary and body words - never by raw output a
// suppressed or unprojected row would not paint. Each source that matches
// produces its own hit, all sharing the item's turn label.
// A steer's or a memory refresh's row shows only what the shared projection
// reads for it (Find's rule, shared): a suppressed task steer renders nothing,
// a daemon steer's reminder wrapper is stripped on screen, and a refresh's
// recorded Text stays behind a folded Source. Its raw `text` is therefore not a
// word a hit could land on - and a tool call's raw `text` is not what its row
// paints either.
function itemSearchTexts(item: ItemModel, projected: ReadonlyMap<string, readonly string[]>): string[] {
  const texts: string[] = [];
  // A message is read as its row shows it (a reply's Markdown rendered), the
  // way the session's own Find reads it, so a message row here is one Find
  // can land on.
  const message = messageAsShown(item);
  // A system notice or warning is read the way its row shows it (projected
  // below), not from the raw wire text: a scaffold's raw Markdown and a
  // failure's echoed line are not what is on screen. A thought's `text` is its
  // trace, which no row shows, so only the summaries below are read for it.
  if (message !== null) texts.push(message);
  else if (!rowShowsOwnText(item) && item.type !== "reasoning" && item.text) texts.push(item.text);
  // What the view shows this item as - an action row's rationale, a thought's
  // summaries where the view shows the thought. Find's own rule, shared, so a
  // hit here is always one Find can land on.
  const shown = projected.get(item.id);
  if (shown !== undefined) texts.push(...shown);
  return texts;
}

// A search query as its words, for a scan of one session's loaded text.
// Quotes are the hub's phrase syntax for a search across sessions; a session
// scan has no phrases, so it reads a quoted query as its words, here and in
// the session's Find the words are handed to. A quote is a word boundary, as
// the hub reads it: a quote and the whitespace beside it become one space, so
// text glued to a quote stays its own word and the rest reads as typed.
export function withoutQuotes(query: string): string {
  return query.replace(/\s*"\s*/g, " ").trim();
}

export function findInSessionMatches(
  model: ThreadModel,
  query: string,
  config: TranscriptDisplayConfigV1,
): InSessionMatch[] {
  // The shared find needle: case and the shape of whitespace never decide a
  // match, here or in the session's Find, and neither do quote characters.
  const q = findNeedle(withoutQuotes(query));
  if (!q) return [];
  const projected = projectedSearchTexts(model, config);
  const out: InSessionMatch[] = [];
  let turnNumber = 0;
  for (const turn of model.turns) {
    turnNumber += 1;
    for (const item of turn.items) {
      for (const raw of new Set(itemSearchTexts(item, projected))) {
        const text = normalizeWhitespace(raw);
        if (!text) continue;
        const hit = findIndexIn(text, q);
        if (hit < 0) continue;
        out.push({ turn: turnNumber, itemId: item.id, snippet: buildSnippet(text, hit, q.length) });
      }
    }
  }
  return out;
}

const SNIPPET_CONTEXT = 40;

export function buildSnippet(text: string, hit: number, len: number): HighlightPart[] {
  const start = Math.max(0, hit - SNIPPET_CONTEXT);
  const end = Math.min(text.length, hit + len + SNIPPET_CONTEXT);
  const before = (start > 0 ? "…" : "") + text.slice(start, hit);
  const match = text.slice(hit, hit + len);
  const after = text.slice(hit + len, end) + (end < text.length ? "…" : "");
  return [
    { text: before, mark: false },
    { text: match, mark: true },
    { text: after, mark: false },
  ];
}

export function highlightParts(text: string, query: string): HighlightPart[] {
  if (!query) return [{ text, mark: false }];
  const needle = findNeedle(withoutQuotes(query));
  const i = findIndexIn(text, needle);
  if (i < 0) return [{ text, mark: false }];
  return [
    { text: text.slice(0, i), mark: false },
    { text: text.slice(i, i + needle.length), mark: true },
    { text: text.slice(i + needle.length), mark: false },
  ];
}

// The hub's message matches that have no live or past row, in the hub's order.
// A session already listed as live or past keeps that one row, so a message
// match never adds a second row for it.
export function messageMatchRows(resp: SearchResponse | null | undefined, listed: ReadonlySet<string>): SearchResult[] {
  return (resp?.inSessions ?? []).filter((result) => !listed.has(result.ref));
}

// The newest hit's snippet for each session the hub matched by message text,
// keyed by session ref. The hub returns a session's hits newest first; a
// session without hits has no snippet.
export function messageSnippets(resp: SearchResponse | null | undefined): Map<string, HighlightPart[]> {
  const snippets = new Map<string, HighlightPart[]>();
  for (const result of resp?.inSessions ?? []) {
    const newest = result.hits?.[0];
    if (!newest) continue;
    snippets.set(
      result.ref,
      newest.snippet.map((part) => ({ text: part.text, mark: part.match === true })),
    );
  }
  return snippets;
}

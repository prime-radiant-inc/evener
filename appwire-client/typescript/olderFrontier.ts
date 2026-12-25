// Older-history frontier provenance (#5585): the cursor and the statement it
// makes about the frontier always travel together. Kept in its own module so
// both transcriptHistory.ts and turnHistoryMerge.ts can write the pair without
// importing each other.

import { comparePositions, type OlderFrontier, type ThreadModel, type TurnModel } from "./model";
import type { ThreadItemPosition } from "./types.gen";

/** The frontier provenance a source response names: its cursor, or a
 * source-named end of history when it carries none. */
export function frontierFromCursor(resp: { olderCursor?: string }): OlderFrontier {
  return resp.olderCursor ?? "none";
}

/** A model's frontier provenance. A model that never recorded one — a cache
 * seed, a hand-built model, or a lean read that never asked for history — is
 * explicitly UNKNOWN, never "none". */
export function olderFrontierOf(model: Pick<ThreadModel, "olderFrontier">): OlderFrontier {
  return model.olderFrontier ?? "unknown";
}

/** True only when a source read or page named the end of older history: no
 * cursor AND recorded provenance "none". A cache seed's unknown frontier is
 * never exhausted. */
export function olderHistoryExhausted(model: Pick<ThreadModel, "olderCursor" | "olderFrontier">): boolean {
  return model.olderCursor === undefined && olderFrontierOf(model) === "none";
}

/** The one place a source-named frontier is written: the opaque cursor and its
 * provenance always change together. */
export function withOlderFrontier<M extends ThreadModel>(model: M, cursor: string | undefined): M {
  const next = { ...model, olderCursor: cursor, olderFrontier: cursor === undefined ? "none" : cursor };
  delete next.olderRebase;
  return next;
}

/** Records that the source refused the held cursor. The cursor stays, so a
 * re-read that fails leaves the next demand something to ask with, but its
 * provenance is unknown: the next read's own cursor replaces it. */
export function refuseOlderCursor<M extends ThreadModel>(model: M): M {
  return { ...model, olderFrontier: "unknown" };
}

// The earliest held item's position: turns are ordered by position, but a
// turn without items can come first, so every turn's first item counts.
export function earliestPosition(turns: readonly TurnModel[]): ThreadItemPosition | undefined {
  let earliest: ThreadItemPosition | undefined;
  for (const turn of turns) {
    const position = turn.items[0]?.position;
    if (position && (!earliest || comparePositions(position, earliest) < 0)) earliest = position;
  }
  return earliest;
}

function holdsPosition(turns: readonly TurnModel[], position: ThreadItemPosition): boolean {
  return turns.some((turn) => turn.items.some((item) => comparePositions(item.position, position) === 0));
}

/** The position the next older page is asked from beside olderCursor, or none
 * when the cursor already stands there. The row must still be held: rows
 * dropped since then would otherwise be skipped. */
export function olderPageBefore(
  model: Pick<ThreadModel, "olderRebase" | "history" | "turns">,
): ThreadItemPosition | undefined {
  const rebase = model.olderRebase;
  if (rebase === undefined) return undefined;
  return holdsPosition(model.history?.turns ?? model.turns, rebase) ? rebase : undefined;
}

export type OlderPaging = Pick<ThreadModel, "olderCursor" | "olderFrontier" | "olderRebase">;

export function heldOlderPaging(model: ThreadModel): OlderPaging {
  return {
    olderCursor: model.olderCursor,
    olderFrontier: olderFrontierOf(model),
    olderRebase: model.olderRebase,
  };
}

/** How older paging continues once a latest-window read merged into held
 * history. `turns` are the held rows the read leaves in place, `window` the
 * range it returned.
 *
 * The held cursor stays while rows older than the window are held and no
 * source refused it. Otherwise the read's own cursor continues; when it
 * replaces a refused one, the older rows held stay, and olderRebase names
 * where they end. */
export function olderPagingAfterRead(
  model: ThreadModel,
  turns: readonly TurnModel[],
  window: readonly [ThreadItemPosition, ThreadItemPosition] | undefined,
  read: { olderCursor: string | undefined; olderFrontier: OlderFrontier },
  fallback: boolean,
): OlderPaging {
  const known = olderFrontierOf(model) !== "unknown";
  // A saved window speaks for the saved index: it never replaces a live
  // continuation the held history names.
  if (fallback && known && model.olderCursor !== undefined) return heldOlderPaging(model);
  const oldest = earliestPosition(turns);
  if (!oldest || (window && comparePositions(oldest, window[0]) >= 0)) return read;
  // Held rows reach further back than the window. An unknown frontier is not
  // evidence of a held continuation: keeping it would leave a cursorless
  // recovery read with an unchanged frontier, and older demand would retry
  // forever.
  if (known) return heldOlderPaging(model);
  const refused = model.olderCursor !== undefined;
  return refused && read.olderCursor !== undefined ? { ...read, olderRebase: oldest } : read;
}

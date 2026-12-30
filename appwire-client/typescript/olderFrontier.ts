// Older-history frontier provenance (#5585): the cursor and the statement it
// makes about the frontier always travel together. Kept in its own module so
// both transcriptHistory.ts and turnHistoryMerge.ts can write the pair without
// importing each other.

import { comparePositions, type OlderFrontier, type OlderGap, type ThreadModel, type TurnModel } from "./model";
import type { ThreadItemPosition, Turn } from "./types.gen";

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

// The earliest held item's position, or the earliest newer than `after`.
// Turns are ordered by position, but a turn without items can come first and
// one turn can hold rows on both sides of `after`, so every turn counts.
export function earliestPosition(
  turns: readonly TurnModel[],
  after?: ThreadItemPosition,
): ThreadItemPosition | undefined {
  let earliest: ThreadItemPosition | undefined;
  for (const turn of turns) {
    const position = after
      ? turn.items.find((item) => item.position && comparePositions(item.position, after) > 0)?.position
      : turn.items[0]?.position;
    if (position && (!earliest || comparePositions(position, earliest) < 0)) earliest = position;
  }
  return earliest;
}

function latestPositionBefore(turns: readonly TurnModel[], before: ThreadItemPosition): ThreadItemPosition | undefined {
  let latest: ThreadItemPosition | undefined;
  for (const turn of turns) {
    for (const { position } of turn.items) {
      if (!position || comparePositions(position, before) >= 0) continue;
      if (!latest || comparePositions(position, latest) > 0) latest = position;
    }
  }
  return latest;
}

/** The oldest row held without a gap up to the live end. */
export function oldestConnectedPosition(
  model: Pick<ThreadModel, "history" | "turns" | "olderGap">,
): ThreadItemPosition | undefined {
  return earliestPosition(model.history?.turns ?? model.turns, model.olderGap?.to);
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

export interface OlderPaging extends Pick<ThreadModel, "olderCursor" | "olderRebase" | "olderGap"> {
  olderFrontier: OlderFrontier;
}

export function heldOlderPaging(model: ThreadModel): OlderPaging {
  return {
    olderCursor: model.olderCursor,
    olderFrontier: olderFrontierOf(model),
    olderRebase: model.olderRebase,
    olderGap: model.olderGap,
  };
}

/** Closes the gap once rows down to `reached` are held above it: older paging
 * goes on with what continues below the run held there. A run that lost rows
 * since, or has no usable continuation, is passed by position instead. */
function closeOlderGap(paging: OlderPaging, reached: ThreadItemPosition, turns: readonly TurnModel[]): OlderPaging {
  const gap = paging.olderGap;
  if (!gap || comparePositions(reached, gap.to) > 0) return paging;
  if (comparePositions(reached, gap.from) < 0) return closeOlderGap({ ...paging, olderGap: gap.below }, reached, turns);
  if (gap.olderFrontier !== "unknown" && holdsPosition(turns, gap.from))
    return {
      olderCursor: gap.olderCursor,
      olderFrontier: gap.olderFrontier,
      olderRebase: undefined,
      olderGap: gap.below,
    };
  return { ...paging, olderRebase: earliestPosition(turns, gap.below?.to), olderGap: gap.below };
}

/** Older paging after a page merged: `model` held the rows before it. A page
 * that names no older history has served everything below it. */
export function olderPagingAfterPage<M extends ThreadModel>(
  model: ThreadModel,
  merged: M,
  page: readonly Turn[],
  end: boolean,
): M {
  if (!merged.olderGap) return merged;
  if (end) return { ...merged, olderGap: undefined };
  let reached: ThreadItemPosition | undefined;
  for (const { position } of page.flatMap((turn) => turn.items ?? []))
    if (position && (!reached || comparePositions(position, reached) < 0)) reached = position;
  if (!reached) return merged;
  return { ...merged, ...closeOlderGap(heldOlderPaging(merged), reached, model.history?.turns ?? model.turns) };
}

/** How older paging continues once a latest-window read merged into held
 * history. `turns` are the held rows the read leaves in place, `window` the
 * range it returned.
 *
 * The held cursor stays while the rows it stands below reach the window
 * without a gap and no source refused it. Otherwise the read's own cursor
 * continues: beside a refused one, olderRebase names where the held rows end;
 * above a gap, olderGap keeps what continued the rows held below it. */
export function olderPagingAfterRead(
  model: ThreadModel,
  turns: readonly TurnModel[],
  window: readonly [ThreadItemPosition, ThreadItemPosition] | undefined,
  read: { olderCursor: string | undefined; olderFrontier: OlderFrontier },
  fallback: boolean,
): OlderPaging {
  const own = heldOlderPaging(model);
  const known = own.olderFrontier !== "unknown";
  // A saved window speaks for the saved index: it never replaces a live
  // continuation the held history names.
  const keepsLive = fallback && known && own.olderCursor !== undefined;
  const oldest = earliestPosition(turns, own.olderGap?.to);
  if (!oldest) return keepsLive ? own : read;
  const next: OlderPaging = keepsLive ? own : { ...read, olderGap: own.olderGap };
  if (window && comparePositions(oldest, window[0]) >= 0) return closeOlderGap(next, window[0], turns);
  // Held rows reach further back than the window. A live cursor kept through a
  // saved window stands below the gap that window opened, not above it.
  const usable = known && !(window && own.olderGap?.olderFrontier === own.olderFrontier);
  const held = model.history?.turns ?? [];
  const to = window && latestPositionBefore(held, window[0]);
  if (window && to && read.olderCursor !== undefined && !holdsPosition(held, window[0])) {
    const olderGap: OlderGap = {
      to,
      from: oldest,
      olderCursor: usable ? own.olderCursor : undefined,
      olderFrontier: usable ? own.olderFrontier : "unknown",
      below: own.olderGap,
    };
    return { ...next, olderRebase: undefined, olderGap };
  }
  if (keepsLive || usable) return own;
  // An unknown frontier is not evidence of a held continuation: keeping it
  // would leave a cursorless recovery read with an unchanged frontier, and
  // older demand would retry forever.
  const refused = own.olderCursor !== undefined;
  return refused && read.olderCursor !== undefined ? { ...next, olderRebase: oldest } : next;
}

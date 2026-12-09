import type { AnsiByteRow, AnsiByteRows, AnsiByteState, DecodedJobOutputPage } from "@evener/appwire-client";
import { parseAnsiByteRows } from "@evener/appwire-client";

export const JOB_LOG_PAGE_BYTES = 64 * 1024;
export const JOB_LOG_WINDOW_BYTES = 512 * 1024;

export type JobLogRow = AnsiByteRow;
export type JobLogByteWindow = {
  offsetBytes: number;
  bytes: Uint8Array;
  initialState?: AnsiByteState;
  rows: JobLogRow[];
  boundaries: AnsiByteRows["boundaries"];
};
export type JobLogWindows = {
  older: JobLogByteWindow | null;
  live: JobLogByteWindow | null;
  retainedStartBytes: number;
  totalBytes: number;
};
export type JobLogDemand = { direction: "backward" | "forward"; boundaryBytes: number; limitBytes: number };
export type JobLogPageSelection = { beforeBytes: number; maxBytes: number };

/** A rendered display row: output text, or a missing byte interval's marker. */
// The command preamble row never takes part in a paging decision: the demand
// logic only anchors on output rows and unloaded gaps, so the command variant
// carries nothing it reads.
export type JobLogDemandRow =
  | { kind: "command" }
  | { kind: "output"; row: { offsetBytes: number; endBytes: number } }
  | { kind: "unloaded" | "pruned"; startBytes: number; endBytes: number };

/** An unloaded display row and its index in the display rows. */
export type JobLogGapCandidate = {
  row: { startBytes: number; endBytes: number };
  index: number;
};

export type JobLogBoundaryGeometry = {
  viewportTop: number;
  viewportHeight: number;
  /** Client-space bottom of the display row at this index, measured or estimated. */
  rowBottom: (rowIndex: number) => number | undefined;
};

export type JobLogDemandGap = {
  /** Display-row index of the gap to page from, or -1. */
  index: number;
  /** The gap was found only by geometry: no visible marker, no crossed gap. The
   * reader is already at the boundary, so the caller must not scroll to it. */
  geometric: boolean;
};

// The one boundary invariant both wheel directions share: when the reading
// position has moved past a gap's adjacent loaded row just far enough that the
// unloaded marker is off-screen, page from that gap. "Backward" looks at the
// row after the gap and the viewport top; "forward" at the row before the gap
// and the viewport bottom. The one-viewport allowance keeps a reader deeper
// inside the loaded window from teleporting to the gap.
function geometricBoundaryGap(input: {
  rows: readonly JobLogDemandRow[];
  gaps: readonly JobLogGapCandidate[];
  geometry: JobLogBoundaryGeometry;
  direction: "backward" | "forward";
}): JobLogDemandGap {
  const { rows, gaps, geometry, direction } = input;
  const edge = direction === "backward" ? geometry.viewportTop : geometry.viewportTop + geometry.viewportHeight;
  for (const { row, index } of gaps) {
    const adjacentIndex = index + (direction === "backward" ? 1 : -1);
    const adjacent = rows[adjacentIndex];
    if (adjacent?.kind !== "output") continue;
    if (direction === "backward" ? adjacent.row.offsetBytes !== row.endBytes : adjacent.row.endBytes !== row.startBytes)
      continue;
    const bottom = geometry.rowBottom(adjacentIndex);
    if (bottom === undefined) continue;
    const distance = direction === "backward" ? edge - bottom : bottom - edge;
    if (distance < 0 || distance > geometry.viewportHeight) continue;
    return { index, geometric: true };
  }
  return { index: -1, geometric: false };
}

/** The unloaded gap a scroll at this position must page from.
 *
 * A gap is demanded when its marker is on screen, when the reading position
 * crossed it in either direction, or when geometry shows the reader reached
 * the boundary with the marker just off-screen. */
export function jobLogDemandGapIndex(input: {
  rows: readonly JobLogDemandRow[];
  gaps: readonly JobLogGapCandidate[];
  markerStartBytes: number | undefined;
  previous: { byteOffset: number; following: boolean } | null;
  byteOffset: number | undefined;
  following: boolean;
  geometry: JobLogBoundaryGeometry;
}): JobLogDemandGap {
  const { rows, gaps, markerStartBytes, previous, byteOffset, following, geometry } = input;
  const crossed = (row: { startBytes: number; endBytes: number }) =>
    previous !== null &&
    !(previous.following && following) &&
    byteOffset !== undefined &&
    ((previous.byteOffset < row.startBytes && byteOffset >= row.endBytes) ||
      (previous.byteOffset >= row.endBytes && byteOffset < row.startBytes));
  for (const { row, index } of gaps) {
    if (row.startBytes === markerStartBytes || crossed(row)) return { index, geometric: false };
  }
  // Without a prior capture or a byte offset there is no travel direction to
  // classify; a following reader is at the live bottom, not at a retained gap.
  if (previous === null || following || byteOffset === undefined) return { index: -1, geometric: false };
  // A backward wheel that reaches the loaded window's start can leave the
  // unloaded marker just above the viewport: measuring the rows the wheel
  // scrolled past adjusts the offset to keep the visible content still, and the
  // marker ends up off-screen. The viewport is nonetheless at the paging
  // boundary - the first loaded row has been scrolled fully past the top - so
  // page from the gap above it even though the marker cannot be seen. Without
  // this, the wheel that reached the boundary strands the reader until an
  // unrelated scroll reveals the marker again.
  if (byteOffset < previous.byteOffset) return geometricBoundaryGap({ rows, gaps, geometry, direction: "backward" });
  // The same measurement race runs the other way on a forward wheel toward the
  // live window: the marker can end up just below the viewport, with the last
  // loaded row before it still on screen and its bottom below the viewport
  // bottom. No marker is visible and no gap was crossed, so page from the gap
  // below that row (#4825).
  if (byteOffset > previous.byteOffset && !previous.following)
    return geometricBoundaryGap({ rows, gaps, geometry, direction: "forward" });
  return { index: -1, geometric: false };
}

export function emptyJobLogWindows(): JobLogWindows {
  return { older: null, live: null, retainedStartBytes: 0, totalBytes: 0 };
}

export function reconcileJobLogBounds(
  windows: JobLogWindows,
  retainedStartBytes: number,
  totalBytes: number,
): JobLogWindows {
  if (
    !Number.isSafeInteger(retainedStartBytes) ||
    !Number.isSafeInteger(totalBytes) ||
    retainedStartBytes < windows.retainedStartBytes ||
    totalBytes < windows.totalBytes ||
    retainedStartBytes > totalBytes
  ) {
    throw new Error("job output bounds are inconsistent");
  }
  return { ...windows, retainedStartBytes, totalBytes };
}

function verifyOverlap(window: JobLogByteWindow | null, page: Pick<DecodedJobOutputPage, "offsetBytes" | "bytes">) {
  if (window === null) return;
  const end = Math.min(window.offsetBytes + window.bytes.length, page.offsetBytes + page.bytes.length);
  for (let offset = Math.max(window.offsetBytes, page.offsetBytes); offset < end; offset++) {
    if (window.bytes[offset - window.offsetBytes] !== page.bytes[offset - page.offsetBytes]) {
      throw new Error("job output bytes changed at an existing position");
    }
  }
}

function mergeRawWindow(
  window: JobLogByteWindow | null,
  page: Pick<DecodedJobOutputPage, "offsetBytes" | "bytes">,
): Pick<JobLogByteWindow, "offsetBytes" | "bytes" | "initialState"> {
  if (window === null) return { offsetBytes: page.offsetBytes, bytes: page.bytes.slice() };
  const oldEnd = window.offsetBytes + window.bytes.length;
  const pageEnd = page.offsetBytes + page.bytes.length;
  if (page.offsetBytes > oldEnd || pageEnd < window.offsetBytes)
    return { offsetBytes: page.offsetBytes, bytes: page.bytes.slice() };
  verifyOverlap(window, page);
  const start = Math.min(window.offsetBytes, page.offsetBytes);
  const end = Math.max(oldEnd, pageEnd);
  const bytes = new Uint8Array(end - start);
  bytes.set(window.bytes, window.offsetBytes - start);
  bytes.set(page.bytes, page.offsetBytes - start);
  return { offsetBytes: start, bytes, initialState: start === window.offsetBytes ? window.initialState : undefined };
}

export function applyJobLogPage(
  windows: JobLogWindows,
  page: DecodedJobOutputPage,
  target: "older" | "live",
  keep: "start" | "end",
): JobLogWindows {
  const next = reconcileJobLogBounds(windows, page.retainedStartBytes, page.totalBytes);
  if (page.bytes.length === 0 && next[target] !== null) return next;
  verifyOverlap(next[target === "older" ? "live" : "older"], page);
  const previous = next[target];
  const merged = mergeRawWindow(previous, page);
  let parsed = parseAnsiByteRows(merged.bytes, merged.offsetBytes, merged.initialState, previous ? [previous] : []);
  if (merged.bytes.length > JOB_LOG_WINDOW_BYTES) {
    if (keep === "end") {
      const minimumCut = merged.offsetBytes + merged.bytes.length - JOB_LOG_WINDOW_BYTES;
      const boundary = parsed.boundaries.find((entry) => entry.offsetBytes >= minimumCut);
      if (boundary === undefined) throw new Error("job output trim has no parsed boundary");
      merged.bytes = merged.bytes.slice(boundary.offsetBytes - merged.offsetBytes);
      merged.offsetBytes = boundary.offsetBytes;
      merged.initialState = boundary.state;
    } else {
      const maximumEnd = merged.offsetBytes + JOB_LOG_WINDOW_BYTES;
      let boundary = parsed.boundaries[0];
      for (const entry of parsed.boundaries) {
        if (entry.offsetBytes > maximumEnd) break;
        boundary = entry;
      }
      if (boundary === undefined) throw new Error("job output trim has no parsed boundary");
      merged.bytes = merged.bytes.slice(0, boundary.offsetBytes - merged.offsetBytes);
    }
    parsed = parseAnsiByteRows(merged.bytes, merged.offsetBytes, merged.initialState, [parsed]);
  }
  return { ...next, [target]: { ...merged, rows: parsed.rows, boundaries: parsed.boundaries } };
}

export function retainJobLogReadingWindow(windows: JobLogWindows, byteOffset: number): JobLogWindows {
  const contains = (window: JobLogByteWindow | null) =>
    window !== null && byteOffset >= window.offsetBytes && byteOffset < window.offsetBytes + window.bytes.length;
  if (contains(windows.older) || !contains(windows.live)) return windows;
  return { ...windows, older: windows.live };
}

export function selectJobLogDemand(windows: JobLogWindows, demand: JobLogDemand): JobLogPageSelection | null {
  const floor = windows.retainedStartBytes;
  if (demand.direction === "backward") {
    const beforeBytes = Math.min(demand.boundaryBytes, windows.totalBytes);
    if (beforeBytes <= floor) return null;
    return { beforeBytes, maxBytes: Math.min(JOB_LOG_PAGE_BYTES, beforeBytes - floor) };
  }
  const start = Math.max(demand.boundaryBytes, floor);
  const limit = Math.min(demand.limitBytes, windows.totalBytes);
  if (start >= limit) return null;
  const count = Math.min(JOB_LOG_PAGE_BYTES, limit - start);
  return { beforeBytes: start + count, maxBytes: count };
}

export function jobLogSourceBytes({ older, live }: JobLogWindows): number {
  if (older === null) return live?.bytes.length ?? 0;
  if (live === null) return older.bytes.length;
  const overlap = Math.max(
    0,
    Math.min(older.offsetBytes + older.bytes.length, live.offsetBytes + live.bytes.length) -
      Math.max(older.offsetBytes, live.offsetBytes),
  );
  return older.bytes.length + live.bytes.length - overlap;
}

export function jobLogRows({ older, live }: JobLogWindows): JobLogRow[] {
  if (older === null) return live?.rows ?? [];
  if (live === null || live === older) return older.rows;
  const [first, second] = older.offsetBytes <= live.offsetBytes ? [older, live] : [live, older];
  if (first.offsetBytes + first.bytes.length < second.offsetBytes) return [...first.rows, ...second.rows];
  // This union is temporary presentation input, never a third retained window.
  const merged = mergeRawWindow(first, second);
  return parseAnsiByteRows(merged.bytes, merged.offsetBytes, merged.initialState, [first, second]).rows;
}

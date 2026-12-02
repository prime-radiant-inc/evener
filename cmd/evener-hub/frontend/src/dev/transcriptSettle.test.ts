// @vitest-environment node

import { expect, test } from "vitest";
import {
  createPagedOpenSettleTracker,
  createPagingPrependSettleTracker,
  createPagingReadyTracker,
  createTranscriptSettleTracker,
  describeTranscriptSettleBlocker,
  PAGING_PREPEND_STABLE_FRAMES,
  type PagedOpenSample,
  type PagedOpenSettleTracker,
  type PagingPrependSample,
  SETTLE_OVERFLOW_FACTOR,
  SETTLE_QUIESCENT_FRAMES,
  type TranscriptGeometry,
  type TranscriptSettleBlocker,
  type TranscriptSettleSample,
  type TranscriptSettleTracker,
} from "./transcriptSettle";

const TURNS = 42;
const PORT = 725;

/** A rendered, overflowing transcript sitting `bottomGap` px above the true bottom. */
function rendered(bottomGap = 0): TranscriptGeometry {
  const scrollHeight = 11_487;
  return { scrollHeight, clientHeight: PORT, scrollTop: scrollHeight - PORT - bottomGap };
}

function sample(geometry: TranscriptGeometry | null, turns = TURNS): TranscriptSettleSample {
  return { turns, geometry };
}

/** Feeds one sample repeatedly, returning the last verdict. */
function hold(tracker: TranscriptSettleTracker, one: TranscriptSettleSample, frames: number) {
  let blocker: TranscriptSettleBlocker | null = { kind: "unmounted" };
  for (let i = 0; i < frames; i++) blocker = tracker.observe(one);
  return blocker;
}

function pagedSample(geometry: TranscriptGeometry, turns = TURNS): PagedOpenSample {
  return { turns, geometry };
}

/** Feeds one paged-open sample repeatedly, returning the last verdict. */
function holdPaged(tracker: PagedOpenSettleTracker, one: PagedOpenSample, frames: number) {
  let ready = false;
  for (let i = 0; i < frames; i++) ready = tracker.observe(one);
  return ready;
}

// The first frame has nothing to compare against, so a run of
// SETTLE_QUIESCENT_FRAMES unchanged frames needs one frame more than that.
const FRAMES_TO_READY = SETTLE_QUIESCENT_FRAMES + 1;

// --- ready ------------------------------------------------------------------

test("a rendered transcript that holds still becomes ready to drive", () => {
  const tracker = createTranscriptSettleTracker(TURNS);
  expect(hold(tracker, sample(rendered()), FRAMES_TO_READY)).toBeNull();
});

test("a transcript parked a few pixels above the true bottom is still ready to drive", () => {
  // A webfont that swaps in after the mount's scroll-to-end grows the content
  // below the fold with no scroll event and no item-count change, so nothing
  // re-anchors the landing. Where the mount landed is the runner's assertion to
  // make; withholding readiness for it strands the guard on a condition that
  // will never come true.
  const tracker = createTranscriptSettleTracker(TURNS);
  expect(hold(tracker, sample(rendered(21)), FRAMES_TO_READY)).toBeNull();
});

test("readiness needs the stillness run to be consecutive, not merely accumulated", () => {
  const tracker = createTranscriptSettleTracker(TURNS);
  hold(tracker, sample(rendered()), SETTLE_QUIESCENT_FRAMES);
  // One frame of movement resets the run, so the next frame cannot complete it.
  tracker.observe(sample({ ...rendered(), scrollHeight: 11_500, scrollTop: 11_500 - PORT }));
  expect(tracker.observe(sample(rendered()))).not.toBeNull();
  expect(hold(tracker, sample(rendered()), SETTLE_QUIESCENT_FRAMES)).toBeNull();
});

// --- withheld, and for the right reason -------------------------------------

test("an unmounted scroll element is named as such, not as a geometry failure", () => {
  const tracker = createTranscriptSettleTracker(TURNS);
  expect(hold(tracker, sample(null), FRAMES_TO_READY)).toEqual({ kind: "unmounted" });
});

test("a half-loaded thread names the turns it is missing", () => {
  const tracker = createTranscriptSettleTracker(TURNS);
  expect(hold(tracker, sample(rendered(), 17), FRAMES_TO_READY)).toEqual({ kind: "turns", turns: 17, expected: TURNS });
});

test("a transcript that never overflows never becomes ready, and the overflow is what is named", () => {
  const tracker = createTranscriptSettleTracker(TURNS);
  const short: TranscriptGeometry = { scrollHeight: PORT + 40, clientHeight: PORT, scrollTop: 40 };
  expect(hold(tracker, sample(short), 500)).toEqual({
    kind: "overflow",
    scrollHeight: PORT + 40,
    clientHeight: PORT,
    required: PORT * SETTLE_OVERFLOW_FACTOR,
  });
});

test("geometry that keeps moving names the movement, not the overflow it already has", () => {
  const tracker = createTranscriptSettleTracker(TURNS);
  let blocker: TranscriptSettleBlocker | null = null;
  for (let i = 0; i < 500; i++) {
    const grown = 11_487 + i;
    blocker = tracker.observe(sample({ scrollHeight: grown, clientHeight: PORT, scrollTop: grown - PORT }));
  }
  expect(blocker?.kind).toBe("moving");
});

test("a stillness run still short of the requirement names how far it got", () => {
  const tracker = createTranscriptSettleTracker(TURNS);
  expect(hold(tracker, sample(rendered()), SETTLE_QUIESCENT_FRAMES)).toEqual({
    kind: "quiescing",
    frames: SETTLE_QUIESCENT_FRAMES - 1,
    required: SETTLE_QUIESCENT_FRAMES,
  });
});

// --- the blocker's own account of itself -----------------------------------

test("every blocker carries the numbers that decided it into its description", () => {
  // The wording is free to change; what a reader has to be able to recover from
  // a tripwire message is the geometry that withheld readiness, since that is
  // the whole reason this reports a blocker instead of a ceiling.
  const evidence: [TranscriptSettleBlocker, string[]][] = [
    [{ kind: "unmounted" }, []],
    [{ kind: "turns", turns: 17, expected: 42 }, ["17", "42"]],
    [{ kind: "overflow", scrollHeight: 765, clientHeight: 725, required: 2900 }, ["765", "725", "2900"]],
    [{ kind: "moving", scrollHeight: 11487, scrollTop: 10741 }, ["11487", "10741"]],
    [{ kind: "quiescing", frames: 3, required: 20 }, ["3", "20"]],
  ];
  for (const [blocker, numbers] of evidence) {
    const described = describeTranscriptSettleBlocker(blocker);
    expect(described.length).toBeGreaterThan(0);
    for (const number of numbers) expect(described).toContain(number);
  }
});

// --- the ?paged=1 open -------------------------------------------------------

// The paged fixture's read answers with a single older page, and that page
// returns no further cursor - so the regression this pass exists for (an
// auto-load at open) clears olderCursor and unmounts the paging row. Readiness
// must not wait on the row: doing so spins to the harness tripwire and reports
// a settle timeout instead of the pass's own "auto-loaded N older page(s)"
// failure. These cases pin the row-agnostic shape directly.

test("a hydrated paged open that holds still settles even though the paging row is gone", () => {
  const tracker = createPagedOpenSettleTracker(TURNS);
  // The regression's fingerprint: the auto-loaded page pushed the turn count
  // past the read's, and the row has unmounted. Neither is part of the sample.
  expect(holdPaged(tracker, pagedSample(rendered(), TURNS + 12), FRAMES_TO_READY)).toBe(true);
});

test("a paged open whose read has not hydrated yet is not ready", () => {
  const tracker = createPagedOpenSettleTracker(TURNS);
  expect(holdPaged(tracker, pagedSample(rendered(), 17), FRAMES_TO_READY)).toBe(false);
});

test("a paged open whose scroll port has not been laid out is not ready, however many turns hydrated", () => {
  const tracker = createPagedOpenSettleTracker(TURNS);
  // A mounted-but-unlaid-out pane reports zero geometry and holds it still; the
  // wait must not settle the open there before the paged shape has rendered.
  const unlaid: TranscriptGeometry = { scrollHeight: 0, clientHeight: 0, scrollTop: 0 };
  expect(holdPaged(tracker, pagedSample(unlaid, TURNS), FRAMES_TO_READY)).toBe(false);
});

test("paged-open stillness must be consecutive, not merely accumulated", () => {
  const tracker = createPagedOpenSettleTracker(TURNS);
  holdPaged(tracker, pagedSample(rendered()), SETTLE_QUIESCENT_FRAMES);
  tracker.observe(pagedSample({ ...rendered(), scrollHeight: 11_500, scrollTop: 11_500 - PORT }));
  expect(tracker.observe(pagedSample(rendered()))).toBe(false);
  expect(holdPaged(tracker, pagedSample(rendered()), SETTLE_QUIESCENT_FRAMES)).toBe(true);
});

test("paged-open readiness waits through absent scroll geometry and restarts stillness after remount", () => {
  const tracker = createPagedOpenSettleTracker(TURNS);
  expect(tracker.observe({ turns: TURNS, geometry: null })).toBe(false);
  holdPaged(tracker, pagedSample(rendered()), SETTLE_QUIESCENT_FRAMES - 1);
  expect(tracker.observe({ turns: TURNS, geometry: null })).toBe(false);
  // The unmount must restart the stillness run. The null branch clears
  // lastTurns, which is what makes the next rendered frame begin a fresh run:
  // without that clear the stale 18-frame run survives the remount and
  // readiness arrives on the second frame instead of the twenty-first (mutant
  // observed). The counter reset rides along and is not separable here. Pin
  // every sample of the run.
  for (let frame = 0; frame < SETTLE_QUIESCENT_FRAMES; frame++) {
    expect(tracker.observe(pagedSample(rendered()))).toBe(false);
  }
  // Frame 1 after a reset only starts the run, so completing it takes one more.
  expect(tracker.observe(pagedSample(rendered()))).toBe(true);
});

// --- the atomic item paging probe -------------------------------------------

/** One settled-looking prepend frame; overrides are the state under test. */
function prependFrame(signature: string, overrides: Partial<PagingPrependSample> = {}): PagingPrependSample {
  return { loadedPage: true, toolRows: 1, layoutCommitted: true, signature, ...overrides };
}

/** Feeds the same sample repeatedly, returning the last verdict. */
function holdPrepend(
  tracker: ReturnType<typeof createPagingPrependSettleTracker>,
  one: PagingPrependSample,
  frames: number,
) {
  let settled = false;
  for (let i = 0; i < frames; i++) settled = tracker.observe(one);
  return settled;
}

// The first reading has nothing to compare against, so a run of
// PAGING_PREPEND_STABLE_FRAMES unchanged readings takes one frame more.
const PREPEND_FRAMES_TO_SETTLE = PAGING_PREPEND_STABLE_FRAMES + 1;

test("a prepend that loaded its page and mounted its tool row settles once the anchors hold still", () => {
  const tracker = createPagingPrependSettleTracker();
  expect(holdPrepend(tracker, prependFrame("a:10|b:50"), PREPEND_FRAMES_TO_SETTLE - 1)).toBe(false);
  expect(tracker.observe(prependFrame("a:10|b:50"))).toBe(true);
});

test("a still anchor signature without the mounted tool row is not settled", () => {
  const tracker = createPagingPrependSettleTracker();
  // The failure this wait exists for: the pane's anchors hold still for frame
  // after frame while the prepended page's tool row is not in the window. A
  // signature-only wait calls the second of those frames settled and measures
  // there.
  expect(holdPrepend(tracker, prependFrame("a:10|b:50", { toolRows: 0 }), 50)).toBe(false);
});

test("a prepend whose page boundary never reaches the store is not settled", () => {
  const tracker = createPagingPrependSettleTracker();
  expect(holdPrepend(tracker, prependFrame("a:10|b:50", { loadedPage: false }), 50)).toBe(false);
});

test("a frame whose rows have not committed their measured layout is not settled", () => {
  const tracker = createPagingPrependSettleTracker();
  expect(holdPrepend(tracker, prependFrame("a:10|b:50", { layoutCommitted: false }), 50)).toBe(false);
});

test("an anchor-stillness run restarts when the rows move again", () => {
  const tracker = createPagingPrependSettleTracker();
  holdPrepend(tracker, prependFrame("a:10|b:50"), PAGING_PREPEND_STABLE_FRAMES);
  // One frame of movement resets the run, so the next frame cannot complete it.
  expect(tracker.observe(prependFrame("a:10|b:51"))).toBe(false);
  expect(holdPrepend(tracker, prependFrame("a:10|b:51"), PAGING_PREPEND_STABLE_FRAMES)).toBe(true);
});

test("a frame that is not a prepend candidate breaks the run, and the run restarts when it qualifies again", () => {
  const tracker = createPagingPrependSettleTracker();
  holdPrepend(tracker, prependFrame("a:10|b:50"), PAGING_PREPEND_STABLE_FRAMES);
  // The tool row unmounting between two otherwise identical frames must not be
  // papered over: the frames on either side of it are not consecutive.
  expect(tracker.observe(prependFrame("a:10|b:50", { toolRows: 0 }))).toBe(false);
  expect(tracker.observe(prependFrame("a:10|b:50"))).toBe(false);
  expect(tracker.observe(prependFrame("a:10|b:50"))).toBe(false);
  expect(tracker.observe(prependFrame("a:10|b:50"))).toBe(true);
});

test("a pane that has not been laid out is never ready to drive", () => {
  const tracker = createPagingReadyTracker();
  const unlaid = { scrollTop: 0, scrollHeight: 0, clientHeight: 0 };
  for (let frame = 0; frame < 200; frame++) expect(tracker.observe(unlaid)).toBe(false);
});

test("a pane still reconciling its mount becomes ready only after its geometry holds still", () => {
  const tracker = createPagingReadyTracker();
  // The mount's scrollToIndex(end) reconcile keeps retargeting while rows are
  // measured, so scrollTop moves frame after frame.
  for (let frame = 0; frame < 5; frame++) {
    expect(tracker.observe({ scrollTop: 900 + frame, scrollHeight: 1640, clientHeight: 725 })).toBe(false);
  }
  const still = { scrollTop: 905, scrollHeight: 1640, clientHeight: 725 };
  expect(holdReady(tracker, still, FRAMES_TO_READY - 1)).toBe(false);
  expect(tracker.observe(still)).toBe(true);
});

test("one moving frame restarts the pane-stillness run", () => {
  const tracker = createPagingReadyTracker();
  const still = { scrollTop: 905, scrollHeight: 1640, clientHeight: 725 };
  holdReady(tracker, still, SETTLE_QUIESCENT_FRAMES);
  expect(tracker.observe({ ...still, scrollTop: 950 })).toBe(false);
  // The moving frame already started the new run, so one frame fewer completes it.
  expect(holdReady(tracker, { ...still, scrollTop: 950 }, FRAMES_TO_READY - 2)).toBe(false);
  expect(tracker.observe({ ...still, scrollTop: 950 })).toBe(true);
});

/** Feeds one pane reading repeatedly, returning the last verdict. */
function holdReady(
  tracker: ReturnType<typeof createPagingReadyTracker>,
  one: { scrollTop: number; scrollHeight: number; clientHeight: number },
  frames: number,
) {
  let ready = false;
  for (let i = 0; i < frames; i++) ready = tracker.observe(one);
  return ready;
}

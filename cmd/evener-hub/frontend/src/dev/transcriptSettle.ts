// When is the transcriptscrollguard harness ready to be DRIVEN? This is the
// readiness decision transcriptscrollguard-entry.tsx spins on before its first
// probe, kept here as a pure frame-by-frame tracker so both the ready verdict
// and the reason it is being withheld can be tested without a browser.
//
// Readiness is exactly two things:
//
//   the fixture rendered   - the scripted turns are all in the model and the
//     scroll container overflows its port several times over. A harness that
//     rendered nothing then fails HERE, naming the harness, instead of as a
//     geometry mystery in a downstream pill assertion
//     (docs/developing-evener/testing.md's unfalsifiable-fixture trap).
//
//   the mount stopped moving it - scrollHeight AND scrollTop unchanged for
//     SETTLE_QUIESCENT_FRAMES consecutive frames. This half is load-bearing:
//     the mount's own scrollToIndex(count-1, {align:"end"}) reconcile loop
//     stays active while post-mount measurement corrections keep moving its
//     target, and while it is active it claims ANY scroll-offset change
//     (including the guard's scroll-away) as part of its programmatic scroll
//     and yanks back - a spurious failure the runner cannot tell from a
//     product regression.
//
// DELIBERATELY NOT a readiness condition: where the mount landed. Opening a
// session scrolls to the end from the virtualizer's estimates and measures
// once (useTranscriptScroll's mount effect); nothing re-anchors that landing
// afterwards unless a scroll event or an item-count mutation arrives. A
// webfont that swaps in AFTER that landing grows the content below the fold
// without either, so the transcript sits a few pixels short of the true
// bottom with no pill - measured at 21px on a cold profile, scrollHeight
// 11466 -> 11487 at document.fonts.ready with scrollTop pinned at 10741. That
// is a real product property worth asserting, but asserting it HERE, inside a
// wait, turns it into a timeout that reports whichever condition was true all
// along. The runner asserts the mount's own visible contract (no pill at
// mount) on the sample this tracker returns; where the jump lands is what
// clickPillAndSettle measures, to 1px, which is the property this guard exists
// for.

/** The transcript scroll container's live geometry. */
export interface TranscriptGeometry {
  scrollTop: number;
  scrollHeight: number;
  clientHeight: number;
}

/** One frame's observation of the mounting transcript. */
export interface TranscriptSettleSample {
  /** Turns currently in the thread model. */
  turns: number;
  /** The scroll container's geometry, or null while VirtualList is unmounted. */
  geometry: TranscriptGeometry | null;
}

/** Why readiness is still being withheld, carrying the numbers that decided it. */
export type TranscriptSettleBlocker =
  /**
   * The transcript's scroll element is absent. `during` names the post-settle
   * wait that lost it mid-pass; the readiness waits omit it, because for them an
   * absent element is the mount not having happened yet.
   */
  | { kind: "unmounted"; during?: string }
  | { kind: "turns"; turns: number; expected: number }
  | { kind: "overflow"; scrollHeight: number; clientHeight: number; required: number }
  | { kind: "moving"; scrollHeight: number; scrollTop: number }
  | { kind: "quiescing"; frames: number; required: number };

/**
 * Consecutive frames of unchanged geometry that mean the mount's reconcile
 * loop has stopped. Twenty at a 60Hz vsync is a third of a second of stillness;
 * the loop's own corrections land within a handful of frames of each other, so
 * a run this long cannot span two of them.
 */
export const SETTLE_QUIESCENT_FRAMES = 20;

/**
 * How far the transcript must overflow its port to count as rendered. The
 * scripted thread overflows ~16x (measured 11487px of content in a 725px
 * port), so this is a floor no healthy fixture approaches, not a threshold.
 *
 * scripts/transcriptscrollguard/run.mjs re-asserts the same overflow on the
 * measurement it is handed, and reads the floor from that measurement's
 * `overflowRequired` rather than keeping a second copy of this factor.
 */
export const SETTLE_OVERFLOW_FACTOR = 4;

export interface TranscriptSettleTracker {
  /** Records one frame. Returns null once the transcript is ready to drive. */
  observe(sample: TranscriptSettleSample): TranscriptSettleBlocker | null;
}

/** Human-readable form of a blocker, for the harness's tripwire message. */
export function describeTranscriptSettleBlocker(blocker: TranscriptSettleBlocker): string {
  switch (blocker.kind) {
    case "unmounted":
      return blocker.during === undefined
        ? "the transcript VirtualList scroll element never mounted"
        : `the transcript VirtualList scroll element unmounted during ${blocker.during}`;
    case "turns":
      return `only ${blocker.turns} of ${blocker.expected} scripted turns reached the model`;
    case "overflow":
      return (
        `the transcript never overflowed its scroll port (scrollHeight ${blocker.scrollHeight}, ` +
        `clientHeight ${blocker.clientHeight}, needs more than ${blocker.required})`
      );
    case "moving":
      return (
        `the transcript's geometry never stopped moving (last scrollHeight ${blocker.scrollHeight}, ` +
        `scrollTop ${blocker.scrollTop})`
      );
    case "quiescing":
      return `the transcript held still for only ${blocker.frames} of ${blocker.required} consecutive frames`;
  }
}

/**
 * Counts consecutive frames in which the transcript's scroll geometry has not
 * moved. The mount's reconcile loop is what moves scrollHeight/scrollTop, so a
 * run long enough with neither changing means it has stopped. Shared by both
 * readiness waits so the stillness rule - which fields count, the NaN
 * sentinels, the reset on any change - is written once.
 */
function createStillnessCounter(): {
  /** Records one frame; returns the consecutive-still run including it (0 once moved). */
  observe(scrollHeight: number, scrollTop: number): number;
  /** Drops the run for a frame that is not a stillness candidate at all. */
  reset(): void;
} {
  let frames = 0;
  // No frame has been seen yet, so the first one can never read as "unchanged".
  let lastScrollHeight = Number.NaN;
  let lastScrollTop = Number.NaN;
  return {
    observe(scrollHeight, scrollTop) {
      const stillStanding = scrollHeight === lastScrollHeight && scrollTop === lastScrollTop;
      lastScrollHeight = scrollHeight;
      lastScrollTop = scrollTop;
      frames = stillStanding ? frames + 1 : 0;
      return frames;
    },
    reset() {
      frames = 0;
    },
  };
}

/**
 * Tracks readiness across frames. `expectedTurns` is the scripted thread's turn
 * count: the fixture is not rendered until every one of them is in the model.
 */
export function createTranscriptSettleTracker(expectedTurns: number): TranscriptSettleTracker {
  const stillness = createStillnessCounter();

  return {
    observe({ turns, geometry }) {
      if (geometry === null) {
        stillness.reset();
        return { kind: "unmounted" };
      }
      if (turns !== expectedTurns) {
        stillness.reset();
        return { kind: "turns", turns, expected: expectedTurns };
      }

      const { scrollHeight, clientHeight, scrollTop } = geometry;
      const still = stillness.observe(scrollHeight, scrollTop);

      const required = clientHeight * SETTLE_OVERFLOW_FACTOR;
      if (scrollHeight <= required) {
        stillness.reset();
        return { kind: "overflow", scrollHeight, clientHeight, required };
      }
      if (still === 0) return { kind: "moving", scrollHeight, scrollTop };

      if (still >= SETTLE_QUIESCENT_FRAMES) return null;
      return { kind: "quiescing", frames: still, required: SETTLE_QUIESCENT_FRAMES };
    },
  };
}

/**
 * One frame's observation of the ?paged=1 open. Like initial hydration,
 * asynchronous cache/read admission can leave the scroll port unmounted.
 */
export type PagedOpenSample = TranscriptSettleSample;

export interface PagedOpenSettleTracker {
  /** Records one frame. Returns true once the paged open is settled enough to read. */
  observe(sample: PagedOpenSample): boolean;
}

/**
 * Tracks ?paged=1 readiness across frames: the read's turns are in the model
 * AND the scroll port is laid out AND the geometry has held still for
 * SETTLE_QUIESCENT_FRAMES consecutive frames.
 *
 * DELIBERATELY NOT a readiness condition: the paging row staying mounted. The
 * regression this pass exists for auto-loads the fixture's single older page,
 * which clears olderCursor and unmounts the row - waiting on the row would spin
 * to the harness tripwire and report a settle timeout instead of the pass's own
 * "auto-loaded N older page(s)" failure. The runner asserts the row is mounted
 * and that no page loaded, so settling without the row is exactly what turns
 * the regression into the fast, specific failure the pass exists to give. What
 * replaces the row as the "the shape rendered" signal is the port being laid
 * out: a mounted-but-unlaid-out pane reports its (zero) geometry, holds it
 * still, and would otherwise settle the open before anything rendered.
 */
export function createPagedOpenSettleTracker(expectedTurns: number): PagedOpenSettleTracker {
  const stillness = createStillnessCounter();
  let lastTurns = Number.NaN;

  return {
    observe({ turns, geometry }) {
      if (geometry === null) {
        stillness.reset();
        lastTurns = Number.NaN;
        return false;
      }
      const still = stillness.observe(geometry.scrollHeight, geometry.scrollTop);
      // The read has hydrated once the model carries at least the scripted
      // turns (a prepended older page pushes it past that) and the port has a
      // box (clientHeight > 0).
      const standing = turns >= expectedTurns && geometry.clientHeight > 0 && still > 0 && turns === lastTurns;
      lastTurns = turns;
      if (!standing) {
        stillness.reset();
        return false;
      }
      return still >= SETTLE_QUIESCENT_FRAMES;
    },
  };
}

// --- the atomic item paging probe -------------------------------------------

/**
 * One frame's observation of the paging probe's own prepend.
 *
 * The probe records the top visible anchor, asks the store for an older page,
 * and then measures how far that anchor moved. Every field here is a piece of
 * the state the measurement is ABOUT, so the wait cannot accept a frame the
 * assertion would call broken:
 *
 *   loadedPage        - the store's model carries the prepended page boundary.
 *   toolRows          - the mounted `[data-testid="tool-call-item"]` rows. The
 *     folded tool call/result the assertion requires lives in the prepended
 *     page, so a pane that has not mounted it is still mid-prepend.
 *   layoutCommitted   - every mounted row's rendered height equals the offset
 *     the virtualizer gave it. Until estimates are replaced by measurements
 *     the two disagree, and an anchor read then is a mid-transition number.
 *   signature         - `id:top` for every mounted `[data-view-anchor-id]`, in
 *     DOM order; two equal frames mean the rows stopped moving.
 */
export interface PagingPrependSample {
  loadedPage: boolean;
  toolRows: number;
  layoutCommitted: boolean;
  signature: string;
}

/**
 * Consecutive identical-anchor frames that mean the prepend's layout has
 * stopped moving. Two repeats (three readings) is the stillness the probe has
 * always required; the fields above decide WHICH frames may count.
 */
export const PAGING_PREPEND_STABLE_FRAMES = 2;

export interface PagingPrependSettleTracker {
  /** Records one frame. Returns true once the prepend has settled. */
  observe(sample: PagingPrependSample): boolean;
}

export function createPagingPrependSettleTracker(): PagingPrependSettleTracker {
  let previous = "";
  let stable = 0;

  return {
    observe({ loadedPage, toolRows, layoutCommitted, signature }) {
      const candidate = loadedPage && toolRows > 0 && layoutCommitted;
      stable = candidate && signature === previous ? stable + 1 : 0;
      previous = candidate ? signature : "";
      return stable >= PAGING_PREPEND_STABLE_FRAMES;
    },
  };
}

/** One frame's observation of the paging pane before the probe drives it. */
export interface PagingReadySample {
  scrollTop: number;
  scrollHeight: number;
  clientHeight: number;
}

export interface PagingReadyTracker {
  /** Records one frame. Returns true once the pane is still enough to drive. */
  observe(sample: PagingReadySample): boolean;
}

/**
 * The pane is ready to be driven once its own scroll geometry has held still
 * for SETTLE_QUIESCENT_FRAMES consecutive frames.
 *
 * This is not scene-setting: the mount's scrollToIndex(end) reconcile loop is
 * live for a frame or two after the pane renders, and its target is recomputed
 * from the item set on every frame. A prepend driven inside that window is
 * retargeted at the NEW end, which scrolls the reader down a row's worth and
 * takes the prepended page's tool row out of the window. Measured on a cold
 * page: the reader's anchor moved -202px and `toolRows` read 0 while the
 * reconcile was pending; with this wait it never is.
 */
export function createPagingReadyTracker(): PagingReadyTracker {
  const stillness = createStillnessCounter();

  return {
    observe({ scrollTop, scrollHeight, clientHeight }) {
      if (clientHeight <= 0) {
        stillness.reset();
        return false;
      }
      return stillness.observe(scrollHeight, scrollTop) >= SETTLE_QUIESCENT_FRAMES;
    },
  };
}

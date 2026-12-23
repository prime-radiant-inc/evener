import { requireClass } from "../internal/requireClass";
import styles from "./cadence.module.css";

export type CadenceState = "idle" | "working" | "needs-you" | "failed" | "ended";

export interface CadenceProps {
  state: CadenceState;
  /** Epoch-ms timestamp of each frame's arrival. Unsorted is fine. */
  frameTimes: number[];
  /** Epoch-ms "current" instant ticks decay relative to. Never read from
   * Date.now() internally — Cadence is a pure render of its props, so the
   * caller (which does own a clock) controls decay. */
  now: number;
}

const WINDOW_MS = 60_000; // "the last ~60s of frame arrivals"
const BUCKET_COUNT = 4;
const BUCKET_MS = WINDOW_MS / BUCKET_COUNT;
const VIEWBOX_WIDTH = 64;
const VIEWBOX_HEIGHT = 10;
const TICK_WIDTH = 1.2;

/** The one session-status vocabulary. Every surface that names a session's
 * state in words reads this table: the accessible names on Cadence and
 * StatusDot, and the kind rows in the activity tree. */
export const STATE_LABELS: Record<CadenceState, string> = {
  idle: "Idle",
  working: "Working",
  "needs-you": "Needs you",
  failed: "Failed",
  ended: "Ended",
};

export type StatusFamily = "alive" | "attention" | "danger" | "neutral";

/** The one session-state -> status-family map. StatusDot renders the same
 * families without Cadence's activity trace, so it reads this table rather
 * than carrying a copy. */
export const STATE_FAMILY: Record<CadenceState, StatusFamily> = {
  working: "alive",
  "needs-you": "attention", // dot AND trailing (freshest) ticks go amber
  failed: "danger",
  idle: "neutral", // "quiet" — ticks (if any) read as already-aged
  ended: "neutral",
};

export function stateFamily(state: CadenceState): StatusFamily {
  return STATE_FAMILY[state];
}

const BASE_CLASS = {
  cadence: requireClass(styles.cadence, "cadence.module.css", "cadence"),
  dot: requireClass(styles.dot, "cadence.module.css", "dot"),
  trace: requireClass(styles.trace, "cadence.module.css", "trace"),
  tick: requireClass(styles.tick, "cadence.module.css", "tick"),
};

const FAMILY_CLASS: Record<StatusFamily, string> = {
  alive: requireClass(styles.alive, "cadence.module.css", "alive"),
  attention: requireClass(styles.attention, "cadence.module.css", "attention"),
  danger: requireClass(styles.danger, "cadence.module.css", "danger"),
  neutral: requireClass(styles.neutral, "cadence.module.css", "neutral"),
};

const BUCKET_CLASS: readonly [string, string, string, string] = [
  requireClass(styles.age0, "cadence.module.css", "age0"),
  requireClass(styles.age1, "cadence.module.css", "age1"),
  requireClass(styles.age2, "cadence.module.css", "age2"),
  requireClass(styles.age3, "cadence.module.css", "age3"),
];

function bucketOf(age: number): 0 | 1 | 2 | 3 {
  const bucket = Math.floor(age / BUCKET_MS);
  return Math.min(BUCKET_COUNT - 1, Math.max(0, bucket)) as 0 | 1 | 2 | 3;
}

interface Tick {
  key: string;
  x: number;
  bucket: 0 | 1 | 2 | 3;
}

function ticksFor(frameTimes: number[], now: number): Tick[] {
  // Evicting the oldest frame shifts every index. Only arrivals in the
  // same millisecond need a tie-breaker to keep their ticks distinct.
  const occurrences = new Map<number, number>();
  return (
    frameTimes
      .map((frameTime): Tick | null => {
        const age = now - frameTime;
        if (age < 0 || age > WINDOW_MS) return null; // outside the trace window
        const occurrence = occurrences.get(frameTime) ?? 0;
        occurrences.set(frameTime, occurrence + 1);
        return {
          key: `${frameTime}-${occurrence}`,
          // oldest at the left edge, "now" at the right edge
          x: (VIEWBOX_WIDTH - TICK_WIDTH) * (1 - age / WINDOW_MS),
          bucket: bucketOf(age),
        };
      })
      .filter((tick): tick is Tick => tick !== null)
      // ascending x = oldest (smallest x) first, freshest (largest x) last,
      // so the freshest tick paints on top and a dense burst reads clearly
      .sort((a, b) => a.x - b.x)
  );
}

/**
 * The signature widget: a state dot plus a 64x10px trace of the last ~60s
 * of frame arrivals as fading vertical ticks. Rendered everywhere a
 * session appears (tree row, pane header, mobile card).
 *
 * Pure: no timers, no Date.now(). It only ever changes what it shows when
 * React re-renders it with new props, so a stalled agent shows honest
 * decay instead of faked liveness.
 *
 * A trace with no in-window frames renders nothing at all (not an empty
 * 64px box): callers with no live frame feed — every rail row today —
 * would otherwise reserve 64px of dead width per row, which is what
 * squeezed rail titles into "Simp…"-style truncation. The state's
 * accessible name lives on the wrapper (role="img" + aria-label), not the
 * SVG <title>, so it survives the trace's absence.
 */
export function Cadence({ state, frameTimes, now }: CadenceProps) {
  const familyClass = FAMILY_CLASS[stateFamily(state)];
  const ticks = ticksFor(frameTimes, now);

  return (
    <span className={BASE_CLASS.cadence} role="img" aria-label={STATE_LABELS[state]}>
      <span data-testid="cadence-dot" aria-hidden="true" className={`${BASE_CLASS.dot} ${familyClass}`} />
      {ticks.length > 0 && (
        <svg
          className={BASE_CLASS.trace}
          viewBox={`0 0 ${VIEWBOX_WIDTH} ${VIEWBOX_HEIGHT}`}
          aria-hidden="true"
          data-testid="cadence-trace"
        >
          {ticks.map((tick) => (
            <rect
              key={tick.key}
              className={`${BASE_CLASS.tick} ${familyClass} ${BUCKET_CLASS[tick.bucket]}`}
              x={tick.x}
              y={0}
              width={TICK_WIDTH}
              height={VIEWBOX_HEIGHT}
            />
          ))}
        </svg>
      )}
    </span>
  );
}

// Adapted from Beautiful UI's Loading State (beautifului.dev, MIT © 2026 Shane Levine) — see LICENSES/beautiful-ui.txt.
import { requireClass } from "../internal/requireClass";
import styles from "./loader.module.css";

export interface LoaderProps {
  /** Visible + accessible label. Defaults to "Loading". */
  label?: string;
  /** Seat the grid in the transcript's icon rail (the same column the
   * speaker avatars, tool-row kind glyphs, and the thinking row's thought bubble
   * occupy): the grid centres in a --speaker-avatar-size slot with the
   * standard speaker gap after it, and above the 700px breakpoint the whole
   * row pulls one --speaker-gutter left, so the label lands at the content
   * edge exactly where every other run row's text does. Opt-in: the default
   * loader keeps its own tighter inline geometry. */
  rail?: boolean;
  /** Epoch-ms instant the wait began. Paired with `now` to render an mm:ss
   * elapsed readout; omit either one and no readout renders at all. */
  startedAt?: number;
  /** Epoch-ms "current" instant elapsed is measured against. Never read
   * from Date.now() internally - Loader is a pure render of its props,
   * mirroring Cadence (see src/widgets/cadence/index.tsx): the caller (which
   * does own a clock) controls what "now" means, and a component with no
   * internal timer can't drift or fake liveness between renders. */
  now?: number;
}

const CELL_COUNT = 9;

const BASE_CLASS = {
  loader: requireClass(styles.loader, "loader.module.css", "loader"),
  rail: requireClass(styles.rail, "loader.module.css", "rail"),
  railGrid: requireClass(styles.railGrid, "loader.module.css", "railGrid"),
  grid: requireClass(styles.grid, "loader.module.css", "grid"),
  cell: requireClass(styles.cell, "loader.module.css", "cell"),
  label: requireClass(styles.label, "loader.module.css", "label"),
  elapsed: requireClass(styles.elapsed, "loader.module.css", "elapsed"),
};

// Both operands are module constants fixed at init, so the joined name is
// built once too - requireClass's own rule for class lookups: build them at
// module scope, never inside render.
const RAIL_CLASS_NAME = `${BASE_CLASS.loader} ${BASE_CLASS.rail}`;

function formatElapsed(startedAt: number, now: number): string {
  const clampedMs = Math.max(0, now - startedAt); // clock-skew guard, same stance as Cadence's ticksFor
  const totalSeconds = Math.floor(clampedMs / 1000);
  const minutes = Math.floor(totalSeconds / 60);
  const seconds = totalSeconds % 60;
  return `${minutes}:${String(seconds).padStart(2, "0")}`;
}

/**
 * A small pixel-grid glyph plus an optional mm:ss elapsed readout, for a
 * genuinely indeterminate wait (a network fetch, a spawn). Loader is NOT a
 * general agent-liveness stand-in: Cadence owns that signal with its own
 * honest-liveness stance (pure render, decaying trace, no faked motion). The
 * one scoped exception is the transcript's content-free "Thinking…"
 * placeholder for a live reasoning item with the Reasoning content flag off
 * (transcriptDisplay's projector emits it; ThinkBlock renders it) - a
 * user-approved use of this grid as the only motion the transcript adds,
 * recorded in docs/web-ui/motion.md (Continuous motion).
 *
 * The grid's animation is the one deliberate exception to the app's ban on
 * idle animation (Direction, Global Constraints): it only exists at all
 * inside `@media (prefers-reduced-motion: no-preference)` (see
 * loader.module.css), runs at a slow, ~1.4s period, and freezes to a static
 * dim grid under reduced motion - the elapsed readout keeps ticking either
 * way, since it's driven by props, not by the animation.
 */
export function Loader({ label, rail, startedAt, now }: LoaderProps) {
  const accessibleLabel = label ?? "Loading";
  const showElapsed = startedAt !== undefined && now !== undefined;

  return (
    <span className={rail ? RAIL_CLASS_NAME : BASE_CLASS.loader} role="status" aria-label={accessibleLabel}>
      <span data-testid="loader-grid" aria-hidden="true" className={rail ? BASE_CLASS.railGrid : BASE_CLASS.grid}>
        {Array.from({ length: CELL_COUNT }, (_, i) => (
          // Interchangeable, content-free, decorative cells - same
          // index-key rationale as Skeleton's placeholder lines.
          // biome-ignore lint/suspicious/noArrayIndexKey: interchangeable decorative cells, see above
          <span key={i} data-testid="loader-cell" className={BASE_CLASS.cell} />
        ))}
      </span>
      {label !== undefined && (
        <span data-testid="loader-label" className={BASE_CLASS.label}>
          {label}
        </span>
      )}
      {showElapsed && (
        <span data-testid="loader-elapsed" className={BASE_CLASS.elapsed}>
          {formatElapsed(startedAt, now)}
        </span>
      )}
    </span>
  );
}

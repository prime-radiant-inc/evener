// The app's one chevron. Every disclosure triangle, tree twisty and dropdown
// caret draws from here.
//
// It replaces the text glyphs (`▸` / `▾`) these sites used to render, for two
// reasons - one visual, one structural.
//
// Visual: a typographic triangle is tiny, and how tiny is a property of
// whatever font happened to load. At the app's caption size `▸` painted about
// 6px across - a reviewer auditing a session for correctness had already
// flagged it as easy to miss when deciding whether a collapsed row had more to
// inspect (see toolcallitem.module.css's own note). This draws a stroked
// chevron from the icon family's 24-unit grid (the same grammar as CloseIcon,
// BackIcon and openbutton's OpenIcon), at a size that is a design decision rather
// than a font's.
//
// Structural: a text glyph's box is its line box - 6x18 at caption size, far
// taller than it is wide. The disclosure sites turn their chevron with
// `transform: rotate(90deg)`, and turning a 6x18 box paints it 18px wide,
// 6px past its own layout box on EACH side. Where that overhang met the right
// edge of the transcript's reading measure it escaped the row, and because
// the transcript's scroll containers declare `overflow-y: auto` (which
// computes overflow-x to `auto`, never `visible`) the escape became a
// horizontal scrollbar across the whole pane - clipping the first character of
// every line above it. A square box cannot do that at any rotation, so
// squareness is asserted in this widget's own test rather than trusted to
// each caller.
//
// Consumers that ANIMATE the turn (a disclosure opening) pass `open`; this
// widget sets `data-open` on the svg and owns the 90-degree rotation and its
// reduced-motion-gated transition in chevron.module.css. Callers no longer
// reach into `> svg` to turn it, and every rotation targets the same square
// element. Consumers with a fixed direction (a dropdown caret, a tree row's
// current state) pass `direction` and get a different glyph of the family - no
// transform to collide with.

import type { LucideIcon } from "lucide-react";
import ChevronDown from "lucide-react/icons/chevron-down";
import ChevronLeft from "lucide-react/icons/chevron-left";
import ChevronRight from "lucide-react/icons/chevron-right";
import ChevronUp from "lucide-react/icons/chevron-up";
import { ICON_STROKE } from "../internal/iconStroke";
import { requireClass } from "../internal/requireClass";
import styles from "./chevron.module.css";

const CLASS = {
  chevron: requireClass(styles.chevron, "chevron.module.css", "chevron"),
};

export type ChevronDirection = "right" | "down" | "left" | "up";

// Each direction is the family's glyph for that side, so the four read as one
// caret seen from four sides rather than as four drawings.
const GLYPHS: Record<ChevronDirection, LucideIcon> = {
  right: ChevronRight,
  down: ChevronDown,
  left: ChevronLeft,
  up: ChevronUp,
};

export interface ChevronProps {
  direction?: ChevronDirection;
  /** Box edge in px. Square by construction - see this widget's own test. */
  size?: number;
  /** Whether the thing this chevron marks is open. Sets `data-open` on the
   * svg and turns it 90 degrees, so a disclosure's leading glyph learns the
   * state from the disclosure rather than from a caller descendant selector. */
  open?: boolean;
}

// 14px: the same edge CloseIcon and BackIcon use, so every icon in the app
// occupies one box size unless it has a reason not to.
const DEFAULT_SIZE = 14;

export function Chevron({ direction = "right", size = DEFAULT_SIZE, open }: ChevronProps = {}) {
  const Glyph = GLYPHS[direction];
  return (
    <Glyph
      className={CLASS.chevron}
      size={size}
      strokeWidth={ICON_STROKE}
      nonScalingStroke
      aria-hidden="true"
      focusable="false"
      data-open={open === undefined ? undefined : open ? "true" : "false"}
      // Inline rather than a class: `display` here is correctness (an inline
      // SVG would sit in a line box taller than itself, undoing the square box
      // above), not styling a consumer should be able to override. The class
      // carries only the open rotation in chevron.module.css.
      style={{ display: "block" }}
    />
  );
}

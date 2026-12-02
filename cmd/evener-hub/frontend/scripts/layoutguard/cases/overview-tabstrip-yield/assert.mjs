// overview-tabstrip-yield: the Overview kind strip keeps all six tabs
// (About, Links, Agents, Jobs, Watches, Tasks) inside its own content box at
// the 280px compact-desktop yield, at 300px, at the compact-strip boundary
// (317px is the last compact width, 318px the first base-padding width), and
// at the 320px/321px unyielded widths. The strip is a fixed six-cell row, so
// the check is geometric: every tab's box lies inside the tablist's content
// box, the row does not scroll horizontally, each label and count stays inside
// its own tab's padding box, and each cell keeps a tappable box.
//
// The hit-target floor is WCAG 2.2 AA's 24 CSS px minimum for pointer input;
// the desktop Overview runs a fine pointer, where that is the applicable
// floor (the 44px tap floor is scoped to coarse pointers by tapfloor.module.css
// and tabs.module.css itself).
const MIN_POINTER_TARGET = 24;

export default function assert(measurement) {
  const failures = [];
  const EPSILON = 0.5;

  const requiredWidths = [280, 300, 317, 318, 320, 321];
  const measuredWidths = new Set(measurement.map((side) => side.width));
  for (const width of requiredWidths) {
    if (!measuredWidths.has(width)) failures.push(`missing the ${width}px fixture`);
  }

  for (const side of measurement) {
    const where = `${side.width}px Overview`;
    const tabs = side.tabs;
    const contentLeft = side.tablist.left + side.tablist.borderLeftWidth;
    const contentRight = contentLeft + side.tablist.clientWidth;

    if (side.tabs.length !== 6) {
      failures.push(`${where}: ${side.tabs.length} tabs, want 6`);
      continue;
    }

    // The fixture drives its width through --overview-width; if that plumbing
    // breaks, every fixture renders at the CSS fallback and the guard would
    // pass while the real yield clips.
    if (Math.abs(side.sidebar.width - side.width) > 1) {
      failures.push(
        `${where}: the sidebar rendered ${side.sidebar.width.toFixed(1)}px wide, not the fixture's ${side.width}px`,
      );
    }

    if (side.tablist.scrollWidth > side.tablist.clientWidth + EPSILON) {
      failures.push(
        `${where}: the tab strip scrolls horizontally (scrollWidth ${side.tablist.scrollWidth.toFixed(1)}px > clientWidth ${side.tablist.clientWidth.toFixed(1)}px, ${(side.tablist.scrollWidth - side.tablist.clientWidth).toFixed(1)}px clipped)`,
      );
    }

    for (const [index, tab] of tabs.entries()) {
      const name = tab.label.text;
      if (tab.left < contentLeft - EPSILON || tab.right > contentRight + EPSILON) {
        failures.push(
          `${where}: ${name} tab box ${tab.left.toFixed(1)}..${tab.right.toFixed(1)} escapes the strip's content box ${contentLeft.toFixed(1)}..${contentRight.toFixed(1)}`,
        );
      }
      if (index > 0 && tab.left < tabs[index - 1].right - EPSILON) {
        failures.push(`${where}: ${name} tab overlaps the previous tab`);
      }
      if (tab.width < MIN_POINTER_TARGET || tab.height < MIN_POINTER_TARGET) {
        failures.push(
          `${where}: ${name} tab target collapsed to ${tab.width.toFixed(1)}x${tab.height.toFixed(1)}px (floor ${MIN_POINTER_TARGET}px)`,
        );
      }
      // A tab narrower than its label spills the text past the cell's padding
      // box; that is the clipped/truncated state this case rules out.
      const labelLeft = tab.left + tab.paddingLeft;
      const labelRight = tab.right - tab.paddingRight;
      for (const piece of [tab.label, tab.detail]) {
        if (piece === null) continue;
        if (piece.left < labelLeft - EPSILON || piece.right > labelRight + EPSILON) {
          failures.push(
            `${where}: "${piece.text}" (${piece.left.toFixed(1)}..${piece.right.toFixed(1)}) escapes the ${name} tab's padding box (${labelLeft.toFixed(1)}..${labelRight.toFixed(1)})`,
          );
        }
        if (piece.textOverflow === "ellipsis") {
          failures.push(`${where}: "${piece.text}" is ellipsized`);
        }
      }
    }
  }

  return failures.length === 0
    ? {
        pass: true,
        reason:
          "all six Overview tabs sit inside the strip's content box with no horizontal scroll, no clipped text, and a tappable cell at 280/300/317/318/320/321px",
      }
    : { pass: false, reason: failures.join("; ") };
}

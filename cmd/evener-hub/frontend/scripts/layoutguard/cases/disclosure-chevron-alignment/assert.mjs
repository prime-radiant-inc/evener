// A Disclosure's trailing chevron belongs on the summary's first text line,
// not on the row's top edge. The phone tap floor makes the summary taller than
// a line of text; the summary centers its natural content block, and the
// chevron's first-line pin sits inside that block. The glyph must share the
// first line's centre at every summary size, including when the text wraps.
//
// 1px tolerance for sub-pixel rounding: the contract is visual alignment, not
// a font-metric identity.
const TOLERANCE = 1;

// The task row's first line is caption-sized (13px), so its line box is 20.8px
// while the summary's 1lh is 25.6px. The chevron's 1lh wrapper deliberately
// follows the summary's line, leaving the pre-existing 2.4px offset on that
// fixture. The other fixtures use the 1px tolerance.
const TASKROW_TOLERANCE = 3;

export default function assert(measurement) {
  const failures = [];
  const check = (name, fixture, tolerance = TOLERANCE) => {
    if (fixture.lines.length === 0) {
      failures.push(`${name}: no text lines measured`);
      return;
    }
    const first = fixture.lines[0];
    const firstCenter = (first.top + first.bottom) / 2;
    const drift = fixture.chevron.center - firstCenter;
    if (!(Math.abs(drift) <= tolerance)) {
      failures.push(
        `${name}: chevron centre ${fixture.chevron.center.toFixed(1)} sits ${drift.toFixed(1)}px from the first text line centre ${firstCenter.toFixed(1)} (chevron [${fixture.chevron.top.toFixed(1)}, ${fixture.chevron.bottom.toFixed(1)}], first line [${first.top.toFixed(1)}, ${first.bottom.toFixed(1)}], summary [${fixture.summary.top.toFixed(1)}, ${fixture.summary.bottom.toFixed(1)}])`,
      );
    }
    return Math.abs(drift);
  };

  const completedDrift = check("completed", measurement.completed);
  const promptDrift = check("prompt", measurement.prompt);
  const taskrowDrift = check("taskrow", measurement.taskrow, TASKROW_TOLERANCE);
  const wrappedDrift = check("wrapped", measurement.wrapped);

  if (measurement.completed.lines.length !== 1) {
    failures.push(`completed: text rendered ${measurement.completed.lines.length} lines, expected 1`);
  }
  if (measurement.taskrow.lines.length !== 2) {
    failures.push(
      `taskrow: text rendered ${measurement.taskrow.lines.length} lines, expected 2; the fixture no longer exercises the two-line live row`,
    );
  }
  // The wrapped fixture must stay wrapped. The upper bound catches a fixture
  // that grew without bound; this text renders four lines at the 345px panel.
  if (!(measurement.wrapped.lines.length >= 2 && measurement.wrapped.lines.length <= 6)) {
    failures.push(
      `wrapped: text rendered ${measurement.wrapped.lines.length} lines, expected 2 to 6; the fixture no longer exercises a wrapped summary`,
    );
  }

  const { height, minHeight } = measurement.completed.summary;
  if (!(Math.abs(height - minHeight) <= TOLERANCE)) {
    failures.push(
      `completed: summary is ${height.toFixed(1)}px tall but its computed min-height is ${minHeight.toFixed(1)}px; the phone tap floor is not seating the row, so the case no longer exercises the taller-row geometry`,
    );
  }

  if (failures.length > 0) return { pass: false, reason: failures.join("; ") };

  return {
    pass: true,
    reason: `completed ${completedDrift.toFixed(1)}px, prompt ${promptDrift.toFixed(1)}px, taskrow ${taskrowDrift.toFixed(1)}px, wrapped ${wrappedDrift.toFixed(1)}px from their first text lines; completed summary ${height.toFixed(1)}px tall (min-height ${minHeight.toFixed(1)}px); taskrow ${measurement.taskrow.lines.length} lines, wrapped ${measurement.wrapped.lines.length} lines`,
  };
}

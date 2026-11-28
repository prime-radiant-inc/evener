// A Disclosure's trailing chevron belongs on the summary's text, not on the
// row's top edge. The phone tap floor makes the summary taller than a line of
// text; a chevron pinned with align-self: flex-start then rides above the
// words while every other summary child centres. The glyph must centre on the
// text box at every summary size, and a wrapped summary's glyph centres on the
// text block it trails.
//
// 1px tolerance for sub-pixel rounding: the contract is visual alignment, not
// a font-metric identity.
const TOLERANCE = 1;

export default function assert(measurement) {
  const failures = [];
  const check = (name, fixture, expectedLines) => {
    if (fixture.lines.length !== expectedLines && expectedLines !== null) {
      failures.push(`${name}: text rendered ${fixture.lines.length} lines, expected ${expectedLines}`);
    }
    const drift = fixture.chevron.center - fixture.text.center;
    if (Math.abs(drift) > TOLERANCE) {
      failures.push(
        `${name}: chevron centre ${fixture.chevron.center.toFixed(1)} sits ${drift.toFixed(1)}px from the text centre ${fixture.text.center.toFixed(1)} (chevron [${fixture.chevron.top.toFixed(1)}, ${fixture.chevron.bottom.toFixed(1)}], text [${fixture.text.top.toFixed(1)}, ${fixture.text.bottom.toFixed(1)}], summary [${fixture.summary.top.toFixed(1)}, ${fixture.summary.bottom.toFixed(1)}])`,
      );
    }
    return Math.abs(drift);
  };

  const completedDrift = check("completed", measurement.completed, 1);
  // The prompt summary is itself a flex row (label + preview), so a range over
  // its contents yields several child rects on the one line; its box centre is
  // the alignment reference, not a line count.
  const promptDrift = check("prompt", measurement.prompt, null);
  const taskrowDrift = check("taskrow", measurement.taskrow, null);
  const wrappedDrift = check("wrapped", measurement.wrapped, null);

  if (measurement.wrapped.lines.length < 2) {
    failures.push(
      `wrapped: text rendered ${measurement.wrapped.lines.length} line(s); the fixture no longer exercises a wrapped summary`,
    );
  }
  if (measurement.completed.summary.height < 43) {
    failures.push(
      `completed: summary is ${measurement.completed.summary.height.toFixed(1)}px tall; the phone tap floor is not active, so the case no longer exercises the taller-row geometry`,
    );
  }

  if (failures.length > 0) return { pass: false, reason: failures.join("; ") };

  return {
    pass: true,
    reason: `completed ${completedDrift.toFixed(1)}px, prompt ${promptDrift.toFixed(1)}px, taskrow ${taskrowDrift.toFixed(1)}px, wrapped ${wrappedDrift.toFixed(1)}px from their text centres; completed summary ${measurement.completed.summary.height.toFixed(1)}px tall (tap floor active); wrapped text ${measurement.wrapped.lines.length} lines`,
  };
}

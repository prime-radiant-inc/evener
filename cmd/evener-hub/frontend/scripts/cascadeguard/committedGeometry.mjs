// The preparation check for the native interruption hold: the held row's
// committed geometry must have changed beyond tolerance, or the release has
// nothing to commit and the journey proves nothing.
//
// The row's box is what the virtual list measures. Its height is the measured
// size, but content that does not rewrap at the narrower port keeps the exact
// same height: the fixture's repeated short paragraphs fit one line at both
// 622px and 542px. Such a row still commits the width change, and the product's
// reflow rule (wantedReadingOffset) treats a width change as a reflow, so the
// check keys on either axis (#8007).
//
// `run.mjs` calls this exact function; the browser run cannot prove the
// width-insensitive case on demand, so the rule is pinned here.
export const COMMITTED_GEOMETRY_TOLERANCE = 1.5;

export function committedGeometryChanged(before, prepared, tolerance = COMMITTED_GEOMETRY_TOLERANCE) {
  return (
    Math.abs(prepared.height - before.height) > tolerance ||
    Math.abs(prepared.width - before.width) > tolerance
  );
}

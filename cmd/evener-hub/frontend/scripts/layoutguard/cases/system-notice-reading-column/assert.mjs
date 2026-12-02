// A grouped system-notice run and a standalone notice share one reading
// column at desktop widths. jsdom computes no cascade, so this is the only
// check that can see the group wrapper missing the run-content indent.
//
// 1px tolerance: sub-pixel rounding, not a font-metric identity.
const TOLERANCE = 1;

export default function assert(measurement) {
  const failures = [];
  if (measurement.standaloneLeft === undefined) {
    failures.push("the standalone notice rendered no line to measure");
  }
  if (measurement.groupedLeft === undefined || measurement.groupedMembers !== 3) {
    failures.push(
      `the grouped run rendered ${measurement.groupedMembers ?? 0} member lines; the fixture no longer exercises a coalesced group`,
    );
  }
  if (measurement.groupOpen !== true) {
    failures.push("the grouped run stayed closed, so its members were never measured");
  }
  if (failures.length === 0) {
    const drift = measurement.groupedLeft - measurement.standaloneLeft;
    if (!(Math.abs(drift) <= TOLERANCE)) {
      failures.push(
        `grouped notices sit ${drift.toFixed(1)}px from the standalone reading column (grouped ${measurement.groupedLeft.toFixed(1)}, standalone ${measurement.standaloneLeft.toFixed(1)})`,
      );
    }
  }
  if (failures.length > 0) return { pass: false, reason: failures.join("; ") };
  return {
    pass: true,
    reason: `grouped and standalone notices share the ${measurement.standaloneLeft.toFixed(1)}px reading column`,
  };
}

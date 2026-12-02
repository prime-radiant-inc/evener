// The failed tool call's --surface-1 slab and a folded tool run's --hover-1 /
// --hover-2 wash are painted surfaces, and the row they paint reads as ONE
// band across the transcript's icon rail: above 700px the paint reaches the
// rail's left edge (turn.left, the same 0-24px avatar column every railed
// row's glyph occupies) while the kind icon / chevron stays at turn.left and
// every text line, plus the expanded body, keeps its content-edge x. Below
// 700px the gutter collapses, so the paint already starts at the row's own
// edge and must not bleed or move anything.
//
// The forced-hover summary lives in the top document (CDP forcePseudoState
// reaches only that document) at the case's desktop viewport; the two iframes
// cover the 920px and 390px regimes.
//
// 1px tolerances absorb sub-pixel rounding noise.
const EDGE = 1;
const TRANSPARENT = "rgba(0, 0, 0, 0)";

const near = (a, b) => Math.abs(a - b) <= EDGE;

function edgeFailure(label, actual, expected) {
  return `${label} is at ${actual.toFixed(1)}, expected ${expected.toFixed(1)} (off by ${(actual - expected).toFixed(1)}px)`;
}

// A surface that must span from `left` to `right`; returns the span text for a
// failure, or null when both edges are in place.
function spanFailure(box, left, right, expected = "") {
  if (near(box.left, left) && near(box.right, right)) return null;
  return `${box.left.toFixed(1)}..${box.right.toFixed(1)}, expected ${expected}${left.toFixed(1)}..${right.toFixed(1)}`;
}

export default function assert(measurement) {
  // LAYOUTGUARD_DUMP_MEASUREMENT=1 prints the boxes the checks below read, so a
  // change to the band's geometry can be re-measured without editing the case.
  if (process.env.LAYOUTGUARD_DUMP_MEASUREMENT) console.log(`measurement ${JSON.stringify(measurement)}`);
  const failures = [];
  const { hover, frames } = measurement;

  // --- the folded run's :hover wash, in the top document ------------------
  const h = hover;
  if (!near(h.summary.left, h.turn.left)) {
    failures.push(`hovered run summary: painted left ${edgeFailure("edge", h.summary.left, h.turn.left)}, so the wash stops short of the icon rail's left edge`);
  }
  if (!near(h.summary.right, h.turn.right)) {
    failures.push(`hovered run summary: ${edgeFailure("painted right edge", h.summary.right, h.turn.right)}`);
  }
  if (!near(h.chevron.left, h.turn.left)) {
    failures.push(`hovered run summary: ${edgeFailure("rail chevron", h.chevron.left, h.turn.left)}`);
  }
  if (!near(h.label.left, h.probe.left)) {
    failures.push(`hovered run summary: ${edgeFailure("label text", h.label.left, h.probe.left)}`);
  }
  if (h.background === TRANSPARENT || h.background === h.restingBackground) {
    failures.push(`the forced :hover did not paint the measured summary (hovered background ${h.background}, resting ${h.restingBackground})`);
  }
  if (h.startRadius !== "0px") {
    failures.push(`hovered run summary: the rail-side corner keeps a ${h.startRadius} radius, so the wash's painted ink stops short of turn.left at its corners while the failed slab's is square`);
  }

  // --- the two breakpoint regimes ----------------------------------------
  const regimes = frames.map((f) => `${f.mode}:${f.viewportWidth}`).sort();
  if (regimes.length !== 2 || regimes[0] !== "desktop:920" || regimes[1] !== "phone:390") {
    return {
      pass: false,
      reason: `expected the phone(390) and desktop(920) regime frames, measured [${regimes.join(", ")}] - an iframe failed to load or render`,
    };
  }

  for (const f of frames) {
    const { mode, turn, probe, failed, run } = f;
    if (failed.background === TRANSPARENT) {
      failures.push(`${mode}: the failed call's slab is not painted (background ${failed.background})`);
    }
    if (run.background === TRANSPARENT) {
      failures.push(`${mode}: the open run summary is not painted (background ${run.background})`);
    }
    // No painted surface escapes the turn's box in either regime.
    for (const [label, box] of [["failed slab", failed.slab], ["run summary", run.summary]]) {
      if (box.left < turn.left - EDGE) {
        failures.push(`${mode}: the ${label} escapes the turn's box (left ${box.left.toFixed(1)} < turn.left ${turn.left.toFixed(1)})`);
      }
    }

    if (mode === "desktop") {
      if (!near(probe.left - turn.left, 34)) {
        failures.push(`${mode}: the reading margin is ${(probe.left - turn.left).toFixed(1)}px from the rail, expected 34px`);
      }
      if (!near(failed.slab.left, turn.left)) {
        failures.push(`${mode}: failed slab: ${edgeFailure("painted left edge", failed.slab.left, turn.left)} - the --surface-1 tint starts on the text edge, not the rail's`);
      }
      if (!near(failed.slab.right, turn.right)) {
        failures.push(`${mode}: failed slab: ${edgeFailure("painted right edge", failed.slab.right, turn.right)}`);
      }
      if (!near(failed.slot.left, turn.left)) {
        failures.push(`${mode}: failed call: ${edgeFailure("icon slot", failed.slot.left, turn.left)}`);
      }
      if (!near(failed.text.left, probe.left)) {
        failures.push(`${mode}: failed call: ${edgeFailure("summary text", failed.text.left, probe.left)} - bleeding the slab moved the text`);
      }
      const failedSpan = spanFailure(failed.body, probe.left, turn.right);
      if (failedSpan) failures.push(`${mode}: failed call: expanded body spans ${failedSpan}`);
      if (!near(run.summary.left, turn.left)) {
        failures.push(`${mode}: open run summary: ${edgeFailure("painted left edge", run.summary.left, turn.left)} - the wash starts on the text edge, not the rail's`);
      }
      if (!near(run.summary.right, turn.right)) {
        failures.push(`${mode}: open run summary: ${edgeFailure("painted right edge", run.summary.right, turn.right)}`);
      }
      if (!near(run.chevron.left, turn.left)) {
        failures.push(`${mode}: open run: ${edgeFailure("rail chevron", run.chevron.left, turn.left)}`);
      }
      if (!near(run.label.left, probe.left)) {
        failures.push(`${mode}: open run: ${edgeFailure("label text", run.label.left, probe.left)} - bleeding the wash moved the text`);
      }
      const runSpan = spanFailure(run.body, probe.left, turn.right);
      if (runSpan) failures.push(`${mode}: open run: expanded body spans ${runSpan}`);
      if (run.startRadius !== "0px") {
        failures.push(`${mode}: open run summary: the rail-side corner keeps a ${run.startRadius} radius, so the painted band is rounded at the rail while the failed slab is square`);
      }
    } else {
      // Phone: the gutter collapsed, so nothing bleeds and nothing moved.
      const slabSpan = spanFailure(failed.slab, turn.left, turn.right, "the row ");
      if (slabSpan) failures.push(`${mode}: failed slab spans ${slabSpan}`);
      if (!near(failed.slot.left, probe.left)) {
        failures.push(`${mode}: failed call: ${edgeFailure("icon slot", failed.slot.left, probe.left)} - it must lead inline, not pull into a rail`);
      }
      if (!near(failed.text.left, probe.left + 34)) {
        failures.push(`${mode}: failed call: ${edgeFailure("summary text", failed.text.left, probe.left + 34)} - it must keep its one-gutter lead behind the inline slot`);
      }
      if (!near(failed.body.left, probe.left)) {
        failures.push(`${mode}: failed call: ${edgeFailure("expanded body left edge", failed.body.left, probe.left)}`);
      }
      const summarySpan = spanFailure(run.summary, turn.left, turn.right, "the row ");
      if (summarySpan) failures.push(`${mode}: open run summary spans ${summarySpan}`);
      if (!near(run.chevron.left, probe.left)) {
        failures.push(`${mode}: open run: ${edgeFailure("rail chevron", run.chevron.left, probe.left)} - it must lead inline`);
      }
      if (!near(run.label.left, probe.left + 34)) {
        failures.push(`${mode}: open run: ${edgeFailure("label text", run.label.left, probe.left + 34)}`);
      }
      if (!near(run.body.left, probe.left)) {
        failures.push(`${mode}: open run: ${edgeFailure("expanded body left edge", run.body.left, probe.left)}`);
      }
      if (run.startRadius !== run.endRadius) {
        failures.push(`${mode}: open run summary corners are asymmetric (${run.startRadius} start / ${run.endRadius} end) - the collapsed gutter must leave the summary's own radius alone`);
      }
    }
  }

  if (failures.length > 0) return { pass: false, reason: failures.join("; ") };

  return {
    pass: true,
    reason:
      "above 700px the failed call's --surface-1 slab and the folded run's hover/open wash both start at the icon rail's left edge (turn.left) and span to the turn's right edge while the icon/chevron, every text line and each expanded body stay on the content edge and the 34px reading margin; below 700px the paint stays on the row's own edges with the slot leading inline and nothing moved",
  };
}

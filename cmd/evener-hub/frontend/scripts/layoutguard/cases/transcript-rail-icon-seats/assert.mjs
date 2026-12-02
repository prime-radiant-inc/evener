// The transcript's shared icon rail (Option A):
//
// 1. Above the 700px breakpoint every railed transcript row — live thought,
//    compact settled thought, full settled thought, compact live thought
//    Loader, static notification, collapsible notification, steering divider,
//    tool call, folded tool run, and turn failure — seats its leading icon in
//    ONE 0-24px avatar column starting at turn.left, while every row's text
//    starts on the shared 34px content edge (probe.left) with a 10px speaker
//    gap. The tool call's demoted summary line and the collapsible
//    notification's expanded card also align on probe.left.
// 2. Below 700px the gutter collapses: every slot leads its line inline at
//    probe.left and its text starts one full gutter (34px) later.
// 3. No seat ever escapes the turn's box in either regime.
//
// 4. The painted band: the failed call's --surface-1 slab and the open run's
//    wash reach the rail (turn.left) above 700px while the failed call's own
//    icon, text and expanded body and the run's chevron, label and expanded
//    body keep their seats; below 700px both surfaces stay on the row's own
//    edges. The rail-side corners are square at rest, on hover and while the
//    summary is keyboard-focused, since a focused band is still a band.
//
// 1px tolerances absorb sub-pixel rounding noise.
const TRANSPARENT = "rgba(0, 0, 0, 0)";

function checkBand(mode, band, failures) {
  const { turn, probe, failed, run } = band;
  if (failed.background === TRANSPARENT) {
    failures.push(`${mode}: the failed call's slab is not painted (background ${failed.background})`);
  }
  if (run.background === TRANSPARENT) {
    failures.push(`${mode}: the open run summary is not painted (background ${run.background})`);
  }

  if (mode === "desktop") {
    if (Math.abs(failed.slab.left - turn.left) > 1) {
      failures.push(
        `${mode}: failed slab painted left is ${failed.slab.left.toFixed(1)}, not the rail ${turn.left.toFixed(1)} - the --surface-1 tint starts on the text edge`,
      );
    }
    if (Math.abs(failed.slab.right - turn.right) > 1) {
      failures.push(`${mode}: failed slab painted right is ${failed.slab.right.toFixed(1)}, not the turn edge ${turn.right.toFixed(1)}`);
    }
    if (Math.abs(failed.slot.left - turn.left) > 1) {
      failures.push(`${mode}: failed call's icon sits at ${failed.slot.left.toFixed(1)}, not in the rail ${turn.left.toFixed(1)}`);
    }
    if (Math.abs(failed.text.left - probe.left) > 1) {
      failures.push(
        `${mode}: failed call's text starts at ${failed.text.left.toFixed(1)}, not the content edge ${probe.left.toFixed(1)} - bleeding the slab moved the text`,
      );
    }
    if (Math.abs(failed.body.left - probe.left) > 1 || Math.abs(failed.body.right - turn.right) > 1) {
      failures.push(
        `${mode}: failed call's expanded body spans ${failed.body.left.toFixed(1)}..${failed.body.right.toFixed(1)}, expected ${probe.left.toFixed(1)}..${turn.right.toFixed(1)}`,
      );
    }

    if (Math.abs(run.summary.left - turn.left) > 1) {
      failures.push(
        `${mode}: open run wash painted left is ${run.summary.left.toFixed(1)}, not the rail ${turn.left.toFixed(1)} - the wash starts on the text edge`,
      );
    }
    if (Math.abs(run.summary.right - turn.right) > 1) {
      failures.push(`${mode}: open run wash painted right is ${run.summary.right.toFixed(1)}, not the turn edge ${turn.right.toFixed(1)}`);
    }
    if (run.startRadius !== "0px") {
      failures.push(
        `${mode}: open run summary's rail-side corner keeps a ${run.startRadius} radius, so the wash's ink stops short of the rail at its corners`,
      );
    }
    if (Math.abs(run.chevron.left - turn.left) > 1) {
      failures.push(`${mode}: open run's chevron sits at ${run.chevron.left.toFixed(1)}, not in the rail ${turn.left.toFixed(1)}`);
    }
    if (Math.abs(run.label.left - probe.left) > 1) {
      failures.push(
        `${mode}: open run's label starts at ${run.label.left.toFixed(1)}, not the content edge ${probe.left.toFixed(1)} - bleeding the wash moved the text`,
      );
    }
    if (Math.abs(run.body.left - probe.left) > 1 || Math.abs(run.body.right - turn.right) > 1) {
      failures.push(
        `${mode}: open run's expanded body spans ${run.body.left.toFixed(1)}..${run.body.right.toFixed(1)}, expected ${probe.left.toFixed(1)}..${turn.right.toFixed(1)}`,
      );
    }
  } else {
    for (const [label, surface] of [
      ["failed slab", failed.slab],
      ["open run wash", run.summary],
    ]) {
      if (Math.abs(surface.left - turn.left) > 1 || Math.abs(surface.right - turn.right) > 1) {
        failures.push(
          `${mode}: ${label} spans ${surface.left.toFixed(1)}..${surface.right.toFixed(1)}, expected the row ${turn.left.toFixed(1)}..${turn.right.toFixed(1)} - the gutter collapsed, so nothing bleeds`,
        );
      }
    }
    if (Math.abs(failed.slot.left - probe.left) > 1) {
      failures.push(`${mode}: failed call's icon sits at ${failed.slot.left.toFixed(1)}, expected inline at ${probe.left.toFixed(1)}`);
    }
    if (Math.abs(failed.text.left - (probe.left + 34)) > 1) {
      failures.push(`${mode}: failed call's text starts at ${failed.text.left.toFixed(1)}, expected ${(probe.left + 34).toFixed(1)}`);
    }
    if (Math.abs(failed.body.left - probe.left) > 1) {
      failures.push(`${mode}: failed call's expanded body starts at ${failed.body.left.toFixed(1)}, expected ${probe.left.toFixed(1)}`);
    }
    if (Math.abs(run.chevron.left - probe.left) > 1) {
      failures.push(`${mode}: open run's chevron sits at ${run.chevron.left.toFixed(1)}, expected inline at ${probe.left.toFixed(1)}`);
    }
    if (Math.abs(run.label.left - (probe.left + 34)) > 1) {
      failures.push(`${mode}: open run's label starts at ${run.label.left.toFixed(1)}, expected ${(probe.left + 34).toFixed(1)}`);
    }
    if (Math.abs(run.body.left - probe.left) > 1) {
      failures.push(`${mode}: open run's expanded body starts at ${run.body.left.toFixed(1)}, expected ${probe.left.toFixed(1)}`);
    }
    if (run.startRadius !== run.endRadius) {
      failures.push(
        `${mode}: open run summary's corners are asymmetric (${run.startRadius} start / ${run.endRadius} end) - the collapsed gutter must leave the summary's own radius alone`,
      );
    }
  }
}

function checkStates(states, failures) {
  const { turn, probe, hover, focus } = states;
  if (hover.background === TRANSPARENT || hover.background === hover.restingBackground) {
    failures.push(
      `the forced :hover did not paint the run summary (hovered ${hover.background}, resting ${hover.restingBackground})`,
    );
  }
  if (Math.abs(hover.summary.left - turn.left) > 1) {
    failures.push(
      `hovered run wash painted left is ${hover.summary.left.toFixed(1)}, not the rail ${turn.left.toFixed(1)} - the hover wash starts on the text edge`,
    );
  }
  if (hover.startRadius !== "0px") {
    failures.push(`hovered run summary's rail-side corner keeps a ${hover.startRadius} radius, so the hover wash stops short of the rail`);
  }
  if (Math.abs(hover.label.left - probe.left) > 1) {
    failures.push(`hovered run summary's label starts at ${hover.label.left.toFixed(1)}, not the content edge ${probe.left.toFixed(1)}`);
  }
  if (Math.abs(focus.summary.left - turn.left) > 1) {
    failures.push(`keyboard-focused run wash painted left is ${focus.summary.left.toFixed(1)}, not the rail ${turn.left.toFixed(1)}`);
  }
  if (focus.startRadius !== "0px") {
    failures.push(
      `keyboard-focused run summary's rail-side corner keeps a ${focus.startRadius} radius, so the wash pulls away from the rail at exactly the state a keyboard user sees`,
    );
  }
  if (focus.endRadius === "0px") {
    failures.push("keyboard-focused run summary lost its focus radius on the non-rail side");
  }
}

export default function assert(measurement) {
  const regimes = measurement.map((m) => `${m.mode}:${m.viewportWidth}`).sort();
  if (regimes.length !== 2 || regimes[0] !== "desktop:920" || regimes[1] !== "phone:390") {
    return {
      pass: false,
      reason: `expected the phone(390) and desktop(920) regime frames, measured [${regimes.join(", ")}] - an iframe failed to load or render`,
    };
  }
  const failures = [];
  for (const m of measurement) {
    const { mode, turn, probe, rows, toolDemoted, notifExpanded, band } = m;
    if (!rows || rows.length !== 10) {
      failures.push(`${mode}: expected 10 railed rows, measured ${rows?.length ?? 0}`);
      continue;
    }

    checkBand(mode, band, failures);
    if (mode === "desktop") {
      if (m.states) checkStates(m.states, failures);
      else failures.push("desktop: the top-document forced-state fixture was not measured");
    }

    // No seat escapes the turn's box in either regime.
    for (const { row, slot } of rows) {
      if (slot.left < turn.left - 1) {
        failures.push(
          `${mode}: the ${row} row's slot escapes the turn's box (slot.left=${slot.left.toFixed(1)} < turn.left=${turn.left.toFixed(1)})`,
        );
      }
    }

    if (mode === "desktop") {
      // Every slot starts at turn.left (0px rail origin).
      for (const { row, slot } of rows) {
        if (Math.abs(slot.left - turn.left) > 1) {
          failures.push(
            `${mode}: the ${row} row's slot starts at ${slot.left.toFixed(1)}, not turn.left ${turn.left.toFixed(1)} - its gutter pull is off`,
          );
        }
      }
      // All 10 icon slots share one centered avatar column.
      const centres = rows.map((r) => r.slot.left + r.slot.width / 2);
      const spread = Math.max(...centres) - Math.min(...centres);
      if (spread > 1) {
        failures.push(`${mode}: the 10 icon seats do not share one avatar column (spread ${spread.toFixed(1)}px)`);
      }
      // Every row's text starts at the shared 34px content edge.
      for (const { row, text } of rows) {
        if (Math.abs(text.left - probe.left) > 1) {
          failures.push(
            `${mode}: the ${row} row's text starts at ${text.left.toFixed(1)}, not the content edge ${probe.left.toFixed(1)}`,
          );
        }
      }
      // Tool call's demoted summary line and collapsible notification's expanded body align on probe.left.
      if (Math.abs(toolDemoted.left - probe.left) > 1) {
        failures.push(
          `${mode}: the tool call's demoted summary starts at ${toolDemoted.left.toFixed(1)}, not the content edge ${probe.left.toFixed(1)}`,
        );
      }
      if (Math.abs(notifExpanded.left - probe.left) > 1) {
        failures.push(
          `${mode}: the collapsible notification's expanded body starts at ${notifExpanded.left.toFixed(1)}, not the content edge ${probe.left.toFixed(1)}`,
        );
      }
      // Slot-to-text gap is the 10px speaker gap on every row.
      for (const { row, slot, text } of rows) {
        const gap = text.left - slot.right;
        if (gap < 9 || gap > 11) {
          failures.push(`${mode}: the ${row} row's slot-to-text gap is ${gap.toFixed(1)}px, expected 10px`);
        }
      }
    } else {
      // Phone: no pull. Every slot leads inline at probe.left, text starts
      // 34px later, and each single-line row's slot stays vertically centred
      // on its text even when Disclosure grows to the 44px phone tap floor.
      for (const { row, slot, text } of rows) {
        if (Math.abs(slot.left - probe.left) > 1) {
          failures.push(
            `${mode}: the ${row} row's slot starts at ${slot.left.toFixed(1)}, not inline at the content edge ${probe.left.toFixed(1)}`,
          );
        }
        const lead = text.left - slot.left;
        if (Math.abs(lead - 34) > 1) {
          failures.push(`${mode}: the ${row} row's text leads its slot by ${lead.toFixed(1)}px, expected 34px`);
        }
        const slotCenterY = slot.top + slot.height / 2;
        const textCenterY = text.top + text.height / 2;
        if (Math.abs(slotCenterY - textCenterY) > 2.5) {
          failures.push(
            `${mode}: the ${row} row's slot centre (${slotCenterY.toFixed(1)}) drifts ${(slotCenterY - textCenterY).toFixed(1)}px from its text centre (${textCenterY.toFixed(1)})`,
          );
        }
      }
      const toolRow = rows.find((r) => r.row === "tool-call");
      if (Math.abs(toolDemoted.left - toolRow.text.left) > 1) {
        failures.push(
          `${mode}: the tool call's demoted summary starts at ${toolDemoted.left.toFixed(1)}, not its rationale edge ${toolRow.text.left.toFixed(1)}`,
        );
      }
      if (toolDemoted.right > turn.right + 1) {
        failures.push(
          `${mode}: the tool call's demoted summary overflows the turn right edge (${toolDemoted.right.toFixed(1)} > ${turn.right.toFixed(1)})`,
        );
      }
      if (Math.abs(notifExpanded.left - probe.left) > 1) {
        failures.push(
          `${mode}: the collapsible notification's expanded body starts at ${notifExpanded.left.toFixed(1)}, not ${probe.left.toFixed(1)}`,
        );
      }
    }
  }
  if (failures.length > 0) return { pass: false, reason: failures.join("; ") };

  return {
    pass: true,
    reason:
      "all 10 transcript rail seats share the 0-24px avatar column on desktop with every row's text, tool summary, and expanded notification body aligned on the 34px content edge (10px speaker gap), lead inline below 700px, and never escape the turn's box; the failed call's slab and the open, hovered and keyboard-focused run washes each start at the rail above 700px with square rail-side corners while their text, chevrons and expanded bodies keep their seats, and stay on the row's own edges below 700px",
  };
}

// The Markdown heading ramp's host boundary, measured as computed font sizes:
// h1/h2 take the document ramp (page title, pane title) on a READING surface
// where the host sets no override, and compose with the host's own heading
// step wherever a caption-sized host opts in. h3 keeps its composed step in
// both, body copy keeps the host's size in both, and a caption host's h1/h2
// never fall below its copy or rise above its heading step.
//
// Two-sided bounds and finite checks, per docs/developing-evener/testing.md:
// parseFloat("") is NaN and every NaN comparison is false, so a one-sided
// comparison would pass with a node that never rendered.
const EPS = 0.01;

const CAPTION_HOSTS = [
  ["askWhy", "the ask card's why line", ["h1", "h2", "h3"]],
  ["askNote", "the transcript ask_user note line", ["h1", "h2", "h3"]],
  ["taskPrompt", "the task prompt body", ["h1", "h2", "h3"]],
  ["taskPreviewH1", "the collapsed task prompt preview's # heading", ["h1"]],
  ["taskPreviewH2", "the collapsed task prompt preview's ## heading", ["h2"]],
  ["compactBubble", "the compact markdown bubble", ["h1", "h2", "h3"]],
];

function close(actual, expected) {
  return Number.isFinite(actual) && Math.abs(actual - expected) <= EPS;
}

function measured(name, value, failures) {
  if (Number.isFinite(value)) return true;
  failures.push(`${name} measured ${value}, so the node did not render or resolved no size`);
  return false;
}

function expectSize(label, actual, expected, failures) {
  if (!close(actual, expected)) {
    failures.push(`${label} computed ${actual}px, expected ${expected}px`);
  }
}

export default function assert(measurement) {
  const failures = [];
  if (measurement === undefined || measurement === null) {
    return { pass: false, reason: "the harness returned no measurement" };
  }
  const { steps, reading, captionHosts } = measurement;
  if (!steps || !reading || !captionHosts) {
    return { pass: false, reason: "the measurement is missing steps, reading, or captionHosts" };
  }

  for (const [name, value] of Object.entries(steps)) measured(`step ${name}`, value, failures);
  for (const name of ["h1", "h2", "h3", "copy"]) {
    measured(`the reading surface's ${name}`, reading[name], failures);
  }
  for (const [key, , levels] of CAPTION_HOSTS) {
    const sizes = captionHosts[key];
    if (!sizes) {
      failures.push(`caption host ${key} measured nothing`);
      continue;
    }
    for (const name of [...levels, "copy"]) {
      measured(`${key}'s ${name}`, sizes[name], failures);
    }
  }
  if (failures.length > 0) return { pass: false, reason: failures.join("; ") };

  // h3's composed step is the floor a host's headings may not fall under
  // (never smaller than the prose it heads or the h4 step below it). A
  // caption-sized host's ceiling is that same step: it opts OUT of the fixed
  // document ramp, not into a new one.
  const captionCeiling = Math.max(steps.caption, steps.body);
  const readingCeiling = Math.max(steps.prose, steps.body);

  for (const [key, label, levels] of CAPTION_HOSTS) {
    const sizes = captionHosts[key];
    for (const level of levels) {
      expectSize(`${label}'s ${level}`, sizes[level], captionCeiling, failures);
    }
    expectSize(`${label}'s body copy`, sizes.copy, steps.caption, failures);
    // The other side of the ceiling pinned above: never below the host's own
    // copy. A heading that keeps the document ramp stays above both steps.
    const level = levels[0];
    const heading = sizes[level];
    if (heading < steps.caption - EPS) {
      failures.push(`${label}'s ${level} sits at ${heading}px, below its ${steps.caption}px copy`);
    }
    if (!(heading < steps.paneTitle - EPS)) {
      failures.push(`${label}'s ${level} at ${heading}px still uses the pane-title step ${steps.paneTitle}px`);
    }
    if (!(heading < reading.h1 - EPS)) {
      failures.push(
        `${label}'s ${level} at ${heading}px is not below the reading surface's page-title h1 ${reading.h1}px`,
      );
    }
  }

  expectSize("the reading surface's h1", reading.h1, steps.pageTitle, failures);
  expectSize("the reading surface's h2", reading.h2, steps.paneTitle, failures);
  expectSize("the reading surface's h3", reading.h3, readingCeiling, failures);
  expectSize("the reading surface's body copy", reading.copy, steps.prose, failures);

  if (failures.length > 0) return { pass: false, reason: failures.join("; ") };
  return {
    pass: true,
    reason: `caption hosts h1/h2/h3 all ${captionCeiling}px (copy ${steps.caption}px); reading surface h1 ${reading.h1}px, h2 ${reading.h2}px`,
  };
}

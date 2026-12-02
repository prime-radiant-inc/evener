// The Markdown heading ramp's host boundary, measured as computed font sizes:
// h1/h2 take the document ramp (page title, pane title) on a READING surface
// where the host sets no override, and compose with the host's own heading
// step wherever a caption-sized host opts in. h3 keeps its composed step in
// both, and body copy keeps the host's size in both.
//
// One comparison per measured element. A node that never rendered resolves
// fontSize to NaN, and every NaN comparison is false, so the finite check in
// expectSize is what keeps an unrendered fixture from passing vacuously.
const EPS = 0.01;

const CAPTION_HOSTS = [
  ["askWhy", "the ask card's why line", ["h1", "h2", "h3"]],
  ["askNote", "the transcript ask_user note line", ["h1", "h2", "h3"]],
  ["taskPrompt", "the task prompt body", ["h1", "h2", "h3"]],
  ["taskPreviewH1", "the collapsed task prompt preview's # heading", ["h1"]],
  ["taskPreviewH2", "the collapsed task prompt preview's ## heading", ["h2"]],
];

function expectSize(failures, label, actual, expected) {
  if (!Number.isFinite(actual) || Math.abs(actual - expected) > EPS) {
    failures.push(`${label} computed ${actual}px, expected ${expected}px`);
  }
}

export default function assert(measurement) {
  if (measurement === undefined || measurement === null) {
    return { pass: false, reason: "the harness returned no measurement" };
  }
  const { steps, reading, captionHosts } = measurement;
  if (!steps || !reading || !captionHosts) {
    return { pass: false, reason: "the measurement is missing steps, reading, or captionHosts" };
  }

  const failures = [];
  // A caption host opts OUT of the document ramp, not into a new one: its
  // heading step is h3's own composition, never smaller than the prose it
  // heads.
  const captionStep = Math.max(steps.caption, steps.body);
  const readingStep = Math.max(steps.prose, steps.body);

  for (const [key, label, levels] of CAPTION_HOSTS) {
    const sizes = captionHosts[key];
    if (!sizes) {
      failures.push(`${label} measured nothing`);
      continue;
    }
    for (const level of levels) expectSize(failures, `${label}'s ${level}`, sizes[level], captionStep);
    expectSize(failures, `${label}'s body copy`, sizes.copy, steps.caption);
  }

  expectSize(failures, "the reading surface's h1", reading.h1, steps.pageTitle);
  expectSize(failures, "the reading surface's h2", reading.h2, steps.paneTitle);
  expectSize(failures, "the reading surface's h3", reading.h3, readingStep);
  expectSize(failures, "the reading surface's body copy", reading.copy, steps.prose);

  if (failures.length > 0) return { pass: false, reason: failures.join("; ") };
  return {
    pass: true,
    reason: `caption hosts at ${captionStep}px headings (copy ${steps.caption}px); reading surface h1 ${reading.h1}px, h2 ${reading.h2}px`,
  };
}

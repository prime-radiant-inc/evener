import { describe, expect, test } from "vitest";
import assert from "./assert.mjs";

const STEPS = { pageTitle: 26, paneTitle: 20, prose: 16, body: 15, caption: 12 };

function captionHost() {
  // A caption-sized host opts out of the document ramp: every heading level
  // composes to the same step, above its 12px copy and at the body floor.
  return { h1: 15, h2: 15, h3: 15, copy: 12 };
}

function measurement() {
  return {
    steps: { ...STEPS },
    captionHosts: {
      askWhy: captionHost(),
      askNote: captionHost(),
      taskPrompt: captionHost(),
      taskPreviewH1: { h1: 15, copy: 12 },
      taskPreviewH2: { h2: 15, copy: 12 },
    },
    reading: { h1: 26, h2: 20, h3: 16, copy: 16 },
  };
}

// The browser case reports live computed sizes, so it cannot produce a node
// that resolved no size, a truncated measurement, or a step table that does
// not match the tokens it read; those are this module's own failure modes.
describe("markdown-heading-ramp assertions", () => {
  test("passes a composed caption ramp beside the unchanged document ramp", () => {
    expect(assert(measurement()).pass).toBe(true);
  });

  test("fails when a node resolved no size instead of passing vacuously", () => {
    const m = measurement();
    m.captionHosts.taskPreviewH2 = { h2: Number.NaN, copy: 12 };
    const result = assert(m);
    expect(result.pass).toBe(false);
    expect(result.reason).toContain("## heading");
  });

  test("fails when the harness returns a partial measurement", () => {
    expect(assert(undefined).pass).toBe(false);
    const m = measurement();
    delete m.captionHosts.askNote;
    const result = assert(m);
    expect(result.pass).toBe(false);
    expect(result.reason).toContain("ask_user note line measured nothing");
  });

  test("fails when the step table does not match the headings it read", () => {
    const m = measurement();
    m.steps.caption = 16;
    m.steps.body = 16;
    const result = assert(m);
    expect(result.pass).toBe(false);
    expect(result.reason).toContain("expected 16px");
  });
});

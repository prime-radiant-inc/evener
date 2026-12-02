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
      compactBubble: captionHost(),
    },
    reading: { h1: 26, h2: 20, h3: 16, copy: 16 },
  };
}

describe("markdown-heading-ramp assertions", () => {
  test("passes the composed caption ramp beside the unchanged document ramp", () => {
    const result = assert(measurement());
    expect(result.pass).toBe(true);
  });

  test("fails when a caption host renders the document ramp again", () => {
    const m = measurement();
    m.captionHosts.askWhy = { h1: 26, h2: 20, h3: 15, copy: 12 };
    const result = assert(m);
    expect(result.pass).toBe(false);
    expect(result.reason).toContain("why line");
  });

  test("fails when only the collapsed task preview keeps the document ramp", () => {
    const m = measurement();
    m.captionHosts.taskPreviewH1 = { h1: 26, copy: 12 };
    const result = assert(m);
    expect(result.pass).toBe(false);
    expect(result.reason).toContain("collapsed task prompt preview's # heading");
  });

  test("fails when a caption host's headings fall below its own copy", () => {
    const m = measurement();
    m.captionHosts.askNote = { h1: 11, h2: 11, h3: 15, copy: 12 };
    const result = assert(m);
    expect(result.pass).toBe(false);
  });

  test("fails when a caption host's body copy changes size", () => {
    const m = measurement();
    m.captionHosts.taskPrompt = { h1: 15, h2: 15, h3: 15, copy: 16 };
    const result = assert(m);
    expect(result.pass).toBe(false);
    expect(result.reason).toContain("body copy");
  });

  test("fails when the reading surface loses the page-title h1", () => {
    const m = measurement();
    m.reading = { h1: 15, h2: 20, h3: 16, copy: 16 };
    const result = assert(m);
    expect(result.pass).toBe(false);
    expect(result.reason).toContain("page-title");
  });

  test("fails when a measurement resolved no size instead of passing vacuously", () => {
    const m = measurement();
    m.captionHosts.compactBubble = { h1: Number.NaN, h2: 15, h3: 15, copy: 12 };
    const result = assert(m);
    expect(result.pass).toBe(false);
    expect(result.reason).toContain("compactBubble");
  });

  test("fails when the harness returns no measurement", () => {
    expect(assert(undefined).pass).toBe(false);
  });
});

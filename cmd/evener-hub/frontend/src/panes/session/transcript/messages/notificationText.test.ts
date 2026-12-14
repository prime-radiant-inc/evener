// @vitest-environment node
import { expect, test } from "vitest";
import { excerptPreview, excerptText } from "./notificationText";

// A failed gate's diagnostics ride at the head of its shell excerpt, ahead of
// the second excerpt label the producer closes the block with
// (agent/job_notify.go). The preview must keep a bounded head of them beside
// the usual log tail: the tail bound alone would cut exactly the lines the
// failure block exists to surface.
test("a failed shell excerpt previews its failure lines beside the log tail", () => {
  const excerpt =
    "first failure lines:\n" +
    "--- FAIL: TestWidget\n" +
    "    widget_test.go:42: want 3, got 4\n" +
    "excerpt:\n" +
    "HEAD_MARKER_" +
    "h".repeat(2000) +
    "\n" +
    "t".repeat(600) +
    "_TAIL_MARKER";
  const preview = excerptPreview(excerpt, true);
  expect(preview).toContain("first failure lines:");
  expect(preview).toContain("--- FAIL: TestWidget");
  expect(preview).toContain("_TAIL_MARKER");
});

// The failure head is bounded like every other preview field: a block that
// would swamp the row keeps its first lines and an ellipsis, not the rest.
test("the previewed failure head is bounded", () => {
  const excerpt =
    "first failure lines:\n" +
    Array.from({ length: 20 }, (_, i) => `--- FAIL: TestN${i} ${"d".repeat(60)}`).join("\n") +
    "\nexcerpt:\n" +
    "t".repeat(600) +
    "_TAIL_MARKER";
  const preview = excerptPreview(excerpt, true);
  expect(preview).toContain("first failure lines:");
  expect(preview).toContain("TestN0");
  expect(preview).toContain("…");
  expect(preview).not.toContain("TestN19");
  expect(preview).toContain("_TAIL_MARKER");
});

// A notice without failure evidence keeps its existing tail-bounded preview.
test("a shell excerpt without failure lines keeps its tail-bound preview", () => {
  const excerpt = `HEAD_MARKER_${"h".repeat(1000)}\n${"t".repeat(600)}_TAIL_MARKER`;
  const preview = excerptPreview(excerpt, true);
  expect(preview).toContain("_TAIL_MARKER");
  expect(preview).not.toContain("HEAD_MARKER_");
});

// A failure block without its closing excerpt label (a producer change or a
// hand-written frame) falls back to the whole-body tail bound rather than
// inventing a preview shape.
test("an unterminated failure block falls back to the tail bound", () => {
  const excerpt = `first failure lines:\n--- FAIL: TestWidget\n${"t".repeat(600)}_TAIL_MARKER`;
  const preview = excerptPreview(excerpt, true);
  expect(preview).toContain("_TAIL_MARKER");
  expect(preview).not.toContain("first failure lines:");
});

// A failed command's diagnostics can carry ANSI. The failure head must be
// bounded on its VISIBLE text: a raw slice can cut inside an SGR sequence and
// bleed the diagnostic's styling into the log tail, and an incomplete control
// sequence can swallow the tail entirely when the preview is parsed back. The
// head previews as plain text; the log tail keeps its ANSI rendering.
test("a colored failure head bounds on visible text and never cuts an escape", () => {
  const failure = "F".repeat(197) + "\u001B[31;1m" + "F".repeat(100) + "\u001B[0m";
  const excerpt =
    "first failure lines:\n" + failure + "\nexcerpt:\nLOG_LINE_MARKER\n" + "t".repeat(100) + "_TAIL_MARKER";
  const preview = excerptPreview(excerpt, true);
  expect(preview).toContain("first failure lines:");
  expect(preview).toContain("F".repeat(200));
  expect(preview).not.toContain("\u001B");
  const text = excerptText(excerpt, true);
  expect(text).toContain("LOG_LINE_MARKER");
});

import { expect, test, vi } from "vitest";
import { foldWarningParams, RAW_WARNING_FRAME_MAX_CHARS } from "./warningFold";

test("foldWarningParams scans each stored warning string once", () => {
  const scannedLengths: number[] = [];
  const originalExec = RegExp.prototype.exec;
  const spy = vi.spyOn(RegExp.prototype, "exec").mockImplementation(function (this: RegExp, value: string) {
    if (this.source === "\\S") scannedLengths.push(value.length);
    return originalExec.call(this, value);
  });

  let folded: ReturnType<typeof foldWarningParams>;
  try {
    folded = foldWarningParams({ threadId: "thr_t", ref: "ref_t", title: "Title", hint: "Hint", source: "Source" });
  } finally {
    spy.mockRestore();
  }

  expect(folded).toEqual({ text: "", title: "Title", hint: "Hint", source: "Source" });
  expect([...scannedLengths].sort((a, b) => a - b)).toEqual(
    ["Title".length, "Hint".length, "Source".length].sort((a, b) => a - b),
  );
});

const longFieldRows = [
  { label: "long title", field: "title", value: `T${"t".repeat(RAW_WARNING_FRAME_MAX_CHARS)}` },
  {
    label: "long title with leading blanks",
    field: "title",
    value: `${" ".repeat(5)}T${"t".repeat(RAW_WARNING_FRAME_MAX_CHARS)}`,
  },
  { label: "long hint", field: "hint", value: `H${"h".repeat(RAW_WARNING_FRAME_MAX_CHARS)}` },
  {
    label: "long hint with leading blanks",
    field: "hint",
    value: `${" ".repeat(12)}H${"h".repeat(RAW_WARNING_FRAME_MAX_CHARS)}`,
  },
  { label: "long source", field: "source", value: `S${"s".repeat(RAW_WARNING_FRAME_MAX_CHARS)}` },
  {
    label: "long source with leading blanks",
    field: "source",
    value: `${" ".repeat(7)}S${"s".repeat(RAW_WARNING_FRAME_MAX_CHARS)}`,
  },
] as const;

test.each(longFieldRows)(
  "foldWarningParams cuts a $label at the maximum from its first non-blank character",
  ({ field, value }) => {
    const folded = foldWarningParams({ threadId: "thr_t", ref: "ref_t", [field]: value });
    const content = value.slice(value.search(/\S/));
    expect(folded[field]).toBe(content.slice(0, RAW_WARNING_FRAME_MAX_CHARS));
  },
);

test("foldWarningParams cuts a long message text at the maximum from its first non-blank character", () => {
  const message = `${" ".repeat(9)}M${"m".repeat(RAW_WARNING_FRAME_MAX_CHARS)}`;
  const folded = foldWarningParams({ threadId: "thr_t", ref: "ref_t", message });
  const content = message.slice(message.search(/\S/));
  expect(folded.text).toBe(content.slice(0, RAW_WARNING_FRAME_MAX_CHARS));
});

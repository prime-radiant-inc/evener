// @vitest-environment node
import { expect, test } from "vitest";
import { formatDurationMs } from "./displayFormat";
import {
  capitalized,
  clip,
  clipJobID,
  formatByteCount,
  formatToolDuration,
  intentDisposition,
  lineCount,
  parseArgs,
  parseJSONObject,
  str,
  TOOL_BODY_MAX_CHARS,
  tailFold,
  tailSlice,
  trailingBracketFooter,
} from "./toolCallText";

// The surrogate halves in `text` that are not part of a complete pair, so a
// test can name the exact code unit a cut left orphaned.
function loneSurrogateUnits(text: string): number[] {
  const lone: number[] = [];
  for (let i = 0; i < text.length; i += 1) {
    const code = text.charCodeAt(i);
    if (code >= 0xd800 && code <= 0xdbff) {
      const next = text.charCodeAt(i + 1);
      if (next >= 0xdc00 && next <= 0xdfff) i += 1;
      else lone.push(code);
    } else if (code >= 0xdc00 && code <= 0xdfff) {
      lone.push(code);
    }
  }
  return lone;
}

// --- clip ---------------------------------------------------------------

test("clip: text at or under the limit passes through unchanged", () => {
  expect(clip("hello", 10)).toBe("hello");
  expect(clip("hello", 5)).toBe("hello");
});

test("clip: text over the limit is head-truncated with an ellipsis", () => {
  expect(clip("hello world", 5)).toBe("hello…");
});

test("clip: empty string stays empty", () => {
  expect(clip("", 5)).toBe("");
});

test("clip: a cut that would split a UTF-16 surrogate pair drops the pair whole", () => {
  // U+1F600 (😀) is D83D DE00. With the pair's high half as the last code unit
  // the head cut keeps, slicing at 8000 alone would end on D83D.
  const text = `${"a".repeat(TOOL_BODY_MAX_CHARS - 1)}😀`;
  const clipped = clip(text, TOOL_BODY_MAX_CHARS);
  expect(loneSurrogateUnits(clipped)).toEqual([]);
  // tailSlice drops a split pair rather than keep max+1 units, so clip keeps
  // max-1: the last kept unit before the ellipsis is the plain 'a', not D83D.
  const body = clipped.slice(0, -1);
  expect(body).toHaveLength(TOOL_BODY_MAX_CHARS - 1);
  expect(body.charCodeAt(body.length - 1)).toBe(0x61);
});

test("clip: a pair that ends exactly at the cap is kept whole", () => {
  // U+20000 is D840 DC00: a non-BMP CJK character, cut at the same seam.
  const pair = String.fromCodePoint(0x20000);
  const text = `${"a".repeat(TOOL_BODY_MAX_CHARS - 2)}${pair}b`;
  const clipped = clip(text, TOOL_BODY_MAX_CHARS);
  expect(loneSurrogateUnits(clipped)).toEqual([]);
  const body = clipped.slice(0, -1);
  expect(body).toHaveLength(TOOL_BODY_MAX_CHARS);
  expect(body.codePointAt(body.length - 2)).toBe(0x20000);
});

test("clipJobID: same-owner jobs retain their complete distinct suffixes", () => {
  const owner = "02wMz5TxvEMoJEDTDGOTil";
  const first = `job_${owner}_000000000001`;
  const second = `job_${owner}_000000000002`;
  expect(clipJobID("short")).toBe("short");
  expect(clipJobID(first)).toContain("000000000001");
  expect(clipJobID(second)).toContain("000000000002");
  expect(clipJobID(first)).not.toBe(clipJobID(second));
});

// --- tailSlice ------------------------------------------------------------

test("tailSlice: text at or under max passes through unchanged", () => {
  expect(tailSlice("hello", 10)).toBe("hello");
});

test("tailSlice: text over max keeps only the last max chars", () => {
  expect(tailSlice("abcdefghij", 4)).toBe("ghij");
});

test("tailSlice: a cut that would split a UTF-16 surrogate pair advances by one instead", () => {
  // U+1F600 (😀) is the surrogate pair D83D DE00. Keeping the last 1 code
  // unit alone would split it; tailSlice must drop the orphaned low
  // surrogate rather than split the pair.
  const text = "x😀"; // "x" + full emoji
  expect(tailSlice(text, 1)).toBe("");
  expect(tailSlice(text, 2)).toBe("😀");
  // An unpaired low surrogate at the cut has no mate on either side of it, and
  // is still dropped: the kept run never starts with a lone half.
  expect(tailSlice("ab\uDC00cdef", 5)).toBe("cdef");
});

// --- tailFold ---------------------------------------------------------

test("tailFold: text under budget passes through with no elision note", () => {
  expect(tailFold("hello", 10)).toBe("hello");
});

test("tailFold: text over budget gets an honest elision line then the tail slice", () => {
  const text = "a".repeat(20);
  expect(tailFold(text, 5)).toBe(`earlier output not retained — showing the last 5 chars\n${"a".repeat(5)}`);
});

// --- formatToolDuration ---------------------------------------------------

test("formatToolDuration: sub-1000ms rounds and never shows 0ms", () => {
  expect(formatToolDuration(0)).toBe("1ms");
  expect(formatToolDuration(0.4)).toBe("1ms");
  expect(formatToolDuration(499)).toBe("499ms");
  expect(formatToolDuration(999)).toBe("999ms");
});

test("formatToolDuration: 1s-10s shows one decimal, trailing .0 stripped", () => {
  expect(formatToolDuration(1000)).toBe("1s");
  expect(formatToolDuration(1500)).toBe("1.5s");
  expect(formatToolDuration(9999)).toBe("10s");
});

test("formatToolDuration: 10s and above rounds to whole seconds", () => {
  expect(formatToolDuration(10000)).toBe("10s");
  expect(formatToolDuration(65400)).toBe("65s");
});

test("formatToolDuration: shares the one duration rule with formatDurationMs (#1228)", () => {
  // Regression: this helper used to carry a second implementation that
  // rounded the seconds tier from the RAW millisecond value, while
  // displayFormat.ts's formatDurationMs rounds to whole milliseconds first.
  // The two names therefore disagreed about the same fractional input even
  // though both document the same duration rule.
  // Both now resolve through the one duration rule.
  expect(formatToolDuration(999.5)).toBe(formatDurationMs(999.5));
  expect(formatToolDuration(1049.5)).toBe(formatDurationMs(1049.5));
  expect(formatToolDuration(999.5)).toBe("1s");
  expect(formatToolDuration(1049.5)).toBe("1.1s");
});

// --- formatByteCount -------------------------------------------------------

test("formatByteCount: never unit-scales, singular only for exactly 1", () => {
  expect(formatByteCount(0)).toBe("0 bytes");
  expect(formatByteCount(1)).toBe("1 byte");
  expect(formatByteCount(2)).toBe("2 bytes");
  expect(formatByteCount(2_000_000)).toBe("2000000 bytes");
});

// --- lineCount -------------------------------------------------------------

test("lineCount: empty string has zero lines", () => {
  expect(lineCount("")).toBe(0);
});

test("lineCount: a single line with no trailing newline counts as one", () => {
  expect(lineCount("one line")).toBe(1);
});

test("lineCount: a trailing newline is not counted as an extra empty line", () => {
  expect(lineCount("a\nb\nc\n")).toBe(3);
});

test("lineCount: only ONE trailing empty element is dropped, not more", () => {
  expect(lineCount("a\nb\n\n")).toBe(3); // "a", "b", "" - the blank line is real content
});

// --- capitalized -----------------------------------------------------------

test("capitalized: upper-cases only the first letter", () => {
  expect(capitalized("updated its note")).toBe("Updated its note");
});

test("capitalized: an empty string stays empty", () => {
  expect(capitalized("")).toBe("");
});

// --- parseArgs / str -------------------------------------------------------

test("parseArgs: parses a well-formed JSON object", () => {
  expect(parseArgs('{"a":"b","n":1}')).toEqual({ a: "b", n: 1 });
});

test("parseArgs: malformed JSON degrades to an empty object, never throws", () => {
  expect(() => parseArgs("{not json")).not.toThrow();
  expect(parseArgs("{not json")).toEqual({});
});

test("parseArgs: undefined input degrades to an empty object", () => {
  expect(parseArgs(undefined)).toEqual({});
});

test("parseArgs: a valid JSON array or primitive is not an object - degrades to empty", () => {
  expect(parseArgs("[1,2,3]")).toEqual({});
  expect(parseArgs("42")).toEqual({});
  expect(parseArgs("null")).toEqual({});
});

test("str: reads a string field, undefined for a missing or non-string field", () => {
  expect(str({ a: "hello" }, "a")).toBe("hello");
  expect(str({ a: 1 }, "a")).toBeUndefined();
  expect(str({}, "a")).toBeUndefined();
});

test("parseJSONObject: parses well-formed JSON text into an object, mirrors parseArgs' leniency", () => {
  expect(parseJSONObject('{"x":1}')).toEqual({ x: 1 });
  expect(parseJSONObject("not json")).toBeUndefined();
  expect(parseJSONObject(undefined)).toBeUndefined();
  expect(parseJSONObject("[1]")).toBeUndefined();
});

// --- trailingBracketFooter ----------------------------------------------
// Ground truth: several agent-side formatters (formatShellResult,
// formatJobStop, formatDelegateSend, formatJobReadOutput) all end their
// plain-text output in a "[... · ...]" bracketed footer summarizing the
// call's own outcome. This extracts that footer's inner text verbatim
// (the tool already wrote a good human summary; no need to re-derive
// individual fields from it) rather than the whole preceding body.

test("trailingBracketFooter: extracts the inner text of a trailing bracket", () => {
  expect(trailingBracketFooter("some output\n[job job_1 · completed · already_terminal]")).toBe(
    "job job_1 · completed · already_terminal",
  );
});

test("trailingBracketFooter: trailing whitespace after the closing bracket is tolerated", () => {
  expect(trailingBracketFooter("x\n[exit 0]\n\n")).toBe("exit 0");
});

test("trailingBracketFooter: undefined when the text doesn't end in a bracket", () => {
  expect(trailingBracketFooter("plain text, no footer")).toBeUndefined();
});

test("trailingBracketFooter: undefined for an empty string", () => {
  expect(trailingBracketFooter("")).toBeUndefined();
});

// --- intentDisposition -----------------------------------------------------

const NO_CONSUMED_KEYS: ReadonlySet<string> = new Set();

test("intentDisposition: a stated string intent paints, and its key is consumed", () => {
  const { text, leftovers } = intentDisposition(
    { description: "Row words." },
    { intent: "A different reason." },
    NO_CONSUMED_KEYS,
  );
  expect(text).toBe("A different reason.");
  expect(leftovers).toEqual({});
});

test("intentDisposition: a blank string intent paints nowhere and is consumed anyway", () => {
  const { text, leftovers } = intentDisposition({}, { intent: "  " }, NO_CONSUMED_KEYS);
  expect(text).toBeUndefined();
  expect(leftovers).toEqual({});
});

test("intentDisposition: an intent the row already states is consumed, not repeated", () => {
  const { text, leftovers } = intentDisposition(
    { description: "Row words." },
    { intent: " Row words.\n" },
    NO_CONSUMED_KEYS,
  );
  expect(text).toBeUndefined();
  expect(leftovers).toEqual({});
});

test("intentDisposition: a wrong-typed intent is not consumed, so it stays evidence", () => {
  const { text, leftovers } = intentDisposition({}, { intent: 7 }, NO_CONSUMED_KEYS);
  expect(text).toBeUndefined();
  expect(leftovers).toEqual({ intent: 7 });
});

test("intentDisposition: keeps a body's own consumed keys out and other keys in the leftovers", () => {
  const { text, leftovers } = intentDisposition(
    {},
    { note: "Mission.", intent: "Only here.", stray: true },
    new Set(["note"]),
  );
  expect(text).toBe("Only here.");
  expect(leftovers).toEqual({ stray: true });
});

test("intentDisposition: skip names a value a body treats as not provided", () => {
  const { leftovers } = intentDisposition(
    {},
    { reload_skills: null },
    NO_CONSUMED_KEYS,
    (key, value) => key === "reload_skills" && value === null,
  );
  expect(leftovers).toEqual({});
});

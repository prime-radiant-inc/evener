// @vitest-environment node

import { appendChunk, chunkViewBackingForTests } from "@evener/appwire-client/testing/reducerHooks";
import { buildFloodChunks } from "@evener/appwire-client/testing/tokenFlood";
import { expect, test } from "vitest";
import {
  joinedReasoningParagraphs,
  lastMeaningfulThoughtLine,
  segmentReasoningTrace,
  thoughtDurationMs,
} from "./reasoningFormat";

// --- joinedReasoningParagraphs ---------------------------------------------

test.each([
  { name: "undefined summaries", input: undefined, expected: [] },
  { name: "empty summaries", input: [], expected: [] },
  {
    name: "joins each summaryIndex chunks",
    input: [
      ["Hel", "lo "],
      ["wor", "ld"],
    ],
    expected: ["Hello ", "world"],
  },
  { name: "drops empty paragraph", input: [["real content"], [], ["more"]], expected: ["real content", "more"] },
  { name: "drops whitespace-only paragraph", input: [["real"], ["  ", "\n"]], expected: ["real"] },
  { name: "all empty yields empty array", input: [[], ["   "]], expected: [] },
])("joinedReasoningParagraphs: $name", ({ input, expected }) => {
  expect(joinedReasoningParagraphs(input)).toEqual(expected);
});

function foldLiveReasoning(deltas: string[][]): { summaries: string[][] } {
  const summaries = deltas.map((chunks) => {
    let view: string[] | undefined;
    for (const delta of chunks) view = appendChunk(view, delta);
    return view ?? [];
  });
  return { summaries };
}

test("joinedReasoningParagraphs over live chunk views returns the same paragraphs as plain-array joins", () => {
  const deltas = [buildFloodChunks(12, 7), buildFloodChunks(9, 11), buildFloodChunks(1, 13)];
  const { summaries } = foldLiveReasoning(deltas);
  for (const chunks of summaries) {
    expect(chunkViewBackingForTests(chunks)).toBeDefined();
  }
  const expected = summaries.map((chunks) => chunks.join(""));
  expect(joinedReasoningParagraphs(summaries)).toEqual(expected);
});

test("joinedReasoningParagraphs drops empty live-view paragraphs exactly like plain ones", () => {
  const deltas = [buildFloodChunks(5, 3), ["  ", "\n", "\t"]];
  const { summaries } = foldLiveReasoning(deltas);
  const plain = summaries.map((chunks) => [...chunks]);
  expect(joinedReasoningParagraphs(plain)).toEqual(joinedReasoningParagraphs(summaries));
  expect(joinedReasoningParagraphs(summaries)).toHaveLength(1);
});

// --- thoughtDurationMs -------------------------------------------------------

test.each([
  { name: "both undefined", args: [undefined, undefined], expected: undefined },
  { name: "missing end", args: ["2026-01-01T00:00:00.000Z", undefined], expected: undefined },
  { name: "missing start", args: [undefined, "2026-01-01T00:00:00.000Z"], expected: undefined },
  { name: "unparseable start", args: ["not a date", "2026-01-01T00:00:00.000Z"], expected: undefined },
  { name: "elapsed 4.4s", args: ["2026-01-01T00:00:00.000Z", "2026-01-01T00:00:04.400Z"], expected: 4_400 },
  { name: "elapsed 4.6s", args: ["2026-01-01T00:00:00.000Z", "2026-01-01T00:00:04.600Z"], expected: 4_600 },
  { name: "impossible Feb 30", args: ["2026-02-30T00:00:00.000Z", "2026-03-03T00:00:00.000Z"], expected: undefined },
  { name: "impossible month 13", args: ["2026-13-01T00:00:00.000Z", "2026-01-02T00:00:00.000Z"], expected: undefined },
  { name: "valid leap day", args: ["2024-02-29T00:00:00.000Z", "2024-03-01T00:00:00.000Z"], expected: 86_400_000 },
  {
    name: "timezone offset",
    args: ["2026-01-01T00:00:00.000-05:00", "2026-01-01T01:00:00.000-05:00"],
    expected: 3_600_000,
  },
  { name: "fractional seconds", args: ["2026-01-01T00:00:00.12Z", "2026-01-01T00:00:01.123456Z"], expected: 1_003 },
  { name: "sub-second span", args: ["2026-01-01T00:00:00.000Z", "2026-01-01T00:00:00.200Z"], expected: 200 },
  { name: "neither wire nor observed pair", args: [undefined, undefined, undefined, undefined], expected: undefined },
  {
    name: "falls back to observed pair",
    args: [undefined, undefined, "2026-01-01T00:00:00.000Z", "2026-01-01T00:00:04.400Z"],
    expected: 4_400,
  },
  {
    name: "wire pair wins over observed pair",
    args: [
      "2026-01-01T00:00:00.000Z",
      "2026-01-01T00:00:10.000Z",
      "2026-01-01T00:00:00.000Z",
      "2026-01-01T00:00:02.000Z",
    ],
    expected: 10_000,
  },
  { name: "backwards pair", args: ["2026-01-01T00:00:02.000Z", "2026-01-01T00:00:01.000Z"], expected: undefined },
  { name: "exact zero boundary", args: ["2026-01-01T00:00:01.000Z", "2026-01-01T00:00:01.000Z"], expected: 0 },
] as ReadonlyArray<{ name: string; args: Parameters<typeof thoughtDurationMs>; expected: number | undefined }>)(
  "thoughtDurationMs: $name",
  ({ args, expected }) => {
    expect(thoughtDurationMs(...args)).toBe(expected);
  },
);

// --- lastMeaningfulThoughtLine ---------------------------------------------

test.each([
  { name: "blank paragraphs", paragraphs: ["", "  ", "\n\n"], limit: 80, expected: "" },
  { name: "empty array", paragraphs: [], limit: 80, expected: "" },
  {
    name: "final nonblank trimmed",
    paragraphs: ["first line\nsecond line\n  ", "\nthird line"],
    limit: 80,
    expected: "third line",
  },
  { name: "clips over bound", paragraphs: ["first", "a very long final line"], limit: 11, expected: "a very long…" },
  { name: "keeps short line", paragraphs: ["first", "short"], limit: 11, expected: "short" },
  {
    name: "clips without splitting Unicode code points",
    paragraphs: [`a${"🙂".repeat(10)}`],
    limit: 5,
    expected: "a🙂🙂🙂🙂…",
  },
  {
    name: "strips common Markdown decoration",
    paragraphs: ["## plan", "- **ship** `it`"],
    limit: 80,
    expected: "ship it",
  },
  { name: "underscore bold and em", paragraphs: ["__bold__ _em_"], limit: 80, expected: "bold em" },
  { name: "image alt text", paragraphs: ["![diagram](https://x/image_(1).png)"], limit: 80, expected: "diagram" },
  { name: "link label", paragraphs: ["[docs](https://x/path_(1)/docs)"], limit: 80, expected: "docs" },
  { name: "blockquote task list", paragraphs: ["> > - [ ] **task**"], limit: 80, expected: "task" },
  { name: "blockquote heading", paragraphs: ["> ## heading"], limit: 80, expected: "heading" },
  {
    name: "preserves snake_case identifiers",
    paragraphs: ["## heading `code` ordinary_path_name"],
    limit: 80,
    expected: "heading code ordinary_path_name",
  },
  {
    name: "flattens Markdown inside image alt text",
    paragraphs: ["![**diagram**](https://x)"],
    limit: 80,
    expected: "diagram",
  },
])("lastMeaningfulThoughtLine: $name", ({ paragraphs, limit, expected }) => {
  expect(lastMeaningfulThoughtLine(paragraphs, limit)).toBe(expected);
});

// --- segmentReasoningTrace ---------------------------------------------------

test.each([
  { name: "no paragraphs", input: [], expected: [] },
  { name: "whitespace-only source", input: ["   ", "\n\n", "  "], expected: [] },
  {
    name: "single plain paragraph",
    input: ["just one plain thought, no structure"],
    expected: ["just one plain thought, no structure"],
  },
  {
    name: "multiple plain paragraphs stay joined",
    input: ["first thought", "second thought", "third thought"],
    expected: ["first thought\n\nsecond thought\n\nthird thought"],
  },
  {
    name: "heading at start creates no empty preamble",
    input: ["## Plan\n\nfigure it out"],
    expected: ["## Plan\n\nfigure it out"],
  },
  {
    name: "text before first heading leads its own section",
    input: ["intro text", "## Plan\n\nfigure it out"],
    expected: ["intro text", "## Plan\n\nfigure it out"],
  },
  {
    name: "multiple headings split sections",
    input: ["## Survey\n\n- check a\n- check b", "## Decide\n\nship it", "## Verify\n\nrun the tests"],
    expected: ["## Survey\n\n- check a\n- check b", "## Decide\n\nship it", "## Verify\n\nrun the tests"],
  },
  {
    name: "heading wins over paragraph breaks",
    input: ["intro", "middle", "## Plan\n\nfinish it"],
    expected: ["intro\n\nmiddle", "## Plan\n\nfinish it"],
  },
  {
    name: "indented code block keeps leading whitespace",
    input: ["    indented\n    code block", "## Heading\n\ntext"],
    expected: ["    indented\n    code block", "## Heading\n\ntext"],
  },
  {
    name: "reconstructed section preserves source markdown",
    input: ["setup notes", "## Steps\n\n1. one\n2. two\n\nsome **bold** trailing prose"],
    expected: ["setup notes", "## Steps\n\n1. one\n2. two\n\nsome **bold** trailing prose"],
  },
])("segmentReasoningTrace: $name", ({ input, expected }) => {
  expect(segmentReasoningTrace(input)).toEqual(expected);
});

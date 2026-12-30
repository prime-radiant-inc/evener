// @vitest-environment node

import { expect, test } from "vitest";
import {
  buildComposerInput,
  buildDehydratedComposerInput,
  buildDehydratedInput,
  buildInput,
  CLIENT_ATTACHMENT_METADATA_KEYS,
  type ComposerMention,
  estimatedInputAttachmentBytes,
  formatQuoteBlock,
  inputHasFileItems,
  mergeDraftText,
  reconcileComposerMentions,
  stripClientAttachmentMetadata,
} from "./composerInput";
import type { InputItem } from "./types.gen";

// Skill names reach buildInput from drafts, recovery records and queue
// projections. Any of those can carry a stray space, an empty string or a
// repeat, and the wire must never receive an empty or duplicated skill item:
// the backend rejects an empty canonical name, and a repeat renders duplicate
// markers and sends the same selection twice.
test("buildInput trims, drops empty names and dedupes skill selections preserving order", () => {
  const input = buildInput("hello", undefined, [" pkg:probe ", "", "pkg:probe", "pkg:other", "pkg:other"]);

  expect(input.filter((item) => item.type === "skill")).toEqual([
    { type: "skill", name: "pkg:probe" },
    { type: "skill", name: "pkg:other" },
  ]);
});

test("buildInput emits no skill items when every name is empty", () => {
  const input = buildInput("hello", undefined, ["", "   "]);

  expect(input.filter((item) => item.type === "skill")).toEqual([]);
});

test("buildInput keeps same-spelling skills and commands distinct and dedupes each kind", () => {
  expect(buildInput("DATA_318", undefined, ["probe"], [" probe ", "", "probe", "pkg:probe"])).toEqual([
    { type: "text", text: "DATA_318" },
    { type: "skill", name: "probe" },
    { type: "command", name: "probe" },
    { type: "command", name: "pkg:probe" },
  ]);
});

test("wire editing locations follow attachment translation without activating prose", () => {
  const text = "😀 [image 1] /same /same /same";
  const mentions = [
    { kind: "command" as const, name: "same", offset: text.indexOf("/same") },
    { kind: "skill" as const, name: "same", offset: text.indexOf("/same") + 6 },
  ];
  const input = buildComposerInput(
    text,
    [{ marker: 1, mediaType: "image/png", data: "AQID", name: "one.png" }],
    ["same"],
    ["same"],
    mentions,
  );
  expect(input[0]).toEqual({
    type: "text",
    text: "😀 (attached image 1: one.png) /same /same /same",
    mentions: [
      { kind: "command", name: "same", offset: 31 },
      { kind: "skill", name: "same", offset: 37 },
    ],
  });
  expect(input.filter((item) => item.type === "command")).toEqual([{ type: "command", name: "same" }]);
  expect(input.filter((item) => item.type === "skill")).toEqual([{ type: "skill", name: "same" }]);
  expect(mentions[0]?.offset).toBe(text.indexOf("/same"));
});

test("mergeDraftText appends after exactly one blank line, or replaces a blank draft", () => {
  expect(mergeDraftText("", "queued text")).toBe("queued text");
  expect(mergeDraftText("  \n", "queued text")).toBe("queued text");
  expect(mergeDraftText("my draft  \n\n", "queued text")).toBe("my draft\n\nqueued text");
  expect(mergeDraftText("my draft", "  spaced")).toBe("my draft\n\n  spaced");
});

test("mergeDraftText can put the addition in front with no separator", () => {
  expect(mergeDraftText("rest", "> quote\n\n", "prefix")).toBe("> quote\n\nrest");
});

test("formatQuoteBlock turns a single line into one '> ' line plus a trailing blank line", () => {
  expect(formatQuoteBlock("hello world")).toBe("> hello world\n\n");
});

test("formatQuoteBlock gives each line of a multi-line selection its own '> ' prefix", () => {
  expect(formatQuoteBlock("first line\nsecond line\nthird line")).toBe("> first line\n> second line\n> third line\n\n");
});

test("formatQuoteBlock trims leading/trailing whitespace-only lines before quoting", () => {
  expect(formatQuoteBlock("\n\n  middle  \n\n")).toBe("> middle\n\n");
});

test("formatQuoteBlock normalizes CRLF line endings to a single '> ' prefix per line", () => {
  expect(formatQuoteBlock("a\r\nb")).toBe("> a\n> b\n\n");
});

test("formatQuoteBlock preserves a blank line in the middle of the selection as an empty '>' line", () => {
  expect(formatQuoteBlock("first\n\nsecond")).toBe("> first\n> \n> second\n\n");
});

test("formatQuoteBlock formats an empty or whitespace-only selection to an empty string", () => {
  expect(formatQuoteBlock("")).toBe("");
  expect(formatQuoteBlock("   \n  ")).toBe("");
});

test("deselects a full selected label extended into a larger slash token", () => {
  const before = "😀 /skill";
  const mention = { kind: "skill" as const, name: "skill", offset: before.indexOf("/skill") };
  expect(reconcileComposerMentions(before, "😀 /skillExtra", [mention])).toEqual([]);
});

test("preserves existing identities when a slash command prefixes the whole draft", () => {
  const before = "/alpha /build kept";
  const mentions = [
    { kind: "skill" as const, name: "alpha", offset: 0 },
    { kind: "command" as const, name: "build", offset: 7 },
  ];
  expect(reconcileComposerMentions(before, `/review ${before}`, mentions)).toEqual([
    { kind: "skill", name: "alpha", offset: 8 },
    { kind: "command", name: "build", offset: 15 },
  ]);
  expect(reconcileComposerMentions(before, `/review ${before}`, [])).toEqual([]);
});

test("an exact splice maps a mention around an ambiguous identical prepend", () => {
  const mention = { kind: "skill" as const, name: "alpha", offset: 0 };
  expect(
    reconcileComposerMentions("/alpha", "/review /alpha", [mention], { start: 0, end: 0, insertedLength: 8 }),
  ).toEqual([{ ...mention, offset: 8 }]);
});

test("an exact splice drops a mention whose label is edited in place", () => {
  const mention = { kind: "skill" as const, name: "alpha", offset: 0 };
  expect(reconcileComposerMentions("/alpha", "/betalpha", [mention], { start: 1, end: 1, insertedLength: 3 })).toEqual(
    [],
  );
});

test("prefers an exact append over an ambiguous whole-draft suffix", () => {
  const before = "/alpha";
  const mention = { kind: "skill" as const, name: "alpha", offset: 0 };
  expect(reconcileComposerMentions(before, `${before} ${before}`, [mention])).toEqual([mention]);
  expect(reconcileComposerMentions(before, `${before} /build`, [mention])).toEqual([mention]);
});

test("whole-draft prepend recognition keeps changed labels and joined tokens unselected", () => {
  const mention = { kind: "skill" as const, name: "alpha", offset: 0 };
  expect(reconcileComposerMentions("/alpha", "/review /alphas", [mention])).toEqual([]);
  expect(reconcileComposerMentions("/alpha", "review/alpha", [mention])).toEqual([]);
  expect(reconcileComposerMentions("/alpha", "/pkg:alpha", [mention])).toEqual([]);
});

test("deselects a selected label when a prefix is inserted inside its reference", () => {
  expect(reconcileComposerMentions("/skill", "/pkg:skill", [{ kind: "skill", name: "skill", offset: 0 }])).toEqual([]);
});

test("reconciles selected references with browser token, punctuation, namespace, and UTF-16 boundaries", () => {
  const mention = { kind: "skill" as const, name: "skill", offset: 0 };
  expect(reconcileComposerMentions("/skill", "x/skill", [mention])).toEqual([]);
  expect(reconcileComposerMentions("/skill", "/skill.", [mention])).toEqual([mention]);
  expect(reconcileComposerMentions("/skill.", "/skill. unrelated", [mention])).toEqual([mention]);
  expect(reconcileComposerMentions("/plugin", "/plugin:hidden", [{ ...mention, name: "plugin" }])).toEqual([]);

  const before = "😀 /skill.";
  const nonBMPMention = { ...mention, offset: before.indexOf("/skill") };
  expect(reconcileComposerMentions(before, "🐈 😀 /skill.", [nonBMPMention])).toEqual([
    { ...nonBMPMention, offset: "🐈 😀 ".length },
  ]);
});

test("preserves complete repeated labels at shifted nonBMP UTF-16 offsets", () => {
  const before = "😀 /skill /skill";
  const mentions = [
    { kind: "skill" as const, name: "skill", offset: before.indexOf("/skill") },
    { kind: "skill" as const, name: "skill", offset: before.indexOf("/skill", before.indexOf("/skill") + 1) },
  ];
  const prefix = "🐈 ";
  expect(reconcileComposerMentions(before, `${prefix}${before}`, mentions)).toEqual(
    mentions.map((mention) => ({ ...mention, offset: mention.offset + prefix.length })),
  );
  expect(reconcileComposerMentions(before, "😀 /skillExtra /skill", mentions)).toEqual([
    { kind: "skill", name: "skill", offset: "😀 /skillExtra ".length },
  ]);
});

test("reconcile shifts and drops file mentions by the whole-mention rule", () => {
  const mention = { kind: "file" as const, name: "@docs/a.md", offset: 0 };
  expect(reconcileComposerMentions("@docs/a.md", "pre @docs/a.md", [mention])).toEqual([{ ...mention, offset: 4 }]);
  expect(reconcileComposerMentions("@docs/a.md", "@docs/a.md!", [mention])).toEqual([mention]);
  expect(reconcileComposerMentions("@docs/a.md", "x@docs/a.md", [mention])).toEqual([]);
  expect(reconcileComposerMentions("@docs/a.md", "@docs/a.md", [])).toEqual([]);
});

test("input assembly never carries file mentions to the wire", () => {
  const text = "see @docs/a.md /same";
  const mentions: ComposerMention[] = [
    { kind: "file", name: "@docs/a.md", offset: 4 },
    { kind: "skill", name: "same", offset: 15 },
  ];
  const input = buildComposerInput(text, [], ["same"], [], mentions);
  expect(input[0]?.mentions).toEqual([{ kind: "skill", name: "same", offset: 15 }]);
  expect(input[0]?.text).toBe(text);
});

test("dehydrated queue and recovery assembly drops file mentions too", () => {
  // The queue mutation and recovery records ride buildDehydratedComposerInput;
  // the same choke point must keep editing-only file identity out of them.
  const mentions: ComposerMention[] = [
    { kind: "command", name: "review", offset: 0 },
    { kind: "file", name: "@cmd/main.go", offset: 8 },
  ];
  const input = buildDehydratedComposerInput("/review @cmd/main.go", [], [], ["review"], mentions);
  const textItem = input.find((item) => item.type === "text");
  expect(textItem?.mentions).toEqual([{ kind: "command", name: "review", offset: 0 }]);
  expect(textItem?.text).toBe("/review @cmd/main.go");
});

test("a file-only draft and its plain-text recovery assemble identical input items", () => {
  // An unchanged resend must replay the same mutation identity, and the
  // outbox judges that by comparing assembled input. Emitting `mentions: []`
  // for a draft whose every mention is a file would make the file-only send
  // differ from its own plain-text recovery, minting a fresh identity and
  // letting a delivered message through twice.
  const fileOnly = buildDehydratedComposerInput("see @docs/a.md", [], undefined, undefined, [
    { kind: "file", name: "@docs/a.md", offset: 4 },
  ]);
  const plain = buildDehydratedComposerInput("see @docs/a.md", [], undefined, undefined, undefined);
  expect(fileOnly).toEqual(plain);
  expect("mentions" in (fileOnly[0] ?? {})).toBe(false);
});

// --- unified attachment input builders -------------------------------------
// Every attachment item carries its editing marker in `metadata.marker`; a
// dehydrated item omits the bytes and carries the client-only identity keys
// in metadata until the wire hydration boundary strips them.

test("buildInput emits images and files with their marker metadata", () => {
  const input = buildInput("see", [
    { marker: 1, kind: "image", mediaType: "image/png", data: "AQID", name: "one.png" },
    { marker: 2, kind: "file", mediaType: "text/csv", data: "YSxi", name: "old.csv" },
  ]);

  expect(input).toEqual([
    { type: "text", text: "see" },
    { type: "image", mediaType: "image/png", data: "AQID", name: "one.png", metadata: { marker: "1" } },
    { type: "file", mediaType: "text/csv", data: "YSxi", name: "old.csv", metadata: { marker: "2" } },
  ]);
});

test("buildInput trims a file name and falls back to 'file' when it is blank", () => {
  const input = buildInput("", [
    { marker: 1, kind: "file", mediaType: "text/csv", data: "AQID", name: "  old.csv  " },
    { marker: 2, kind: "file", mediaType: "application/octet-stream", data: "", name: "   " },
  ]);

  expect(input.map((item) => item.name)).toEqual(["old.csv", "file"]);
  expect(input.map((item) => item.type)).toEqual(["file", "file"]);
});

test("buildInput treats an omitted kind as an image and defaults nothing else", () => {
  const input = buildInput("", [{ marker: 3, mediaType: "image/png", data: "AQID" }]);

  expect(input).toEqual([{ type: "image", mediaType: "image/png", data: "AQID", metadata: { marker: "3" } }]);
});

test("buildComposerInput translates both marker kinds before building the wire input", () => {
  const input = buildComposerInput("[file 1] and [image 2]", [
    { marker: 1, kind: "file", mediaType: "text/csv", data: "AQID", name: "old.csv" },
    { marker: 2, kind: "image", mediaType: "image/png", data: "AQID", name: "chart.png" },
  ]);

  expect(input[0]).toEqual({ type: "text", text: "(attached file 1: old.csv) and (attached image 2: chart.png)" });
  expect(input.filter((item) => item.type === "file")).toEqual([
    { type: "file", mediaType: "text/csv", data: "AQID", name: "old.csv", metadata: { marker: "1" } },
  ]);
  expect(input.filter((item) => item.type === "image")).toEqual([
    { type: "image", mediaType: "image/png", data: "AQID", name: "chart.png", metadata: { marker: "2" } },
  ]);
});

test("buildDehydratedInput omits data and writes the client identity into metadata", () => {
  const input = buildDehydratedInput("[image 1]", [
    {
      marker: 1,
      kind: "image",
      mediaType: "image/png",
      data: "AQID",
      name: "one.png",
      size: 3,
      contentSha: "abc",
      attachmentRefId: "ref-1",
    },
    { marker: 2, kind: "file", mediaType: "text/csv", data: "YSxi", name: "old.csv", size: 3 },
  ]);

  expect(input).toEqual([
    { type: "text", text: "[image 1]" },
    {
      type: "image",
      mediaType: "image/png",
      name: "one.png",
      metadata: { marker: "1", attachmentRefId: "ref-1", contentSha: "abc", size: "3" },
    },
    { type: "file", mediaType: "text/csv", name: "old.csv", metadata: { marker: "2", size: "3" } },
  ]);
  for (const item of input) expect("data" in item).toBe(false);
});

test("buildDehydratedInput carries projected path and sha only on file attachments", () => {
  const sha = "492d5ea496056f1a6a6592241032fab764c321596317930b4fa0e1e8bc3b7470";
  const input = buildDehydratedInput("", [
    { marker: 1, kind: "image", mediaType: "image/png", name: "shot.png", path: "/scratch/shot.png", sha },
    { marker: 2, kind: "file", mediaType: "text/csv", name: "data.csv", path: "/scratch/data.csv", sha },
  ]);

  expect(input).toEqual([
    { type: "image", mediaType: "image/png", name: "shot.png", metadata: { marker: "1" } },
    {
      type: "file",
      mediaType: "text/csv",
      name: "data.csv",
      path: "/scratch/data.csv",
      metadata: { marker: "2", sha },
    },
  ]);
});

test("buildDehydratedComposerInput translates markers and still omits bytes", () => {
  const input = buildDehydratedComposerInput("[file 1]", [
    { marker: 1, kind: "file", mediaType: "text/csv", data: "AQID", name: "old.csv", size: 3 },
  ]);

  expect(input).toEqual([
    { type: "text", text: "(attached file 1: old.csv)" },
    { type: "file", mediaType: "text/csv", name: "old.csv", metadata: { marker: "1", size: "3" } },
  ]);
});

test("CLIENT_ATTACHMENT_METADATA_KEYS names the three client-only keys", () => {
  expect([...CLIENT_ATTACHMENT_METADATA_KEYS]).toEqual(["attachmentRefId", "contentSha", "size"]);
});

test("stripClientAttachmentMetadata removes client-only keys, preserves marker, and drops empty metadata", () => {
  const input: InputItem[] = [
    { type: "text", text: "hi" },
    {
      type: "image",
      mediaType: "image/png",
      data: "AQID",
      metadata: { marker: "1", attachmentRefId: "r", contentSha: "c", size: "3" },
    },
    { type: "file", mediaType: "text/csv", data: "", name: "x", metadata: { marker: "2" } },
    {
      type: "file",
      mediaType: "text/plain",
      data: "",
      name: "z",
      path: "/scratch/uploads/z",
      metadata: { marker: "3", sha: "deadbeef" },
    },
    { type: "file", name: "w", path: "/scratch/uploads/w" },
    { type: "file", name: "y" },
    { type: "image", metadata: { attachmentRefId: "r2" } },
  ];

  expect(stripClientAttachmentMetadata(input)).toEqual([
    { type: "text", text: "hi" },
    { type: "image", mediaType: "image/png", data: "AQID", metadata: { marker: "1" } },
    { type: "file", mediaType: "text/csv", data: "", name: "x", metadata: { marker: "2" } },
    { type: "file", mediaType: "text/plain", data: "", name: "z", metadata: { marker: "3" } },
    { type: "file", name: "w" },
    { type: "file", name: "y" },
    { type: "image" },
  ]);
  // The caller's own record is not mutated.
  expect(input[1]?.metadata).toEqual({ marker: "1", attachmentRefId: "r", contentSha: "c", size: "3" });
});

test("inputHasFileItems reports whether the input carries a file item", () => {
  expect(inputHasFileItems(undefined)).toBe(false);
  expect(inputHasFileItems([{ type: "image", mediaType: "image/png", data: "AQID" }])).toBe(false);
  expect(
    inputHasFileItems([
      { type: "text", text: "hi" },
      { type: "file", name: "x" },
    ]),
  ).toBe(true);
});

test("estimatedInputAttachmentBytes counts attachment bytes, preferring metadata size", () => {
  expect(estimatedInputAttachmentBytes(undefined)).toBe(0);
  expect(
    estimatedInputAttachmentBytes([
      { type: "text", text: "not counted" },
      { type: "image", mediaType: "image/png", data: "AQID" },
      { type: "file", mediaType: "text/csv", data: "YQ==" },
    ]),
  ).toBe(4);
  expect(
    estimatedInputAttachmentBytes([
      { type: "file", mediaType: "text/csv", metadata: { marker: "1", size: "1048576" } },
      { type: "image", mediaType: "image/png", metadata: { marker: "2", size: "not a number" } },
    ]),
  ).toBe(1048576);
});

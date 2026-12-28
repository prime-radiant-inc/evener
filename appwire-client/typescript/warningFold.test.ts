import { expect, test, vi } from "vitest";
import { isHighSurrogate } from "./surrogates";
import { foldWarningParams, RAW_WARNING_FRAME_MAX_CHARS } from "./warningFold";
import { WarningCodeContextBudget } from "./warnings";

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

// Spies on JSON.stringify and records the length of every string it was
// asked to serialize - the pattern several oversized-frame tests below use
// to prove the PRUNE bounds its input before JSON.stringify ever walks it,
// not just the final output. Call `restore()` (in a `finally`) once done.
function recordStringifyOutputLengths(): { lengths: number[]; restore: () => void } {
  const originalStringify = JSON.stringify;
  const lengths: number[] = [];
  const spy = vi.spyOn(JSON, "stringify").mockImplementation((...args: Parameters<typeof JSON.stringify>) => {
    const result = originalStringify(...args);
    if (typeof result === "string") lengths.push(result.length);
    return result;
  });
  return { lengths, restore: () => spy.mockRestore() };
}

test("the warning fold carries the wire code onto the item", () => {
  const params = {
    threadId: "thr_t",
    ref: "ref_t",
    message: "Output allocation reduced for inst/model: requested=100 admitted=50",
    code: WarningCodeContextBudget,
  };
  const folded = foldWarningParams(params);

  expect({ type: "warning", warning: { code: folded.code } }).toMatchObject({
    type: "warning",
    warning: { code: WarningCodeContextBudget },
  });
});

test("a blank wire code folds to absent, like every other blank warning field", () => {
  const params = { threadId: "thr_t", ref: "ref_t", message: "rate limit approaching", code: "   " };
  const folded = foldWarningParams(params);

  expect(folded.code).toBeUndefined();
});

test("a runtime non-string title/hint/source folds to undefined, never a value ItemModel.warning claims is a string", () => {
  const params = {
    threadId: "thr_t",
    ref: "ref_t",
    message: "rate limit approaching",
    // A malformed frame from a producer that doesn't honor the wire's
    // declared string type — the fold must not carry these through
    // verbatim, since ItemModel.warning.title/hint/source are read as
    // strings by every consumer (WarningItem.tsx renders them as React
    // children).
    source: { nested: "object" } as unknown as string,
    title: { nested: "object" } as unknown as string,
    hint: 42 as unknown as string,
  };
  const folded = foldWarningParams(params);

  expect(folded.source).toBeUndefined();
  expect(folded.title).toBeUndefined();
  expect(folded.hint).toBeUndefined();
});

// The string-or-absent contract means "absent" too, not just "not a
// string": a whitespace-only value is not real content (hasWarningText's
// own reading, which every consumer must apply), so storing it verbatim
// leaves a future reader one missed hasWarningText call away from
// rendering blank content. Normalize at the fold instead.
test("a whitespace-only title/hint/source folds to undefined at the source, not just at each consumer", () => {
  const params = {
    threadId: "thr_t",
    ref: "ref_t",
    message: "rate limit approaching",
    source: "   ",
    title: "   ",
    hint: "\n\t",
  };
  const folded = foldWarningParams(params);

  expect(folded.source).toBeUndefined();
  expect(folded.title).toBeUndefined();
  expect(folded.hint).toBeUndefined();
});

test("a cancel-shaped warning (cause present) still lands, ignoring cause", () => {
  // EventError's user-cancel branch sends the same inline shape as
  // EventWarning plus `cause` (internal/appprojector/appwire_projection.go:
  // 520-535). cause has no model consumer — assert only that the fold's
  // result lands with its meta; do not invent a field to carry it.
  const params = {
    threadId: "thr_t",
    ref: "ref_t",
    message: "context canceled",
    source: "user",
    title: "Cancelled",
    hint: "",
    cause: { kind: "provider", provider: "anthropic" },
  };
  const folded = foldWarningParams(params);

  const result = {
    type: "warning",
    text: folded.text,
    warning: { source: folded.source, title: folded.title, hint: folded.hint },
  };
  expect(result).toMatchObject({
    type: "warning",
    text: "context canceled",
    // An empty-string hint is blank, not absent-but-still-a-string — the
    // fold normalizes it to undefined (foldWarningParams), the same
    // string-or-absent reading every consumer already applies via
    // hasWarningText.
    warning: { source: "user", title: "Cancelled", hint: undefined },
  });
});

test("warning with object-form `warning.message` and no top-level message renders that nested message", () => {
  const params = { threadId: "thr_t", ref: "ref_t", warning: { message: "nested warning text" } };
  const folded = foldWarningParams(params);

  expect(folded.text).toBe("nested warning text");
});

test("warning with bare-string `warning` and no top-level message renders that string", () => {
  const params = { threadId: "thr_t", ref: "ref_t", warning: "provider hiccup" };
  const folded = foldWarningParams(params);

  expect(folded.text).toBe("provider hiccup");
});

// A warning frame that carries no message anywhere renders the frame itself,
// not a blank row — the same contract appwire/warning.go's EffectiveMessage/
// DecodeWarningParams enforces server-side ("no message anywhere renders the
// frame itself, not a bare title"): a malformed or message-less warning must
// stay visible, or a producer's typo
// vanishes silently instead of surfacing as the diagnosis it is. Bounded
// because the frame's shape is unknown on the wire and can carry anything.
test.each([
  ["blank string warning", ""],
  ["object warning with no message field", { source: "x" }],
  ["object warning with non-string message", { message: 42 }],
  ["number warning", 42],
])("warning with no message anywhere (%s) renders the frame itself, bounded", (_case, warning) => {
  const params = { threadId: "thr_t", ref: "ref_t", warning };
  const folded = foldWarningParams(params);

  expect(folded.text).toBe(JSON.stringify(params));
});

// A raw-frame fallback that is itself oversized must not paste an unbounded
// blob into the fold's result text: this is package-level code feeding both
// hosts, and neither host's own display bound can be assumed to run before
// something else reads that text (a test, a notification log). `warning: 42`
// is message-less (warningMessage returns "" for a non-string, non-object
// warning field), so this actually reaches rawWarningFrame — a plain string
// `warning` IS a usable message and would short-circuit before the fallback
// ever runs, making the bound assertion trivially true either way.
test("an oversized warning frame's fallback text stays bounded", () => {
  const params = { threadId: "thr_t", ref: "ref_t", warning: 42, extra: "x".repeat(10_000) };
  const folded = foldWarningParams(params);

  expect(folded.text.length).toBeLessThan(JSON.stringify(params).length);
  expect(folded.text.length).toBeGreaterThan(0);
});

// rawWarningFrame's bound must truncate by code point, not by UTF-16 unit: a
// plain String#slice can cut a surrogate pair (an emoji, a codepoint outside
// the BMP - two UTF-16 units) exactly in half, leaving a lone, unpaired
// surrogate at the tail. warning: 42 keeps warningMessage from short-
// circuiting on a usable message, so text falls all the way to
// rawWarningFrame(params) - the JSON.stringify of the whole frame, `extra`
// included.
test("an oversized warning frame's fallback text never splits a surrogate pair at the truncation boundary", () => {
  const EMOJI = "😀"; // U+1F600: one surrogate pair, two UTF-16 code units.
  const marker = '"extra":"';
  const withoutContent = JSON.stringify({ threadId: "thr_t", ref: "ref_t", warning: 42, extra: "" });
  const contentStart = withoutContent.indexOf(marker) + marker.length;
  // Pad so the emoji's high surrogate lands exactly at index 2000 (0-indexed
  // 1999) of the stringified frame - the byte a naive slice(0, 2000) keeps,
  // cutting the low surrogate that follows.
  const padLen = RAW_WARNING_FRAME_MAX_CHARS - 1 - contentStart;
  const params = { threadId: "thr_t", ref: "ref_t", warning: 42, extra: "a".repeat(padLen) + EMOJI };
  const folded = foldWarningParams(params);

  expect(folded.text.length).toBeGreaterThan(0);
  // Bounded by CODE POINTS, not UTF-16 units: keeping the boundary emoji
  // whole can run one code point's worth of extra UTF-16 units past
  // RAW_WARNING_FRAME_MAX_CHARS, which is exactly what must happen instead of splitting it.
  expect(Array.from(folded.text).length).toBeLessThanOrEqual(RAW_WARNING_FRAME_MAX_CHARS);
  const lastUnit = folded.text.charCodeAt(folded.text.length - 1);
  expect(isHighSurrogate(lastUnit)).toBe(false);
});

// prunedForStringify truncates a field's own string value with its own
// UTF-16 slice, one level in from the outer frame's boundedCodePoints - a
// surrogate pair straddling THAT boundary can be split the same way the
// test above closes for the outer frame. The outer frame bound is the SAME
// 2000-code-point cap, so anything the field-level slice mangles near ITS
// own boundary always sits past the frame's own cutoff and would otherwise
// be silently dropped rather than observed - spying on JSON.stringify's
// argument inspects the pruned object BEFORE the outer bound ever runs.
test("prunedForStringify's own field truncation never splits a surrogate pair either", () => {
  const EMOJI = "😀"; // U+1F600: one surrogate pair, two UTF-16 code units.
  // 1999 'a' code points + one emoji code point = exactly 2000 code points -
  // within the field cap, so a code-point-safe truncation must leave this
  // value untouched. A naive UTF-16 slice(0, 2000) instead cuts at UTF-16
  // index 2000 (extraValue.length is 2001, one past the emoji's high
  // surrogate), splitting the pair.
  const extraValue = "a".repeat(RAW_WARNING_FRAME_MAX_CHARS - 1) + EMOJI;
  const params = { threadId: "thr_t", ref: "ref_t", warning: 42, extra: extraValue };

  const originalStringify = JSON.stringify;
  let prunedArg: { extra?: unknown } | undefined;
  const spy = vi.spyOn(JSON, "stringify").mockImplementation((...args: Parameters<typeof JSON.stringify>) => {
    if (prunedArg === undefined) prunedArg = args[0] as { extra?: unknown };
    return originalStringify(...args);
  });
  try {
    foldWarningParams(params);
  } finally {
    spy.mockRestore();
  }

  expect(prunedArg?.extra).toBe(extraValue);
});

// rawWarningFrame must bound its input
// BEFORE expanding to code points, not after — Array.from(JSON.stringify
// (params)) on the whole frame is an O(frame-size) temporary allocation, and
// the transport allows frames up to 128 MiB. Spies on Array.from to prove
// every string it actually expands is already bounded well under the huge
// frame, never the full JSON blob.
test("an oversized warning frame's fallback bounds its input before Array.from, not after", () => {
  const HUGE = 500_000;
  const params = { threadId: "thr_t", ref: "ref_t", warning: 42, extra: "x".repeat(HUGE) };
  const originalArrayFrom = Array.from;
  const stringArgLengths: number[] = [];
  const spy = vi.spyOn(Array, "from").mockImplementation((...args: unknown[]) => {
    const [input] = args;
    if (typeof input === "string") stringArgLengths.push(input.length);
    // biome-ignore lint/suspicious/noExplicitAny: passes through to the real Array.from, whatever its overload.
    return (originalArrayFrom as (...a: any[]) => unknown[])(...args);
  });

  let folded: ReturnType<typeof foldWarningParams>;
  try {
    folded = foldWarningParams(params);
  } finally {
    spy.mockRestore();
  }

  expect(Array.from(folded.text).length).toBeLessThanOrEqual(RAW_WARNING_FRAME_MAX_CHARS);
  expect(stringArgLengths.length).toBeGreaterThan(0);
  for (const len of stringArgLengths) {
    // Nowhere near the ~500,000-char frame: bounded well before expansion.
    expect(len).toBeLessThan(RAW_WARNING_FRAME_MAX_CHARS * 4);
  }
});

// rawWarningFrame's own JSON.stringify(params) call walks the whole object
// graph before this file gets a chance to slice anything — a transport-sized
// (up to 128 MiB) malformed warning can still make that ONE call allocate
// proportional to the whole frame even though the code-point bound above
// only ever touches its output. The frame must be pruned (strings truncated,
// arrays capped, depth capped) before it reaches JSON.stringify at all.
test("an oversized warning frame's fallback bounds the frame before JSON.stringify walks it, not just its output", () => {
  const { lengths: outputLengths, restore } = recordStringifyOutputLengths();

  const HUGE = 5_000_000; // a 5 MB single string field
  const params = {
    threadId: "thr_t",
    ref: "ref_t",
    warning: 42,
    extra: "z".repeat(HUGE),
  };
  let folded: ReturnType<typeof foldWarningParams>;
  try {
    folded = foldWarningParams(params);
  } finally {
    restore();
  }

  expect(folded.text.length).toBeGreaterThan(0);
  expect(outputLengths.length).toBeGreaterThan(0);
  for (const len of outputLengths) {
    // Nowhere near the 5 MB field: JSON.stringify itself never walks more
    // than the pruned (small-string, capped-array, depth-capped) frame.
    expect(len).toBeLessThan(10_000);
  }
});

test("an oversized warning frame's fallback prunes deep nesting before JSON.stringify walks it", () => {
  // A deeply nested structure well past the prune's depth cap — without
  // pruning, JSON.stringify still walks every level.
  let deep: unknown = "leaf";
  for (let i = 0; i < 50; i++) deep = { nested: deep };

  const params = { threadId: "thr_t", ref: "ref_t", warning: 42, extra: deep };
  const folded = foldWarningParams(params);

  expect(folded.text.length).toBeGreaterThan(0);
  // The pruned representation replaces anything past the depth cap with a
  // short placeholder, so "leaf" never survives 50 levels of nesting into
  // the bounded output.
  expect(folded.text).not.toContain("leaf");
});

// The per-array/per-string/per-depth caps alone leave a gap: many small
// object keys (each individually tiny, each within the array/string/depth
// bounds) can still sum to a huge object for JSON.stringify to walk. The
// prune needs a total node budget too, not just per-level caps.
test("an oversized warning frame's fallback bounds a many-key object, not just deep nesting or long strings", () => {
  const manyKeys: Record<string, string> = {};
  for (let i = 0; i < 100_000; i++) manyKeys[`key${i}`] = "v";

  const { lengths: outputLengths, restore } = recordStringifyOutputLengths();

  const params = { threadId: "thr_t", ref: "ref_t", warning: 42, extra: manyKeys };
  let folded: ReturnType<typeof foldWarningParams>;
  try {
    folded = foldWarningParams(params);
  } finally {
    restore();
  }

  expect(folded.text.length).toBeGreaterThan(0);
  expect(outputLengths.length).toBeGreaterThan(0);
  for (const len of outputLengths) {
    // 100,000 keys would stringify to well over a megabyte unbounded; the
    // per-object key cap (RAW_WARNING_FRAME_MAX_OBJECT_KEYS, 50) alone
    // already keeps JSON.stringify's own walk small here - this flat,
    // single-level object never grows past 50 nodes, so it says nothing
    // about the total node budget on its own (see the node-budget test
    // below, which reaches the same conclusion via branching instead).
    expect(len).toBeLessThan(10_000);
  }
});

// The per-level caps (RAW_WARNING_FRAME_MAX_OBJECT_KEYS /
// RAW_WARNING_FRAME_MAX_ARRAY_ITEMS, 50 each) bound how many entries survive
// at any ONE level, but say nothing about the total across levels: many
// small objects, each individually within the 50-key cap, can still sum to
// far more than RAW_WARNING_FRAME_MAX_NODES (500) nodes overall. This frame
// stays within every per-level cap at every level (50 keys, each holding a
// 50-key object - 50 + 50*50 = 2,550 nodes) yet only the total node budget
// stops JSON.stringify from walking all of it; the many-key test above
// can't tell the two caps apart, since a single flat level never exceeds 50
// nodes regardless of the total budget.
test("an oversized warning frame's fallback bounds a tree that breaches only the total node budget, not any per-level cap", () => {
  const branches: Record<string, Record<string, string>> = {};
  for (let i = 0; i < 50; i++) {
    const leaf: Record<string, string> = {};
    for (let j = 0; j < 50; j++) leaf[`leaf${j}`] = "v";
    branches[`branch${i}`] = leaf;
  }

  const { lengths: outputLengths, restore } = recordStringifyOutputLengths();

  const params = { threadId: "thr_t", ref: "ref_t", warning: 42, extra: branches };
  let folded: ReturnType<typeof foldWarningParams>;
  try {
    folded = foldWarningParams(params);
  } finally {
    restore();
  }

  expect(folded.text.length).toBeGreaterThan(0);
  expect(outputLengths.length).toBeGreaterThan(0);
  for (const len of outputLengths) {
    expect(len).toBeLessThan(10_000);
  }
});

// for...in still needs one full key enumeration (ownKeys) — the same O(keys)
// cost Object.entries(value) (or Object.keys) would pay, and the same order
// as the JSON.parse that produced this object in the first place, so this
// loop adds no NEW asymptotic cost there. What it avoids is allocating a
// [key, value] pair PER OWN KEY and reading more values than survive the
// cap: Object.entries reads and copies every value up front, regardless of
// the array's own later .slice(0, 50); this loop counts and breaks. A Proxy
// observes both — one ownKeys call, and every property GET the prune
// actually performs — so the test documents the true bound instead of
// overclaiming that the walk never materializes the key list at all.
test("an oversized warning frame's fallback enumerates keys once and never accesses more than the key cap's worth of property values", () => {
  const MAX_OBJECT_KEYS = 50; // mirrors warningFold.ts's RAW_WARNING_FRAME_MAX_OBJECT_KEYS
  const target: Record<string, string> = {};
  for (let i = 0; i < 100_000; i++) target[`key${i}`] = "v";
  let ownKeysCalls = 0;
  let getCount = 0;
  const observed = new Proxy(target, {
    ownKeys(t) {
      ownKeysCalls++;
      return Reflect.ownKeys(t);
    },
    get(t, prop, receiver) {
      if (typeof prop === "string" && prop.startsWith("key")) getCount++;
      return Reflect.get(t, prop, receiver);
    },
  });

  const params = { threadId: "thr_t", ref: "ref_t", warning: 42, extra: observed };
  const folded = foldWarningParams(params);

  expect(folded.text.length).toBeGreaterThan(0);
  // One enumeration of the full key list, no more — the cost the loop
  // cannot avoid, and no worse than a single Object.keys/entries call would
  // cost.
  expect(ownKeysCalls).toBe(1);
  // A small margin above the cap for any incidental re-reads, but nowhere
  // near the 100,000 keys an Object.entries/.keys allocation would touch.
  expect(getCount).toBeLessThanOrEqual(MAX_OBJECT_KEYS + 1);
});

// The object-key COUNT cap (RAW_WARNING_FRAME_MAX_OBJECT_KEYS) bounds how
// many properties survive the prune, but says nothing about how long each
// property NAME is — a single key whose own name is multi-megabyte still
// rides through verbatim into the pruned object and JSON.stringify's walk.
test("an oversized warning frame's fallback bounds an oversized property NAME, not just its value", () => {
  const HUGE = 5_000_000;
  const params = { threadId: "thr_t", ref: "ref_t", warning: 42, extra: { [`k${"x".repeat(HUGE)}`]: "v" } };

  const { lengths: outputLengths, restore } = recordStringifyOutputLengths();

  let folded: ReturnType<typeof foldWarningParams>;
  try {
    folded = foldWarningParams(params);
  } finally {
    restore();
  }

  expect(folded.text.length).toBeGreaterThan(0);
  expect(outputLengths.length).toBeGreaterThan(0);
  for (const len of outputLengths) {
    expect(len).toBeLessThan(10_000);
  }
});

// JSON.parse creates an own, enumerable property literally named
// "__proto__" (it does not invoke any setter) - the same shape a wire frame
// carrying that field name arrives in after being parsed off the transport.
// Assigning pruned[boundedKey] into a plain `{}` accumulator invokes
// Object.prototype's __proto__ SETTER instead, silently dropping the field
// from the rendered fallback (and repointing the accumulator's own
// prototype, though that has no observable effect here since the result
// only ever reaches JSON.stringify).
test("prunedForStringify preserves a wire key literally named __proto__ instead of setting a prototype", () => {
  const params = JSON.parse(
    '{"threadId":"thr_t","ref":"ref_t","warning":42,"extra":{"__proto__":{"marker":"present"}}}',
  );
  const folded = foldWarningParams(params);

  expect(folded.text).toContain("present");
});

// Two distinct wire keys that share their first RAW_WARNING_FRAME_MAX_CHARS
// (2000) code points truncate to the identical boundedKey ("<2000 shared
// chars>…") - a naive `pruned[boundedKey] = ...` assignment then has the
// second key's value silently overwrite the first's, so one of the two
// fields vanishes from the pruned object even though both survived pruning.
// Spying on JSON.stringify's argument inspects the pruned object BEFORE the
// outer frame bound runs (see the surrogate-pair test above): the two
// truncated keys alone already exceed the frame's own 2000-code-point cap,
// so the fold's result text can never show both regardless of this bug - the
// loss has to be observed one level in, on the object prunedForStringify
// actually built.
test("prunedForStringify keeps both values when two keys truncate to the same bounded prefix", () => {
  const sharedPrefix = "x".repeat(RAW_WARNING_FRAME_MAX_CHARS + 1);
  const params = {
    threadId: "thr_t",
    ref: "ref_t",
    warning: 42,
    extra: { [`${sharedPrefix}A`]: "valueA", [`${sharedPrefix}B`]: "valueB" },
  };

  const originalStringify = JSON.stringify;
  let prunedArg: { extra?: Record<string, unknown> } | undefined;
  const spy = vi.spyOn(JSON, "stringify").mockImplementation((...args: Parameters<typeof JSON.stringify>) => {
    if (prunedArg === undefined) prunedArg = args[0] as { extra?: Record<string, unknown> };
    return originalStringify(...args);
  });
  try {
    foldWarningParams(params);
  } finally {
    spy.mockRestore();
  }

  expect(Object.values(prunedArg?.extra ?? {})).toEqual(expect.arrayContaining(["valueA", "valueB"]));
});

// Only the message-less raw-frame fallback was bounded; a huge message,
// title, hint, or source string reaches the fold's result text or fields
// verbatim otherwise, leaving the same oversized-frame vector open through
// a different field. Every string the fold puts into its result must be
// bounded, not just the fallback.
test("an oversized message, title, hint, and source are each bounded at the fold", () => {
  const HUGE = 5_000_000;
  const params = {
    threadId: "thr_t",
    ref: "ref_t",
    message: "m".repeat(HUGE),
    title: "t".repeat(HUGE),
    hint: "h".repeat(HUGE),
    source: "s".repeat(HUGE),
  };
  const folded = foldWarningParams(params);

  expect(folded.text.length).toBeGreaterThan(0);
  expect(folded.text.length).toBeLessThan(RAW_WARNING_FRAME_MAX_CHARS * 2);
  expect(folded.title?.length).toBeLessThan(RAW_WARNING_FRAME_MAX_CHARS * 2);
  expect(folded.hint?.length).toBeLessThan(RAW_WARNING_FRAME_MAX_CHARS * 2);
  expect(folded.source?.length).toBeLessThan(RAW_WARNING_FRAME_MAX_CHARS * 2);
});

// warningMessage and hasWarningText decide "is there any content here" with
// a regex scan of the raw wire value, never a copy of it (a bounded copy
// then trimmed used to be how this was answered, which was also the source
// of the misclassification the test above closes - the bound ran before the
// scan). Spies on String.prototype.trim to prove hasWarningText no longer
// calls it at all.
test("a huge warning message is never trimmed at full size before it's bounded", () => {
  const HUGE = 5_000_000;
  const originalTrim = String.prototype.trim;
  const trimmedLengths: number[] = [];
  const spy = vi.spyOn(String.prototype, "trim").mockImplementation(function (this: string) {
    trimmedLengths.push(this.length);
    return originalTrim.call(this);
  });

  const params = { threadId: "thr_t", ref: "ref_t", message: "m".repeat(HUGE) };
  let folded: ReturnType<typeof foldWarningParams>;
  try {
    folded = foldWarningParams(params);
  } finally {
    spy.mockRestore();
  }

  expect(folded.text.length).toBeGreaterThan(0);
  expect(trimmedLengths.length).toBe(0);
});

// hasWarningText bounded its candidate to RAW_WARNING_FRAME_MAX_CHARS code
// points BEFORE checking for non-blank content, so real text starting past
// that bound was invisible to the check - a message with more than 2000
// leading blank code points then real text was misclassified as blank
// (falling back to the raw-frame JSON dump instead of storing the message).
// The stored value keeps the window starting at the message's own first
// non-whitespace code point, not the leading padding, so the real text is
// what the fold's result text ends up holding.
test("a warning message with more than 2000 leading blank code points is not misclassified as blank", () => {
  const params = { threadId: "thr_t", ref: "ref_t", message: `${" ".repeat(3000)}real content` };
  const folded = foldWarningParams(params);

  expect(folded.text).toBe("real content");
});

// hasWarningText detects a title's content anywhere in the string, but the
// stored title used to be bounded from index 0 regardless - a title with
// more than 2000 leading blank code points then real text passed
// hasWarningText yet was stored as nothing but the blank prefix, so
// WarningItem.tsx (which renders item.warning.title verbatim) had nothing
// visible to show. Invariant: stored warning strings are the bounded
// prefix of the CONTENT, never of the padding in front of it.
test("a warning title with more than 2000 leading blank code points renders its real text, not the padding", () => {
  const params = { threadId: "thr_t", ref: "ref_t", title: `${" ".repeat(3000)}URGENT` };
  const folded = foldWarningParams(params);

  expect(folded.title).toBe("URGENT");
});

// The scan-for-content-then-bound-from-there rule above only has anything to
// skip when the value actually needs truncating - a short title well under
// the bound must survive verbatim, leading whitespace included, since no
// bounding is happening at all.
test("a short warning title keeps its leading whitespace when it's nowhere near the bound", () => {
  const params = { threadId: "thr_t", ref: "ref_t", title: " URGENT" };
  const folded = foldWarningParams(params);

  expect(folded.title).toBe(" URGENT");
});

// A message-less frame that DOES carry a title or hint is something to show:
// the fold leaves its result text blank rather than duplicating title/hint
// with the raw JSON envelope (WarningItem.tsx renders title/hint directly;
// mobile's warning row reads them from item.warning when text is blank - see
// mobile/src/conversation/project.ts's warningItem).
test("a message-less warning with a title leaves text blank instead of falling back to the raw frame", () => {
  const params = { threadId: "thr_t", ref: "ref_t", title: "Sandbox blocked" };
  const folded = foldWarningParams(params);

  expect(folded.text).toBe("");
  expect(folded.title).toBe("Sandbox blocked");
});

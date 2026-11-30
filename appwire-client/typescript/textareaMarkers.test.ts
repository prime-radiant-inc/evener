// @vitest-environment node
import { expect, test } from "vitest";
import {
  adoptedMarkerRanges,
  attachmentMarkerPattern,
  attachmentMarkerRanges,
  insertMarker,
  markerPattern,
  markerRemovalSplice,
  markerText,
  reconcileMarkerRanges,
  stripMarker,
  stripMarkerAt,
  validMarkerRanges,
} from "./textareaMarkers";

test("markerText renders the literal [image N] placeholder", () => {
  expect(markerText(1)).toBe("[image 1]");
  expect(markerText(42)).toBe("[image 42]");
});

// --- markerPattern: the ONE matcher for the literal markerText renders ------
// Every site that scans or rewrites "[image N]" (attachmentMarkers' send-time
// translation, recoveryDraft's renumbering, TurnFailureEndCap's retry
// round-trip) goes through this, and these two tests pin it to markerText so
// changing the placeholder syntax can never update the template without the
// pattern.

test("markerPattern matches exactly the literal markerText renders, capturing N", () => {
  for (const n of [1, 42, 1000]) {
    const marker = markerText(n);
    const match = markerPattern().exec(marker);
    expect(match?.[0]).toBe(marker);
    expect(match?.[1]).toBe(String(n));
  }
});

test("markerPattern is a global scan that finds every marker", () => {
  const found = Array.from("[image 1] between [image 12]".matchAll(markerPattern()), (match) => Number(match[1]));
  expect(found).toEqual([1, 12]);
});

// --- insertMarker: parity-m5-composer.md §G / test-composer-image-markers.js ---
// Pure string splicing - callers apply the result through their own text
// state, never a direct DOM mutation (see the module's header comment for why).

test("inserts text at the cursor position, splitting the existing value", () => {
  const result = insertMarker("hello world", 5, 5, markerText(1));
  expect(result.value).toBe("hello[image 1] world");
});

test("returns the cursor position just after the inserted text", () => {
  const result = insertMarker("hello world", 5, 5, markerText(1));
  expect(result.cursor).toBe(5 + "[image 1]".length);
});

test("inserting at the end of the value appends", () => {
  const result = insertMarker("look ", 5, 5, markerText(1));
  expect(result.value).toBe("look [image 1]");
});

test("replaces a selected range rather than inserting inside it", () => {
  const result = insertMarker("hello world", 0, 5, markerText(1)); // "hello" selected
  expect(result.value).toBe("[image 1] world");
});

test("two sequential inserts land side by side when the second starts at the first's returned cursor", () => {
  const first = insertMarker("ab", 1, 1, markerText(1));
  expect(first.value).toBe("a[image 1]b");
  const second = insertMarker(first.value, first.value.length, first.value.length, markerText(2));
  expect(second.value).toBe("a[image 1]b[image 2]");
});

// --- stripMarker: removes only the first literal occurrence ------------

test("strips the first occurrence of the given marker only", () => {
  const result = stripMarker("[image 1][image 2]", 0, 1);
  expect(result.value).toBe("[image 2]");
});

test("leaves sibling markers untouched", () => {
  const result = stripMarker("[image 1][image 2][image 3]", 0, 2);
  expect(result.value).toBe("[image 1][image 3]");
});

test("shifts the cursor back when it sat past the removed marker", () => {
  const marker = markerText(1);
  const value = `${marker} tail`;
  const result = stripMarker(value, marker.length + 5, 1); // cursor inside "tail"
  expect(result.value).toBe(" tail");
  expect(result.cursor).toBe(5); // shifted back by marker.length
});

test("does not move the cursor when it sat before the removed marker", () => {
  const marker = markerText(2);
  const value = `head ${marker}`;
  const result = stripMarker(value, 2, 2);
  expect(result.value).toBe("head ");
  expect(result.cursor).toBe(2);
});

test("no-ops (returns the original value/cursor) when the marker is not present", () => {
  const result = stripMarker("no markers here", 3, 99);
  expect(result.value).toBe("no markers here");
  expect(result.cursor).toBe(3);
});

test("returns an undefined cursor unchanged when the caller's cursor is unknown", () => {
  const result = stripMarker("[image 1]", undefined, 1);
  expect(result.value).toBe("");
  expect(result.cursor).toBeUndefined();
});

// --- reconcileMarkerRanges: a caller's exact splice beats the inference -----
// An attachment gesture knows the span it replaced. A before/after pair does
// not: two literals that begin "[image " share a prefix that stops INSIDE the
// untouched one, so an insertion immediately before it reads as a splice
// through it and the anchor is retired. That is the state that shipped
// "[image 1]" as prose with no image behind it.

test("an exact splice shifts an untouched marker past text inserted at its own start", () => {
  const ranges = [{ marker: 1, start: 0, end: 9 }];
  const before = "[image 1]";
  const after = "[image 2][image 1]";
  // The inference (shared prefix 7, shared suffix 2) cuts through the marker.
  expect(reconcileMarkerRanges(before, after, ranges, 7, 2)).toEqual([]);
  // The gesture's own coordinates say the span replaced was empty and sat
  // before the marker, so the marker survives, shifted by the insertion.
  expect(reconcileMarkerRanges(before, after, ranges, 7, 2, { start: 0, end: 0, insertedLength: 9 })).toEqual([
    { marker: 1, start: 9, end: 18 },
  ]);
});

// --- kind-qualified markers -------------------------------------------------
// A file marker is a distinct literal from an image marker with the same
// number, so every scan, removal, validation and adoption decision carries
// the kind.

test("markerText renders [file N] for kind file and keeps image as the default", () => {
  expect(markerText(1, "file")).toBe("[file 1]");
  expect(markerText(2, "image")).toBe("[image 2]");
  expect(markerText(3)).toBe("[image 3]");
});

test("markerPattern keeps matching only [image N]", () => {
  expect("[file 2]".match(markerPattern())).toBeNull();
  const found = Array.from("[image 1][file 2][image 3]".matchAll(markerPattern()), (match) => Number(match[1]));
  expect(found).toEqual([1, 3]);
});

test("attachmentMarkerPattern captures kind and digits for both markers", () => {
  const matches = Array.from("[image 1][file 2]".matchAll(attachmentMarkerPattern()), (match) => [match[1], match[2]]);
  expect(matches).toEqual([
    ["image", "1"],
    ["file", "2"],
  ]);
});

test("attachmentMarkerRanges parses mixed kinds with their exact spans", () => {
  expect(attachmentMarkerRanges("[image 1][file 2]")).toEqual([
    { kind: "image", marker: 1, start: 0, end: 9 },
    { kind: "file", marker: 2, start: 9, end: 17 },
  ]);
  expect(attachmentMarkerRanges("[image] [file 2] [File 3]")).toEqual([{ kind: "file", marker: 2, start: 8, end: 16 }]);
});

test("stripMarker removes the literal of the requested kind only", () => {
  expect(stripMarker("[image 1][file 1]", 0, 1).value).toBe("[file 1]");
  expect(stripMarker("[image 1][file 1]", 0, 1, "file").value).toBe("[image 1]");
  expect(stripMarker("[image 1][file 1]", 0, 1, "image").value).toBe("[file 1]");
});

test("markerRemovalSplice finds the requested kind's literal", () => {
  expect(markerRemovalSplice("[image 1][file 1]", 1, "file")).toEqual({ start: 9, end: 17, insertedLength: 0 });
  expect(markerRemovalSplice("[file 1]", 1)).toBeUndefined();
});

test("stripMarkerAt removes only the exact kind-and-number occurrence", () => {
  const text = "[image 1][file 1]";
  expect(stripMarkerAt(text, 0, { kind: "file", marker: 1, start: 9, end: 17 }).value).toBe("[image 1]");
  // The same span spelled as an image marker is not this range's literal.
  expect(stripMarkerAt(text, 0, { kind: "image", marker: 1, start: 9, end: 17 }).value).toBe(text);
});

test("validMarkerRanges keeps a range only where its own kind's literal sits", () => {
  const text = "[image 1][file 1]";
  expect(
    validMarkerRanges(text, [
      { kind: "image", marker: 1, start: 0, end: 9 },
      { kind: "file", marker: 1, start: 9, end: 17 },
    ]),
  ).toEqual([
    { kind: "image", marker: 1, start: 0, end: 9 },
    { kind: "file", marker: 1, start: 9, end: 17 },
  ]);
  expect(validMarkerRanges(text, [{ kind: "file", marker: 1, start: 0, end: 9 }])).toEqual([]);
  // An omitted kind means image, and this span spells a file marker.
  expect(validMarkerRanges(text, [{ marker: 1, start: 9, end: 17 }])).toEqual([]);
});

test("reconcileMarkerRanges shifts a file range and preserves its kind", () => {
  const before = "[file 1]";
  const after = "x[file 1]";
  expect(
    reconcileMarkerRanges(before, after, [{ kind: "file", marker: 1, start: 0, end: 8 }], 0, 8, {
      start: 0,
      end: 0,
      insertedLength: 1,
    }),
  ).toEqual([{ kind: "file", marker: 1, start: 1, end: 9 }]);
});

test("adoptedMarkerRanges reads a legacy bare number as an image marker only", () => {
  expect(adoptedMarkerRanges("[image 1][file 1]", [1], undefined)).toEqual([{ marker: 1, start: 0, end: 9 }]);
  expect(adoptedMarkerRanges("[file 1]", [1], undefined)).toEqual([]);
});

test("adoptedMarkerRanges preserves explicit kind-qualified ranges alongside the legacy list", () => {
  const fileRange = { kind: "file" as const, marker: 1, start: 9, end: 17 };
  expect(adoptedMarkerRanges("[image 1][file 1]", [], [fileRange])).toEqual([fileRange]);
  // The bare number names the image at 0-9; the explicit range names the file.
  expect(adoptedMarkerRanges("[image 1][file 1]", [1], [fileRange])).toEqual([
    { marker: 1, start: 0, end: 9 },
    fileRange,
  ]);
  // An explicit image range already locates the legacy number.
  expect(adoptedMarkerRanges("[image 1]", [1], [{ kind: "image", marker: 1, start: 0, end: 9 }])).toEqual([
    { kind: "image", marker: 1, start: 0, end: 9 },
  ]);
});

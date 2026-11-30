// @vitest-environment node
import { expect, test } from "vitest";
import {
  compactDuration,
  durationParts,
  effectiveContextStatus,
  firstLine,
  formatBytes,
  formatCharCount,
  formatClockTime,
  formatDurationMs,
  formatSpan,
  formatTokenCount,
  parseTimestampMs,
  parseTokenCount,
  spokenDuration,
} from "./displayFormat";

// --- formatTokenCount -----------------------------------------------------
// The one token count formatter both clients use (spec 5's compact numbers):
// 1.2K, 39.8K, 412K, 46M, 1.5B.

test.each([
  [0, "0"],
  [1, "1"],
  [12.6, "13"],
  [999, "999"],
  [1_000, "1K"],
  [1_234, "1.2K"],
  [39_800, "39.8K"],
  [99_950, "100K"],
  [412_000, "412K"],
  [999_499, "999K"],
  // From here it would round to 1000K, which reads better as the next unit.
  [999_500, "1M"],
  [1_000_000, "1M"],
  [1_200_000, "1.2M"],
  [46_000_000, "46M"],
  [99_950_000, "100M"],
  [412_000_000, "412M"],
  [999_500_000, "1B"],
  [1_500_000_000, "1.5B"],
  [46_000_000_000, "46B"],
  // B is the last unit: past a thousand billions it keeps counting in B.
  [1_500_000_000_000, "1500B"],
  [-5, "0"],
  [Number.NaN, "0"],
  [Number.POSITIVE_INFINITY, "0"],
])("formatTokenCount(%d) reads %s", (n, text) => {
  expect(formatTokenCount(n)).toBe(text);
});

test.each([
  ["250000", 250_000],
  [" 250,000 ", 250_000],
  ["250k", 250_000],
  [" 250k ", 250_000],
  ["250K", 250_000],
  ["1.13k", 1_130],
  ["0.29M", 290_000],
  ["1.5m", 1_500_000],
  ["2147483647", 2_147_483_647],
])("parseTokenCount(%j) parses exact integer %d", (raw, expected) => {
  expect(parseTokenCount(raw)).toBe(expected);
});

test.each(["", "   ", "0", "0k", "-5k", "1.5", "1.2345k", "1.1234567m", "2147483648", "3000m", "abc"])(
  "parseTokenCount(%j) rejects invalid or out-of-range input with null",
  (raw) => {
    expect(parseTokenCount(raw)).toBeNull();
  },
);

test("effectiveContextStatus uses compactionThreshold when positive and falls back to contextWindow otherwise", () => {
  expect(
    effectiveContextStatus({
      contextUsed: 200_000,
      contextWindow: 1_000_000,
      contextPressure: 0.2,
      compactionThreshold: 250_000,
    }),
  ).toEqual({
    ceiling: 250_000,
    pressure: 0.8,
    remaining: 50_000,
    hasCustomThreshold: true,
  });

  expect(
    effectiveContextStatus({
      contextUsed: 50_000,
      contextWindow: 200_000,
    }),
  ).toEqual({
    ceiling: 200_000,
    pressure: 0.25,
    remaining: 150_000,
    hasCustomThreshold: false,
  });
});

// --- formatDurationMs -------------------------------------------------------
// Same tier
// breakpoints/rounding as the terminal-footer variant, but floored at 1ms so
// nothing ever prints the dishonest "0ms". Used for turn separators, whose
// duration is real server-measured time (never fabricated client-side).

test("formatDurationMs: sub-1000ms renders whole milliseconds", () => {
  expect(formatDurationMs(1)).toBe("1ms");
  expect(formatDurationMs(250)).toBe("250ms");
  expect(formatDurationMs(999)).toBe("999ms");
});

test("formatDurationMs: floors at 1ms - a sub-millisecond duration never prints 0ms", () => {
  expect(formatDurationMs(0)).toBe("1ms");
  expect(formatDurationMs(0.2)).toBe("1ms");
});

test("formatDurationMs: 1000-9999ms renders one decimal of seconds, trailing .0 stripped", () => {
  expect(formatDurationMs(1000)).toBe("1s");
  expect(formatDurationMs(1500)).toBe("1.5s");
  expect(formatDurationMs(9999)).toBe("10s"); // (9999/1000).toFixed(1) rounds to "10.0"
});

test("formatDurationMs: 10000ms and above renders whole seconds, no decimal", () => {
  expect(formatDurationMs(10000)).toBe("10s");
  expect(formatDurationMs(65432)).toBe("65s");
});

test("formatDurationMs: non-finite input renders no duration, so a caller can treat it as absent", () => {
  expect(formatDurationMs(NaN)).toBe("");
  expect(formatDurationMs(Infinity)).toBe("");
});

// --- firstLine --------------------------------------------------------------
// A general-purpose "first non-blank line, clipped" helper: used for the
// think-block settled preview and the system-notice group's "first event"
// mention. Deliberately simpler than legacy's reasoningGist (no filler-word
// stripping, no last-sentence preference) - the wave-4 scope calls for a
// "first-line preview", not a reproduction of that specific legacy
// heuristic.

test("firstLine: returns the only line untouched when short", () => {
  expect(firstLine("hello world", 80)).toBe("hello world");
});

test("firstLine: takes the first line of a multi-line string", () => {
  expect(firstLine("first line\nsecond line", 80)).toBe("first line");
});

test("firstLine: skips leading blank lines", () => {
  expect(firstLine("\n\n  \nactual content", 80)).toBe("actual content");
});

test("firstLine: trims surrounding whitespace on the chosen line", () => {
  expect(firstLine("   padded text   \nmore", 80)).toBe("padded text");
});

test("firstLine: an all-blank string yields an empty string", () => {
  expect(firstLine("   \n  \n", 80)).toBe("");
});

test("firstLine: clips a long line and appends an ellipsis", () => {
  const long = "a".repeat(100);
  const result = firstLine(long, 10);
  expect(result).toBe("aaaaaaaaaa…");
});

test("firstLine: a line exactly at the max length is not clipped", () => {
  const exact = "a".repeat(10);
  expect(firstLine(exact, 10)).toBe(exact);
});

// --- formatClockTime --------------------------------------------------------
// The slack-lean speaker header's time slot: local "HH:MM" from an
// ItemModel.startedAt ISO timestamp. Expected values are computed through the
// same Date parsing the helper uses, never hardcoded, so the suite is
// timezone-independent (CI and dev machines differ).

test("formatClockTime: renders a valid ISO timestamp as local HH:MM", () => {
  const iso = "2026-07-29T12:41:00";
  const parsed = new Date(iso);
  const expected = `${String(parsed.getHours()).padStart(2, "0")}:${String(parsed.getMinutes()).padStart(2, "0")}`;
  expect(formatClockTime(iso)).toBe(expected);
});

test("formatClockTime: a Zulu ISO with seconds projects to the correct local hour and minute", () => {
  const iso = "2026-07-29T04:41:37Z";
  const parsed = new Date(iso);
  const expected = `${String(parsed.getHours()).padStart(2, "0")}:${String(parsed.getMinutes()).padStart(2, "0")}`;
  expect(formatClockTime(iso)).toBe(expected);
});

test("formatClockTime: zero-pads single-digit hours and minutes", () => {
  const iso = "2026-07-29T01:05:00Z";
  expect(formatClockTime(iso)).toMatch(/^\d{2}:\d{2}$/);
});

test("formatClockTime: undefined input yields undefined, so a header with no time shows no time", () => {
  expect(formatClockTime(undefined)).toBeUndefined();
});

test("formatClockTime: an unparseable string yields undefined rather than a guess", () => {
  expect(formatClockTime("not a timestamp")).toBeUndefined();
  expect(formatClockTime("")).toBeUndefined();
});

// --- formatCharCount ----------------------------------------------------------
// Counts characters with the same uppercase K the token counts use.

test.each([
  [0, "0 chars"],
  [999, "999 chars"],
  [1_000, "1K chars"],
  [2_500, "2.5K chars"],
  [8_234, "8.2K chars"],
])("formatCharCount(%d) reads %s", (n, text) => {
  expect(formatCharCount(n)).toBe(text);
});

// --- durations on the floor ladder -----------------------------------------
// One boundary table every duration/age formatter in the package and both
// clients builds on: a duration is its one largest whole unit, rounded down.

test.each([
  [0, "0s", "0 seconds"],
  [999, "0s", "0 seconds"],
  [1_000, "1s", "1 second"],
  [59_999, "59s", "59 seconds"],
  [60_000, "1m", "1 minute"],
  [119_999, "1m", "1 minute"],
  [120_000, "2m", "2 minutes"],
  [3_599_999, "59m", "59 minutes"],
  [3_600_000, "1h", "1 hour"],
  [86_399_999, "23h", "23 hours"],
  [86_400_000, "1d", "1 day"],
  [26 * 3_600_000, "1d", "1 day"],
  [-5, "0s", "0 seconds"],
  [Number.NaN, "0s", "0 seconds"],
  [Number.POSITIVE_INFINITY, "0s", "0 seconds"],
])("duration of %dms reads %s and is spoken %s", (ms, compact, spoken) => {
  expect(compactDuration(ms)).toBe(compact);
  expect(spokenDuration(ms)).toBe(spoken);
});

test("durationParts names the unit and its count", () => {
  expect(durationParts(59_000)).toEqual({ count: 59, unit: "second" });
  expect(durationParts(60_000)).toEqual({ count: 1, unit: "minute" });
  expect(durationParts(3_600_000)).toEqual({ count: 1, unit: "hour" });
  expect(durationParts(2 * 86_400_000)).toEqual({ count: 2, unit: "day" });
});

// --- formatSpan -------------------------------------------------------------
// A caller-supplied span of seconds in the units a person would say it in;
// rounding runs first so a 60s carry never surfaces.

test.each([
  [45, "45s"],
  [1.5, "1.5s"],
  [59.6, "1m"],
  [60, "1m"],
  [90, "1m30s"],
  [3_599, "59m59s"],
  [3_600, "1h"],
  [3_900, "1h05m"],
  [86_400, "24h"],
])("formatSpan(%d) reads %s", (seconds, text) => {
  expect(formatSpan(seconds)).toBe(text);
});

// --- parseTimestampMs -------------------------------------------------------

test("parseTimestampMs answers undefined for a missing or malformed timestamp", () => {
  expect(parseTimestampMs("2026-08-09T12:00:00Z")).toBe(Date.parse("2026-08-09T12:00:00Z"));
  expect(parseTimestampMs(undefined)).toBeUndefined();
  expect(parseTimestampMs("")).toBeUndefined();
  expect(parseTimestampMs("not a time")).toBeUndefined();
});

// --- formatBytes ------------------------------------------------------------
// Attachment sizes print in binary units, one decimal below ten of a unit,
// with non-finite and negative input clamping to zero bytes.

test.each([
  [0, "0 B"],
  [1, "1 B"],
  [512, "512 B"],
  [1023, "1023 B"],
  [1024, "1 KiB"],
  [1536, "1.5 KiB"],
  [10 * 1024, "10 KiB"],
  [1024 * 1024, "1 MiB"],
  [20 * 1024 * 1024, "20 MiB"],
  [1024 * 1024 * 1024, "1 GiB"],
  [1.5 * 1024 * 1024 * 1024, "1.5 GiB"],
  [1024 * 1024 - 1, "1 MiB"],
  [-1, "0 B"],
  [Number.NaN, "0 B"],
  [Number.POSITIVE_INFINITY, "0 B"],
])("formatBytes(%d) reads %s", (bytes, text) => {
  expect(formatBytes(bytes)).toBe(text);
});

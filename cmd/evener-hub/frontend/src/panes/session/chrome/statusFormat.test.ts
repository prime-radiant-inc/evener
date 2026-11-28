// @vitest-environment node
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { expect, test } from "vitest";
import { contextTone, formatWorkDuration, modelIdentity, modelLabel, totalWorkMillis } from "./statusFormat";

// A session's accumulated work time reads "Ns" under a minute, "Nm" under an
// hour, and "Nh Nm" above. This is deliberately separate from
// protocol/displayFormat.ts's formatDurationMs: that one
// is scoped to short tool-call durations (sub-second precision, no hour
// bucket) - work time can span a whole session, hours included.
test("clamps a zero or negative duration up to the honest minimum of 1 second", () => {
  expect(formatWorkDuration(0)).toBe("1s");
  expect(formatWorkDuration(-500)).toBe("1s");
});

test("sub-minute durations render as whole seconds, floored", () => {
  expect(formatWorkDuration(500)).toBe("1s"); // floor(0.5s) = 0, clamped to 1
  expect(formatWorkDuration(1000)).toBe("1s");
  expect(formatWorkDuration(59_999)).toBe("59s");
});

test("a duration of exactly one minute rolls over to the minutes bucket, not 60s", () => {
  expect(formatWorkDuration(60_000)).toBe("1m");
});

test("sub-hour durations render as whole minutes, floored", () => {
  expect(formatWorkDuration(90_000)).toBe("1m"); // 1.5 minutes
  expect(formatWorkDuration(59 * 60_000)).toBe("59m");
});

test("a duration of exactly one hour rolls over to the hours bucket", () => {
  expect(formatWorkDuration(60 * 60_000)).toBe("1h 0m");
});

test("hour-scale durations render as 'Nh Nm', with minutes modulo 60", () => {
  expect(formatWorkDuration(60 * 60_000 + 60_000)).toBe("1h 1m");
  expect(formatWorkDuration(2 * 60 * 60_000 + 5 * 60_000)).toBe("2h 5m");
});

// modelLabel: Thread has no separate "model id" field on the cold-hydrate
// wire snapshot (reducer.ts's own hydrateThread comment) - only
// ModelProvider, which the reducer also copies into ThreadModel.model
// verbatim until a live thread/model/changed actually splits them apart.
// Showing "X/X" for that cold-hydrate shape would be a visible artifact of
// an implementation detail leaking into the UI, so this collapses to a
// single label whenever they're still identical.
test("modelLabel collapses to a single label when provider and model are still identical (cold-hydrate shape)", () => {
  expect(modelLabel("anthropic/claude-sonnet-4-5", "anthropic/claude-sonnet-4-5")).toBe("anthropic/claude-sonnet-4-5");
});

test("modelLabel shows provider/model once they've actually been split apart (post thread/model/changed)", () => {
  expect(modelLabel("anthropic", "claude-opus-5")).toBe("anthropic/claude-opus-5");
});

// modelIdentity: the picker addresses rows by qualified id, unlike modelLabel's
// collapsed display copy (see the helper's own comment).
test("modelIdentity keeps the bare model when the cold-hydrate equal pair names no modelProfile", () => {
  expect(modelIdentity({ modelProvider: "kimi-for-coding", model: "kimi-for-coding" })).toBe("kimi-for-coding");
});

test("modelIdentity qualifies an equal provider/model pair through modelProfile", () => {
  expect(
    modelIdentity({ modelProvider: "kimi-for-coding", model: "kimi-for-coding", modelProfile: "kimi-for-coding" }),
  ).toBe("kimi-for-coding/kimi-for-coding");
});

test("modelIdentity qualifies a split provider/model pair", () => {
  expect(modelIdentity({ modelProvider: "anthropic", model: "claude-opus-5" })).toBe("anthropic/claude-opus-5");
});

// totalWorkMillis: workMillis is the cumulative time already banked for
// completed turns; activeTurnStartedAt (present only while a turn is
// in-flight - see ThreadModel's own doc comment) adds the still-running
// turn's live elapsed time on top, so the status row's clock keeps ticking
// during an active turn instead of freezing at the last completed total.
test("totalWorkMillis is just workMillis when no turn is currently active", () => {
  expect(totalWorkMillis(90_000, undefined, 1_000_000)).toBe(90_000);
});

test("totalWorkMillis adds the in-flight turn's live elapsed time on top of workMillis", () => {
  const startedAt = new Date(1_000_000).toISOString();
  expect(totalWorkMillis(60_000, startedAt, 1_030_000)).toBe(90_000);
});

// The reducer's epochMsToISO now maps a present-but-zero wire anchor to
// absent at the source, so a 1970 ISO string should never arrive via hydrate.
// This exercises statusFormat's own independent guard - defense-in-depth for
// an epoch anchor reaching the model by any other path. Trusting one as a
// real turn start makes the in-flight term now-minus-epoch - an absurd
// ~500000h clock. An anchor at or before the Unix epoch is an unset sentinel,
// not a turn that has run since 1970, so fall back to the banked total.
test("ignores an at-epoch activeTurnStartedAt (defense-in-depth) instead of clocking now-minus-epoch", () => {
  const epochAnchor = new Date(0).toISOString(); // the epoch sentinel shape
  expect(totalWorkMillis(45_000, epochAnchor, 1_800_000_000_000)).toBe(45_000);
});

test("ignores a pre-epoch (Go zero-time) or unparseable activeTurnStartedAt, falling back to the banked total", () => {
  const preEpoch = new Date(-6_000_000_000).toISOString(); // parses to a negative epoch-ms
  expect(totalWorkMillis(45_000, preEpoch, 1_800_000_000_000)).toBe(45_000);
  expect(totalWorkMillis(45_000, "not-a-timestamp", 1_800_000_000_000)).toBe(45_000);
});

// contextTone is the ONE ladder both gauge surfaces read (the status row and
// the details panel). The thresholds are inclusive lower bounds, so the
// boundary values themselves belong to the higher tier.
test("context pressure below the warn threshold is neutral", () => {
  expect(contextTone(0)).toBe("neutral");
  expect(contextTone(0.5)).toBe("neutral");
  expect(contextTone(0.799)).toBe("neutral");
});

test("context pressure from the warn threshold up to the danger tier is attention", () => {
  expect(contextTone(0.8)).toBe("attention");
  expect(contextTone(0.9)).toBe("attention");
  expect(contextTone(0.949)).toBe("attention");
});

test("context pressure at or above the ceiling tier is danger", () => {
  expect(contextTone(0.95)).toBe("danger");
  expect(contextTone(1)).toBe("danger");
  expect(contextTone(1.5)).toBe("danger");
});

// The gauge surfaces each carried their own copy of this ladder, and two
// copies can drift into reporting different severities for one session. This
// asserts the copies are gone: each surface imports the one helper and
// declares no contextTone of its own. The Overview About pane now draws its
// gauge through the shared SessionUsageGroup, so it too must carry no local
// ladder. Comments are stripped first, so a doc comment that merely MENTIONS
// contextTone can't satisfy the import check or trip the local-declaration
// check.
test("both gauge surfaces read the one shared contextTone, not a local copy", () => {
  const here = dirname(fileURLToPath(import.meta.url));
  for (const surface of ["StatusRow.tsx", "SessionAboutParts.tsx"]) {
    const code = readFileSync(join(here, surface), "utf8")
      .replace(/\/\/[^\n]*/g, "")
      .replace(/\/\*[\s\S]*?\*\//g, "");
    expect(code).toContain('from "./statusFormat"');
    expect(code).toMatch(/import\s*\{[^}]*\bcontextTone\b[^}]*\}\s*from\s*"\.\/statusFormat"/);
    expect(code).not.toMatch(/function\s+contextTone/);
  }
  const details = readFileSync(join(here, "DetailsPanel.tsx"), "utf8")
    .replace(/\/\/[^\n]*/g, "")
    .replace(/\/\*[\s\S]*?\*\//g, "");
  expect(details).not.toMatch(/function\s+contextTone/);
});

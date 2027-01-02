// @vitest-environment node
import { STUCK_AFTER_MS } from "@evener/appwire-client";
import { expect, test } from "vitest";
import {
  describeLiveness,
  formatExactGap,
  formatQuietBucket,
  formatRetryCause,
  QUIET_THRESHOLD_MS,
  type RetryWait,
} from "./liveness";

function retryWait(overrides: Partial<RetryWait> & Pick<RetryWait, "attempt" | "attemptCap" | "delayMs">): RetryWait {
  return { errorClass: undefined, model: undefined, groupElapsedMs: 5_000, inProgress: false, ...overrides };
}

test("QUIET_THRESHOLD_MS is 20s", () => {
  expect(QUIET_THRESHOLD_MS).toBe(20_000);
});

test.each([
  { name: "inactive thread ignores gap", gap: 999_999, active: false, children: 0, level: "none", text: null },
  { name: "active fresh frame", gap: 0, active: true, children: 0, level: "none", text: null },
  { name: "just under quiet threshold", gap: 19_999, active: true, children: 0, level: "none" },
  { name: "at quiet threshold", gap: 20_000, active: true, children: 0, level: "quiet" },
  { name: "just under stuck threshold", gap: STUCK_AFTER_MS - 1, active: true, children: 0, level: "quiet" },
  { name: "at stuck threshold", gap: STUCK_AFTER_MS, active: true, children: 0, level: "stalled" },
  {
    name: "inactive thread with running children",
    gap: 999_999,
    active: false,
    children: 3,
    level: "none",
    text: null,
  },
])("describeLiveness level: $name", ({ gap, active, children, level, text }) => {
  const result = describeLiveness(gap, active, children);
  expect(result.level).toBe(level);
  if (text !== undefined) expect(result.text).toBe(text);
});

test("describeLiveness: quiet and stalled text include their formatted gap helpers", () => {
  expect(describeLiveness(30_000, true, 0).text).toContain(formatQuietBucket(30_000));
  const stalled = describeLiveness(STUCK_AFTER_MS + 5_000, true, 0);
  expect(stalled.level).toBe("stalled");
  expect(stalled.text).toContain(formatExactGap(STUCK_AFTER_MS + 5_000));
});

test("running children suppress both quiet and stalled messages without duplicating the Agents count", () => {
  for (const gap of [19_999, 20_000, 60_000, STUCK_AFTER_MS, 999_999_999]) {
    for (const count of [1, 2, 24]) {
      expect(describeLiveness(gap, true, count)).toEqual({ level: "none", text: null });
    }
  }
});

test("describeLiveness: once no children are running, the plain quiet/stalled decision applies again", () => {
  expect(describeLiveness(30_000, true, 0).level).toBe("quiet");
  expect(describeLiveness(STUCK_AFTER_MS + 5_000, true, 0).level).toBe("stalled");
});

test.each([
  [20_000, "~30s"],
  [44_999, "~30s"],
  [45_000, "~1m"],
  [89_999, "~1m"],
  [90_000, "~2m"],
  [179_999, "~2m"],
  [180_000, "~3m"],
  [STUCK_AFTER_MS - 1, "~9m"],
] as const)("formatQuietBucket(%i) => %s", (gap, expected) => {
  expect(formatQuietBucket(gap)).toBe(expected);
});

test.each([
  [5_000, "5s"],
  [59_000, "59s"],
  [180_000, "3m"],
  [185_000, "3m 5s"],
  [185_999, "3m 5s"],
] as const)("formatExactGap(%i) => %s", (gap, expected) => {
  expect(formatExactGap(gap)).toBe(expected);
});

test.each([
  {
    name: "pending retry explains quiet",
    gap: 30_000,
    children: 0,
    retry: retryWait({ attempt: 9, attemptCap: 11, delayMs: 60_000, errorClass: "rate_limit" }),
    expected: { level: "retrying", text: "rate limited — attempt 9/11 — retrying in 60s — 5s on this call" },
  },
  {
    name: "non-rate-limit retryable error",
    gap: 30_000,
    children: 0,
    retry: retryWait({ attempt: 2, attemptCap: 11, delayMs: 4_000, errorClass: "server" }),
    expected: { level: "retrying", text: "provider error — attempt 2/11 — retrying in 4s — 5s on this call" },
  },
  {
    name: "past stuck threshold reports both retry and stall",
    gap: 630_000,
    children: 0,
    retry: retryWait({ attempt: 9, attemptCap: 11, delayMs: 60_000, errorClass: "rate_limit" }),
    expected: {
      level: "stalled",
      text: "rate limited — attempt 9/11 — retrying in 60s — 5s on this call — no updates for 10m 30s",
    },
  },
  {
    name: "attempt 1 under quiet threshold stays invisible",
    gap: 5_000,
    children: 0,
    retry: retryWait({ attempt: 1, attemptCap: 11, delayMs: 1_000, errorClass: "rate_limit" }),
    expected: { level: "none", text: null },
  },
  {
    name: "sub-second attempt 1 under quiet threshold stays invisible",
    gap: 600,
    children: 0,
    retry: retryWait({ attempt: 1, attemptCap: 11, delayMs: 500, errorClass: "rate_limit" }),
    expected: { level: "none", text: null },
  },
  {
    name: "retry pre-empts subagent wait",
    gap: 30_000,
    children: 2,
    retry: retryWait({ attempt: 3, attemptCap: 11, delayMs: 8_000, errorClass: "rate_limit" }),
    expected: { level: "retrying", text: "rate limited — attempt 3/11 — retrying in 8s — 5s on this call" },
  },
  {
    name: "fast retry storm second attempt visible immediately",
    gap: 3_000,
    children: 0,
    retry: retryWait({ attempt: 2, attemptCap: 11, delayMs: 2_000, errorClass: "rate_limit" }),
    expected: { level: "retrying", text: "rate limited — attempt 2/11 — retrying in 2s — 5s on this call" },
  },
  {
    name: "sustained-cadence second attempt visible immediately",
    gap: 3_000,
    children: 0,
    retry: retryWait({ attempt: 2, attemptCap: 11, delayMs: 46_000, errorClass: "rate_limit" }),
    expected: { level: "retrying", text: "rate limited — attempt 2/11 — retrying in 46s — 5s on this call" },
  },
  {
    name: "denominator uses attemptCap",
    gap: 30_000,
    children: 0,
    retry: retryWait({ attempt: 3, attemptCap: 4, delayMs: 5_000, errorClass: "rate_limit" }),
    expected: { level: "retrying", text: "rate limited — attempt 3/4 — retrying in 5s — 5s on this call" },
  },
  {
    name: "names fallback model",
    gap: 30_000,
    children: 0,
    retry: retryWait({ attempt: 1, attemptCap: 4, delayMs: 5_000, errorClass: "rate_limit", model: "gpt-5" }),
    expected: { level: "retrying", text: "rate limited (gpt-5) — attempt 1/4 — retrying in 5s — 5s on this call" },
  },
  {
    name: "inProgress replaces delay countdown",
    gap: 30_000,
    children: 0,
    retry: retryWait({ attempt: 9, attemptCap: 11, delayMs: 60_000, errorClass: "rate_limit", inProgress: true }),
    expected: { level: "retrying", text: "rate limited — attempt 9/11 — in progress — 5s on this call" },
  },
  {
    name: "exact waiting chip string",
    gap: 30_000,
    children: 0,
    retry: retryWait({ attempt: 3, attemptCap: 4, delayMs: 32_000, errorClass: "server", groupElapsedMs: 14 * 60_000 }),
    expected: { level: "retrying", text: "provider error — attempt 3/4 — retrying in 32s — 14m on this call" },
  },
  {
    name: "exact streaming chip string",
    gap: 30_000,
    children: 0,
    retry: retryWait({
      attempt: 3,
      attemptCap: 4,
      delayMs: 32_000,
      errorClass: "server",
      groupElapsedMs: 14 * 60_000,
      inProgress: true,
    }),
    expected: { level: "retrying", text: "provider error — attempt 3/4 — in progress — 14m on this call" },
  },
  {
    name: "attemptCap 0 omits denominator",
    gap: 30_000,
    children: 0,
    retry: retryWait({ attempt: 3, attemptCap: 0, delayMs: 5_000, errorClass: "server" }),
    expected: { level: "retrying", text: "provider error — attempt 3 — retrying in 5s — 5s on this call" },
  },
])("describeLiveness retry: $name", ({ gap, children, retry, expected }) => {
  expect(describeLiveness(gap, true, children, retry)).toEqual(expected);
});

test("describeLiveness: a retry is never stuck while a subagent runs", () => {
  const retry = retryWait({ attempt: 9, attemptCap: 11, delayMs: 60_000, errorClass: "rate_limit" });
  expect(describeLiveness(STUCK_AFTER_MS * 2, true, 1, retry).level).toBe("retrying");
});

test("describeLiveness: shows the retry group's elapsed time, per the current call rather than the whole turn", () => {
  const chip = (groupElapsedMs: number, gapMs: number) =>
    describeLiveness(
      gapMs,
      true,
      0,
      retryWait({ attempt: 9, attemptCap: 11, delayMs: 60_000, errorClass: "rate_limit", groupElapsedMs }),
    ).text;
  expect(chip(14 * 60_000, 30_000)).not.toBe(chip(5 * 60_000, 30_000));
  expect(chip(14 * 60_000, 30_000)).toBe(chip(14 * 60_000, 90_000));
});

// --- usage-limit wait -------------------------------------------------------

test.each([
  { name: "below quiet threshold (0ms)", gap: 0, active: true, children: 0, level: "quota" },
  { name: "below quiet threshold (19999ms)", gap: 19_999, active: true, children: 0, level: "quota" },
  { name: "pre-empts subagent wait", gap: 30_000, active: true, children: 3, level: "quota" },
  { name: "inactive thread shows nothing", gap: 30_000, active: false, children: 0, level: "none", text: null },
])("describeLiveness quota: $name", ({ gap, active, children, level, text }) => {
  const info = describeLiveness(gap, active, children, undefined, { remainingMs: 60_000, passedReset: false });
  expect(info.level).toBe(level);
  if (text !== undefined) expect(info.text).toBe(text);
});

test("describeLiveness: a known usage-limit wait explains the silence without stall escalation or raw seconds", () => {
  const info = describeLiveness(30_000, true, 0, undefined, { remainingMs: 21_600_000, passedReset: false });
  expect(info.level).toBe("quota");
  expect(info.quota?.passedReset).toBe(false);
  expect(info.quota?.remainingMs).toBe(21_600_000);
  expect(info.quota?.model).toBeUndefined();
  expect(info.quota?.elapsedMs).toBeUndefined();
  expect(info.text).not.toContain("21600s");

  const pastStuck = describeLiveness(STUCK_AFTER_MS * 2, true, 0, undefined, {
    remainingMs: 21_600_000,
    passedReset: false,
  });
  expect(pastStuck.level).toBe("quota");
  expect(pastStuck.text).not.toContain(formatExactGap(STUCK_AFTER_MS * 2));
});

test("describeLiveness: no quota wait leaves the ordinary quiet decision untouched", () => {
  expect(describeLiveness(30_000, true, 0).level).toBe("quiet");
});

test("describeLiveness: past the reset instant the wait reads pending with the same metadata", () => {
  const bare = describeLiveness(30_000, true, 0, undefined, { passedReset: true });
  expect(bare.level).toBe("quota");
  expect(bare.quota?.passedReset).toBe(true);

  const counting = describeLiveness(30_000, true, 0, undefined, {
    remainingMs: 21_600_000,
    passedReset: false,
    model: "gpt-5",
    elapsedMs: 14 * 60_000,
  });
  const pending = describeLiveness(30_000, true, 0, undefined, {
    passedReset: true,
    model: "gpt-5",
    elapsedMs: 14 * 60_000,
  });
  expect(counting.quota).toMatchObject({ model: "gpt-5", elapsedMs: 14 * 60_000, passedReset: false });
  expect(pending.quota).toMatchObject({ model: "gpt-5", elapsedMs: 14 * 60_000, passedReset: true });
});

test("formatRetryCause: a quota_exceeded class reads apart from a provider fault", () => {
  const quota = formatRetryCause("quota_exceeded");
  expect(quota).not.toBe(formatRetryCause(undefined));
  expect(quota).not.toBe(formatRetryCause("server_error"));
  expect(quota).not.toBe(formatRetryCause("rate_limit"));
});

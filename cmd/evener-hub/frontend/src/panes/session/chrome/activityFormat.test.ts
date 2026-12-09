import { expect, test } from "vitest";
import { activitySummary } from "../../../stores/sessionActivityTestUtils";
import {
  activityActionLabel,
  authoredIntentOf,
  compactJobHandle,
  firstCommandLine,
  formatUsagePair,
  isFailedStatus,
  jobStatusDisplay,
  jobStatusDotState,
  jobStatusStrip,
} from "./activityFormat";

test("Overview labels retain unknown activity instead of inventing a zero count", () => {
  const subagents = { known: true, total: 4, active: 3, failed: 0, completed: 1 };
  const labels = [
    activityActionLabel(undefined, subagents),
    activityActionLabel(activitySummary(), null),
    activityActionLabel(activitySummary(), { ...subagents, known: false }),
  ];
  for (const label of labels) expect(label).not.toMatch(/\d/);
});

// Subagents count at every depth (the subtree count, useSubagentCounts); jobs
// count for the session itself. The session's own delegate count is ignored.
test("Overview labels count subagents at every depth and the session's jobs", () => {
  const summary = activitySummary();
  summary.delegates = { known: true, total: 1, active: 1, failed: 0, completed: 0 };
  const subagents = { known: true, total: 4, active: 3, failed: 0, completed: 1 };
  // 3 subagents at every depth plus the session's 2 running jobs; the
  // session's own delegate is not counted again.
  expect(activityActionLabel(summary, subagents).match(/\d+/g)).toEqual(["5"]);
  subagents.active = 0;
  summary.jobs.active = 0;
  expect(activityActionLabel(summary, subagents).match(/\d+/g)).toEqual(["0"]);
  summary.jobs.known = false;
  expect(activityActionLabel(summary, subagents)).not.toMatch(/\d/);
});

test("formatUsagePair renders arrows with compact counts", () => {
  expect(formatUsagePair({ inputTokens: 41200, outputTokens: 6100 })).toBe("↑41.2K ↓6.1K");
  expect(formatUsagePair({ inputTokens: 900, outputTokens: 12 })).toBe("↑900 ↓12");
  expect(formatUsagePair(undefined)).toBeNull();
});

test("jobStatusDotState maps statuses onto StatusDot states", () => {
  expect(jobStatusDotState("running")).toBe("working");
  expect(jobStatusDotState("queued")).toBe("working");
  expect(jobStatusDotState("failed")).toBe("failed");
  expect(jobStatusDotState("exhausted")).toBe("failed");
  expect(jobStatusDotState("command_exited_nonzero", true)).toBe("failed");
  expect(jobStatusDotState("command_killed", true)).toBe("failed");
  expect(jobStatusDotState("blocked")).toBe("needs-you");
  expect(jobStatusDotState("completed", true)).toBe("ended");
  expect(jobStatusDotState("stopped")).toBe("ended");
  expect(jobStatusDotState("whatever")).toBe("idle");
});

test("isFailedStatus matches the danger set", () => {
  expect(isFailedStatus("failed")).toBe(true);
  expect(isFailedStatus("exhausted")).toBe(true);
  expect(isFailedStatus("command_exited_nonzero")).toBe(true);
  expect(isFailedStatus("command_killed")).toBe(true);
  expect(isFailedStatus("completed")).toBe(false);
});

test("jobStatusDisplay keeps raw machine words except the command outcomes", () => {
  expect(jobStatusDisplay("running")).toBe("running");
  expect(jobStatusDisplay("failed")).toBe("failed");
  expect(jobStatusDisplay("exhausted")).toBe("exhausted");
  // The two command outcomes get display words, distinct from each other.
  expect(jobStatusDisplay("command_exited_nonzero")).not.toBe("command_exited_nonzero");
  expect(jobStatusDisplay("command_killed")).not.toBe("command_killed");
  expect(jobStatusDisplay("command_exited_nonzero")).not.toBe(jobStatusDisplay("command_killed"));
});

test("jobStatusStrip states a live run's elapsed and quietness", () => {
  const now = Date.parse("2026-08-05T15:30:00Z");
  const live = {
    status: "running",
    startedAt: "2026-08-05T15:22:00Z",
    lastOutputAt: "2026-08-05T15:25:00Z",
    terminal: false,
  };
  expect(jobStatusStrip(live, now)).toBe("running 8m00s · quiet 5m");
  expect(jobStatusStrip({ ...live, lastOutputAt: "2026-08-05T15:29:40Z" }, now)).toBe("running 8m00s");
});

test("jobStatusStrip states a settled run's outcome, duration, and failing exit", () => {
  const now = Date.parse("2026-08-05T15:30:00Z");
  const settled = (exitCode?: number, endedAt = "2026-08-05T15:18:00Z") => ({
    status: "failed",
    startedAt: "2026-08-05T15:10:00Z",
    endedAt,
    terminal: true,
    exitCode,
  });
  expect(jobStatusStrip(settled(1), now)).toBe("failed after 8m00s · exit 1");
  // A zero exit drops: the outcome word already states the clean result.
  expect(jobStatusStrip(settled(0), now)).toBe("failed in 8m00s");
  // A settled record with no ended timestamp ("" parses to NaN) still states
  // the failing exit.
  expect(jobStatusStrip(settled(2, ""), now)).toBe("failed · exit 2");
  // An unparseable start is no strip at all.
  expect(jobStatusStrip({ ...settled(1), startedAt: "nope" }, now)).toBeUndefined();
});

test("compactJobHandle keeps a job readable by its id's final segment", () => {
  expect(compactJobHandle("job_sess_root_a1b2c3d4")).toBe("job a1b2c3d4");
  expect(compactJobHandle("weird")).toBe("job weird");
});

test("jobStatusStrip rejects a zero-sentinel timestamp", () => {
  const now = Date.parse("2026-08-05T15:30:00Z");
  const zeroTime = "0001-01-01T00:00:00Z";
  // A zero start states no elapsed time at all.
  expect(jobStatusStrip({ status: "running", startedAt: zeroTime, terminal: false }, now)).toBeUndefined();
  // A finish-only retained record serializes the zero sentinel as its end:
  // the outcome and the failing exit stay, the impossible duration does not.
  expect(
    jobStatusStrip(
      { status: "failed", startedAt: "2026-08-05T15:10:00Z", endedAt: zeroTime, terminal: true, exitCode: 2 },
      now,
    ),
  ).toBe("failed · exit 2");
});

test("authoredIntentOf drops a description that merely repeats the command", () => {
  // The daemon fills an absent description with the command at projection
  // time, so a repeated command is not intent the model stated.
  expect(authoredIntentOf({ description: "make lint", command: "make lint" })).toBeUndefined();
  // The daemon trims the command when it synthesizes the description, so a raw
  // command with a trailing newline repeats it just the same.
  expect(authoredIntentOf({ description: "make lint", command: "make lint\n" })).toBeUndefined();
  // The daemon trims the command when it synthesizes the description, so a raw
  // command with a trailing newline repeats it just the same.
  expect(authoredIntentOf({ description: "make lint", command: "make lint\n" })).toBeUndefined();
  expect(authoredIntentOf({ description: "release the lane", command: "make lint" })).toBe("release the lane");
  expect(authoredIntentOf({ description: "   ", command: "make lint" })).toBeUndefined();
  expect(authoredIntentOf({ command: "make lint" })).toBeUndefined();
});

test("firstCommandLine names a command's first line", () => {
  expect(firstCommandLine("make lint\n# second")).toBe("make lint");
  expect(firstCommandLine("\nmake lint")).toBeUndefined();
  expect(firstCommandLine(undefined)).toBeUndefined();
});

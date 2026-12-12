// @vitest-environment node
import { describe, expect, test } from "vitest";
import { cadenceStateFor, SIGNAL_STATES } from "./sessionStatus";

// cadenceStateFor reads both the raw ThreadStatus.type vocabulary a live
// ThreadModel carries (systemError, closed) and a navigation summary's
// normalized one (errored, ended).
describe("cadenceStateFor", () => {
  test.each([
    ["errored", "failed"],
    ["systemError", "failed"],
    ["awaiting", "idle"],
    ["active", "working"],
    ["warning", "needs-you"],
    ["restartRequired", "needs-you"],
    ["idle", "idle"],
    ["ended", "ended"],
    ["closed", "ended"],
    ["notLoaded", "idle"],
    ["", "idle"],
    ["some-unknown-future-state", "idle"],
  ] as const)("maps wire state %s to Cadence state %s", (wireState, expected) => {
    expect(cadenceStateFor(wireState)).toBe(expected);
  });

  test("a pending question keeps awaiting in the needs-you family", () => {
    expect(cadenceStateFor("awaiting", { askPending: true })).toBe("needs-you");
    expect(cadenceStateFor("awaiting", { approvalPending: true })).toBe("needs-you");
  });

  test("a rest waiting on running children draws the working signal", () => {
    expect(cadenceStateFor("idle", { runningChildren: true })).toBe("working");
    expect(cadenceStateFor("awaiting", { wakePending: true, runningChildren: true })).toBe("working");
  });

  test("a rest waiting only on a job or a watch stays in the idle cadence family", () => {
    expect(cadenceStateFor("idle", { wakePending: true, runningJobs: true, armedWatches: true })).toBe("idle");
    expect(SIGNAL_STATES.has(cadenceStateFor("idle", { wakePending: true }))).toBe(false);
  });

  test("running children never lift a needs-you class into working", () => {
    expect(cadenceStateFor("awaiting", { askPending: true, runningChildren: true })).toBe("needs-you");
    expect(cadenceStateFor("idle", { approvalPending: true, runningChildren: true })).toBe("needs-you");
  });
});

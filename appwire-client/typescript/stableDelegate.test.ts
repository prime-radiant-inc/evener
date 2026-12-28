import { expect, test } from "vitest";
import { activityAfter, delegateWaitText, delegateWorkText, joinDelegateState, revisionOf } from "./stableDelegate";

// The one rule every surface shares: a working row's newest tool intent
// stands in for the status word, and every other row state keeps the word the
// surface passed in -- so each client keeps its own status vocabulary.
test("a working row's intent stands in for the status word", () => {
  expect(delegateWorkText({ terminal: false, latestIntent: "Reading the board." }, "working")).toBe(
    "Reading the board.",
  );
});

test("a terminal row keeps the status word over a stale intent", () => {
  expect(
    delegateWorkText({ terminal: true, outcome: "completed", latestIntent: "Reading the board." }, "completed"),
  ).toBe("completed");
});

test("a row without a non-empty intent keeps the status word", () => {
  expect(delegateWorkText({ terminal: false }, "working")).toBe("working");
  expect(delegateWorkText({ latestIntent: "" }, "working")).toBe("working");
});

// The hold, not the count, decides whether a row reads as waiting. These assert
// the transition between states rather than the copy: which source supplies the
// text, and what it reverts to when the hold clears.
test("the drain hold, not the job count, supplies the wait text", () => {
  const held = { terminal: false, drainHeldByJobs: true, runningJobCount: 1 };
  expect(delegateWaitText(held)).not.toBe("");
  // Held outranks the intent: the intent stopped moving for the whole hold.
  expect(delegateWorkText({ ...held, latestIntent: "Reading." }, "working")).toBe(delegateWaitText(held));

  // A positive count with no hold is a delegate still working: it keeps both
  // its own intent and, without one, the status word.
  const working = { terminal: false, runningJobCount: 3 };
  expect(delegateWaitText(working)).toBe("");
  expect(delegateWorkText({ ...working, latestIntent: "Reading." }, "working")).toBe("Reading.");
  expect(delegateWorkText(working, "working")).toBe("working");
});

test("clearing the hold puts the intent and the status word back", () => {
  const intent = "Retrying the flaky search.";
  const held = { terminal: false, drainHeldByJobs: true, runningJobCount: 2, latestIntent: intent };
  expect(delegateWorkText(held, "working")).not.toBe(intent);

  // The same row once the drain has let go: the intent resumes, and with no
  // intent the status word does.
  const released = { ...held, drainHeldByJobs: false, runningJobCount: 0 };
  expect(delegateWorkText(released, "working")).toBe(intent);
  expect(delegateWorkText({ ...released, latestIntent: "" }, "working")).toBe("working");

  // A terminal row never claims a wait, whatever the hold flag last said.
  expect(delegateWaitText({ terminal: true, drainHeldByJobs: true, runningJobCount: 2 })).toBe("");
});

// The count phases the wait; it never changes whether there is one.
test("the job count phrases the hold and nothing more", () => {
  const one = delegateWaitText({ terminal: false, drainHeldByJobs: true, runningJobCount: 1 });
  const many = delegateWaitText({ terminal: false, drainHeldByJobs: true, runningJobCount: 4 });
  expect(one).not.toBe("");
  expect(many).not.toBe("");
  expect(one).not.toBe(many);
  // A hold with no countable job states no wait: the count is required to
  // phrase one, and an unphrased hold is not rendered at all.
  expect(delegateWaitText({ terminal: false, drainHeldByJobs: true })).toBe("");
});

// A coordinator parked in its finalization drain on open descendant subagents
// is waiting exactly as one parked on its own jobs is. The same hold gates it,
// so a running delegate with children keeps its intent: only the drain flag
// makes the count a wait.
test("a subagent hold reads as a wait, and its count phrases it", () => {
  const held = { terminal: false, drainHeldBySubagents: true, runningSubagentCount: 2 };
  const wait = delegateWaitText(held);
  expect(wait).not.toBe("");
  expect(wait).toContain("2");
  // Held outranks the frozen pre-drain intent.
  expect(delegateWorkText({ ...held, latestIntent: "Retrying the flaky search." }, "working")).toBe(wait);

  // Singular and plural are different claims about how many are still open.
  const one = delegateWaitText({ terminal: false, drainHeldBySubagents: true, runningSubagentCount: 1 });
  const many = delegateWaitText({ terminal: false, drainHeldBySubagents: true, runningSubagentCount: 4 });
  expect(one).not.toBe("");
  expect(many).not.toBe("");
  expect(one).not.toBe(many);
  expect(one).toContain("1");

  // The count alone is a delegate still working, not a wait.
  const working = { terminal: false, runningSubagentCount: 3 };
  expect(delegateWaitText(working)).toBe("");
  expect(delegateWorkText({ ...working, latestIntent: "Reading." }, "working")).toBe("Reading.");
  // A hold with nothing countable states no wait.
  expect(delegateWaitText({ terminal: false, drainHeldBySubagents: true })).toBe("");
  expect(delegateWaitText({ terminal: true, drainHeldBySubagents: true, runningSubagentCount: 2 })).toBe("");
});

// A delegate can be parked on both at once: its own shells and the descendants
// below it. Neither count may hide the other.
test("a hold on both jobs and subagents reports both counts", () => {
  const both = delegateWaitText({
    terminal: false,
    drainHeldByJobs: true,
    runningJobCount: 2,
    drainHeldBySubagents: true,
    runningSubagentCount: 3,
  });
  expect(both).not.toBe("");
  expect(both).toContain("2");
  expect(both).toContain("3");
  // It is a different claim from either half alone.
  expect(both).not.toBe(delegateWaitText({ terminal: false, drainHeldByJobs: true, runningJobCount: 2 }));
  expect(both).not.toBe(delegateWaitText({ terminal: false, drainHeldBySubagents: true, runningSubagentCount: 3 }));
});

// A caller that renders the waiting subagents expanded below the row passes
// omitSubagents so the row does not repeat them. The frozen pre-drain intent
// must NOT come back in their place: the delegate is still parked, and the
// intent stopped moving when the drain took the run.
test("omitting subagents leaves a subagent-only wait blank instead of the frozen intent", () => {
  const held = {
    terminal: false,
    drainHeldBySubagents: true,
    runningSubagentCount: 2,
    latestIntent: "Retrying the flaky search.",
  };
  expect(delegateWorkText(held, "working", { omitSubagents: true })).toBe("");

  // The jobs the caller is not rendering still show: only the subagent half is
  // omitted.
  const both = delegateWorkText({ ...held, drainHeldByJobs: true, runningJobCount: 1 }, "working", {
    omitSubagents: true,
  });
  expect(both).not.toBe("");
  expect(both).toContain("1");
  // Omitting the subagent half leaves exactly the job-only wait, whatever
  // words that wait is phrased with.
  expect(both).toBe(delegateWaitText({ terminal: false, drainHeldByJobs: true, runningJobCount: 1 }));

  // Nothing to omit when the drain holds no subagent: the intent stands.
  expect(
    delegateWorkText(
      { terminal: false, drainHeldBySubagents: false, runningSubagentCount: 0, latestIntent: "Reading." },
      "working",
      { omitSubagents: true },
    ),
  ).toBe("Reading.");
  // Nor is a terminal row affected by the option.
  expect(
    delegateWorkText(
      { terminal: true, outcome: "completed", drainHeldBySubagents: true, runningSubagentCount: 2 },
      "completed",
      { omitSubagents: true },
    ),
  ).toBe("completed");
});

interface ActivityAfterRow {
  name: string;
  candidate: string | undefined;
  current: string | undefined;
  expected: boolean;
}

const activityAfterRows: ActivityAfterRow[] = [
  {
    name: "a later timestamp wins",
    candidate: "2026-01-03T00:00:00Z",
    current: "2026-01-01T00:00:00Z",
    expected: true,
  },
  {
    name: "a timestamp one day later wins",
    candidate: "2026-01-02T00:00:00Z",
    current: "2026-01-01T00:00:00Z",
    expected: true,
  },
  {
    name: "an earlier timestamp loses",
    candidate: "2026-01-01T00:00:00Z",
    current: "2026-01-02T00:00:00Z",
    expected: false,
  },
  {
    name: "a later fraction below a millisecond wins",
    candidate: "2026-01-01T00:00:00.000900Z",
    current: "2026-01-01T00:00:00.000100Z",
    expected: true,
  },
  {
    name: "an earlier fraction below a millisecond loses",
    candidate: "2026-01-01T00:00:00.000500Z",
    current: "2026-01-01T00:00:00.000900Z",
    expected: false,
  },
  // Equal to the millisecond, later by one nanosecond.
  {
    name: "a fraction below a microsecond orders by nanosecond",
    candidate: "2026-01-01T00:00:00.000000002Z",
    current: "2026-01-01T00:00:00.000000001Z",
    expected: true,
  },
  // Date normalizes 31 February into March; the projector's parser rejects it.
  {
    name: "a calendar-invalid candidate never wins",
    candidate: "2026-02-31T00:00:00Z",
    current: "2026-01-01T00:00:00Z",
    expected: false,
  },
  // JS parses this one and the projector's RFC3339Nano does not, so it must not win.
  {
    name: "a Date.parse-only candidate never wins",
    candidate: "2026-01-02 00:00:00",
    current: "2026-01-01T00:00:00Z",
    expected: false,
  },
  {
    name: "a comma fraction candidate never orders",
    candidate: "2026-01-01T00:00:01,500Z",
    current: "2026-01-01T00:00:00.500Z",
    expected: false,
  },
  {
    name: "an unparseable candidate never wins",
    candidate: "not-a-date",
    current: "2026-01-01T00:00:00Z",
    expected: false,
  },
  {
    name: "a parseable candidate does not win against an unparseable current",
    candidate: "2026-02-02T00:00:00Z",
    current: "not-a-date",
    expected: false,
  },
  {
    name: "a missing candidate never wins",
    candidate: undefined,
    current: "2026-01-01T00:00:00Z",
    expected: false,
  },
  {
    name: "a missing current takes the candidate",
    candidate: "2026-01-01T00:00:00Z",
    current: undefined,
    expected: true,
  },
  {
    name: "an equal timestamp never wins",
    candidate: "2026-01-01T00:00:00Z",
    current: "2026-01-01T00:00:00Z",
    expected: false,
  },
];

test.each(activityAfterRows)("$name", ({ candidate, current, expected }) => {
  expect(activityAfter(candidate, current)).toBe(expected);
});

interface RevisionOfRow {
  name: string;
  value: number | undefined;
  expected: number;
}

const revisionOfRows: RevisionOfRow[] = [
  { name: "a revision number keeps its value", value: 5, expected: 5 },
  { name: "a missing revision counts as zero", value: undefined, expected: 0 },
  { name: "a NaN revision counts as zero", value: Number.NaN, expected: 0 },
  { name: "a non-number revision counts as zero", value: "not-a-number" as unknown as number, expected: 0 },
];

test.each(revisionOfRows)("$name", ({ value, expected }) => {
  expect(revisionOf(value)).toBe(expected);
});

interface DelegateJoinState {
  projectionRevision: number;
  status: string;
  latestActivityAt?: string;
}

interface DelegateJoinRow {
  name: string;
  incoming: DelegateJoinState;
  current: DelegateJoinState;
  incomingWins: boolean;
  expected: DelegateJoinState;
  keepsWinner: boolean;
}

const delegateJoinRows: DelegateJoinRow[] = [
  // Same revision, later activity
  {
    name: "an equal revision with a later incoming activity takes the later timestamp",
    incoming: { projectionRevision: 1, status: "idle", latestActivityAt: "2026-01-03T00:00:00Z" },
    current: { projectionRevision: 1, status: "running", latestActivityAt: "2026-01-01T00:00:00Z" },
    incomingWins: false,
    expected: { projectionRevision: 1, status: "running", latestActivityAt: "2026-01-03T00:00:00Z" },
    keepsWinner: false,
  },
  {
    name: "an equal revision with an earlier incoming activity keeps the current row",
    incoming: { projectionRevision: 1, status: "idle", latestActivityAt: "2026-01-01T00:00:00.000500Z" },
    current: { projectionRevision: 1, status: "idle", latestActivityAt: "2026-01-01T00:00:00.000900Z" },
    incomingWins: false,
    expected: { projectionRevision: 1, status: "idle", latestActivityAt: "2026-01-01T00:00:00.000900Z" },
    keepsWinner: true,
  },
  // Incoming with unparseable activity
  {
    name: "an unparseable incoming activity leaves the current activity",
    incoming: { projectionRevision: 1, status: "idle", latestActivityAt: "not-a-date" },
    current: { projectionRevision: 1, status: "idle", latestActivityAt: "2026-01-01T00:00:00Z" },
    incomingWins: false,
    expected: { projectionRevision: 1, status: "idle", latestActivityAt: "2026-01-01T00:00:00Z" },
    keepsWinner: true,
  },
  {
    name: "an unparseable incoming activity at the same revision keeps the current row",
    incoming: { projectionRevision: 1, status: "completed", latestActivityAt: "not-a-date" },
    current: { projectionRevision: 1, status: "completed", latestActivityAt: "2026-01-01T00:00:00Z" },
    incomingWins: false,
    expected: { projectionRevision: 1, status: "completed", latestActivityAt: "2026-01-01T00:00:00Z" },
    keepsWinner: true,
  },
  // no latestActivityAt
  {
    name: "a missing incoming activity leaves the current activity",
    incoming: { projectionRevision: 1, status: "idle" },
    current: { projectionRevision: 1, status: "idle", latestActivityAt: "2026-01-01T00:00:00Z" },
    incomingWins: false,
    expected: { projectionRevision: 1, status: "idle", latestActivityAt: "2026-01-01T00:00:00Z" },
    keepsWinner: true,
  },
  // no latestActivityAt
  {
    name: "a missing current activity takes the incoming activity",
    incoming: { projectionRevision: 1, status: "idle", latestActivityAt: "2026-01-01T00:00:00Z" },
    current: { projectionRevision: 1, status: "idle" },
    incomingWins: false,
    expected: { projectionRevision: 1, status: "idle", latestActivityAt: "2026-01-01T00:00:00Z" },
    keepsWinner: false,
  },
  // Same delegate again
  {
    name: "an identical row gives the winner itself",
    incoming: { projectionRevision: 1, status: "idle", latestActivityAt: "2026-01-01T00:00:00Z" },
    current: { projectionRevision: 1, status: "idle", latestActivityAt: "2026-01-01T00:00:00Z" },
    incomingWins: false,
    expected: { projectionRevision: 1, status: "idle", latestActivityAt: "2026-01-01T00:00:00Z" },
    keepsWinner: true,
  },
  {
    name: "a stale incoming row loses to the current row",
    incoming: { projectionRevision: 3, status: "running" },
    current: { projectionRevision: 5, status: "completed" },
    incomingWins: false,
    expected: { projectionRevision: 5, status: "completed" },
    keepsWinner: true,
  },
  {
    name: "a lower-revision incoming row's later activity advances only the timestamp",
    incoming: { projectionRevision: 3, status: "running", latestActivityAt: "2026-01-02T00:00:00Z" },
    current: { projectionRevision: 5, status: "completed", latestActivityAt: "2026-01-01T00:00:00Z" },
    incomingWins: false,
    expected: { projectionRevision: 5, status: "completed", latestActivityAt: "2026-01-02T00:00:00Z" },
    keepsWinner: false,
  },
  {
    name: "an incoming row with a higher revision wins the fields and keeps the current row's later activity",
    incoming: { projectionRevision: 6, status: "failed", latestActivityAt: "2026-01-01T00:00:00Z" },
    current: { projectionRevision: 5, status: "running", latestActivityAt: "2026-01-02T00:00:00Z" },
    incomingWins: true,
    expected: { projectionRevision: 6, status: "failed", latestActivityAt: "2026-01-02T00:00:00Z" },
    keepsWinner: false,
  },
  {
    name: "a calendar-invalid incoming activity leaves the current row",
    incoming: { projectionRevision: 3, status: "running", latestActivityAt: "2026-02-31T00:00:00Z" },
    current: { projectionRevision: 5, status: "completed", latestActivityAt: "2026-01-01T00:00:00Z" },
    incomingWins: false,
    expected: { projectionRevision: 5, status: "completed", latestActivityAt: "2026-01-01T00:00:00Z" },
    keepsWinner: true,
  },
  {
    name: "a sub-millisecond later incoming activity advances only the timestamp",
    incoming: { projectionRevision: 3, status: "running", latestActivityAt: "2026-01-01T00:00:00.000000002Z" },
    current: { projectionRevision: 5, status: "completed", latestActivityAt: "2026-01-01T00:00:00.000000001Z" },
    incomingWins: false,
    expected: { projectionRevision: 5, status: "completed", latestActivityAt: "2026-01-01T00:00:00.000000002Z" },
    keepsWinner: false,
  },
  {
    name: "a Date.parse-only incoming activity leaves the current row",
    incoming: { projectionRevision: 3, status: "running", latestActivityAt: "2026-01-02 00:00:00" },
    current: { projectionRevision: 5, status: "completed", latestActivityAt: "2026-01-01T00:00:00Z" },
    incomingWins: false,
    expected: { projectionRevision: 5, status: "completed", latestActivityAt: "2026-01-01T00:00:00Z" },
    keepsWinner: true,
  },
  {
    name: "a parseable incoming activity displaces an unparseable current one at a higher revision",
    incoming: { projectionRevision: 2, status: "completed", latestActivityAt: "2026-02-02T00:00:00Z" },
    current: { projectionRevision: 1, status: "completed", latestActivityAt: "not-a-date" },
    incomingWins: true,
    expected: { projectionRevision: 2, status: "completed", latestActivityAt: "2026-02-02T00:00:00Z" },
    keepsWinner: true,
  },
  {
    name: "a winning incoming row without activity takes the current row's parseable activity",
    incoming: { projectionRevision: 2, status: "completed" },
    current: { projectionRevision: 1, status: "completed", latestActivityAt: "2026-01-01T00:00:00.500Z" },
    incomingWins: true,
    expected: { projectionRevision: 2, status: "completed", latestActivityAt: "2026-01-01T00:00:00.500Z" },
    keepsWinner: false,
  },
];

test.each(delegateJoinRows)("$name", (row) => {
  const joined = joinDelegateState(row.incoming, row.current, row.incomingWins);
  expect(joined.projectionRevision).toBe(row.expected.projectionRevision);
  expect(joined.status).toBe(row.expected.status);
  expect(joined.latestActivityAt).toBe(row.expected.latestActivityAt);
  if (row.keepsWinner) expect(joined).toBe(row.incomingWins ? row.incoming : row.current);
});

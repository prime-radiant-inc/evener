import { describe, expect, it } from "vitest";
import { QUIET_AFTER_MS, STUCK_AFTER_MS } from "../../sessionActivity";
import type { NavigationSessionSummary } from "../../types.gen";
import {
  AGENT_QUIET_AFTER_MS,
  approvalRefs,
  bandOf,
  boardState,
  hostLabeler,
  hubTime,
  lastLine,
  liveBands,
  liveSummary,
  quietOrWorking,
  rowClassifier,
  stateWord,
  subagentChipText,
  summaryText,
  taskLine,
  usualPlace,
  waitingOnSubagents,
  waitingOnWatches,
  whyLine,
  workingActivity,
} from "./liveAttention";

const row = (ref: string, over: Partial<NavigationSessionSummary> = {}): NavigationSessionSummary => ({
  ref,
  host_id: "local",
  session_id: ref,
  title: ref,
  project: "evener",
  state: "idle",
  kind: "session",
  live: true,
  children: [],
  ...over,
});
const at = (minutes: number) => new Date(Date.UTC(2026, 8, 26, 12, minutes)).toISOString();
const never = () => false;

describe("a row's Board state (spec 13.1)", () => {
  it.each([
    [{ state: "errored" }, false, "failed"],
    [{ state: "restartRequired" }, false, "restartNeeded"],
    [{ state: "warning" }, false, "warning"],
    [{ state: "awaiting", ask_pending: true }, false, "question"],
    [{ state: "awaiting", ask_pending: true }, true, "question"],
    [{ state: "active" }, true, "approval"],
    [{ state: "active" }, false, "working"],
    // Awaiting without a question is a turn that merely finished: it rests
    // Idle (#2629).
    [{ state: "awaiting" }, false, "idle"],
    // A turn that ended otherwise rests Idle, seen or not: the row's blue
    // dot says whether anything is new (#4093).
    [{ state: "idle" }, false, "idle"],
    [{ state: "idle", dormant: true }, false, "idle"],
    [{ state: "ended" }, false, "shutDown"],
    [{ state: "notLoaded" }, false, "shutDown"],
    [{ state: "ended", offline: true }, false, "shutDown"],
    [{ state: "active", offline: true }, false, "shutDown"],
    [{ state: "active", offline: true }, true, "shutDown"],
    [{ state: "awaiting", ask_pending: true, offline: true }, false, "shutDown"],
    [{ state: "active", approval_pending: true }, false, "approval"],
    [{ state: "active", offline: true, approval_pending: true }, false, "shutDown"],
    [{ state: "awaiting", ask_pending: true, approval_pending: true }, false, "question"],
    [{ state: "awaiting", approval_pending: true }, false, "approval"],
    [{ state: "awaiting", awaiting_answer: true }, false, "awaitingAnswer"],
    [{ state: "awaiting", awaiting_answer: true, ask_pending: true }, false, "question"],
    [{ state: "awaiting", awaiting_answer: true, approval_pending: true }, false, "approval"],
    [{ state: "awaiting", awaiting_answer: true, offline: true }, false, "shutDown"],
    [{ state: "active", awaiting_answer: true }, false, "working"],
    [{ state: "idle", awaiting_answer: true }, false, "idle"],
    [{ state: "warning", awaiting_answer: true }, false, "warning"],
    [{ state: "errored", awaiting_answer: true }, false, "failed"],
    [{ state: "errored", approval_pending: true }, false, "failed"],
    // A rest that owns a wake source is waiting: the hub's own flag, or the
    // job, watch and child counts an older hub already sends.
    [{ state: "idle", wake_pending: true }, false, "waiting"],
    [{ state: "idle", running_job_count: 1 }, false, "waiting"],
    [{ state: "idle", armed_watch_count: 2 }, false, "waiting"],
    [{ state: "awaiting", wake_pending: true }, false, "waiting"],
    // A pending approval outranks any wake fact, and an in-flight turn keeps
    // working beside one.
    [{ state: "idle", wake_pending: true }, true, "approval"],
    [{ state: "active", wake_pending: true }, false, "working"],
    // A nonblocking warning keeps yielding to the live work behind it.
    [{ state: "warning", running_job_count: 1 }, false, "working"],
    [{ state: "warning", armed_watch_count: 1 }, false, "working"],
  ] as const)("%o, approval %s → %s", (over, approval, expected) => {
    expect(boardState(row("s", over), approval)).toBe(expected);
  });

  it.each([
    [{ state: "errored", ask_pending: true, approval_pending: true }, "failed"],
    [{ state: "awaiting", ask_pending: true }, "question"],
    [{ state: "active", approval_pending: true }, "approval"],
    [{ state: "errored", offline: true, ask_pending: true, approval_pending: true }, "shutDown"],
    [{ state: "active", ask_pending: true }, "working"],
    // Running children never demote an awaited answer out of Needs you.
    [{ state: "awaiting", awaiting_answer: true }, "awaitingAnswer"],
  ] as const)("keeps own-session attention %o with failed delegates", (over, expected) => {
    expect(boardState(row("s", { ...over, subagents: { running: 0, failed: 3, done: 0 } }), false)).toBe(expected);
  });

  it("keeps own errors ahead of questions and approvals while delegate failures stay outside Needs you", () => {
    const settled = { running: 0, failed: 3, done: 0 };
    const bands = liveBands(
      [
        row("question", { state: "awaiting", ask_pending: true, updated_at: at(1), subagents: settled }),
        row("error", { state: "errored", ask_pending: true, updated_at: at(8), subagents: settled }),
        row("approval", { state: "active", approval_pending: true, updated_at: at(2), subagents: settled }),
        row("working", { state: "active", ask_pending: true, subagents: settled }),
        row("offline", { state: "errored", offline: true, ask_pending: true, subagents: settled }),
      ],
      [],
      never,
    );
    expect(bands.needsYou.map((item) => [item.row.ref, item.state])).toEqual([
      ["error", "failed"],
      ["question", "question"],
      ["approval", "approval"],
    ]);
    expect(bands.working.map((item) => item.row.ref)).toEqual(["working"]);
  });

  it.each([
    [{ state: "idle" }, false, "waiting"],
    // Running children keep a finished turn from resting for good.
    [{ state: "awaiting" }, false, "waiting"],
    [{ state: "idle", dormant: true }, false, "waiting"],
    [{ state: "warning" }, false, "working"],
    [{ state: "warning", ask_pending: true }, false, "warning"],
    [{ state: "warning", approval_pending: true }, false, "warning"],
    [{ state: "warning" }, true, "warning"],
    [{ state: "awaiting", ask_pending: true }, false, "question"],
    [{ state: "idle", approval_pending: true }, false, "approval"],
    [{ state: "idle" }, true, "approval"],
    [{ state: "errored" }, false, "failed"],
    [{ state: "restartRequired" }, false, "restartNeeded"],
    [{ state: "idle", offline: true }, false, "shutDown"],
    [{ state: "ended" }, false, "shutDown"],
    [{ state: "notLoaded" }, false, "shutDown"],
    [{ state: "idle", live: false }, false, "idle"],
    [{ state: "idle", kind: "subagent" }, false, "idle"],
    [{ state: "idle", kind: "fork" }, false, "idle"],
    [{ state: "idle", kind: "cluster" }, false, "idle"],
    [{ state: "active", kind: "subagent" }, false, "working"],
  ] as const)("mixed running/failed children, %o, approval %s → %s", (over, approval, expected) => {
    const parent = row("s", { subagents: { running: 1, failed: 1, done: 0 }, ...over });
    expect(boardState(parent, approval)).toBe(expected);
  });

  it.each([
    [{ subagents: { running: 1, failed: 0, done: 0 } }, "waiting"],
    [{ subagents: { running: 0, failed: 1, done: 1 } }, "idle"],
    [{ state: "errored", subagents: { running: 0, failed: 1, done: 1 } }, "failed"],
    [{}, "idle"],
    [{ children: Array.of(row("child", { state: "active", kind: "subagent" })) }, "idle"],
  ] as const)("only the compact live tally contributes work, %o → %s", (over, expected) => {
    expect(boardState(row("s", over), false)).toBe(expected);
  });

  it.each([
    ["failed", "Failed"],
    ["question", "Question"],
    ["approval", "Approval"],
    ["awaitingAnswer", "Waiting for you"],
    ["warning", "Warning"],
    ["restartNeeded", "Restart needed"],
    ["working", "Working"],
    ["waiting", "Waiting"],
    ["idle", "Idle"],
    ["shutDown", "Shut down"],
  ] as const)("names %s as %s", (state, word) => {
    expect(stateWord(state)).toBe(word);
  });
});

describe("hub timestamps", () => {
  it("reads the hub's ISO time and nothing else", () => {
    expect(hubTime(at(5))).toBe(Date.UTC(2026, 8, 26, 12, 5));
    expect(hubTime(undefined)).toBeNull();
    expect(hubTime(null)).toBeNull();
    expect(hubTime("")).toBeNull();
    expect(hubTime("not a time")).toBeNull();
  });
});

describe("approvals inferred from the needs_you section", () => {
  it("is every row there for no reason its state gives", () => {
    const section = [
      row("a", { state: "awaiting" }),
      row("b", { state: "warning" }),
      row("c", { state: "restartRequired" }),
      row("d", { state: "errored" }),
      row("e", { state: "active" }),
      row("f", { state: "idle" }),
    ];
    expect([...approvalRefs(section)].sort()).toEqual(["e", "f"]);
  });
});

describe("Live bands (spec 7.1)", () => {
  it.each([
    ["failed", "needsYou"],
    ["question", "needsYou"],
    ["approval", "needsYou"],
    ["awaitingAnswer", "needsYou"],
    ["warning", "needsYou"],
    ["restartNeeded", "needsYou"],
    ["working", "working"],
    ["waiting", "working"],
    ["idle", "idle"],
    ["shutDown", null],
  ] as const)("%s → %s", (state, band) => {
    expect(bandOf(state)).toBe(band);
  });

  // The wake facts an older hub sends (no wake_pending) and the hub's own
  // flag file a rest the same way.
  const restsThatWillWake = (hubFlag: boolean) => [
    row("children", {
      state: "idle",
      subagents: { running: 2, failed: 0, done: 0 },
      wake_pending: hubFlag || undefined,
      turn_ended_at: at(7),
    }),
    row("job", { state: "idle", running_job_count: 1, wake_pending: hubFlag || undefined, turn_ended_at: at(9) }),
    row("watch", { state: "idle", armed_watch_count: 1, wake_pending: hubFlag || undefined, turn_ended_at: at(3) }),
    row("finished", {
      state: "awaiting",
      running_job_count: 1,
      wake_pending: hubFlag || undefined,
      turn_ended_at: at(5),
    }),
  ];

  it.each([
    ["the hub's wake_pending flag", true],
    ["an older hub's counts alone", false],
  ])("files a rest that will wake in Working, as waiting, from %s", (_, hubFlag) => {
    const live = [
      row("dead-new", { state: "idle", turn_ended_at: at(10) }),
      ...restsThatWillWake(hubFlag),
      row("dead-old", { state: "idle", turn_ended_at: at(1) }),
    ];
    const bands = liveBands(live, [], never);
    expect(bands.working.map((item) => [item.row.ref, item.state])).toEqual([
      ["job", "waiting"],
      ["children", "waiting"],
      ["finished", "waiting"],
      ["watch", "waiting"],
    ]);
    expect(bands.idle.map((item) => item.row.ref)).toEqual(["dead-new", "dead-old"]);
    expect(bands.needsYou).toEqual([]);
  });

  it("files a rest the hub flags as waking with no count behind it in Working", () => {
    const bands = liveBands([row("flagged", { state: "idle", wake_pending: true })], [], never);
    expect(bands.working.map((item) => [item.row.ref, item.state])).toEqual([["flagged", "waiting"]]);
  });

  it("leads Working with the sessions whose own turn runs, stuck first, then the waiting rests newest-ended first", () => {
    const live = [
      row("wait-old", { state: "idle", wake_pending: true, turn_ended_at: at(2), updated_at: at(20) }),
      row("work-a", { state: "active", updated_at: at(1) }),
      row("wait-new", { state: "idle", running_job_count: 1, turn_ended_at: at(8), updated_at: at(9) }),
      row("work-b-stuck", { state: "active", updated_at: at(3) }),
      row("work-c", { state: "active", updated_at: at(4) }),
      // A waiting rest the activity read calls stuck still follows every
      // active turn: its own turn is over.
      row("wait-mid-stuck", { state: "idle", armed_watch_count: 1, turn_ended_at: at(5) }),
    ];
    const isStuck = (r: NavigationSessionSummary) => r.ref.endsWith("-stuck");
    expect(liveBands(live, [], never, isStuck).working.map((item) => item.row.ref)).toEqual([
      "work-b-stuck",
      "work-a",
      "work-c",
      "wait-new",
      "wait-mid-stuck",
      "wait-old",
    ]);
  });

  it("keeps a session blocked on a person in Needs you whatever will wake it", () => {
    const wake = {
      wake_pending: true,
      running_job_count: 1,
      armed_watch_count: 1,
      subagents: { running: 3, failed: 0, done: 0 },
    };
    const live = [
      row("question", { state: "awaiting", ask_pending: true, ...wake }),
      row("answer", { state: "awaiting", awaiting_answer: true, ...wake }),
      row("approval", { state: "idle", approval_pending: true, ...wake }),
      row("restart", { state: "restartRequired", ...wake }),
      row("failed", { state: "errored", ...wake }),
    ];
    const bands = liveBands(live, [], never);
    expect(bands.needsYou.map((item) => item.row.ref).sort()).toEqual(
      ["answer", "approval", "failed", "question", "restart"].sort(),
    );
    expect(bands.working).toEqual([]);
    expect(bands.idle).toEqual([]);
  });

  it("sorts Needs you by failed, then question or approval, then warning or restart-needed, then oldest first", () => {
    // Every row is newer than each row in the bands below it, ages interleave
    // within a band, and the rows arrive newest first: age order, arrival
    // order and any merged or split band would each give a different sequence.
    const live = [
      row("f-new", { state: "errored", updated_at: at(8) }),
      row("f-old", { state: "errored", updated_at: at(7) }),
      row("q-new", { state: "awaiting", ask_pending: true, updated_at: at(6) }),
      row("a", { state: "active", approval_pending: true, updated_at: at(5) }),
      row("q-old", { state: "awaiting", ask_pending: true, updated_at: at(4) }),
      row("w-new", { state: "warning", updated_at: at(3) }),
      row("r", { state: "restartRequired", updated_at: at(2) }),
      row("w-old", { state: "warning", updated_at: at(1) }),
    ];
    const needsYou = liveBands(live, [], never).needsYou.map((item) => item.row.ref);
    expect(needsYou).toEqual(["f-old", "f-new", "q-old", "a", "q-new", "w-old", "r", "w-new"]);
  });

  it("ranks an awaited answer with questions and approvals, above a warning or restart-needed", () => {
    const live = [
      row("failed", { state: "errored", updated_at: at(9) }),
      row("answer", { state: "awaiting", awaiting_answer: true, updated_at: at(2) }),
      row("question", { state: "awaiting", ask_pending: true, updated_at: at(1) }),
      row("approval", { state: "active", approval_pending: true, updated_at: at(3) }),
      row("warning", { state: "warning", updated_at: at(8) }),
    ];
    const needsYou = liveBands(live, [], never).needsYou.map((item) => item.row.ref);
    expect(needsYou).toEqual(["failed", "question", "answer", "approval", "warning"]);
  });

  // boardState's mark precedence returns "warning"/"restartNeeded" for these
  // rows before it ever looks at ask_pending/approval_pending, so ranking by
  // mark alone would bury a row the hub still counts as blocked on you under
  // every plain warning row, however old. The band must read the flags
  // directly instead. A restart need outranks an approval, as in the hub.
  it("a warning that also carries ask_pending sorts in the middle band, above an older plain warning", () => {
    const bands = liveBands(
      [
        row("w-plain", { state: "warning", updated_at: at(5) }),
        row("w-asking", { state: "warning", ask_pending: true, updated_at: at(30) }),
      ],
      [],
      never,
    );
    expect(bands.needsYou.map((item) => item.row.ref)).toEqual(["w-asking", "w-plain"]);
    // The mark itself is untouched: it still reads Warning, not Question.
    expect(bands.needsYou.find((item) => item.row.ref === "w-asking")?.state).toBe("warning");
  });

  it("a restart-needed row with a stale approval_pending stays in the last band, below a genuine question", () => {
    const bands = liveBands(
      [
        row("r-stale", { state: "restartRequired", approval_pending: true, updated_at: at(1) }),
        row("q", { state: "awaiting", ask_pending: true, updated_at: at(30) }),
        row("r-plain", { state: "restartRequired", updated_at: at(5) }),
      ],
      [],
      never,
    );
    expect(bands.needsYou.map((item) => item.row.ref)).toEqual(["q", "r-stale", "r-plain"]);
    expect(bands.needsYou.find((item) => item.row.ref === "r-stale")?.state).toBe("restartNeeded");
  });

  // A hub that predates S2a never sends approval_pending; approvalRefs infers
  // the approval from needs_you section membership instead (the row's raw
  // approval_pending is absent). That inferred approval must still land in
  // the middle band, not fall to "everything else" for lack of the raw flag.
  it("an approval inferred from the needs_you section (no raw approval_pending) still sorts in the middle band", () => {
    const bands = liveBands(
      [row("w", { state: "warning", updated_at: at(30) }), row("inferred", { state: "active", updated_at: at(1) })],
      [row("inferred", { state: "active" })],
      never,
    );
    expect(bands.needsYou.map((item) => item.row.ref)).toEqual(["inferred", "w"]);
  });

  it("orders Idle newest first, seen or not, and keeps the hub's order for Working", () => {
    const live = [
      row("work-b", { state: "active", updated_at: at(1) }),
      row("done-old", { state: "idle", updated_at: at(2) }),
      row("work-a", { state: "active", updated_at: at(40) }),
      row("done-new", { state: "idle", updated_at: at(50) }),
      row("seen-old", { state: "idle", updated_at: at(3) }),
      row("seen-new", { state: "idle", updated_at: at(4) }),
    ];
    const seen = (r: NavigationSessionSummary) => r.ref.startsWith("seen");
    const bands = liveBands(live, [], seen);
    expect(bands.working.map((item) => item.row.ref)).toEqual(["work-b", "work-a"]);
    expect(bands.idle.map((item) => [item.row.ref, item.unseen])).toEqual([
      ["done-new", true],
      ["seen-new", false],
      ["seen-old", false],
      ["done-old", true],
    ]);
  });

  it("dots a live session with anything new since you last looked, and nothing else (Jesse's ruling)", () => {
    const live = [
      row("work-hub-unseen", { state: "active", unseen: true, turn_ended_at: at(1) }),
      row("work-device-unseen", { state: "active" }),
      row("work-moved", { state: "active" }),
      row("ask-unseen", { state: "awaiting", ask_pending: true }),
      row("done-unseen", { state: "idle" }),
      row("seen-moved", { state: "idle" }),
      row("never-ran", { state: "idle", dormant: true }),
      row("offline-unseen", { state: "idle", offline: true }),
      row("seen-work", { state: "active" }),
    ];
    const seen = (r: NavigationSessionSummary) => r.ref.startsWith("seen");
    const moved = (r: NavigationSessionSummary) => r.ref === "work-moved" || r.ref === "seen-moved";
    const bands = liveBands(live, [], seen, () => false, moved);
    const dotted = [...bands.needsYou, ...bands.working, ...bands.idle]
      .filter((item) => item.unseen)
      .map((item) => item.row.ref)
      .sort();
    // A working row reads the hub alone: its own unseen flag or motion after
    // its seen mark, never this device's fallback.
    expect(dotted).toEqual(["ask-unseen", "done-unseen", "seen-moved", "work-hub-unseen", "work-moved"]);
  });

  it("dots no session that isn't live, is offline, or has never run, however new its output", () => {
    const classify = rowClassifier(
      [],
      () => false,
      () => true,
    );
    for (const over of [
      { state: "ended", live: false },
      { state: "idle", live: false },
      { state: "idle", offline: true },
      { state: "notLoaded" },
      { state: "idle", dormant: true },
    ] as const) {
      expect(classify(row("r", over)).unseen).toBe(false);
    }
  });

  // A pinned, archived, still-running session still appears on the Board
  // while it runs (its pin keeps it reachable), but the rail files it as
  // archived, so it is new to no one: it gets no blue dot (#4199).
  it("dots no session the rail files as archived, however new its output (issue #4199)", () => {
    const classify = rowClassifier(
      [],
      () => false,
      () => true,
    );
    expect(classify(row("pinned-archived", { state: "active", archived: true, turn_ended_at: at(1) })).unseen).toBe(
      false,
    );
    // The same row without the archived fact still dots: the flag is what
    // suppresses it, not the turn end or the motion alone.
    expect(classify(row("pinned-live", { state: "active", turn_ended_at: at(1) })).unseen).toBe(true);
  });

  it("reads an active session's turn from the hub alone, with this phone's pending marks", () => {
    const moved = () => false;
    // The hub decides a row with a turn end: seen through this phone's mark.
    const hubSeen = rowClassifier([], () => true, moved);
    expect(
      hubSeen(row("asking", { state: "active", ask_pending: true, turn_ended_at: at(1), unseen: true })).unseen,
    ).toBe(false);
    // Without a turn end the device's markers never dot an active row.
    const deviceUnseen = rowClassifier([], () => false, moved);
    expect(deviceUnseen(row("approval", { state: "active", approval_pending: true })).unseen).toBe(false);
  });

  it("floats a may-be-stuck session to the top of Working when isStuck is given (spec 7.1, S5)", () => {
    const live = [
      row("work-a", { state: "active", updated_at: at(1) }),
      row("work-b-stuck", { state: "active", updated_at: at(2) }),
      row("work-c", { state: "active", updated_at: at(3) }),
      row("work-d-stuck", { state: "active", updated_at: at(4) }),
    ];
    const isStuck = (r: NavigationSessionSummary) => r.ref.endsWith("-stuck");
    const bands = liveBands(live, [], () => false, isStuck);
    // Both stuck rows float up, keeping their own relative (hub) order;
    // the rest keep theirs too.
    expect(bands.working.map((item) => item.row.ref)).toEqual(["work-b-stuck", "work-d-stuck", "work-a", "work-c"]);
  });

  it("keeps the hub's order for Working when isStuck is omitted, same as before S5", () => {
    const live = [
      row("work-a", { state: "active", updated_at: at(1) }),
      row("work-b", { state: "active", updated_at: at(2) }),
    ];
    expect(liveBands(live, [], () => false).working.map((item) => item.row.ref)).toEqual(["work-a", "work-b"]);
  });

  it("orders Idle by when the turn ended, falling back to updated_at, and leaves Needs you alone", () => {
    const live = [
      // Renamed lately, but its turn ended long ago.
      row("done-renamed", { state: "idle", updated_at: at(59), turn_ended_at: at(10), unseen: true }),
      row("done-ended", { state: "idle", updated_at: at(20), turn_ended_at: at(30), unseen: true }),
      row("done-older-hub", { state: "idle", updated_at: at(20) }),
      row("seen-renamed", { state: "idle", updated_at: at(58), turn_ended_at: at(1) }),
      row("seen-ended", { state: "idle", updated_at: at(2), turn_ended_at: at(40) }),
      row("seen-garbled", { state: "idle", updated_at: at(5), turn_ended_at: "not a time" }),
      row("f-ended-late", { state: "errored", updated_at: at(5), turn_ended_at: at(50) }),
      row("f-ended-early", { state: "errored", updated_at: at(6), turn_ended_at: at(1) }),
    ];
    const seen = (r: NavigationSessionSummary) => r.ref.startsWith("seen");
    const bands = liveBands(live, [], seen);
    expect(bands.idle.map((item) => item.row.ref)).toEqual([
      "seen-ended",
      "done-ended",
      "done-older-hub",
      "done-renamed",
      "seen-garbled",
      "seen-renamed",
    ]);
    expect(bands.needsYou.map((item) => item.row.ref)).toEqual(["f-ended-late", "f-ended-early"]);
  });

  it("sorts a row with a missing or unreadable updated_at as the oldest", () => {
    const live = [
      row("done-dated", { state: "idle", updated_at: at(10) }),
      row("done-missing", { state: "idle" }),
      row("done-garbled", { state: "idle", updated_at: "not a time" }),
      row("failed-dated", { state: "errored", updated_at: at(10) }),
      row("failed-missing", { state: "errored" }),
    ];
    const bands = liveBands(live, [], never);
    expect(bands.idle.map((item) => item.row.ref)).toEqual(["done-dated", "done-garbled", "done-missing"]);
    expect(bands.needsYou.map((item) => item.row.ref)).toEqual(["failed-missing", "failed-dated"]);
  });

  it("shows a session that needs you even when it sits past the Live pages loaded so far", () => {
    const bands = liveBands(
      [row("loaded", { state: "active" })],
      [row("later", { state: "awaiting", ask_pending: true })],
      never,
    );
    expect(bands.needsYou.map((item) => item.row.ref)).toEqual(["later"]);
  });

  it("marks an approval from the section on the Live copy of the row", () => {
    const bands = liveBands(
      [row("x", { state: "active", children: [row("child", { state: "active" })] })],
      [row("x", { state: "active" })],
      never,
    );
    expect(bands.needsYou).toHaveLength(1);
    expect(bands.needsYou[0]?.state).toBe("approval");
    expect(bands.needsYou[0]?.row.children).toHaveLength(1);
  });

  it("leaves shut-down rows to Projects", () => {
    const bands = liveBands([row("gone", { state: "ended" })], [], never);
    expect(Object.values(bands).flat()).toEqual([]);
  });
});

describe("the Live summary line", () => {
  it("shows only when at least two bands have sessions", () => {
    expect(liveSummary(liveBands([row("a", { state: "active" })], [], never))).toBeNull();
    expect(liveSummary(liveBands([row("a", { state: "active" }), row("b", { state: "errored" })], [], never))).toEqual({
      needsYou: 1,
      working: 1,
      idle: 0,
    });
  });

  it("says each count, agreeing in number for Needs you", () => {
    for (const [band, count] of [
      ["needsYou", 1],
      ["needsYou", 4],
      ["working", 9],
      ["idle", 3],
    ] as const)
      expect(summaryText(band, count)).toMatch(new RegExp(`^${count} `));
    // One session needs you; several need you: the words around the count differ.
    expect(summaryText("needsYou", 1).slice(1)).not.toBe(summaryText("needsYou", 4).slice(1));
    expect(summaryText("needsYou", 4).slice(1)).toBe(summaryText("needsYou", 7).slice(1));
  });
});

describe("a running agent's last words", () => {
  it("reads Working until 20 seconds pass without an update, then Quiet", () => {
    expect(AGENT_QUIET_AFTER_MS).toBe(20_000);
    // Under the threshold it says the same as an agent that just spoke.
    expect(quietOrWorking(19_999)).toBe(quietOrWorking(0));
    expect(quietOrWorking(20_000)).not.toBe(quietOrWorking(0));
    // Quiet says for how long.
    expect(quietOrWorking(20_000)).toContain("20s");
  });
});

describe("why lines on the fallbacks (spec 7.2, 18)", () => {
  it.each([
    ["failed", "danger"],
    ["question", "attention"],
    ["approval", "attention"],
    ["awaitingAnswer", "attention"],
    ["warning", "attention"],
    ["restartNeeded", "attention"],
  ] as const)("%s", (state, hue) => {
    const line = whyLine({ row: row("s"), state });
    // The state's word, in its hue, then the reason.
    expect(line).toMatchObject({ kind: "reason", hue, word: stateWord(state) });
    expect(line?.text).not.toBe("");
  });

  it("gives each attention state its own reason", () => {
    const states = ["failed", "question", "approval", "awaitingAnswer", "warning", "restartNeeded"] as const;
    expect(new Set(states.map((state) => whyLine({ row: row("s"), state })?.text)).size).toBe(states.length);
  });

  // A working session whose model call waits out a usage limit until a
  // known reset resumes by itself: while that time is ahead its line says so;
  // past it the line says the retry is pending while the row's summary still
  // names the wait — the daemon serves the wait's summary until the wake, a
  // turn boundary, or the wait's end clears it.
  it.each([
    ["ahead", 90 * 60_000, true],
    ["passed", -60_000, true],
  ] as const)(
    "a working row whose quota wait resume time is %s (%d ms away) has the quota line: %s",
    (_when, offsetMs, quota) => {
      const failure = {
        title: "Usage limit reached",
        cause_kind: "provider",
        status: 429,
        resumes_at: new Date(Date.now() + offsetMs).toISOString(),
      };
      expect(whyLine({ row: row("s", { state: "active", failure }), state: "working" })?.kind === "quota").toBe(quota);
    },
  );

  it("has none for Idle", () => {
    expect(whyLine({ row: row("s"), state: "idle" })).toBeNull();
  });

  it("says what will wake a waiting rest, from the row's own evidence", () => {
    // Subagents lead: a person can watch them finish.
    const agents = row("s", {
      state: "idle",
      wake_pending: true,
      subagents: { running: 2, failed: 0, done: 0 },
      running_job_count: 1,
      armed_watch_count: 3,
    });
    expect(whyLine({ row: agents, state: "waiting" })).toEqual({
      kind: "subagents",
      text: waitingOnSubagents(2),
    });
    // Then the running job's intent or command.
    const stated = row("s", {
      state: "idle",
      running_job_count: 1,
      running_job_intent: "Checking the rail's row tests.",
      armed_watch_count: 3,
    });
    expect(whyLine({ row: stated, state: "waiting" })).toEqual({
      kind: "job",
      text: "Checking the rail's row tests.",
    });
    const bare = row("s", {
      state: "idle",
      running_job_count: 1,
      running_job_command: "go test ./agent/...",
    });
    expect(whyLine({ row: bare, state: "waiting" })).toMatchObject({
      kind: "job",
      text: expect.stringContaining("go test ./agent/..."),
    });
    // Then the armed watch count.
    const watched = row("s", { state: "idle", wake_pending: true, armed_watch_count: 2, watch_count: 5 });
    expect(whyLine({ row: watched, state: "waiting" })).toEqual({
      kind: "watches",
      text: waitingOnWatches(2),
    });
    // A wake fact the row cannot name - the ordinary-subagent case the hub
    // flags but the row counts no fields for - says only that it waits.
    const unnamed = row("s", { state: "idle", wake_pending: true });
    expect(whyLine({ row: unnamed, state: "waiting" })).toEqual({
      kind: "state",
      text: stateWord("waiting"),
    });
  });

  it("says what a working session is doing with what the row carries", () => {
    const one = row("s", { state: "active", subagents: { running: 1, failed: 0, done: 0 } });
    expect(workingActivity(one).kind).toBe("subagents");
    const three = row("s", { state: "active", subagents: { running: 3, failed: 0, done: 0 } });
    expect(workingActivity(three)).toMatchObject({ kind: "subagents", text: expect.stringContaining("3") });
    expect(workingActivity(three).text).not.toBe(workingActivity(one).text);
    const running = row("s", {
      state: "active",
      running_job_count: 1,
      running_job_command: "go test ./agent/...",
    });
    expect(workingActivity(running)).toMatchObject({
      kind: "job",
      text: expect.stringContaining("go test ./agent/..."),
    });
    // A settled tally (no running) leaves the command or the state's word to say it.
    expect(workingActivity(row("s", { state: "active", subagents: { running: 0, failed: 1, done: 11 } })).kind).toBe(
      "state",
    );
    // With nothing more to say, the line is the state's own word, which the
    // row's label then speaks once (BoardRow).
    expect(workingActivity(row("s", { state: "active" }))).toEqual({ kind: "state", text: stateWord("working") });
    expect(whyLine({ row: running, state: "working" })).toEqual(workingActivity(running));
  });

  it("words only running subagents in the native chip", () => {
    const cases: Array<[{ running: number; failed: number }, string]> = [
      [{ running: 2, failed: 0 }, "2 running"],
      [{ running: 0, failed: 3 }, ""],
      [{ running: 2, failed: 3 }, "2 running"],
    ];
    for (const [tally, expected] of cases) expect(subagentChipText(tally)).toBe(expected);
  });
});

describe("the working why line reads S5's activity (spec 7.1, 13.1)", () => {
  const minutes = [0, 0, 0, 0, 0, 0, 0];
  const working = row("s", { state: "active" });
  const kindOf = (line: ReturnType<typeof whyLine>) => line?.kind;

  it("trusts the activity read's subagent tally over the row's own tally", () => {
    // The row's own tally is a fallback the read replaces: the read (every
    // depth, S3) says what is really running, and activity wins.
    const stale = row("s", { state: "active", subagents: { running: 1, failed: 0, done: 0 } });
    const activity = { ref: "s", minutes, runningSubagents: 3 };
    expect(whyLine({ row: stale, state: "working" }, activity, 0)).toEqual(
      workingActivity(row("s", { state: "active", subagents: { running: 3, failed: 0, done: 0 } })),
    );
    expect(whyLine({ row: working, state: "working" }, { ...activity, runningSubagents: 1 }, 0)).toEqual(
      workingActivity(stale),
    );
  });

  it("reads Quiet after three minutes and May be stuck (in the attention tone) after ten", () => {
    const quiet = { ref: "s", minutes, runningSubagents: 0, quietForMs: QUIET_AFTER_MS };
    const quietLine = whyLine({ row: working, state: "working" }, quiet, 0);
    expect(quietLine).toMatchObject({ kind: "quiet", text: expect.stringContaining("3m") });
    expect(quietLine?.stuck).toBeUndefined();
    const stuck = { ref: "s", minutes, runningSubagents: 0, quietForMs: STUCK_AFTER_MS };
    expect(whyLine({ row: working, state: "working" }, stuck, 0)).toMatchObject({
      kind: "stuck",
      stuck: true,
      text: expect.stringContaining("10m"),
    });
  });

  it("counts time since the read toward the quiet duration shown", () => {
    const activity = { ref: "s", minutes, runningSubagents: 0, quietForMs: 2 * 60_000 };
    const threeMinutes = { ...activity, quietForMs: 3 * 60_000 };
    expect(whyLine({ row: working, state: "working" }, activity, 60_000)).toEqual(
      whyLine({ row: working, state: "working" }, threeMinutes, 0),
    );
    expect(kindOf(whyLine({ row: working, state: "working" }, activity, 60_000))).toBe("quiet");
  });

  it("never shows a stuck or quiet label while subagents are running (Jesse's ruling)", () => {
    const activity = { ref: "s", minutes, runningSubagents: 1, quietForMs: 15 * 60_000 };
    expect(kindOf(whyLine({ row: working, state: "working" }, activity, 0))).toBe("subagents");
  });

  it("falls back to the command, or Working, once activity says nothing is running and it isn't quiet yet", () => {
    const activity = { ref: "s", minutes, runningSubagents: 0 };
    expect(whyLine({ row: working, state: "working" }, activity, 0)).toEqual(workingActivity(working));
    expect(kindOf(whyLine({ row: working, state: "working" }, activity, 0))).toBe("state");
    const running = row("s", {
      state: "active",
      running_job_count: 1,
      running_job_command: "go test ./agent/...",
    });
    expect(whyLine({ row: running, state: "working" }, activity, 0)).toEqual(workingActivity(running));
    expect(kindOf(whyLine({ row: running, state: "working" }, activity, 0))).toBe("job");
  });

  it("never lets the row's own subagent tally override an activity read of zero", () => {
    // Without S5 data, this row would say it waits on its 1 subagent (its own
    // tally) - once a real read says zero are running, that must win.
    const stale = row("s", { state: "active", subagents: { running: 1, failed: 0, done: 0 } });
    const activity = { ref: "s", minutes, runningSubagents: 0 };
    expect(kindOf(whyLine({ row: stale, state: "working" }, activity, 0))).toBe("state");
  });

  it("says what the session last set out to do, over the job it is running", () => {
    const intent = { ref: "s", minutes, runningSubagents: 0, latestIntent: "Reading the board's row tests." };
    expect(whyLine({ row: working, state: "working" }, intent, 0)).toEqual({
      kind: "intent",
      text: "Reading the board's row tests.",
    });
    // The session's own words lead the job it is running: they say what the
    // job is for. A read that states none leaves the job to say itself, and
    // a session waiting on subagents, quiet or stuck says so first.
    const running = row("s", { state: "active", running_job_count: 1, running_job_command: "go test ./agent/..." });
    expect(whyLine({ row: running, state: "working" }, intent, 0)).toEqual({
      kind: "intent",
      text: "Reading the board's row tests.",
    });
    expect(kindOf(whyLine({ row: running, state: "working" }, { ref: "s", minutes, runningSubagents: 0 }, 0))).toBe(
      "job",
    );
    expect(kindOf(whyLine({ row: working, state: "working" }, { ...intent, runningSubagents: 1 }, 0))).toBe(
      "subagents",
    );
    expect(kindOf(whyLine({ row: working, state: "working" }, { ...intent, quietForMs: QUIET_AFTER_MS }, 0))).toBe(
      "quiet",
    );
    // No read, no intent: a row before the first poll keeps its own facts.
    expect(kindOf(whyLine({ row: working, state: "working" }))).toBe("state");
  });

  it("keeps the pre-S5 fallback (the row's own tally and jobs) when there is no activity read at all", () => {
    const stale = row("s", { state: "active", subagents: { running: 1, failed: 0, done: 0 } });
    expect(kindOf(whyLine({ row: stale, state: "working" }))).toBe("subagents");
  });

  it("names a running job's own intent instead of its command", () => {
    // The command says what is executing, the intent says why. A job whose
    // model stated one leads with it, with or without an activity read.
    const withJobIntent = row("s", {
      state: "active",
      running_job_count: 1,
      running_job_command: "go test ./agent/...",
      running_job_intent: "Checking the rail's row tests.",
    });
    expect(whyLine({ row: withJobIntent, state: "working" })).toEqual({
      kind: "job",
      text: "Checking the rail's row tests.",
    });
    expect(whyLine({ row: withJobIntent, state: "working" }, { ref: "s", minutes, runningSubagents: 0 }, 0)).toEqual({
      kind: "job",
      text: "Checking the rail's row tests.",
    });
  });

  it("falls back to the command when a running job stated no intent", () => {
    // An older daemon, or a model that omitted the argument: the row still
    // names the work it is doing rather than saying nothing.
    const bare = row("s", { state: "active", running_job_count: 1, running_job_command: "go test ./agent/..." });
    expect(whyLine({ row: bare, state: "working" })).toEqual({
      kind: "job",
      text: expect.stringContaining("go test ./agent/..."),
    });
  });

  it("keeps the activity read's latest intent ahead of a running job's own", () => {
    // The read's intent is the newest tool call the session started, which is
    // newer than a job it launched earlier in the same turn.
    const job = row("s", {
      state: "active",
      running_job_count: 1,
      running_job_command: "go test ./agent/...",
      running_job_intent: "Checking the rail's row tests.",
    });
    expect(
      whyLine(
        { row: job, state: "working" },
        { ref: "s", minutes, runningSubagents: 0, latestIntent: "Fixing it." },
        0,
      ),
    ).toEqual({ kind: "intent", text: "Fixing it." });
  });
});

describe("the task line (spec 7.2, S13)", () => {
  it("names the task now in progress by the hub's own position for it", () => {
    const unfinished = row("s", {
      tasks: { total: 7, done: 3, current_id: 4, current: "Fix the settle/drain race" },
    });
    expect(taskLine(unfinished)).toBe("Task 4 of 7 · Fix the settle/drain race");
  });

  it("trusts current_id over done/cancelled when a later task already settled out of order", () => {
    // 3 tasks are settled (done or cancelled), but the one still in progress
    // is task 2, not task 4: dependency-driven completion can settle a
    // later task before an earlier one. done + cancelled + 1 would say 4.
    const outOfOrder = row("s", {
      tasks: { total: 7, done: 2, cancelled: 1, current_id: 2, current: "Fix the settle/drain race" },
    });
    expect(taskLine(outOfOrder)).toBe("Task 2 of 7 · Fix the settle/drain race");
  });

  it("falls back to counting done and cancelled tasks when the hub omits current_id", () => {
    const withCancellation = row("s", {
      tasks: { total: 4, done: 2, cancelled: 1, current: "Cap retries per host" },
    });
    expect(taskLine(withCancellation)).toBe("Task 4 of 4 · Cap retries per host");
  });

  it("has no line once every task is done or cancelled (current absent)", () => {
    const finished = row("s", { tasks: { total: 3, done: 2, cancelled: 1 } });
    expect(taskLine(finished)).toBeNull();
  });

  it("has no line before any task starts (current absent, nothing done yet)", () => {
    const notStarted = row("s", { tasks: { total: 5, done: 0 } });
    expect(taskLine(notStarted)).toBeNull();
  });

  it("has no line for a session with no task list", () => {
    expect(taskLine(row("s"))).toBeNull();
  });
});

describe("the last line prints project and host only when unusual", () => {
  const fleet = [
    row("a", { project: "evener", host_id: "local" }),
    row("b", { project: "evener", host_id: "local" }),
    row("c", { project: "docs", host_id: "paradise-park" }),
  ];
  const label = (id: string) => (id === "paradise-park" ? "paradise-park" : "this host");

  it("finds the fleet's usual project and host", () => {
    expect(usualPlace(fleet)).toEqual({ project: "evener", host: "local" });
  });

  it("prints what differs and nothing when nothing does", () => {
    const usual = usualPlace(fleet);
    expect(lastLine(fleet[0] as NavigationSessionSummary, usual, label)).toBeNull();
    expect(lastLine(fleet[2] as NavigationSessionSummary, usual, label)).toEqual({
      project: "docs",
      host: "paradise-park",
    });
  });

  it("carries task progress alongside an unusual project and host", () => {
    const usual = usualPlace(fleet);
    const withTask = row("d", {
      project: "docs",
      host_id: "paradise-park",
      tasks: { total: 7, done: 3, current: "Fix the settle/drain race" },
    });
    expect(lastLine(withTask, usual, label)).toEqual({
      task: "Task 4 of 7 · Fix the settle/drain race",
      project: "docs",
      host: "paradise-park",
    });
  });

  it("has no last line when the task list is finished and the project and host are usual", () => {
    const usual = usualPlace(fleet);
    const finished = row("a", { tasks: { total: 2, done: 2 } });
    expect(lastLine(finished, usual, label)).toBeNull();
  });
});

// "Show model on Board rows" (spec 7.2, 12): the model's display name ends
// the last line when the setting is on and the row carries one (S17).
describe("the last line's model", () => {
  const fleet = [row("a", { model_name: "GLM 5.3 Vision" }), row("b"), row("c")];
  const label = (id: string) => id;

  it("ends the line with the model when the setting is on", () => {
    const withTask = row("d", { model_name: "GPT-5", tasks: { total: 7, done: 3, current: "Fix it" } });
    expect(lastLine(withTask, usualPlace(fleet), label, true)).toEqual({
      task: "Task 4 of 7 · Fix it",
      model: "GPT-5",
    });
    expect(lastLine(fleet[0] as NavigationSessionSummary, usualPlace(fleet), label, true)).toEqual({
      model: "GLM 5.3 Vision",
    });
  });

  it("leaves the model out when the setting is off or the row has none", () => {
    expect(lastLine(fleet[0] as NavigationSessionSummary, usualPlace(fleet), label, false)).toBeNull();
    expect(lastLine(fleet[1] as NavigationSessionSummary, usualPlace(fleet), label, true)).toBeNull();
  });
});

describe("host labels from the manifest's sources", () => {
  const sources = [{ id: "local", label: "Laptop", kind: "local", online: true }];

  it("names a host by its source's label, and any other by its id", () => {
    const label = hostLabeler(sources);
    expect(label("local")).toBe("Laptop");
    expect(label("paradise-park")).toBe("paradise-park");
    expect(hostLabeler(undefined)("local")).toBe("local");
  });

  it("hands a host the manifest doesn't name to the fallback", () => {
    const label = hostLabeler(sources, (id) => `host ${id}`);
    expect(label("local")).toBe("Laptop");
    expect(label("paradise-park")).toBe("host paradise-park");
  });
});

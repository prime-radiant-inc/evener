// @vitest-environment node
//
// The shared send/queue gate's oracle, copied row by row from the browser and
// native status tables it had to agree with (the deleted plan it came with is
// docs/superpowers/plans/2026-10-24-client-state-send-queue-gate.md).
// Every expected action and reason below is a literal from the plan; nothing
// here derives an expectation by running sendQueueGate on some other input or
// by reimplementing its branches.
import { describe, expect, test } from "vitest";
import {
  BROWSER_SEND_QUEUE_POLICY,
  NATIVE_SEND_QUEUE_POLICY,
  type SendQueueAction,
  type SendQueueDecision,
  type SendQueuePolicy,
  type SendQueueRecovery,
  sendQueueGate,
} from "./sendQueueGate";
import type { PendingSend } from "./state/mutation/pendingEntries";
import type { ThreadCapabilities } from "./types.gen";

type SendQueueCapabilities = Pick<ThreadCapabilities, "send" | "queue">;

function gate(
  statusType: string,
  send: boolean,
  queue: boolean,
  pendingSend: PendingSend,
  connected: boolean,
  recovery: SendQueueRecovery,
  policy: SendQueuePolicy,
): SendQueueDecision {
  const capabilities: SendQueueCapabilities = { send, queue };
  return sendQueueGate({ statusType, capabilities, pendingSend, connected, recovery, policy });
}

function action(
  statusType: string,
  send: boolean,
  queue: boolean,
  hasPendingSend: boolean,
  connected: boolean,
  recovery: SendQueueRecovery,
  policy: SendQueuePolicy,
): SendQueueAction {
  return gate(statusType, send, queue, hasPendingSend ? "sending" : "none", connected, recovery, policy).action;
}

// Status classes collapse the statuses no branch distinguishes (§5 "Method and
// coverage"). "futureStatus" stands for any status outside the table's known
// sets.
const IDLE_SNAPSHOT_STATUSES = ["idle", "awaiting", "warning", "systemError"] as const;
const ACTIVE_STATUSES = ["active"] as const;
const NOT_LOADED_STATUSES = ["notLoaded"] as const;
const TERMINAL_STATUSES = ["ended", "closed"] as const;
const RESTART_STATUSES = ["restartRequired"] as const;
const UNKNOWN_STATUSES = ["futureStatus"] as const;

const ANY_NON_RESTART_STATUSES = [
  ...IDLE_SNAPSHOT_STATUSES,
  ...ACTIVE_STATUSES,
  ...NOT_LOADED_STATUSES,
  ...TERMINAL_STATUSES,
  ...UNKNOWN_STATUSES,
] as const;
const LIVE_OR_ACTIVE_STATUSES = [...IDLE_SNAPSHOT_STATUSES, ...ACTIVE_STATUSES] as const;
const NON_LIVE_SNAPSHOT_STATUSES = [...NOT_LOADED_STATUSES, ...TERMINAL_STATUSES, ...UNKNOWN_STATUSES] as const;

describe("client policy constants (§3)", () => {
  test("the same shut-down session answers send under one policy and resume under the other", () => {
    const browser = gate("closed", true, false, "none", true, { kind: "none" }, BROWSER_SEND_QUEUE_POLICY);
    const native = gate("closed", true, false, "none", true, { kind: "none" }, NATIVE_SEND_QUEUE_POLICY);
    expect(browser).toEqual({ action: "send", reason: "shut-down-send" });
    expect(native).toEqual({ action: "resume", reason: "resume" });
  });
});

type BaseMatrixTuple = readonly [
  statuses: readonly string[],
  send: boolean,
  queue: boolean,
  pending: boolean,
  browser: SendQueueAction,
  nativeOnline: SendQueueAction,
  nativeOffline: SendQueueAction,
];

type BrowserRecoveryTuple = readonly [
  recovery: "blocked" | "send-resumes" | "folded-resume",
  statuses: readonly string[],
  send: boolean,
  queue: boolean,
  pending: boolean,
  expected: SendQueueAction,
];

type NativeExplicitResumeTuple = readonly [
  statuses: readonly string[],
  send: boolean,
  queue: boolean,
  pending: boolean,
  connected: boolean,
  expected: SendQueueAction,
];

type TransitionTuple = readonly [
  name: string,
  input: readonly [
    statusType: string,
    send: boolean,
    queue: boolean,
    pending: PendingSend,
    connected: boolean,
    recovery: SendQueueRecovery["kind"],
    policy: "browser" | "native",
    expectedAction: SendQueueDecision["action"],
    expectedReason: SendQueueDecision["reason"],
  ],
];

const POLICY_BY_NAME = {
  browser: BROWSER_SEND_QUEUE_POLICY,
  native: NATIVE_SEND_QUEUE_POLICY,
} satisfies Record<"browser" | "native", SendQueuePolicy>;

const RECOVERY_BY_KIND: Record<SendQueueRecovery["kind"], SendQueueRecovery> = {
  none: { kind: "none" },
  blocked: { kind: "blocked" },
  "send-resumes": { kind: "send-resumes" },
  "folded-resume": { kind: "folded-resume" },
  "explicit-resume": { kind: "explicit-resume" },
};

describe("base matrix: no recovery, browser online, native online and offline (§5)", () => {
  // 48 literal rows: six status classes times the eight send/queue/pending
  // combinations. The browser is online only; native tests both connectivities.
  // The 18 existing browser/native differences from §1, as literal parity rows.
  // They are policy inputs, not gate defects, and a future "cleanup" must not
  // silently unify them (plan §5 "Differences", §7 non-goals).
  const BASE_MATRIX: readonly BaseMatrixTuple[] = [
    // idle, awaiting, warning, systemError
    [IDLE_SNAPSHOT_STATUSES, true, true, true, "queue", "queue", "queue"],
    [IDLE_SNAPSHOT_STATUSES, true, true, false, "send", "send", "queue"],
    [IDLE_SNAPSHOT_STATUSES, true, false, true, "none", "none", "none"],
    [IDLE_SNAPSHOT_STATUSES, true, false, false, "send", "send", "none"],
    [IDLE_SNAPSHOT_STATUSES, false, true, true, "queue", "queue", "queue"],
    [IDLE_SNAPSHOT_STATUSES, false, true, false, "send", "none", "queue"],
    [IDLE_SNAPSHOT_STATUSES, false, false, true, "none", "none", "none"],
    [IDLE_SNAPSHOT_STATUSES, false, false, false, "send", "none", "none"],
    // active
    [ACTIVE_STATUSES, true, true, true, "queue", "queue", "queue"],
    [ACTIVE_STATUSES, true, true, false, "queue", "queue", "queue"],
    [ACTIVE_STATUSES, true, false, true, "none", "none", "none"],
    [ACTIVE_STATUSES, true, false, false, "none", "none", "none"],
    [ACTIVE_STATUSES, false, true, true, "queue", "queue", "queue"],
    [ACTIVE_STATUSES, false, true, false, "queue", "queue", "queue"],
    [ACTIVE_STATUSES, false, false, true, "none", "none", "none"],
    [ACTIVE_STATUSES, false, false, false, "none", "none", "none"],
    // notLoaded
    [NOT_LOADED_STATUSES, true, true, true, "queue", "queue", "queue"],
    [NOT_LOADED_STATUSES, true, true, false, "send", "resume", "resume"],
    [NOT_LOADED_STATUSES, true, false, true, "queue", "queue", "queue"],
    [NOT_LOADED_STATUSES, true, false, false, "send", "resume", "resume"],
    [NOT_LOADED_STATUSES, false, true, true, "queue", "queue", "queue"],
    [NOT_LOADED_STATUSES, false, true, false, "send", "none", "none"],
    [NOT_LOADED_STATUSES, false, false, true, "queue", "queue", "queue"],
    [NOT_LOADED_STATUSES, false, false, false, "send", "none", "none"],
    // ended, closed
    [TERMINAL_STATUSES, true, true, true, "queue", "queue", "queue"],
    [TERMINAL_STATUSES, true, true, false, "send", "resume", "resume"],
    [TERMINAL_STATUSES, true, false, true, "queue", "queue", "queue"],
    [TERMINAL_STATUSES, true, false, false, "send", "resume", "resume"],
    [TERMINAL_STATUSES, false, true, true, "queue", "queue", "queue"],
    [TERMINAL_STATUSES, false, true, false, "none", "none", "none"],
    [TERMINAL_STATUSES, false, false, true, "queue", "queue", "queue"],
    [TERMINAL_STATUSES, false, false, false, "none", "none", "none"],
    // restartRequired: every combination answers none, before any recovery face.
    [RESTART_STATUSES, true, true, true, "none", "none", "none"],
    [RESTART_STATUSES, true, true, false, "none", "none", "none"],
    [RESTART_STATUSES, true, false, true, "none", "none", "none"],
    [RESTART_STATUSES, true, false, false, "none", "none", "none"],
    [RESTART_STATUSES, false, true, true, "none", "none", "none"],
    [RESTART_STATUSES, false, true, false, "none", "none", "none"],
    [RESTART_STATUSES, false, false, true, "none", "none", "none"],
    [RESTART_STATUSES, false, false, false, "none", "none", "none"],
    // unknown/future
    [UNKNOWN_STATUSES, true, true, true, "queue", "queue", "queue"],
    [UNKNOWN_STATUSES, true, true, false, "send", "send", "queue"],
    [UNKNOWN_STATUSES, true, false, true, "queue", "queue", "queue"],
    [UNKNOWN_STATUSES, true, false, false, "send", "send", "queue"],
    [UNKNOWN_STATUSES, false, true, true, "queue", "queue", "queue"],
    [UNKNOWN_STATUSES, false, true, false, "send", "none", "queue"],
    [UNKNOWN_STATUSES, false, false, true, "queue", "queue", "queue"],
    [UNKNOWN_STATUSES, false, false, false, "send", "none", "queue"],
  ];

  const BASE_CASES = BASE_MATRIX.flatMap(([statuses, send, queue, pending, browser, nativeOnline, nativeOffline]) =>
    statuses.map((statusType) => ({ statusType, send, queue, pending, browser, nativeOnline, nativeOffline })),
  );

  test.each(BASE_CASES)(
    "base row $statusType send=$send queue=$queue pending=$pending -> browser $browser, native online $nativeOnline, native offline $nativeOffline",
    ({ statusType, send, queue, pending, browser, nativeOnline, nativeOffline }) => {
      expect(action(statusType, send, queue, pending, true, { kind: "none" }, BROWSER_SEND_QUEUE_POLICY)).toBe(browser);
      expect(action(statusType, send, queue, pending, true, { kind: "none" }, NATIVE_SEND_QUEUE_POLICY)).toBe(
        nativeOnline,
      );
      expect(action(statusType, send, queue, pending, false, { kind: "none" }, NATIVE_SEND_QUEUE_POLICY)).toBe(
        nativeOffline,
      );
    },
  );
});

describe("recovery matrix: browser faces, online and offline (§5)", () => {
  // The three browser faces, invariant across every reachable non-restart
  // status and across connectivity.
  const BROWSER_RECOVERY_MATRIX: readonly BrowserRecoveryTuple[] = [
    // blocked: none, with or without a pending send and whatever the caps.
    ["blocked", ANY_NON_RESTART_STATUSES, true, true, true, "none"],
    ["blocked", ANY_NON_RESTART_STATUSES, true, false, true, "none"],
    ["blocked", ANY_NON_RESTART_STATUSES, false, true, true, "none"],
    ["blocked", ANY_NON_RESTART_STATUSES, false, false, true, "none"],
    ["blocked", ANY_NON_RESTART_STATUSES, true, true, false, "none"],
    ["blocked", ANY_NON_RESTART_STATUSES, true, false, false, "none"],
    ["blocked", ANY_NON_RESTART_STATUSES, false, true, false, "none"],
    ["blocked", ANY_NON_RESTART_STATUSES, false, false, false, "none"],
    // send-resumes: send whatever the caps say; behind a waiting message, queue
    // where the table can. A live snapshot's false queue bit is the harness's,
    // and Send stays the way to resume there.
    ["send-resumes", ANY_NON_RESTART_STATUSES, true, true, true, "queue"],
    ["send-resumes", LIVE_OR_ACTIVE_STATUSES, true, false, true, "send"],
    ["send-resumes", NON_LIVE_SNAPSHOT_STATUSES, true, false, true, "queue"],
    ["send-resumes", ANY_NON_RESTART_STATUSES, false, true, true, "queue"],
    ["send-resumes", LIVE_OR_ACTIVE_STATUSES, false, false, true, "send"],
    ["send-resumes", NON_LIVE_SNAPSHOT_STATUSES, false, false, true, "queue"],
    ["send-resumes", ANY_NON_RESTART_STATUSES, true, true, false, "send"],
    ["send-resumes", ANY_NON_RESTART_STATUSES, true, false, false, "send"],
    ["send-resumes", ANY_NON_RESTART_STATUSES, false, true, false, "send"],
    ["send-resumes", ANY_NON_RESTART_STATUSES, false, false, false, "send"],
    // folded-resume: Send with no pending send; none with one.
    ["folded-resume", ANY_NON_RESTART_STATUSES, true, true, true, "none"],
    ["folded-resume", ANY_NON_RESTART_STATUSES, true, false, true, "none"],
    ["folded-resume", ANY_NON_RESTART_STATUSES, false, true, true, "none"],
    ["folded-resume", ANY_NON_RESTART_STATUSES, false, false, true, "none"],
    ["folded-resume", ANY_NON_RESTART_STATUSES, true, true, false, "send"],
    ["folded-resume", ANY_NON_RESTART_STATUSES, true, false, false, "send"],
    ["folded-resume", ANY_NON_RESTART_STATUSES, false, true, false, "send"],
    ["folded-resume", ANY_NON_RESTART_STATUSES, false, false, false, "send"],
  ];

  const BROWSER_RECOVERY_CASES = BROWSER_RECOVERY_MATRIX.flatMap(
    ([recovery, statuses, send, queue, pending, expected]) =>
      statuses.flatMap((statusType) =>
        [true, false].map((connected) => ({ recovery, statusType, send, queue, pending, connected, expected })),
      ),
  );

  test.each(BROWSER_RECOVERY_CASES)(
    "recovery $recovery status=$statusType send=$send queue=$queue pending=$pending connected=$connected -> $expected",
    ({ recovery, statusType, send, queue, pending, connected, expected }) => {
      expect(action(statusType, send, queue, pending, connected, { kind: recovery }, BROWSER_SEND_QUEUE_POLICY)).toBe(
        expected,
      );
    },
  );
});

describe("recovery matrix: native explicit-resume (§5)", () => {
  // Invariant across status except when a pending send consults the table and
  // the queue bit is false: a live snapshot then answers none, while a non-live
  // status keeps the tier-6 queue because its false queue bit is a hub stub.
  const NATIVE_EXPLICIT_RESUME_MATRIX: readonly NativeExplicitResumeTuple[] = [
    [ANY_NON_RESTART_STATUSES, true, true, true, true, "queue"],
    [ANY_NON_RESTART_STATUSES, true, true, true, false, "queue"],
    [LIVE_OR_ACTIVE_STATUSES, true, false, true, true, "none"],
    [LIVE_OR_ACTIVE_STATUSES, true, false, true, false, "none"],
    [NON_LIVE_SNAPSHOT_STATUSES, true, false, true, true, "queue"],
    [NON_LIVE_SNAPSHOT_STATUSES, true, false, true, false, "queue"],
    [ANY_NON_RESTART_STATUSES, false, true, true, true, "queue"],
    [ANY_NON_RESTART_STATUSES, false, true, true, false, "queue"],
    [LIVE_OR_ACTIVE_STATUSES, false, false, true, true, "none"],
    [LIVE_OR_ACTIVE_STATUSES, false, false, true, false, "none"],
    [NON_LIVE_SNAPSHOT_STATUSES, false, false, true, true, "queue"],
    [NON_LIVE_SNAPSHOT_STATUSES, false, false, true, false, "queue"],
    [ANY_NON_RESTART_STATUSES, true, true, false, true, "resume"],
    [ANY_NON_RESTART_STATUSES, true, true, false, false, "resume"],
    [ANY_NON_RESTART_STATUSES, true, false, false, true, "resume"],
    [ANY_NON_RESTART_STATUSES, true, false, false, false, "resume"],
    [ANY_NON_RESTART_STATUSES, false, true, false, true, "resume"],
    [ANY_NON_RESTART_STATUSES, false, true, false, false, "resume"],
    [ANY_NON_RESTART_STATUSES, false, false, false, true, "resume"],
    [ANY_NON_RESTART_STATUSES, false, false, false, false, "resume"],
  ];

  const NATIVE_EXPLICIT_RESUME_CASES = NATIVE_EXPLICIT_RESUME_MATRIX.flatMap(
    ([statuses, send, queue, pending, connected, expected]) =>
      statuses.map((statusType) => ({ statusType, send, queue, pending, connected, expected })),
  );

  test.each(NATIVE_EXPLICIT_RESUME_CASES)(
    "explicit-resume status=$statusType send=$send queue=$queue pending=$pending connected=$connected -> $expected",
    ({ statusType, send, queue, pending, connected, expected }) => {
      expect(
        action(statusType, send, queue, pending, connected, { kind: "explicit-resume" }, NATIVE_SEND_QUEUE_POLICY),
      ).toBe(expected);
    },
  );
});

describe("precedence transitions (§3)", () => {
  // The first matching row wins. blocked/send-resumes/folded/explicit are one
  // union value, so their relative order is structural; each row here pins that
  // face's answer against the table, offline, or online answer it would otherwise
  // receive.
  const TRANSITIONS: readonly TransitionTuple[] = [
    // restart before every recovery face and before connectivity.
    [
      "restartRequired answers none before explicit-resume, even offline",
      ["restartRequired", true, true, "none", false, "explicit-resume", "native", "none", "restart-required"],
    ],
    [
      "restartRequired answers none before blocked",
      ["restartRequired", true, true, "none", true, "blocked", "browser", "none", "restart-required"],
    ],
    [
      "restartRequired answers none before send-resumes",
      ["restartRequired", true, true, "none", true, "send-resumes", "browser", "none", "restart-required"],
    ],
    [
      "restartRequired answers none before folded-resume",
      ["restartRequired", true, true, "none", true, "folded-resume", "browser", "none", "restart-required"],
    ],
    [
      "restartRequired answers none before the table's plain send",
      ["restartRequired", true, true, "none", true, "none", "native", "none", "restart-required"],
    ],
    // blocked refuses the queue and send the table would allow.
    [
      "blocked refuses a queueable active session",
      ["active", true, true, "none", true, "blocked", "browser", "none", "recovery-fenced"],
    ],
    [
      "blocked refuses offline before the offline branch",
      ["idle", true, true, "none", false, "blocked", "browser", "none", "recovery-fenced"],
    ],
    // send-resumes sends where the table would refuse or queue.
    [
      "send-resumes sends with a pending send and no capabilities",
      ["idle", false, false, "sending", true, "send-resumes", "browser", "send", "recovery-send"],
    ],
    [
      "send-resumes sends offline before the offline branch",
      ["idle", false, false, "none", false, "send-resumes", "browser", "send", "recovery-send"],
    ],
    // folded-resume with/without a pending send.
    [
      "folded-resume refuses a second send",
      ["active", true, true, "sending", true, "folded-resume", "browser", "none", "pending-send-in-flight"],
    ],
    [
      "folded-resume sends the first message",
      ["idle", false, false, "none", true, "folded-resume", "browser", "send", "resume-folded"],
    ],
    [
      "folded-resume sends offline before the offline branch",
      ["idle", false, false, "none", false, "folded-resume", "browser", "send", "resume-folded"],
    ],
    // explicit-resume without a pending send, online and offline.
    [
      "explicit-resume resumes without the send capability",
      ["idle", false, true, "none", true, "explicit-resume", "native", "resume", "resume"],
    ],
    [
      "explicit-resume resumes offline before the offline branch",
      ["idle", false, false, "none", false, "explicit-resume", "native", "resume", "resume"],
    ],
    // explicit-resume with a pending send: the table decides, queue seam or not.
    [
      "explicit-resume queues a message behind the first where the harness can",
      ["active", true, true, "sending", true, "explicit-resume", "native", "queue", "queue"],
    ],
    [
      "explicit-resume refuses a parked message with no live queue seam",
      ["active", true, false, "sending", true, "explicit-resume", "native", "none", "queue-unavailable"],
    ],
    [
      "explicit-resume queues on a non-live status with no queue seam",
      ["futureStatus", true, false, "sending", true, "explicit-resume", "native", "queue", "queue"],
    ],
    [
      "explicit-resume keeps its pending-send queue answer offline",
      ["active", true, true, "sending", false, "explicit-resume", "native", "queue", "queue"],
    ],
    // A send the session accepted before it shut down drives no resume, so it
    // refuses none. Where the queue is open the message waits behind it.
    [
      "folded-resume sends past a send the stopped session holds",
      ["notLoaded", true, true, "held", true, "folded-resume", "browser", "send", "resume-folded"],
    ],
    [
      "explicit-resume resumes past a send the stopped session holds",
      ["notLoaded", true, true, "held", true, "explicit-resume", "native", "resume", "resume"],
    ],
    [
      "a message to a shut-down session queues behind the send it holds",
      ["notLoaded", true, true, "held", true, "none", "browser", "queue", "queue"],
    ],
    // offline shut-down first message: resume only with the send capability.
    [
      "offline shut-down first message resumes when send is advertised",
      ["notLoaded", true, false, "none", false, "none", "native", "resume", "resume"],
    ],
    [
      "offline shut-down first message refuses without send",
      ["closed", false, true, "none", false, "none", "native", "none", "send-unavailable"],
    ],
    // offline queue and its refusal.
    [
      "offline queues a message where the harness can",
      ["idle", true, true, "none", false, "none", "native", "queue", "queue"],
    ],
    [
      "offline refuses where the harness cannot queue",
      ["idle", true, false, "none", false, "none", "native", "none", "offline-no-queue"],
    ],
    [
      "offline queues on a non-live status even without a queue seam",
      ["futureStatus", true, false, "none", false, "none", "native", "queue", "queue"],
    ],
    // online queue.
    ["online queues behind a running turn", ["active", true, true, "none", true, "none", "native", "queue", "queue"]],
    // shut-down send versus resume: the two policy constants' difference.
    [
      "shut-down first message is a send in the browser",
      ["ended", true, false, "none", true, "none", "browser", "send", "shut-down-send"],
    ],
    [
      "shut-down first message is a resume in native",
      ["ended", true, false, "none", true, "none", "native", "resume", "resume"],
    ],
    [
      "cold notLoaded first message is a send in the browser",
      ["notLoaded", true, true, "none", true, "none", "browser", "send", "shut-down-send"],
    ],
    [
      "cold notLoaded first message is a resume in native",
      ["notLoaded", true, true, "none", true, "none", "native", "resume", "resume"],
    ],
    // plain send with and without the required capability.
    [
      "plain send with the send capability (native)",
      ["idle", true, true, "none", true, "none", "native", "send", "plain-send"],
    ],
    [
      "plain send without the send capability (native)",
      ["idle", false, true, "none", true, "none", "native", "none", "send-unavailable"],
    ],
    [
      "plain send ignores the send capability in the browser",
      ["idle", false, true, "none", true, "none", "browser", "send", "plain-send"],
    ],
    [
      "no action when the active table refuses both",
      ["active", false, false, "none", true, "none", "native", "none", "no-action"],
    ],
  ];

  const TRANSITION_CASES = TRANSITIONS.map(
    ([name, [statusType, send, queue, pending, connected, recovery, policy, expectedAction, expectedReason]]) => ({
      name,
      statusType,
      send,
      queue,
      pending,
      connected,
      recovery: RECOVERY_BY_KIND[recovery],
      policy: POLICY_BY_NAME[policy],
      expected: { action: expectedAction, reason: expectedReason },
    }),
  );

  test.each(TRANSITION_CASES)("$name", (row) => {
    expect(gate(row.statusType, row.send, row.queue, row.pending, row.connected, row.recovery, row.policy)).toEqual(
      row.expected,
    );
  });

  // restartRequired is first, so no recovery face can move it.
  test.each([
    ["none", true],
    ["none", false],
    ["blocked", true],
    ["blocked", false],
    ["send-resumes", true],
    ["send-resumes", false],
    ["folded-resume", true],
    ["folded-resume", false],
    ["explicit-resume", true],
    ["explicit-resume", false],
  ] as const)("restartRequired answers none for recovery %s, connected %s", (kind, connected) => {
    expect(gate("restartRequired", true, true, "none", connected, { kind }, NATIVE_SEND_QUEUE_POLICY)).toEqual({
      action: "none",
      reason: "restart-required",
    });
  });
});

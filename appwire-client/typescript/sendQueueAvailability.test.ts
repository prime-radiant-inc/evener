import { describe, expect, test } from "vitest";
import { deriveSendQueueAvailability } from "./sendQueueAvailability";
import type { ThreadCapabilities } from "./types.gen";

function caps(overrides: Partial<ThreadCapabilities> = {}): ThreadCapabilities {
  return {
    send: true,
    steer: true,
    interrupt: true,
    compact: true,
    clear: true,
    forkFromTurn: true,
    shutdown: true,
    changeModel: true,
    changeVisionModel: true,
    queue: true,
    goal: true,
    sharedNotes: true,
    rename: true,
    ...overrides,
  };
}

// The capability set a real daemon publishes for an IDLE thread, read off
// server/appwire_thread_projection.go's appCapabilities with every optional callback
// wired: Send is !active; Steer, Interrupt and Queue advertise harness support
// (#1363, #1375) and do not move with `active`, so an idle live daemon
// advertises all three; Clear and ForkFromTurn are hardcoded false.
//
// It is closer to caps() now that the status no longer folds into steer or
// queue, and the two are still distinct fixtures: caps() is nobody's snapshot,
// and a rule proved only against it is proved against a state a daemon never
// sends (kata 8c65). Only Clear and ForkFromTurn differ.
function daemonIdleCapabilities(overrides: Partial<ThreadCapabilities> = {}): ThreadCapabilities {
  return {
    send: true,
    steer: true,
    interrupt: true,
    compact: true,
    clear: false,
    forkFromTurn: false,
    shutdown: true,
    changeModel: true,
    changeVisionModel: true,
    queue: true,
    goal: true,
    sharedNotes: true,
    rename: true,
    ...overrides,
  };
}

const IDLE_CAPS = daemonIdleCapabilities();
const NO_QUEUE_CAPS = daemonIdleCapabilities({ queue: false });

type AvailabilityCase = [
  name: string,
  statusType: string,
  capabilities: ThreadCapabilities,
  canSend: boolean,
  canQueue: boolean,
  hasPendingSend?: boolean,
];

// One test per row of the Send-vs-Queue capability precedence table
// (sendQueueAvailability.ts's own header comment states it). Capabilities
// have no live push on the wire, so a tier keyed on the
// source advertising live send/queue capabilities for the CURRENT state can
// never apply. Capabilities are always a possibly-stale snapshot, never
// freshly re-advertised per status change.
describe("deriveSendQueueAvailability", () => {
  test("tier 1: ended -> both false, even with fully-permissive capabilities", () => {
    expect(deriveSendQueueAvailability({ statusType: "ended", capabilities: caps() })).toEqual({
      canSend: false,
      canQueue: false,
    });
  });

  test("tier 1: closed -> both false, even with fully-permissive capabilities", () => {
    expect(deriveSendQueueAvailability({ statusType: "closed", capabilities: caps() })).toEqual({
      canSend: false,
      canQueue: false,
    });
  });

  test("tier 3: active with capabilities.queue explicitly false -> both false", () => {
    expect(
      deriveSendQueueAvailability({
        statusType: "active",
        capabilities: caps({ queue: false }),
      }),
    ).toEqual({ canSend: false, canQueue: false });
  });

  test("tier 4: active -> send=false, queue=true (queue-mode default), ignoring capabilities.send entirely", () => {
    expect(
      deriveSendQueueAvailability({
        statusType: "active",
        capabilities: caps({ send: false }),
      }),
    ).toEqual({ canSend: false, canQueue: true });
  });

  test("tier 5: idle -> send=true, queue=false (plain-send default), ignoring capabilities entirely", () => {
    expect(
      deriveSendQueueAvailability({
        statusType: "idle",
        capabilities: caps({ send: false, queue: true }),
      }),
    ).toEqual({ canSend: true, canQueue: false });
  });

  test("tier 5: awaiting -> send=true, queue=false, same plain-send default as idle", () => {
    expect(deriveSendQueueAvailability({ statusType: "awaiting", capabilities: caps() })).toEqual({
      canSend: true,
      canQueue: false,
    });
  });

  test("tier 5: an unrecognized/future status type falls to the plain-send default rather than throwing", () => {
    expect(deriveSendQueueAvailability({ statusType: "something-new", capabilities: caps() })).toEqual({
      canSend: true,
      canQueue: false,
    });
  });

  // Race window: thread/status/changed (flips statusType to "active") and
  // turn/started (populates ThreadModel.activeTurnId) are two SEPARATE
  // notifications - there is a real gap between them where a model has
  // status "active" but no activeTurnId yet. The precedence
  // keys ONLY on the state string in this branch, so
  // it queues in that window; this helper must match exactly; it does not
  // take activeTurnId as an input at all (see sendQueueAvailability.ts's own
  // header comment for why folding in activeTurnId would reintroduce this
  // exact race as a bug - a legitimate queue attempt bouncing off a busy
  // daemon as a ConflictError).
  test("statusType 'active' alone - independent of whether a turn id has arrived yet - resolves to queue-mode, never plain-send", () => {
    expect(deriveSendQueueAvailability({ statusType: "active", capabilities: caps() })).toEqual({
      canSend: false,
      canQueue: true,
    });
  });

  // Tier 6, and the mirror image of the race above: send two messages quickly
  // and the second is composed BEFORE any status frame for the first has
  // arrived. statusType still reads idle, so tier 5 routed it to turn/start
  // and the daemon refused it with Conflict("turn is already active").
  //
  // The client knows something the status does not - it submitted a turn
  // itself. That is its OWN record of what it did, not a late guess about the
  // daemon's state, so this is not the activeTurnId fold the header rejects.
  //
  // It has to be its own tier, ABOVE the tier-3 capability veto, so it answers
  // what the active branch would answer before the status says the turn is
  // live. Queue advertises harness support alone (#1375), so the idle
  // snapshot's true bit still routes to the queue, and a false bit is the
  // harness saying it has no queue seam - the case where turn/queue could only
  // answer Unavailable, and where this tier reports the same both-false the
  // active branch does rather than firing a request that cannot land.
  //
  // The queue lands with no turn id: appwire v3 dropped expectedTurnId from
  // turn/queue outright (appwire/types_protocol.go's ProtocolVersion note), so neither
  // handleAppTurnQueue nor the agent's own clientMutationQueue has a turn
  // precondition left to fail - pinned live by
  // cmd/evener-hub/e2e_control_without_turn_ids_test.go's
  // TestE2E_ASendThatRacedAStopStillRuns.
  test("tier 6: a turn this client already submitted queues the next message, against the REAL idle capability set", () => {
    expect(
      deriveSendQueueAvailability({
        statusType: "idle",
        capabilities: daemonIdleCapabilities(),
        hasPendingSend: true,
      }),
    ).toEqual({ canSend: false, canQueue: true });
  });

  // The other direction of the same rule: an idle snapshot whose queue bit is
  // false is the harness saying it has no queue seam (#1375), so there is
  // nothing this client can do with the message while its own turn runs. It
  // reports the both-false the active branch would report once the status
  // catches up, instead of a turn/queue the daemon answers Unavailable.
  test("tier 6 honors a harness with no queue seam: an idle queue:false snapshot with a pending send is both-false", () => {
    expect(
      deriveSendQueueAvailability({
        statusType: "idle",
        capabilities: daemonIdleCapabilities({ queue: false }),
        hasPendingSend: true,
      }),
    ).toEqual({ canSend: false, canQueue: false });
  });

  // The veto is about a LIVE daemon's answer, not about the "idle" spelling:
  // warning and systemError are live statuses too (appStatus), so a false queue
  // bit there is the same "no seam" answer and must not fall through to the
  // queue. A live status table that named only idle/awaiting left these two
  // firing a turn/queue the daemon can only answer Unavailable.
  test.each(["awaiting", "warning", "systemError"])(
    "tier 6: a live %s snapshot with queue:false and a pending send is both-false",
    (statusType) => {
      expect(
        deriveSendQueueAvailability({
          statusType,
          capabilities: daemonIdleCapabilities({ queue: false }),
          hasPendingSend: true,
        }),
      ).toEqual({ canSend: false, canQueue: false });
    },
  );

  test.each(["awaiting", "warning", "systemError"])(
    "tier 6: the same live %s snapshot on a queue-capable harness still queues",
    (statusType) => {
      expect(
        deriveSendQueueAvailability({
          statusType,
          capabilities: daemonIdleCapabilities(),
          hasPendingSend: true,
        }),
      ).toEqual({ canSend: false, canQueue: true });
    },
  );

  test("tier 6 leaves tier 5 alone: the same idle capabilities with no pending send are still plain-send", () => {
    expect(
      deriveSendQueueAvailability({
        statusType: "idle",
        capabilities: daemonIdleCapabilities(),
        hasPendingSend: false,
      }),
    ).toEqual({ canSend: true, canQueue: false });
  });

  // Tier 6 reaches inside tier 1 rather than being shadowed by it. A finished
  // session is resumable - turn/start alone carries the hub's auto-resume
  // (app_rpc.go) - so the first message wakes a daemon, and the seconds it
  // takes to spawn are all window: the status still says the session is over
  // while a turn this client submitted is already in flight. Routing the second
  // message by the status alone sends another turn/start into the daemon that
  // just started, which refuses it with Conflict("turn is already active"). The
  // "notLoaded" spelling of the same race was fixed first and called the widest
  // instance of it; nothing about that argument was specific to which finished
  // status the thread happened to carry.
  test("tier 6 reaches into tier 1: a pending send queues the next message on an ended or closed session", () => {
    for (const statusType of ["ended", "closed"]) {
      expect(
        deriveSendQueueAvailability({ statusType, capabilities: daemonIdleCapabilities(), hasPendingSend: true }),
      ).toEqual({ canSend: false, canQueue: true });
    }
  });

  test("tier 1 with nothing pending is unchanged: an ended or closed session offers neither action", () => {
    for (const statusType of ["ended", "closed"]) {
      expect(
        deriveSendQueueAvailability({ statusType, capabilities: daemonIdleCapabilities(), hasPendingSend: false }),
      ).toEqual({ canSend: false, canQueue: false });
    }
  });

  // The veto tier 6 must not inherit still applies where it is meaningful: a
  // thread the daemon reports as ACTIVE with queue:false really has no queue.
  test("tier 3 survives tier 6: an active thread with queue:false is still both-false, pending send or not", () => {
    expect(
      deriveSendQueueAvailability({
        statusType: "active",
        capabilities: caps({ queue: false }),
        hasPendingSend: true,
      }),
    ).toEqual({ canSend: false, canQueue: false });
  });

  // The Send-vs-Queue capability precedence table from sendQueueAvailability.ts.
  // Capabilities are a possibly-stale snapshot with no live push, so
  // availability keys on the status; only a pending send reads the snapshot's
  // queue bit, and only for live snapshot statuses. The active branch keys on
  // statusType alone - activeTurnId is not an input because
  // thread/status/changed and turn/started are separate notifications. A
  // pending send is this client's own in-flight record: it queues on live
  // snapshots with a queue seam, refuses both on a live snapshot that
  // advertises queue:false, and still queues on a terminal status because the
  // first message resumes the session. restartRequired refuses everything.
  test.each<AvailabilityCase>([
    ["ended with permissive capabilities refuses both", "ended", caps(), false, false],
    ["closed with permissive capabilities refuses both", "closed", caps(), false, false],
    ["active with queue disabled refuses both", "active", caps({ queue: false }), false, false],
    ["active queues when send is disabled", "active", caps({ send: false }), false, true],
    ["idle ignores capabilities and sends", "idle", caps({ send: false, queue: true }), true, false],
    ["awaiting sends under permissive capabilities", "awaiting", caps(), true, false],
    ["unrecognized status falls back to plain send", "something-new", caps(), true, false],
    ["active alone resolves to queue mode", "active", caps(), false, true],
    ["pending send on an idle daemon snapshot queues", "idle", IDLE_CAPS, false, true, true],
    ["idle queue:false with a pending send refuses both", "idle", NO_QUEUE_CAPS, false, false, true],
    ["awaiting queue:false with a pending send refuses both", "awaiting", NO_QUEUE_CAPS, false, false, true],
    ["warning queue:false with a pending send refuses both", "warning", NO_QUEUE_CAPS, false, false, true],
    ["systemError queue:false with a pending send refuses both", "systemError", NO_QUEUE_CAPS, false, false, true],
    ["awaiting with a queue seam and pending send queues", "awaiting", IDLE_CAPS, false, true, true],
    ["warning with a queue seam and pending send queues", "warning", IDLE_CAPS, false, true, true],
    ["systemError with a queue seam and pending send queues", "systemError", IDLE_CAPS, false, true, true],
    ["idle daemon snapshot without a pending send still sends", "idle", IDLE_CAPS, true, false, false],
    ["pending send on ended queues", "ended", IDLE_CAPS, false, true, true],
    ["pending send on closed queues", "closed", IDLE_CAPS, false, true, true],
    ["ended daemon snapshot without a pending send refuses both", "ended", IDLE_CAPS, false, false, false],
    ["closed daemon snapshot without a pending send refuses both", "closed", IDLE_CAPS, false, false, false],
    ["active queue:false with a pending send refuses both", "active", caps({ queue: false }), false, false, true],
    ["restartRequired with an outstanding send refuses both", "restartRequired", caps(), false, false, true],
  ])("%s", (_name, statusType, capabilities, canSend, canQueue, hasPendingSend) => {
    const input =
      hasPendingSend === undefined ? { statusType, capabilities } : { statusType, capabilities, hasPendingSend };
    expect(deriveSendQueueAvailability(input)).toEqual({ canSend, canQueue });
  });
});

test("an incompatible daemon cannot receive another message even with an outstanding send", () => {
  expect(
    deriveSendQueueAvailability({ statusType: "restartRequired", capabilities: caps(), hasPendingSend: true }),
  ).toEqual({ canSend: false, canQueue: false });
});

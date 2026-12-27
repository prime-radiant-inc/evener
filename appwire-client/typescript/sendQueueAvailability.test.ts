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

describe("deriveSendQueueAvailability", () => {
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

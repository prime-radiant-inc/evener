// Pure send/steer/queue/drain routing decisions - framework-agnostic on purpose so Composer.tsx's own
// click/keydown handlers stay thin dispatchers over these, and every branch
// is unit-testable without mounting anything.
import type { SendQueueAvailability } from "./sendQueueAvailability";
import type { ThreadCapabilities } from "./types.gen";

export type SubmitRoute = "send" | "queue" | "none";

// decideSubmitRoute: submit is a no-op when the composer is empty of both
// text and attachments; otherwise queue-mode
// takes priority when available (the daemon is mid-turn and Send is
// deliberately routed to the queue), else plain send, else neither
// capability is available and there is nothing to do. deriveSendQueueAvailability's
// three fixed outcomes never actually produce canSend===canQueue===true
// together, but this checks both explicitly (queue first) rather than
// assuming that exclusivity blindly.
/**
 * @deprecated Use `sendQueueGate` for the Send/Queue action; the shared gate
 * owns restart, recovery, connection, capability policy, and the queue-first
 * mapping. Kept exported for existing SDK consumers.
 */
export function decideSubmitRoute(opts: { hasContent: boolean; availability: SendQueueAvailability }): SubmitRoute {
  if (!opts.hasContent) return "none";
  if (opts.availability.canQueue) return "queue";
  if (opts.availability.canSend) return "send";
  return "none";
}

export type SteerRoute = "steer" | "drain" | "none";

// decideSteerRoute forks the Steer button/Shift+Enter action on composer +
// queue state:
//   - a non-empty queue, OR any staged attachments, ALWAYS routes to
//     turn/drainAsSteer - regardless of the textarea's own text content (an
//     empty textarea with a non-empty queue still drains).
//   - otherwise (empty queue, no attachments): text OR staged skill
//     selections route to classic turn/steer (a selection-only input is
//     content, the same as it is for Send and draft persistence); nothing
//     staged at all is a no-op (focus the textarea, no request).
export function decideSteerRoute(opts: {
  hasText: boolean;
  hasAttachments: boolean;
  hasSkills?: boolean;
  queueDepth: number;
}): SteerRoute {
  const queueEmpty = opts.queueDepth <= 0;
  if (!queueEmpty || opts.hasAttachments) return "drain";
  if (opts.hasText || opts.hasSkills) return "steer";
  return "none";
}

// Session controls: what may this session be asked to do right now.
//
// One derivation, read by the composer (Stop, Steer, the Shift+Enter routes),
// the pending stack (Steer queue now, Steer now) and the palette (/steer,
// /queue, /drain-as-steer). Each surface reads a field; none composes a
// predicate of its own, so a harness that cannot steer is never sent a
// turn/steer, turn/drainAsSteer or turn/promoteQueuedAsSteer it would answer
// Unavailable, from any of them.
//
// The status is the daemon's answer to "is this session working". It is read
// alone, never with ThreadModel.activeTurnId: that id is the transcript's
// bookkeeping of which turn row is open, and the projector closes one row
// before it opens the next. When the daemon runs consecutive turns inside one
// input (a queued message, a notification turn, a goal continuation, a
// drained steering carrier) openTurn emits turn/completed then turn/started,
// the hub relays each as its own message, and the status never leaves active.
// A predicate that read the id went false between those frames, which took
// Steer off the composer at every inline turn boundary and passed the skill
// guard's turn-end barrier mid-input. The daemon says idle with a
// thread/status/changed frame that always follows the closing turn/completed,
// so the status alone is never late in that direction.
//
// Capabilities are the harness's. The hub's `steer`, `interrupt` and `queue`
// are harness support alone (server/appwire_thread_projection.go appCapabilitiesLocked;
// none folds the status in, so an idle client can still tell a harness that
// supports an action from one that cannot). This derivation
// applies the status for all of them, so every action below reads one rule and
// no caller has to know which flags arrive pre-gated.
//
//   stop   turn/interrupt: active && interrupt.
//   steer  turn/steer: active && steer. With nothing running Send is the
//          route; the daemon would accept a steer while idle but it lands in
//          the next turn.
//   drain  turn/drainAsSteer and turn/promoteQueuedAsSteer: steer && (active
//          || resting with a non-empty queue). A session reports resting with
//          a queue in two cases (agent/session_state.go WireState upgrades
//          resting to active on any other pending queued work). A Stop parked
//          the queue (agent/session_client_mutation.go QueueHeld): a drain or
//          promote is one of the runs that releases it
//          (agent/session_client_mutation_queue.go, no status precondition).
//          Or the session cannot record its transcript
//          (agent/session_fail_closed.go): the queue runs by itself once it
//          can. The wire does not say which. Resting only: awaiting with a
//          queue is the ask boundary and that queue runs next on its own.
//   queue  turn/queue: active && queue.
//   send   turn/start: !active && send. The composer routes Send through
//          deriveSendQueueAvailability instead, which folds in its own
//          pending-send tier; this field is the plain wire rule.
//
// reason carries, for each false action, why: the harness's capability
// (STEER_UNAVAILABLE and its siblings) or the status (NO_ACTIVE_TURN).
export const NO_ACTIVE_TURN = "no active turn";
export const TURN_RUNNING = "a turn is running";
export const STEER_UNAVAILABLE = "Steer is not available for this session";
export const STOP_UNAVAILABLE = "Stop is not available for this session";
export const QUEUE_UNAVAILABLE = "Queue is not available for this session";
export const SEND_UNAVAILABLE = "Send is not available for this session";
export const QUEUE_EMPTY = "queue is empty";

export type SessionControlName = "stop" | "steer" | "drain" | "drainQueue" | "queue" | "send";

export interface SessionControls {
  stop: boolean;
  steer: boolean;
  // drain: the composer's drain, which appends what is typed before draining,
  // so it has something to send even with the queue empty. drainQueue: the
  // argless /drain-as-steer commands, which send the queue and nothing else and
  // are refused by the daemon ("queue is empty") when there is none.
  drain: boolean;
  drainQueue: boolean;
  queue: boolean;
  send: boolean;
  reason: Partial<Record<SessionControlName, string>>;
}

// Partial, because a client's capability snapshot may not carry every flag
// (native's completion registry filters on whatever the hub advertised); an
// absent flag reads as false, the same as the hub withholding it.
type ControlCapabilities = Partial<Pick<ThreadCapabilities, "steer" | "interrupt" | "queue" | "send">>;

// A session resting between turns: idle, or resting on a failed turn (the
// daemon reports systemError from a failed turn until the next turn starts;
// agent/session_state.go RestingWireState). A queue left at rest is the user's
// to release from either.
export function isSessionResting(statusType: string): boolean {
  return statusType === "idle" || statusType === "systemError";
}

// The statuses of a session that has shut down: its runtime is gone, and a
// first message resumes it. "notLoaded" is the shape a cold exited evener
// session arrives in (cmd/evener-hub/app_threadread.go's
// pastEntryThreadForList stamps it) and "closed" is a live session that shut
// down in front of the client; both are appwire's own vocabulary
// (appwire/types_protocol.go's ThreadStatus* constants). "ended" never crosses the
// wire, but deriveSendQueueAvailability treats it as terminal, so it is
// matched here too rather than leaving the two modules disagreeing about the
// same word. One set for every client, so none keeps its own copy.
export const SHUT_DOWN_STATUSES: ReadonlySet<string> = new Set(["ended", "closed", "notLoaded"]);

export function sessionControls(
  statusType: string,
  capabilities: ControlCapabilities,
  queueDepth: number,
): SessionControls {
  const active = isTurnActive(statusType);
  const parked = isQueueParked(statusType, queueDepth);
  const controls: SessionControls = {
    stop: active && capabilities.interrupt === true,
    steer: canSteer(statusType, capabilities),
    drain: canDrainQueue(statusType, capabilities, queueDepth),
    drainQueue: canDrainQueue(statusType, capabilities, queueDepth) && queueDepth > 0,
    queue: active && capabilities.queue === true,
    send: !active && capabilities.send === true,
    reason: {},
  };
  if (!controls.stop) controls.reason.stop = capabilities.interrupt === true ? NO_ACTIVE_TURN : STOP_UNAVAILABLE;
  if (!controls.steer) controls.reason.steer = capabilities.steer === true ? NO_ACTIVE_TURN : STEER_UNAVAILABLE;
  if (!controls.drain) {
    controls.reason.drain = capabilities.steer === true && !active && !parked ? NO_ACTIVE_TURN : STEER_UNAVAILABLE;
  }
  if (!controls.drainQueue) controls.reason.drainQueue = controls.reason.drain ?? QUEUE_EMPTY;
  if (!controls.queue) controls.reason.queue = capabilities.queue === true ? NO_ACTIVE_TURN : QUEUE_UNAVAILABLE;
  if (!controls.send) controls.reason.send = capabilities.send === true ? TURN_RUNNING : SEND_UNAVAILABLE;
  return controls;
}

// The internals of sessionControls, exported for the package qualification's
// smoke calls and the tests; surfaces read sessionControls.
export function isTurnActive(statusType: string): boolean {
  return statusType === "active";
}

// The session rests with messages still queued: a Stop parked them, or the
// session cannot record its transcript and runs them by itself once it can.
// Nothing here tells the two apart, so a surface must not blame a Stop. (A
// queue behind a running turn or a pending question is waiting, not parked.)
// The one statement of that rule, for the controls here and for surfaces that
// show a parked queue.
export function isQueueParked(statusType: string, queueDepth: number): boolean {
  return isSessionResting(statusType) && queueDepth > 0;
}

export function canSteer(statusType: string, capabilities: Partial<Pick<ThreadCapabilities, "steer">>): boolean {
  return isTurnActive(statusType) && capabilities.steer === true;
}

export function canDrainQueue(
  statusType: string,
  capabilities: Partial<Pick<ThreadCapabilities, "steer">>,
  queueDepth: number,
): boolean {
  if (capabilities.steer !== true) return false;
  return isTurnActive(statusType) || isQueueParked(statusType, queueDepth);
}

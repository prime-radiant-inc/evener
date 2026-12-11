// The one place a session's wire state, plus the facts around it, becomes the
// attention class every client shows: the phone's Board marks and state line,
// the web rail's dot family and the notification level. The hub states the
// approval half of the rule in hubapi.AttentionState; testdata/attention
// holds the cases both sides run. Pure functions, no imports.

export type AttentionClass =
  | "failed"
  | "question"
  | "approval"
  | "awaitingAnswer"
  | "warning"
  | "restartNeeded"
  | "working"
  | "waiting"
  | "idle"
  | "shutDown";

export interface AttentionFacts {
  askPending?: boolean;
  approvalPending?: boolean;
  // The agent ended its turn on communicate_next send_and_await_answer: it
  // waits on the human's free-form reply or action, without an ask_user
  // question. Actionable attention, unlike the legacy bare awaiting rest.
  awaitingAnswer?: boolean;
  // A live child is running (the phone Board counts running subagents).
  runningChildren?: boolean;
  // The hub's own wake fact: the row's session owns a non-agent job, a live
  // child or an armed watch that will wake it (NavigationSessionSummary's
  // wake_pending). Absent from an older hub.
  wakePending?: boolean;
  // A non-agent job the row's session owns is still running
  // (running_job_count): the old-hub stand-in for wakePending.
  runningJobs?: boolean;
  // An armed watch on the row's own session will wake it (armed_watch_count):
  // the old-hub stand-in for wakePending.
  armedWatches?: boolean;
  // The row's source cannot be reached, whatever state it last reported.
  offline?: boolean;
}

// normalizeWireState maps the raw ThreadStatus.type vocabulary onto the
// navigation summary's (hubcore.NormalizeState): closed->ended,
// systemError->errored. A normalized value passes through unchanged.
export function normalizeWireState(wireState: string): string {
  switch (wireState) {
    case "closed":
      return "ended";
    case "systemError":
      return "errored";
    default:
      return wireState;
  }
}

// These states outrank a pending approval: a failure, a session that needs a
// restart, and one that has ended or never loaded cannot be answered by an
// approval. The stale escalation never masks them.
const OUTRANKS_APPROVAL: ReadonlySet<string> = new Set(["errored", "restartRequired", "ended", "notLoaded"]);

// approvalWaiting says a session is waiting on a person to allow or deny a
// sandbox escalation. Its wire state cannot say so: the escalation blocks the
// turn mid-tool, so the state stays "active". It mirrors hubapi.AttentionState.
export function approvalWaiting(wireState: string, approvalPending: boolean): boolean {
  return approvalPending && !OUTRANKS_APPROVAL.has(normalizeWireState(wireState));
}

// attentionState is the precedence order: offline, failed, restart needed,
// shut down, then a blocking warning, a question, an approval, an awaited
// answer, working. Below those, any wake fact decides a rest: a session whose
// turn ended but owns a job, a live child, an armed watch or the hub's
// wake_pending flag is waiting (it will wake on its own), while a nonblocking
// warning with live work behind it keeps the working presentation it has
// always had. A rest with no wake fact is idle. A failed child never decides
// the parent's class, and neither does a wake fact decide a needs-you class:
// a session blocked on a person stays in the needs-you family however many
// children run (#8280). An awaiting turn with no pending question and no
// awaited answer is a turn that merely finished: it rests, so a wake fact
// reads it waiting rather than idle, but it never re-enters the needs-you
// family (#2629).
export function attentionState(wireState: string, facts: AttentionFacts = {}): AttentionClass {
  if (facts.offline) return "shutDown";
  const state = normalizeWireState(wireState);
  const decisive = decisiveClass(state);
  if (decisive && (decisive !== "warning" || facts.askPending || facts.approvalPending || facts.awaitingAnswer))
    return decisive;
  if (state === "awaiting" && facts.askPending) return "question";
  if (facts.approvalPending) return "approval";
  if (state === "awaiting" && facts.awaitingAnswer) return "awaitingAnswer";
  if (state === "active") return "working";
  // Any wake fact decides a rest: waiting for the rests the hub counts (idle
  // and the bare awaiting finish), working for a nonblocking warning, whose
  // live background work stays what is happening.
  const wake =
    facts.wakePending === true ||
    facts.runningJobs === true ||
    facts.armedWatches === true ||
    facts.runningChildren === true;
  if (wake) return decisive === "warning" ? "working" : "waiting";
  return decisive ?? "idle";
}

function decisiveClass(state: string): AttentionClass | null {
  switch (state) {
    case "errored":
      return "failed";
    case "restartRequired":
      return "restartNeeded";
    case "warning":
      return "warning";
    case "ended":
    case "notLoaded":
      return "shutDown";
  }
  return null;
}

// attentionNeedsYou says the class belongs to the needs-you family: someone
// has to look, as opposed to working, waiting, idle, shut down or failed. A
// finished turn rests - idle, or waiting on a wake source - so it never
// qualifies (#2629).
export function attentionNeedsYou(attention: AttentionClass): boolean {
  switch (attention) {
    case "question":
    case "approval":
    case "awaitingAnswer":
    case "warning":
    case "restartNeeded":
      return true;
    default:
      return false;
  }
}

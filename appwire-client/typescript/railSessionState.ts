import { approvalWaiting } from "./sessionAttention";

// The humanized wire state used by session summaries, including the web
// rail's title HoverCard: the same wire state vocabulary its cadenceStateFor
// reads, worded for a person rather than mapped to a broad Cadence family.
//
// "awaiting" itself splits on askPending and awaitingAnswer: "Question
// waiting" for a pending question, "waiting for you" for a turn stopped on
// communicate_next send_and_await_answer, and "idle" for an awaiting frame
// with neither, the shape an older daemon reported for a turn that ended
// asking for a reply (#2629). A plain reply rests idle and never reads
// awaiting.
// Return values are lowercase so each presentation surface can apply its own
// casing.
//
// "warning" gets its own word for the same reason (kata 59mx): it is a
// dedicated "Warning", distinct from either awaiting band. Sharing Cadence's "needs-you" dot family is still correct: only the
// dot family is shared by design, never the word.
//
// A pending approval (approvalWaiting) leads over working and resting states:
// the escalation blocks its turn mid-tool, so the session keeps
// reporting "active", and "working" would hide the one thing it needs from a
// person. A failure, a restart need and an ended session outrank it.
export function humanizeState(
  wireState: string,
  askPending: boolean,
  approvalPending = false,
  awaitingAnswer = false,
): string {
  if (approvalWaiting(wireState, approvalPending)) return "approval waiting";
  switch (wireState) {
    case "active":
      return "working";
    case "awaiting":
      if (needsResponseRest(wireState, askPending, awaitingAnswer)) return "idle";
      return askPending ? "question waiting" : "waiting for you";
    case "restartRequired":
      return "restart required";
    case "warning":
      return "warning";
    case "errored":
      return "failed";
    case "ended":
      return "ended";
    default: // "idle", "notLoaded", "", and any future/unknown value
      return "idle";
  }
}

// needsResponseRest says a session rests awaiting with no pending question
// and no awaited answer: the legacy shape an older daemon reported for a turn
// that ended asking for a reply, not the actionable wait
// communicate_next send_and_await_answer produces. The hub's
// hubapi.NeedsResponse draws the same line.
//
// Cutover 2026-12-04: a daemon older than awaitingAnswer cannot send it, so
// its bare awaiting turn still reads as this rest.
export function needsResponseRest(wireState: string, askPending: boolean, awaitingAnswer = false): boolean {
  return wireState === "awaiting" && !askPending && !awaitingAnswer;
}

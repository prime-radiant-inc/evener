import {
  type AttentionFacts,
  attentionNeedsYou,
  attentionState,
  type NavigationSessionSummary,
  needsResponseRest,
} from "@evener/appwire-client";
import type { NotificationsLoudScopePref } from "../stores/prefs";

export type AttentionLevel = "working" | "needs_you" | "error" | "idle";

export function levelFromState(state: string, facts: AttentionFacts = {}): AttentionLevel {
  const attention = attentionState(state, facts);
  if (attentionNeedsYou(attention)) return "needs_you";
  switch (attention) {
    // A waiting rest wakes on its own: still in flight, nothing for a person
    // to act on.
    case "working":
    case "waiting":
      return "working";
    case "failed":
      return "error";
    default:
      return "idle";
  }
}

export interface AttentionEntry {
  ref: string;
  title: string;
  level: "needs_you" | "error";
  askPending: boolean;
  approvalPending: boolean;
  awaitingAnswer: boolean;
  // The session rests awaiting with no question: an older daemon reported
  // that shape for a turn that ended asking for a reply. A plain reply rests
  // idle instead.
  needsResponse: boolean;
}

export function snapshotFromNavigation(rows: readonly NavigationSessionSummary[] | null): Map<string, AttentionEntry> {
  const snapshot = new Map<string, AttentionEntry>();
  if (!rows) return snapshot;
  for (const row of rows) {
    const approvalPending = row.approval_pending === true;
    const awaitingAnswer = row.awaiting_answer === true;
    // An approval blocks its turn mid-tool, so the row still reports
    // "active"; like the hub's promotedAttentionLevel, a pending approval
    // makes any row short of a failure need you.
    const level = levelFromState(row.state, {
      askPending: row.ask_pending === true,
      approvalPending,
      awaitingAnswer,
    });
    if (level !== "needs_you" && level !== "error") continue;
    snapshot.set(row.ref, {
      ref: row.ref,
      title: row.title,
      level,
      askPending: row.ask_pending === true,
      approvalPending,
      awaitingAnswer,
      needsResponse: needsResponseRest(row.state, row.ask_pending === true, awaitingAnswer),
    });
  }
  return snapshot;
}

function isLoud(entry: AttentionEntry, loudScope: NotificationsLoudScopePref): boolean {
  return (
    loudScope === "all" ||
    entry.askPending ||
    entry.approvalPending ||
    entry.awaitingAnswer ||
    entry.needsResponse ||
    entry.level === "error"
  );
}

// A session fires when it becomes loud: on entering the tier, or when a row
// already in it turns into something the scope alerts for (a warning that
// settles into a reply request, or an awaited-answer wait whose background
// wake escalates directly into a newly pending approval or terminal failure
// without an intermediate working sample). A row that stays at the same loud
// condition never re-fires.
export function detectFires(
  prev: Map<string, AttentionEntry>,
  next: Map<string, AttentionEntry>,
  loudScope: NotificationsLoudScopePref,
): AttentionEntry[] {
  const fires: AttentionEntry[] = [];
  for (const [ref, entry] of next) {
    if (!isLoud(entry, loudScope)) continue;
    const before = prev.get(ref);
    const awaitingEscalated =
      before !== undefined &&
      before.level === "needs_you" &&
      before.awaitingAnswer &&
      !before.approvalPending &&
      !before.askPending &&
      (entry.level === "error" || entry.approvalPending || entry.askPending);
    if (before && isLoud(before, loudScope) && !awaitingEscalated) continue;
    fires.push(entry);
  }
  return fires;
}

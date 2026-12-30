// Leaf notification classification/folding and refresh/replay stages for the
// threads store. The store owns shared state and passes only the maps and
// operations each leaf needs.

import {
  type AnyNotification,
  applyNotification,
  notificationPreservesConversation,
  SHUT_DOWN_STATUSES,
  type ThreadModel,
} from "@evener/appwire-client";
import { isEntryTranscriptBackgroundOnly } from "./entryTranscriptRoutes";
import { shardedMap } from "./shardedMap";
import type { ThreadModelIndex } from "./threadsPublication";
import type { MutationRuntime } from "./threadsSend";

// Pushes whose acceptance retires a response-derived local commit: the goal
// push retires setGoal's, the notes push retires setHumanNote's. The
// pending-hydration path (targeted sets below) and the steady-state path
// (the per-method blocks in handleNotification) must agree on exactly this
// set, so it lives here rather than inline in both.
export function isFallbackInvalidatingPush(method: string): boolean {
  return method === "evener/goal/updated" || method === "evener/notes/updated";
}

// Fold one notification into matching models; real-pane updates also append
// the same timestamp to their liveness trace.
//
// Routing equivalence argument (why routeByNotificationKey is the scan):
// notificationTargetsThread (protocol/reducer.ts) targets a model by
// params.ref first, else by params.threadId, and both are read off the
// frame's own params — method-agnostic, so the equivalence holds for EVERY
// notification, in the generated catalog or not, and no per-method gate or
// fallback scan is needed:
//   - ref present: exactly the model with model.ref === params.ref, which is
//     map.get(params.ref) (model.ref === map key, hydrateThread
//     construction). A ref matching no map entry means the scan would select
//     nothing.
//   - ref absent, threadId present: exactly the models with
//     model.threadId === params.threadId, which is byThreadId.get(threadId)
//     resolved through the map. The reducer never rewrites threadId (only
//     hydrateThread sets it), so the index is authoritative.
//   - both absent: notificationTargetsThread returns false for every model —
//     the scan is a guaranteed no-op, and routeByNotificationKey's null
//     return produces the same result (no changedRefs, no frame-time writes).
// A reducer fold that produces a new model object keeps its ref/threadId
// (index-stability note above), so routing needs NO re-index here. For a
// ref-routed frame the router returns the single model directly (no wrapper
// array); changedRefs order differs from the scan's map-iteration order, but
// its only consumer (handleNotification's frameTimes loop) is
// order-insensitive, and applyToMap is module-private.
//
// The result names the entries the frame changed rather than a rewritten map.
// The caller applies them to the published map one entry at a time, so a frame
// that changes one model never copies the entries it did not touch.
export function applyToMap(
  routeByNotificationKey: (
    map: ReadonlyMap<string, ThreadModel>,
    index: ThreadModelIndex,
    n: AnyNotification,
    skippedRefs: ReadonlySet<string> | undefined,
  ) => ThreadModel | ThreadModel[] | null,
  foldNotification: (
    model: ThreadModel,
    notification: AnyNotification,
    now: number,
    previous?: ThreadModel,
  ) => { model: ThreadModel; endedResumeOnly: boolean },
  map: ReadonlyMap<string, ThreadModel>,
  index: ThreadModelIndex,
  n: AnyNotification,
  now: number,
  skippedRefs?: ReadonlySet<string>,
  previousModels: ReadonlyMap<string, ThreadModel> = map,
): {
  // The models this frame rewrote, keyed by ref, in fold order. Empty when the
  // frame changed nothing; the caller then publishes no new map at all. The
  // caller owns this bag and may project an entry before publishing it.
  updated: Map<string, ThreadModel>;
  changedRefs: string[];
  acceptedRefs: string[];
  // Refs whose thread/status/changed fold moved them OFF the shut-down set: the
  // merely-resumable window those refs' snapshots described has ended, so their
  // recovery obligation is the caller's to clear (see handleNotification).
  endedResumeOnlyRefs: string[];
} {
  const updates = new Map<string, ThreadModel>();
  const changedRefs: string[] = [];
  const acceptedRefs: string[] = [];
  const endedResumeOnlyRefs: string[] = [];
  const routed = routeByNotificationKey(map, index, n, skippedRefs);
  if (!routed) return { updated: updates, changedRefs, acceptedRefs, endedResumeOnlyRefs };
  for (const model of Array.isArray(routed) ? routed : [routed]) {
    acceptedRefs.push(model.ref);
    const folded = foldNotification(model, n, now, previousModels.get(model.ref));
    if (folded.model === model) continue;
    updates.set(model.ref, folded.model);
    if (folded.endedResumeOnly) endedResumeOnlyRefs.push(model.ref);
    changedRefs.push(model.ref);
  }
  return { updated: updates, changedRefs, acceptedRefs, endedResumeOnlyRefs };
}

// applyThreadUpdates publishes `updates` over `map`, sharing every entry the
// frame did not rewrite. `project` may replace a rewritten model with the
// surface this map publishes for it. Returns null when there is nothing to
// publish, so a no-op frame keeps the published instance and its subscribers
// never run.
export function applyThreadUpdates(
  map: ReadonlyMap<string, ThreadModel>,
  updates: ReadonlyMap<string, ThreadModel>,
  project?: (ref: string, model: ThreadModel) => ThreadModel,
): ReadonlyMap<string, ThreadModel> | null {
  if (updates.size === 0) return null;
  let next = shardedMap(map);
  for (const [ref, model] of updates) next = next.with(ref, project ? project(ref, model) : model);
  return next;
}

// A folded notification that moved a ref OFF the shut-down set ends the
// merely-resumable shape that ref's snapshot described: the resume the hub bit
// was stamped for has started, so the snapshot's resumeOnlyFoldable bit must
// not outlive the status that carried it. The bit is written ONLY by a snapshot
// hydration (reducer.ts's threadFields), while the thread/status/changed branch
// keeps ...model, so without this a stale bit would ride a live status. The
// predicate reads no status of its own, so this is where a bit whose shut-down
// snapshot has ended is cleared - the bit belongs to the snapshot, not to every
// later frame. The ref is reported so the caller clears the recovery obligation
// the same snapshot armed. Only the off-set direction counts: a fold onto the
// set (or within it) keeps the window, and the reverse transition is a shutdown,
// not a resume.
function settleResumeOnlyOffShutdown(
  previous: ThreadModel,
  updated: ThreadModel,
  endedRefs: string[],
  activeStops: ReadonlyMap<string, unknown>,
  invalidateResumeOnlyForReconnect: (model: ThreadModel) => ThreadModel,
): ThreadModel {
  if (!SHUT_DOWN_STATUSES.has(previous.status.type) || SHUT_DOWN_STATUSES.has(updated.status.type)) {
    return updated;
  }
  // Only a model that genuinely carried the snapshot's resume-only shape ends
  // here. A ref that was never resume-only - a restart-required daemon, an
  // unconfirmed force-stop exit, connection recovery - keeps both its bit
  // (already false) and its recovery obligation: an off-shut-down status fold
  // alone is not evidence the hub resumed it, so clearing that ref's fence
  // would admit mutations the hub still rejects.
  if (previous.resumeOnlyFoldable !== true) {
    return updated;
  }
  // A Stop this page started still owns the ref's obligation until its RPC
  // settles (the hub holds Stopping > 0, refusing even turn/start, for that
  // whole window), so the ref is not reported for the obligation clear. Its bit
  // still clears with the snapshot.
  if (!activeStops.has(updated.ref)) endedRefs.push(updated.ref);
  return invalidateResumeOnlyForReconnect(updated);
}

export function foldCanonicalNotification(
  conversationSnapshots: WeakMap<ThreadModel, ThreadModel>,
  activeStops: ReadonlyMap<string, unknown>,
  invalidateResumeOnlyForReconnect: (model: ThreadModel) => ThreadModel,
  model: ThreadModel,
  notification: AnyNotification,
  now: number,
  previous: ThreadModel = model,
): { model: ThreadModel; endedResumeOnly: boolean } {
  const endedRefs: string[] = [];
  const display = isEntryTranscriptBackgroundOnly(model.ref) ? "onRead" : "immediate";
  const folded = applyNotification(model, notification, now, display);
  const updated = settleResumeOnlyOffShutdown(
    previous,
    folded,
    endedRefs,
    activeStops,
    invalidateResumeOnlyForReconnect,
  );
  if (updated !== model && notificationPreservesConversation(notification.method, model, updated)) {
    conversationSnapshots.set(updated, conversationSnapshots.get(model) ?? model);
  }
  return { model: updated, endedResumeOnly: endedRefs.includes(model.ref) };
}

// Refs among `candidates` whose history.invalidatedAtGeneration is set in
// `next` and differs from what it was in `prev` - a fresh invalidation
// (first set, or re-armed at a newer signal; reducer.ts's classifySignal).
// Not every accepted notification invalidates, so this scans only the refs
// applyToMap actually changed, not the whole map.
export function newlyInvalidatedHistoryRefs(
  prev: ReadonlyMap<string, ThreadModel>,
  next: ReadonlyMap<string, ThreadModel> | null,
  candidates: readonly string[],
): string[] {
  if (!next) return [];
  const refs: string[] = [];
  for (const ref of candidates) {
    const before = prev.get(ref)?.history?.invalidatedAtGeneration;
    const after = next.get(ref)?.history?.invalidatedAtGeneration;
    if (after !== undefined && after !== before) refs.push(ref);
  }
  return refs;
}

// Both of a fenced refreshThread's fence evaluations owe the ref they cancel
// the same unwind: a Stop-canceled refresh must not leave standing what its
// session banked on the way - the dispatch gate the enqueue path or an
// earlier refresh opened, and the restart-blocking obligation a proven
// snapshot cleared - or the outbox's own later discovery scan would dispatch
// queued mutations on the strength of both despite the acknowledged Stop. The
// ref leaves the dispatchable set, and the obligation re-arms (the forceStop
// tail's own retention rule) until a fresh snapshot proves it can clear.
//
// But only the ref's NEWEST tracked-hydration attempt may unwind (the attempt
// is the caller's own beginThreadHydration stamp): a superseded refresh
// published nothing to bank, and an overtaken one's banking belongs to the
// newer attempt's fresh proof, so a stale cancellation re-arming recovery
// here would clobber a resume that already succeeded - including closing the
// newer attempt's reconciliation out of its own clear, whose captured
// obligation symbol would no longer match. A refresh that never began
// (no attempt) banked nothing either and does not unwind.
export function unwindStopCanceledRefresh(
  ref: string,
  attempt: number | undefined,
  trackedHydrationAttempts: ReadonlyMap<string, number>,
  dispatchableMutationRefs: Set<string>,
  rearmRestartBlockingObligation: (ref: string) => void,
): void {
  if (attempt === undefined || trackedHydrationAttempts.get(ref) !== attempt) return;
  dispatchableMutationRefs.delete(ref);
  rearmRestartBlockingObligation(ref);
}

export function runAcceptedCopyReplay(
  runtime: MutationRuntime,
  ref: string,
  statusOnly: boolean,
  failedAcceptedCopyReplays: Map<string, { failures: number; retryAt: number }>,
  isCurrentMutationRuntime: (runtime: MutationRuntime | null) => runtime is MutationRuntime,
): void {
  runtime.dispatcher.reconcileAcceptedCopies(ref, new Set(), { statusOnly }).then(
    () => {
      if (isCurrentMutationRuntime(runtime)) failedAcceptedCopyReplays.delete(ref);
    },
    () => {
      if (!isCurrentMutationRuntime(runtime)) return;
      const failures = (failedAcceptedCopyReplays.get(ref)?.failures ?? 0) + 1;
      // The first retry takes the next opportunity, later ones wait up to a minute.
      const delay = Math.min(2_000 * (2 ** (failures - 1) - 1), 60_000);
      failedAcceptedCopyReplays.set(ref, { failures, retryAt: performance.now() + delay });
    },
  );
}

export function retryFailedAcceptedCopyReplay(
  runtime: MutationRuntime,
  ref: string,
  authoritative: boolean,
  failedAcceptedCopyReplays: Map<string, { failures: number; retryAt: number }>,
  isCurrentMutationRuntime: (runtime: MutationRuntime | null) => runtime is MutationRuntime,
): void {
  const failed = failedAcceptedCopyReplays.get(ref);
  if (!failed || performance.now() < failed.retryAt) return;
  // The attempt in flight owns the claim until it answers.
  failed.retryAt = Number.POSITIVE_INFINITY;
  // Only a live read proves a payload replay safe; a status ask always is.
  runAcceptedCopyReplay(runtime, ref, !authoritative, failedAcceptedCopyReplays, isCurrentMutationRuntime);
}

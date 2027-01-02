// Resume-only projection, send eligibility predicates, direct-send admission listener set, and durable/direct mutation enqueue pipeline for the threads store.

import type { AppwireClientLike, ThreadModel } from "@evener/appwire-client";
import { canWriteSharedNotes } from "@evener/appwire-client";
import type { PendingTurnEntry } from "@evener/appwire-client/state/mutation";
import type { StoreApi } from "zustand/vanilla";
import { connectionStore } from "./connection";
import type { MutationAttachment, MutationCommit, MutationIntent, MutationOutboxRecord } from "./mutationOutbox";
import { isRecoveryFenced, isResumeOnly, isSendResumes, type ResumeOnlySignals } from "./recoveryFence";
import { displayConfirmedLive, pinMutationRef } from "./threadsClaims";
import { isStorageFailure } from "./threadsErrors";
import type { PendingThreadHydration } from "./threadsHydration";
import type { MutationRuntime } from "./threadsSend";
import {
  admitDirectSend,
  directSendEligible,
  disarmQuiescedMutationArm,
  dispatchMutationDirectly,
  enqueueDurableMutation,
  markInputSubmission,
  RECOVERY_FENCE_REFUSALS,
  releaseInflightDurableEnqueue,
  waitsForConnection,
} from "./threadsSend";
import type { DirectSendAdmission, OwnedHydration, ThreadsStoreState } from "./threadsTypes";
import { getReadyEpoch, getWiredClient } from "./wiredClient";

export interface ThreadsEnqueueDeps {
  threadsStore: StoreApi<ThreadsStoreState>;
  INDEXEDDB_UNAVAILABLE: string;
  dispatchableMutationRefs: Set<string>;
  inflightDurableEnqueues: Map<string, number>;
  ownedThreadHydrations: Map<string, OwnedHydration>;
  pendingMutationReconciliations: Map<string, Promise<void>>;
  pendingThreadHydrations: Map<string, PendingThreadHydration>;
  watchRefCounts: Map<string, number>;
  currentDispatchClient(
    targetRef?: string,
    method?: string,
    requireArmed?: boolean,
    options?: { storageBlockedAdmissible?: boolean },
  ): AppwireClientLike | null;
  deleteDispatchableRef(ref: string): void;
  getMutationRuntime(): MutationRuntime | null;
  hasUndeliveredMutation(ref: string): boolean;
  noteMutationStateChange(ref: string): void;
  noteUndeliveredMutation(ref: string, clientMutationId: string): void;
  notifyMutationPersistence(targetRefs: Iterable<string>, committed?: MutationCommit): void;
  requireClient(): AppwireClientLike;
  requireReadyClient(timeoutMs?: number): Promise<AppwireClientLike>;
  resumeFencedForSend(
    ref: string,
    automatic?: boolean,
    inherited?: { stopEpoch?: number; stopGeneration?: number; userIntentStopGeneration?: number },
  ): Promise<void>;
  syncTranscriptResidencyOwners(ref: string): void;
  trackedThreadModel(ref: string): ThreadModel | undefined;
  wakeForegroundDuringRecovery(ref: string): void;
}

export function createThreadsEnqueue(deps: ThreadsEnqueueDeps) {
  interface ResumeOnlyProjection {
    // Whether `ref`'s durable outbox has been read and published into the
    // projection. An installed projection whose first durable read for the ref
    // has not resolved yet still holds an EMPTY outbox for it - the same map a
    // ref with no rows holds - so a predicate that read only hasBlockedUnknown/
    // hasQueuedNonSend would report "no uncertainty" through exactly the window
    // between hydration and the refresh completing, where an unreconciled
    // blockedUnknown row can sit. Both reads below therefore fail closed until
    // this is true, per ref.
    isLoaded(ref: string): boolean;
    hasBlockedUnknown(ref: string): boolean;
    // Queued non-turn/start rows (still "submitting", attempted or not): a
    // turn/start queued behind one starves at the target's FIFO, so a ref holding
    // one is not foldable.
    hasQueuedNonSend(ref: string): boolean;
    // Retry's pending-owner input, read at activation: the reconciled entries
    // for `ref`. The shared eligibility decision applies ownPendingTurnInput,
    // and threads.ts cannot import the pending-turns store back without a cycle,
    // so it registers the read here beside the fence's own. Readiness is the
    // threads store's own reactive `pendingProjectionLoadedRefs` copy.
    pendingTurnEntries(ref: string): readonly PendingTurnEntry[];
    // The same per-session submission guard ordinary Send/press uses
    // (submittingRefs through pendingTurnsStore). Retry begins and ends one
    // submission through it, so an ordinary send whose durable enqueue is still
    // in flight blocks Retry, and Retry's own window blocks a second send.
    beginSubmission(ref: string): boolean;
    endSubmission(ref: string): void;
  }
  let resumeOnlyProjection: ResumeOnlyProjection | null = null;

  function installResumeOnlyProjection(projection: ResumeOnlyProjection): void {
    resumeOnlyProjection = projection;
  }

  // The pending-turns projection publishes a ref's durable-read readiness here
  // at the same moment it records it for the fence's own predicate: one
  // authority, a reactive copy for consumers. A transition notifies subscribers,
  // so a mounted Retry action re-renders unloaded -> loaded (or back) rather than
  // reading a stale plain Set.
  function setPendingProjectionLoaded(ref: string, loaded: boolean): void {
    deps.threadsStore.setState((state) => {
      if (state.pendingProjectionLoadedRefs.has(ref) === loaded) return {};
      const pendingProjectionLoadedRefs = new Set(state.pendingProjectionLoadedRefs);
      if (loaded) pendingProjectionLoadedRefs.add(ref);
      else pendingProjectionLoadedRefs.delete(ref);
      return { pendingProjectionLoadedRefs };
    });
  }

  // Whether ref's durable outbox holds delivery-uncertain (blockedUnknown) rows,
  // as the pending-turns projection last published them. True when no projection
  // is installed OR the ref's own durable outbox has not loaded yet (failing
  // closed - an installed-but-unrefreshed projection holds an empty outbox for
  // every ref). Exported so a surface that reasons about the fence can ask the
  // same question the store-wide predicate does.
  function hasBlockedUnknown(ref: string): boolean {
    return (
      resumeOnlyProjection === null ||
      !resumeOnlyProjection.isLoaded(ref) ||
      resumeOnlyProjection.hasBlockedUnknown(ref)
    );
  }

  // Whether ref's durable outbox holds a queued non-turn/start row (still
  // "submitting", attempted or not), as the pending-turns projection last
  // published them. True when no projection is installed OR the ref's own
  // durable outbox has not loaded yet (failing closed). Exported so a surface
  // that reasons about the fence can ask the same question the store-wide
  // predicate does.
  function hasQueuedNonSend(ref: string): boolean {
    return (
      resumeOnlyProjection === null || !resumeOnlyProjection.isLoaded(ref) || resumeOnlyProjection.hasQueuedNonSend(ref)
    );
  }

  // The pending owner's inputs for Retry's shared decision, read at activation
  // rather than trusted from the render that disabled (or enabled) the button.
  // A ref whose durable pending read has not resolved is UNKNOWN, not empty:
  // activation fails closed through the gate's not-ready reason, exactly as the
  // rendered action stays disabled. No installed projection is likewise unknown
  // (and has no entries to offer).
  function retryPendingInputNow(ref: string): {
    pendingMutations: readonly PendingTurnEntry[] | null;
    pendingMutationsReady: boolean;
  } {
    const projection = resumeOnlyProjection;
    return {
      pendingMutations: projection?.pendingTurnEntries(ref) ?? null,
      // No installed projection is unknown, not empty, exactly as before the
      // shared decision.
      pendingMutationsReady: projection !== null && deps.threadsStore.getState().pendingProjectionLoadedRefs.has(ref),
    };
  }

  // Retry's share of the composer's per-session submission guard. The pending
  // store owns `submittingRefs`; no projection installed means no shared owner
  // can certify the window, so Retry fails closed.
  function beginSharedSubmission(ref: string): boolean {
    return resumeOnlyProjection?.beginSubmission(ref) ?? false;
  }

  function endSharedSubmission(ref: string): void {
    resumeOnlyProjection?.endSubmission(ref);
  }

  // isResumeOnly over the store's current model for ref: the ADMISSION
  // predicate the press (liveControls) and enqueue (enqueueMutationIntent) paths
  // share. Unlike isResumeOnly it reads the delivery-uncertain signal
  // itself, from the pending-turns projection (hasBlockedUnknown), and the
  // queued-non-send signal (hasQueuedNonSend), so a direct caller that bypassed
  // the composer's own reads - the palette's slash fallthrough, the ask dock's
  // batch send, a failed turn's Retry - still keeps the fence while blockedUnknown
  // rows or a queued non-send row stand. It can also read the store's own
  // in-flight Stop (stoppingRefs). Dispatch reads its sibling instead:
  // resumeOnlyDispatchable omits the queued-non-send clause because at
  // dispatch the named head record may itself be the send, with no non-send row
  // ahead of it (currentDispatchClient).
  function resumeOnlyModel(ref: string): boolean {
    const model = deps.threadsStore.getState().threads.get(ref);
    return model !== undefined && isResumeOnly(model, localFenceSignals(ref));
  }

  // The store's client-side fence signals, read once from the current state: the
  // delivery-uncertain rows, the in-flight Stop, the queued non-send row, and the
  // mutation-recency mark. resumeOnlyModel, sendResumesModel and
  // sendDrivenModel all share this one literal.
  function localFenceSignals(ref: string): ResumeOnlySignals {
    const state = deps.threadsStore.getState();
    return {
      stopInFlight: state.stoppingRefs.has(ref),
      uncertainMessages: hasBlockedUnknown(ref),
      queuedNonSend: hasQueuedNonSend(ref),
      mutationStateAuthoritative: state.mutationAuthorityRefs.has(ref),
    };
  }

  // isSendResumes over the store's current model for ref: the ADMISSION
  // predicate enqueueMutationIntent and the press (liveControls) share, read from
  // the same store-wide signals resumeOnlyModel reads.
  function sendResumesModel(ref: string): boolean {
    const model = deps.threadsStore.getState().threads.get(ref);
    return (
      model !== undefined &&
      isSendResumes(model, deps.threadsStore.getState().restartBlockingObligations.has(ref), localFenceSignals(ref))
    );
  }

  // The two faces whose only recovery action is a Send: the merely-resumable fold
  // and the Send-resumes face. The admission (enqueueMutationIntent) and the press
  // (liveControls' pressRefusal) both admit turn/start for exactly this union, so
  // they read this one helper rather than recombining the pair.
  function sendDrivenModel(ref: string): boolean {
    return resumeOnlyModel(ref) || sendResumesModel(ref);
  }

  // The DISPATCH reading of the resume-only carve-out, used by
  // currentDispatchClient when it names the exact head record it is about to
  // send. It is deliberately NOT resumeOnlyModel: the two callers ask
  // genuinely different questions. resumeOnlyModel answers ADMISSION - "may
  // a new send be minted behind this queue?" - where any queued non-send row is
  // genuinely ahead of the candidate, so hasQueuedNonSend belongs. Dispatch asks
  // "is this exact head record admissible?", and the head record is the next
  // thing the wire sees: a queued non-send row BEHIND a head turn/start is not
  // ahead of it, so it must not park the head. currentDispatchClient still
  // exempts only turn/start (and the ref-less/pre-record calls), so the gate
  // names a queued non-send method itself and parks it; this reading only stops
  // a tail non-send row from refusing the head send. The delivery-uncertain and
  // in-flight-Stop signals stay, because both fence the head record too.
  function resumeOnlyDispatchable(ref: string): boolean {
    const state = deps.threadsStore.getState();
    const model = state.threads.get(ref);
    return (
      model !== undefined &&
      isResumeOnly(model, {
        stopInFlight: state.stoppingRefs.has(ref),
        uncertainMessages: hasBlockedUnknown(ref),
      })
    );
  }

  // Whether a due note save must keep waiting in its draft: the client is away,
  // the session's read on this connection has not landed, or the session takes no
  // notes now. An ended or deleted session never takes the note, so its save goes
  // on and is refused.
  function noteSaveWaits(ref: string): boolean {
    const state = deps.threadsStore.getState();
    const model = deps.trackedThreadModel(ref);
    if (state.deletedRefs.has(ref) || model?.status.type === "ended" || model?.status.type === "closed") return false;
    return (
      connectionStore.getState().client?.state !== "ready" ||
      !dispatchReplayGateOpen(ref) ||
      // A failed read is being retried, so the model is from before it.
      deps.ownedThreadHydrations.has(ref) ||
      !displayConfirmedLive(model) ||
      !canWriteSharedNotes(model) ||
      isRecoveryFenced(state.restartBlockingObligations.has(ref) || state.stoppingRefs.has(ref))
    );
  }

  // The hydrated-replay gate: a matching pending hydration for the ref keeps
  // dispatch closed while its replay is in flight. Read at the moment it is
  // consulted, never from a value captured earlier - the click's arming and the
  // commit's re-arm both ask NOW, so a hydration that starts or finishes across
  // the write is seen either way. (A captured snapshot would re-arm during a
  // replay that started mid-write, or skip the re-arm for a hydration that
  // finished mid-write, leaving the committed row unarmed until the next
  // discovery.)
  function dispatchReplayGateOpen(ref: string): boolean {
    const pending = deps.pendingThreadHydrations.get(ref);
    return pending?.client !== getWiredClient() || pending.epoch !== getReadyEpoch();
  }

  // A small listener registry for module seams: publish isolates a throwing
  // listener from the operation that is notifying it.
  function createListenerSet<T>(label: string) {
    const listeners = new Set<(value: T) => void>();
    return {
      subscribe(listener: (value: T) => void): () => void {
        listeners.add(listener);
        return () => {
          listeners.delete(listener);
        };
      },
      publish(value: T): void {
        for (const listener of listeners) {
          try {
            listener(value);
          } catch (error) {
            console.error(`${label} listener failed`, error);
          }
        }
      },
    };
  }

  // The id a storage-fallback send minted; see pendingTurns' recordDirectSend
  // for why the pending store needs it.
  const directSendAdmissions = createListenerSet<DirectSendAdmission>("Direct-send admission");

  function subscribeDirectSendAdmission(listener: (admission: DirectSendAdmission) => void): () => void {
    return directSendAdmissions.subscribe(listener);
  }

  // Resolves to the id of the durable row it wrote; a send that went out directly
  // has none.
  async function sendMutationIntent(
    intent: MutationIntent,
    stopBarrier?: Promise<number>,
  ): Promise<string | undefined> {
    // The recovery fence is enforced at the shared admission every durable
    // action funnels through (enqueueMutationIntent's central check), so the
    // alternate send paths - the palette's slash fallthrough, the ask dock's
    // batch send, a failed turn's Retry - hear the same refusal the surfaces
    // render, with nothing parked behind it.
    //
    // The Send-resumes face is the one shape the fence admits: its send parks
    // (no RPC leaves while the obligation stands). After the durable write the
    // store runs the resume the standalone button used to, and the deferred
    // dispatch tails drain the parked row once the resume reconciles. The face
    // is read AFTER the write: a hydration that landed while the write was in
    // flight is the snapshot the admission saw, and re-reading here keeps the
    // drive from being skipped (or spuriously started) across that window.
    // Mark the composer's shared per-session submission guard for every ordinary
    // send path, not only the ones wrapped by submitWithPendingTracking: the
    // command palette's slash fallthrough and the ask dock call send() directly.
    // The marker must exist before the durable enqueue, because Retry can look
    // at an empty projection while that write is still in flight. A submission
    // the composer already marked owns the marker, so this call does not end it.
    const release = markInputSubmission(intent.targetRef, beginSharedSubmission, endSharedSubmission);
    try {
      const record = await enqueueMutationIntent(intent, undefined, "enqueue", stopBarrier);
      if (sendResumesModel(intent.targetRef)) void deps.resumeFencedForSend(intent.targetRef);
      return record?.clientMutationId;
    } finally {
      release();
    }
  }

  async function enqueueMutationIntent(
    intent: MutationIntent,
    onCommitted?: (record: MutationOutboxRecord) => void,
    durableWrite: "enqueue" | "interruptAndCancel" = "enqueue",
    capturedStopBarrier?: Promise<number>,
    takenBack?: MutationIntent,
  ): Promise<MutationOutboxRecord | undefined> {
    const ref = intent.targetRef;
    // The recovery fence, enforced at the one funnel every durable action
    // passes through: a fenced local session's durable intent could only park
    // (the hub refuses these methods for the obligation's whole window), so it
    // is refused here - before any durable write, so every caller shape hears
    // the same admission refusal.
    const fenceRefusal = RECOVERY_FENCE_REFUSALS[intent.method];
    const admissionState = deps.threadsStore.getState();
    if (
      fenceRefusal !== undefined &&
      // The obligation, OR an in-flight Stop of our own: a stale thread refresh
      // can clear restartBlockingObligations while the forceStop RPC still
      // drains, and the hub holds Stopping > 0 (refusing even turn/start) for
      // that whole window - so stopInFlight is an independent fence here, not
      // only a blocker of the resume-only carve-out below.
      isRecoveryFenced(admissionState.restartBlockingObligations.has(ref) || admissionState.stoppingRefs.has(ref)) &&
      // Two shapes admit turn/start at this funnel. A merely-resumable session
      // folds its resume into the send - the hub admits it (cmd/evener-hub's
      // sessionActionRecoveryError turn/start carve-out). The Send-resumes face
      // (isSendResumes) is the broad complement: its only recovery action
      // used to be the standalone Resume button, and a send now drives that
      // resume in the store (resumeFencedForSend) with the button's protections,
      // so its intent must be admitted to park rather than refused. There a
      // message behind a waiting one is a turn/queue, which parks and drives the
      // same resume. turn/start on a live Stop drain or a restartRequired daemon
      // is neither; every other fenced verb keeps the refusal unchanged.
      !(intent.method === "turn/start" && sendDrivenModel(ref)) &&
      !(intent.method === "turn/queue" && sendResumesModel(ref))
    )
      throw new Error(fenceRefusal);
    const client = deps.requireClient();
    const runtime = deps.getMutationRuntime();
    if (client.state !== "ready" && (runtime === null || !waitsForConnection(client, intent)))
      throw new Error(`threads store: cannot enqueue mutation while ${client.state}`);
    if (runtime === null) {
      // No IndexedDB at all: no durable row can be written, so the click-time
      // capture, the reconcile bookkeeping and the dispatcher do not exist either.
      // A composer send still goes out directly (see admitDirectSend); every other
      // durable write keeps its fail-closed contract. A ref the recovery fence
      // refuses to dispatch - a Send-resumes local session whose obligation still
      // stands, say - is refused here too, just as the storage-failure fallback
      // below refuses it.
      const dispatchClient = directSendEligible(intent.method, durableWrite)
        ? admitDirectSend(
            ref,
            intent,
            deps.currentDispatchClient,
            deps.hasUndeliveredMutation,
            deps.inflightDurableEnqueues,
          )
        : null;
      if (dispatchClient === null) {
        throw new Error(deps.INDEXEDDB_UNAVAILABLE);
      }
      await dispatchMutationDirectly(dispatchClient, intent, deps.requireClient, deps.requireReadyClient, (admission) =>
        directSendAdmissions.publish(admission),
      );
      return undefined;
    }
    // §4's stop barrier, the click-time half: the capture's read transaction is
    // REQUESTED here, at true click time — inside the click's own synchronous
    // prefix, before `await runtime.start` and every other wait in the enqueue
    // chain — so nothing can take the queue position ahead of it. On a warm
    // connection the read's transaction is the click's first; on a cold one the
    // request itself issues the open, and the capture is the first transaction
    // the reopened connection creates. A Stop whose durable write is created
    // after this request lands either before the enqueue's own write — the
    // comparison reads its bump, and the row commits born-"canceled" — or after
    // it, where the Stop's cancel scan cancels the row directly. The one
    // unfenceable order is a Stop whose write is created before the capture's
    // transaction can exist at all (§4's honest boundary). The Stop's own
    // interrupt record passes no barrier (it IS the click the epoch records).
    const barrierRead =
      durableWrite === "enqueue" ? (capturedStopBarrier ?? runtime.storage.readStopEpoch(ref)) : undefined;
    await runtime.start;
    // Enqueue schedules discovery before returning; preserve the hydrated replay
    // gate now, but only a durable commit may pin this ref after its pane closes.
    // The click arms the ref for dispatch; a matching pending hydration keeps the
    // replay gate closed instead. Whether this click added the value or found it
    // already set no longer matters - the disarm is quiescence-based, not
    // ownership-based (see disarmQuiescedMutationArm).
    if (dispatchReplayGateOpen(ref)) {
      deps.dispatchableMutationRefs.add(ref);
    }
    // Register this click's durable write as in flight for the ordering guard
    // below. It stays counted until the write settles, so a concurrent enqueue
    // the fallback must not jump stays visible even though it has not committed
    // (and so has not pinned, and its arm a refresh can clear).
    deps.inflightDurableEnqueues.set(ref, (deps.inflightDurableEnqueues.get(ref) ?? 0) + 1);
    let record: MutationOutboxRecord;
    try {
      // The click-time capture, awaited at the write it fences, and the durable
      // enqueue behind it, retried once on a storage timeout (see
      // enqueueDurableMutation).
      record = await enqueueDurableMutation(runtime, intent, onCommitted, durableWrite, barrierRead, takenBack);
    } catch (error) {
      // This click's write has settled; only OTHER enqueues remain counted.
      releaseInflightDurableEnqueue(ref, deps.inflightDurableEnqueues);
      // The direct fallback answers ONLY a durable enqueue whose method is one of
      // the composer's four send verbs (DIRECT_FALLBACK_METHODS). Every other
      // durable write keeps its own contract and fails closed here:
      // turn/interrupt is Stop - its enqueue is enqueueInterruptAndCancel, the
      // one transaction in which the ref's cancelable rows turn "canceled" AND
      // the interrupt record is written, both land or neither does, so falling
      // back would dispatch the interrupt while writing no cancels and leave the
      // queued messages the click was cancelling still queued for a later
      // dispatch. thread/clear needs its response applied locally
      // (applyClearResponse) and notes/human/set needs its onCommitted to mark
      // the draft saved; turn/promoteQueuedAsSteer is a queue action, not a send.
      // A storage failure on any of those propagates exactly as every other
      // submission failure: the caller sees the refusal. This click's own write
      // has settled, so drop the ref's arm if it is now idle - see
      // disarmQuiescedMutationArm. (A Stop therefore lands here, not in the
      // fallback below, so its fail-closed decision lives with its invariant.)
      if (!directSendEligible(intent.method, durableWrite) || !isStorageFailure(error)) {
        disarmQuiescedMutationArm(
          ref,
          deps.hasUndeliveredMutation,
          deps.inflightDurableEnqueues,
          deps.deleteDispatchableRef,
        );
        throw error;
      }
      // Storage failed a composer send's durable write - timed out or refused
      // outright (see isStorageFailure) - so send it as a plain
      // RPC right now, exactly as the non-durable operations do (setModel,
      // rename, compact, ...). The outbox row, the dispatcher, the
      // receipt/settle machinery and the recovery list are all skipped - there
      // is nothing durable to settle or replay.
      //
      // It must still re-earn the admission the dispatcher would grant, because
      // it is NOT the ref's durable FIFO head. currentDispatchClient is that
      // exact admission (the dispatcher asks it per ref and method), so re-run
      // it: it re-checks the wired client and readyEpoch - both may have changed
      // across the failed write - the client's ready state, and the ref's fences (a
      // pending reconciliation, a reconciliation failure, a Stop drain via
      // stoppingRefs, the restart obligation with turn/start's resume-only
      // carve-out, and restartRequired). requireArmed is off: the fallback's own
      // ordering guard is not the dispatcher's arm but the checks admitDirectSend
      // applies.
      // A reconcile the same storage wedge failed is admissible here and nowhere
      // else: storage-blocked is the one fence whose cause cannot be waited out
      // inside the wedge, so the fallback waives it (and the reconcile still
      // pending on that wedge) rather than strand the send. The pending record
      // is classified below when the fallback's own timeout observes the wedge,
      // so the waiver does not wait for the reconcile's own watchdog.
      //
      // A fallback send must not jump an earlier durable send for the ref, and
      // two in-memory facts cover what this tab can see. undeliveredMutationIds
      // holds the ref's committed rows this tab has not proven delivered. (Not
      // the mutation pins: that is a retention pin, and a canceled row keeps a
      // ref pinned with nothing left to deliver, so reading it would refuse the
      // fallback for a ref whose only row a Stop already canceled.) And
      // inflightDurableEnqueues counts durable enqueues whose write has not
      // settled yet - the CONCURRENT case a committed row cannot show: this
      // click's own was just released, so a nonzero count is another enqueue for
      // this ref still in flight, one that has not committed (so not undelivered
      // work yet) and whose dispatch arm a background refresh can clear. The
      // precise answer - whether the ref's nextDispatchable head is this send -
      // lives in storage, which just failed this send; these two are what the
      // in-memory state proves, and the fallback refuses on either rather than
      // reorder.
      // The storage that failed this write is the storage the reconcile reads,
      // so a reconcile still pending for the ref sits on the same failure:
      // classify it now rather than wait for it to reject. Without this, a send
      // whose fallback decision lands while the reconcile has not yet rejected
      // meets the pending fence and dies with the storage error - the exact
      // window the fallback exists to close. A reconcile that later succeeds
      // (a full origin's reads still answer) clears the record, so a read that
      // was healthy after all self-corrects.
      //
      // A full origin's QuotaExceededError refuses only writes, so its pending
      // reconcile may still finish and find an undelivered row this send then
      // jumps. That reorder is accepted on purpose (friction C13's per-ref
      // ordering gap). Keeping the pending fence for quota would fail the send
      // the person just made, in order to wait on a reconcile that usually finds
      // nothing; getting the send out wins.
      if (deps.pendingMutationReconciliations.has(ref)) {
        deps.threadsStore.setState((state) => ({
          mutationReconciliationStorageBlocked: new Set(state.mutationReconciliationStorageBlocked).add(ref),
        }));
      }
      const dispatchClient = admitDirectSend(
        ref,
        intent,
        deps.currentDispatchClient,
        deps.hasUndeliveredMutation,
        deps.inflightDurableEnqueues,
        { storageBlockedAdmissible: true },
      );
      if (dispatchClient === null) {
        disarmQuiescedMutationArm(
          ref,
          deps.hasUndeliveredMutation,
          deps.inflightDurableEnqueues,
          deps.deleteDispatchableRef,
        );
        throw error;
      }
      // The admission above proved the ref has no undelivered work and no enqueue
      // in flight, so it is idle: drop the arm - see disarmQuiescedMutationArm.
      disarmQuiescedMutationArm(
        ref,
        deps.hasUndeliveredMutation,
        deps.inflightDurableEnqueues,
        deps.deleteDispatchableRef,
      );
      //
      // The forfeited cross-tab Stop fence: this send carries no click-time stop
      // epoch - whether the capture read failed, or the capture succeeded and only
      // the enqueue failed. The epoch is a commit-order comparison
      // against the durable row the enqueue would have written, not a wire
      // parameter (the dispatcher sends record.payload alone), so a send with no
      // row carries none either way. A Stop landing in another tab during that
      // window therefore cannot be honoured for it; the composer's draft is
      // untouched (it lives in localStorage), and a send is retryable by hand -
      // the trade the fallback makes against failing closed.
      await dispatchMutationDirectly(dispatchClient, intent, deps.requireClient, deps.requireReadyClient, (admission) =>
        directSendAdmissions.publish(admission),
      );
      return undefined;
    }
    // The success path releases exactly once, here, BEFORE the post-commit
    // bookkeeping and its listeners run: a listener that consults
    // inflightDurableEnqueues sees this click already decremented, which is the
    // ordering the previous structure had. Keeping the bookkeeping OUTSIDE the
    // try means a throw from it can no longer re-enter a release (the
    // double-release bug), and this release is unreachable from an error path
    // because the only other exit from the try is the catch above.
    releaseInflightDurableEnqueue(ref, deps.inflightDurableEnqueues);
    // Every commit bumps the generation refreshes check against: a born-canceled
    // row's pin must survive a stale refresh just as an undelivered row's markers
    // must.
    deps.noteMutationStateChange(ref);
    pinMutationRef(ref, deps.watchRefCounts, deps.syncTranscriptResidencyOwners);
    // A committed row is undelivered work unless the stop barrier committed it
    // born-canceled.
    const committedUndelivered = record.state !== "canceled";
    if (committedUndelivered) deps.noteUndeliveredMutation(ref, record.clientMutationId);
    // A background pin refresh can clear the ref's arm while this write was in
    // flight (it reads the outbox empty before the commit), so re-arm on a
    // successful non-canceled commit rather than wait for the next hydration's
    // re-arm in publishAndReconcileThreadHydration. Gated by the same replay-gate
    // predicate as the click's own arming: a pending hydration still keeps the
    // gate closed.
    if (committedUndelivered && dispatchReplayGateOpen(ref)) {
      deps.dispatchableMutationRefs.add(ref);
      deps.wakeForegroundDuringRecovery(ref);
    }
    deps.notifyMutationPersistence([ref], { record });
    return record;
  }

  // A non-send durable write (thread/clear, notes/human/set,
  // turn/promoteQueuedAsSteer) can never take the direct fallback, so
  // enqueueMutationIntent always resolves with its committed record. This asserts
  // that contract instead of casting it: a cast would hand the caller an
  // undefined record its type called present, where a violation here throws. The
  // union stays enqueueMutationIntent's own return; this is the honest narrow for
  // a caller whose method is never one of the composer send verbs.
  async function enqueueCommittedMutation(
    intent: MutationIntent,
    onCommitted?: (record: MutationOutboxRecord) => void,
    durableWrite: "enqueue" | "interruptAndCancel" = "enqueue",
    takenBack?: MutationIntent,
  ): Promise<MutationOutboxRecord> {
    const record = await enqueueMutationIntent(intent, onCommitted, durableWrite, undefined, takenBack);
    if (record === undefined) {
      throw new Error(`threads store: ${intent.method} unexpectedly took the direct send fallback`);
    }
    return record;
  }

  async function enqueueMutation(
    ref: string,
    method: MutationIntent["method"],
    payload: Record<string, unknown>,
    optimisticDisplay: unknown,
    attachments?: readonly MutationAttachment[],
    durableWrite: "enqueue" | "interruptAndCancel" = "enqueue",
    onCommitted?: (record: MutationOutboxRecord) => void,
  ): Promise<void> {
    await enqueueCommittedMutation(
      {
        targetRef: ref,
        threadId: deps.threadsStore.getState().threads.get(ref)?.threadId,
        instanceId: deps.threadsStore.getState().threads.get(ref)?.instanceId,
        method,
        payload,
        attachments: [...(attachments ?? [])],
        optimisticDisplay,
      },
      onCommitted,
      durableWrite,
    );
    deps.notifyMutationPersistence([ref]);
  }

  return {
    installResumeOnlyProjection,
    setPendingProjectionLoaded,
    hasBlockedUnknown,
    hasQueuedNonSend,
    retryPendingInputNow,
    beginSharedSubmission,
    endSharedSubmission,
    resumeOnlyModel,
    sendResumesModel,
    sendDrivenModel,
    resumeOnlyDispatchable,
    noteSaveWaits,
    dispatchReplayGateOpen,
    subscribeDirectSendAdmission,
    sendMutationIntent,
    enqueueMutationIntent,
    enqueueCommittedMutation,
    enqueueMutation,
  };
}

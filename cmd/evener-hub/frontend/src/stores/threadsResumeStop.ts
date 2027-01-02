// Retry schedulers, resume retry fences, Stop groups, shutdown dispatch gates, resume-fenced-for-send orchestration, and resume-swap mutation retargeting for the threads store.

import type { StoreApi } from "zustand/vanilla";
import { KeyedWaiters } from "./keyedWaiters";
import type { RetargetedMutations } from "./mutationOutboxIndexedDB";
import { pinMutationRef } from "./threadsClaims";
import { StopCanceledError } from "./threadsErrors";
import { connectsByItself, disarmQuiescedMutationArm, type MutationRuntime } from "./threadsSend";
import type { RetryScheduler, ThreadsStoreState } from "./threadsTypes";
import { getWiredClient } from "./wiredClient";

export interface ThreadsResumeStopDeps {
  threadsStore: StoreApi<ThreadsStoreState>;
  getMutationRuntime(): MutationRuntime | null;
  dispatchableMutationRefs: Set<string>;
  inflightDurableEnqueues: Map<string, number>;
  watchRefCounts: Map<string, number>;
  cancelUnattemptedMutations(ref: string): Promise<void>;
  deleteDispatchableRef(ref: string): void;
  dispatchReplayGateOpen(ref: string): boolean;
  hasUndeliveredMutation(ref: string): boolean;
  noteHandledMutation(clientMutationId: string): void;
  noteMutationStateChange(ref: string): void;
  noteUndeliveredMutation(ref: string, clientMutationId: string): void;
  notifyMutationPersistence(targetRefs: Iterable<string>): void;
  notifyReadyForMutationDispatch(refs: Iterable<string>): void;
  scheduleMutationDispatch(runtime: MutationRuntime, targetRefs: Iterable<string>): void;
  syncTranscriptResidencyOwners(ref: string): void;
}

export function createThreadsResumeStop(deps: ThreadsResumeStopDeps) {
  function backoffRetrySchedulerFor(baseMs: number, maxMs: number): RetryScheduler {
    return (attempt, retry) => {
      const delay = Math.min(maxMs, baseMs * 2 ** Math.max(0, attempt - 1));
      const timer = setTimeout(retry, delay);
      return () => clearTimeout(timer);
    };
  }

  const HYDRATION_RETRY_BASE_MS = 500;
  const HYDRATION_RETRY_MAX_MS = 15_000;

  const backoffHydrationRetryScheduler: RetryScheduler = backoffRetrySchedulerFor(
    HYDRATION_RETRY_BASE_MS,
    HYDRATION_RETRY_MAX_MS,
  );

  let hydrationRetryScheduler: RetryScheduler = backoffHydrationRetryScheduler;

  function installHydrationRetrySchedulerForTests(scheduler: RetryScheduler): () => void {
    const previous = hydrationRetryScheduler;
    hydrationRetryScheduler = scheduler;
    return () => {
      hydrationRetryScheduler = previous;
    };
  }

  // #4342's paced re-drive for a mutation the hub refused in band as transient
  // backpressure: the row stays queued, and this paces when the next attempt
  // goes out so a saturated hub is not hammered and a freed hub is re-driven
  // promptly, mirroring the hydration retry's injectable seam.
  const BACKPRESSURE_RETRY_BASE_MS = 500;
  const BACKPRESSURE_RETRY_MAX_MS = 15_000;

  const backoffBackpressureRetryScheduler: RetryScheduler = backoffRetrySchedulerFor(
    BACKPRESSURE_RETRY_BASE_MS,
    BACKPRESSURE_RETRY_MAX_MS,
  );

  let backpressureRetryScheduler = backoffBackpressureRetryScheduler;

  function installBackpressureRetrySchedulerForTests(scheduler: RetryScheduler): () => void {
    const previous = backpressureRetryScheduler;
    backpressureRetryScheduler = scheduler;
    return () => {
      backpressureRetryScheduler = previous;
    };
  }

  // A failed Send-resumes drive is not a dead end: while the ref's restart
  // obligation stands, this owner re-drives the resume with capped backoff and
  // no attempt limit, retiring the moment one resume lands (or the fence clears
  // without it). Native's settle path already retries refused resumes for its
  // parked rows; this is the browser's owner for the same recovery, mirroring
  // the hydration and backpressure seams.
  const RESUME_RETRY_BASE_MS = 5_000;
  const RESUME_RETRY_MAX_MS = 60_000;

  const backoffResumeRetryScheduler: RetryScheduler = backoffRetrySchedulerFor(
    RESUME_RETRY_BASE_MS,
    RESUME_RETRY_MAX_MS,
  );

  let resumeRetryScheduler = backoffResumeRetryScheduler;

  function installResumeRetrySchedulerForTests(scheduler: RetryScheduler): () => void {
    const previous = resumeRetryScheduler;
    resumeRetryScheduler = scheduler;
    return () => {
      resumeRetryScheduler = previous;
    };
  }

  // Per ref, the armed retry as one entry - its pace count and its cancel handle,
  // one structure, not two kept in sync. Module-side like transientRefusalCancels:
  // an imperative side-channel to timers the reactive state cannot hold. The
  // entry outlives a fired callback (its handle is dropped then) so the pace keeps
  // doubling across the loop; only retire - a landed resume, a cleared fence - may
  // reset it. The cancel handle also retires an armed retry whose fence cleared by
  // other means: the fire-time re-check retires it on the next wake rather than
  // checking on every obligation transition. A retry an identity-changing resume
  // armed also carries the resumed identity's Stop fences.
  const resumeRetries = new Map<string, { attempt: number; cancel?: () => void; resumed?: ResumedStopFence }>();

  // The one read every durable stop fence decision shares: a store that cannot
  // answer is an unread epoch, and an unread epoch cancels nothing - the same
  // store cannot have recorded the Stop either.
  async function readDurableStopEpoch(runtime: MutationRuntime | null, ref: string): Promise<number | undefined> {
    if (runtime === null) return undefined;
    try {
      return await runtime.storage.readStopEpoch(ref);
    } catch {
      return undefined;
    }
  }

  // A fence judges only epochs that answered: undefined on either side is an
  // unread store, not a Stop, so it is never a mismatch.
  function stopEpochMoved(fresh: number | undefined, fence: number | undefined): boolean {
    return fresh !== undefined && fence !== undefined && fresh !== fence;
  }

  function scheduleResumeRetryForFence(
    ref: string,
    armedStopEpoch: number | undefined,
    armedResumedFence: ResumedStopFence | undefined,
    awaitsHub: boolean,
  ): void {
    const existing = resumeRetries.get(ref);
    // A prior arm can still stand when a NEW drive fails - a press that arrived
    // while the old backoff ticked. The standing entry's fences belong to the
    // drive that armed it; the failure now arming supersedes them with this
    // drive's fences, or the stale pre-Stop epoch would retire the new Send's
    // recovery at the next fire and leave its pressed row parked. The pace
    // count survives the supersession, so the backoff keeps its doubling.
    // An attempt that found no connection asked the hub nothing, so it slows
    // nothing down: the pace starts anew and the hub's return is met early.
    existing?.cancel?.();
    const attempt = awaitsHub ? 1 : (existing?.attempt ?? 0) + 1;
    // The Stop fences travel with the armed retry: the page's Stop generations
    // (this tab's Stops), the original ref's DURABLE stop epoch captured before
    // the attempt that armed it, and - for an identity-changing resume - the
    // resumed identity's generation and durable epoch captured at adoption; the
    // durable epochs are the ones a Stop from ANY tab bumps, including a
    // force-stop this page never sees as a generation. A fired drive that finds
    // any of them moved is a drive whose user intent a Stop has since reversed:
    // retire it instead of re-driving the resume and restarting the daemon the
    // user stopped. cancelPendingUserIntents retires the armed retry at this
    // page's own Stops, on either identity; these fire-time checks cover a Stop
    // that lands between the arm and this wake, and one from another tab.
    const armedStopGeneration = userIntentStopGenerations.get(ref) ?? 0;
    const cancel = resumeRetryScheduler(attempt, () => {
      // Drop only the handle, not the entry: the pace count persists so the
      // next failure schedules at the next step, and the re-check below still
      // owns retiring the whole entry when the fence is gone.
      const fired = { attempt, resumed: armedResumedFence };
      if (resumeRetries.has(ref)) resumeRetries.set(ref, fired);
      void (async () => {
        const state = deps.threadsStore.getState();
        if (!state.threads.has(ref) || !state.restartBlockingObligations.has(ref)) {
          retireResumeRetry(ref);
          return;
        }
        if ((userIntentStopGenerations.get(ref) ?? 0) !== armedStopGeneration) {
          retireResumeRetry(ref);
          return;
        }
        // The durable fence is only as strong as the durable store: a Stop
        // cannot bump the epoch while that store is unreadable, and an arm that
        // could not read the epoch carries no fence to compare, so both unread
        // shapes check as unchanged rather than blocking the re-drive - and a
        // fire whose own read fails falls through to the drive rather than
        // silently stranding the retry.
        if (armedStopEpoch !== undefined) {
          const firedStopEpoch = await readDurableStopEpoch(deps.getMutationRuntime(), ref);
          if (stopEpochMoved(firedStopEpoch, armedStopEpoch)) {
            retireResumeRetry(ref);
            return;
          }
        }
        // The resumed identity's fences: an identity-changing resume armed this
        // retry, so a Stop of the resumed ref - another pane of this page moves
        // its generation, another tab moves its durable epoch - retires it just
        // as a Stop of the original does.
        if (armedResumedFence !== undefined) {
          if ((userIntentStopGenerations.get(armedResumedFence.ref) ?? 0) !== armedResumedFence.generation) {
            retireResumeRetry(ref);
            return;
          }
          if (armedResumedFence.epoch !== undefined) {
            const firedResumedEpoch = await readDurableStopEpoch(deps.getMutationRuntime(), armedResumedFence.ref);
            if (stopEpochMoved(firedResumedEpoch, armedResumedFence.epoch)) {
              retireResumeRetry(ref);
              return;
            }
          }
        }
        // The epoch read above was awaited: a Stop may have retired this retry
        // while it was pending, and a read that snapshotted before that Stop's
        // cancellation write passes the comparison above. Re-decide at the
        // point the drive is acquired - the entry may be gone (retired by the
        // Stop, or the fence cleared), a newer owner may have replaced it (the
        // entry is no longer this wake's), or the page's own Stop
        // generations may have moved. In every shape this wake no longer speaks
        // for the user's resume intent, and it owns nothing to retire.
        if (resumeRetries.get(ref) !== fired || (userIntentStopGenerations.get(ref) ?? 0) !== armedStopGeneration) {
          return;
        }
        void resumeFencedForSend(ref, true, { stopEpoch: armedStopEpoch, resumed: armedResumedFence });
      })();
    });
    resumeRetries.set(ref, { attempt, cancel, resumed: armedResumedFence });
  }

  function retireResumeRetry(ref: string): void {
    resumeRetries.get(ref)?.cancel?.();
    resumeRetries.delete(ref);
  }
  const userIntentStopGenerations = new Map<string, number>();
  // Stop generations come from one page-wide sequence, never a per-ref counter,
  // and an entry once written persists for the page session - releaseThread
  // deliberately does NOT prune. Deleting the only cancellation evidence let a
  // fence miss a real Stop (baseline 0, Stop nonzero, release deletes, fence
  // reads 0); tombstones with a clearing schedule need a fence-lifetime
  // registry that does not exist, and one that never clears is this. Growth is
  // bounded by the distinct refs a user actually Stops in the page's lifetime.
  // Sequence values are forever-unique and start at 1, so an absent entry's
  // `?? 0` stays below every real generation, an increased entry is exactly a
  // landed Stop, and a Stop after a re-ensure never recycles an older value.
  let userIntentStopSequence = 0;

  function cancelPendingUserIntents(ref: string): void {
    // A user Stop reverses the Send intent the armed resume retry serves, so
    // the retry must die here too - at the one bump every Stop path (interrupt,
    // forceStop, shutdown) shares - or a fired drive would take a fresh stop
    // baseline, blind to this Stop, and restart the daemon the user just
    // stopped. An identity-changing resume armed its retry under the ORIGINAL
    // ref while carrying the resumed identity's fences, so a Stop naming the
    // resumed ref retires that retry too: the map is one entry per armed ref,
    // so the scan is exact and bounded by it.
    retireResumeRetry(ref);
    for (const [armedRef, entry] of resumeRetries) {
      if (entry.resumed?.ref === ref) retireResumeRetry(armedRef);
    }
    userIntentStopGenerations.set(ref, ++userIntentStopSequence);
  }

  // Marks/clears a Force stop this page started as in flight. A fresh Set each
  // change (never mutating the initial state's Set) so a subscriber selects on
  // the boolean and re-renders when the drain begins and ends.
  function markStopping(ref: string, stopping: boolean): void {
    deps.threadsStore.setState((state) => {
      if (state.stoppingRefs.has(ref) === stopping) return state;
      const stoppingRefs = new Set(state.stoppingRefs);
      if (stopping) stoppingRefs.add(ref);
      else stoppingRefs.delete(ref);
      return { stoppingRefs };
    });
    // A drain that just ended settles everything waiting on it. Reading the
    // store rather than `stopping` here is deliberate: a concurrent Stop for the
    // same ref can leave the flag set, and those waiters must keep waiting.
    if (!deps.threadsStore.getState().stoppingRefs.has(ref)) settleDrainWaiters(ref);
  }

  // The refcounted group of Force stops this module has in flight for a ref.
  // markStopping is a boolean Set with no ownership: two overlapping stops would
  // clear the fence when the FIRST completed, while the second was still draining,
  // and a stale thread/read refresh could then clear the restart obligation too -
  // reopening mutation dispatch for the rest of the stop window. A bare count
  // fixes that early clear but not the shared recovery obligation: each stop
  // capturing the map's value and restoring it on its own abort can clobber a
  // fence a sibling still owns, or write back a sibling's arming symbol. So the
  // group records the pre-group obligation once, on the 0 -> 1 transition, and
  // whether any member signalled a daemon, and settles both on the 1 -> 0
  // transition.
  interface StopGroup {
    count: number;
    // The obligation the ref held before the group's first stop armed its own
    // fence. endStop restores it only when no member of the group reached a
    // daemon.
    previousObligation: symbol | undefined;
    // The exact symbol this group armed on its 0 -> 1 transition. endStop
    // restores/deletes the ref's obligation only while the ref still holds THIS
    // symbol: a concurrent hydration can arm a fresh fence during an aborting
    // stop's cancellation await, and only a still-owned entry is the group's to
    // settle. Otherwise the group leaves the newer fence in place.
    ownObligation: symbol;
    // Whether any member reached client.forceStop, i.e. signalled a daemon. A
    // group that did keeps its armed fence (a later snapshot clears it); one that
    // never did restores previousObligation exactly.
    signalled: boolean;
  }
  const activeStops = new Map<string, StopGroup>();

  // Arm the stopping fence and the recovery obligation on the 0 -> 1 transition
  // only: every overlapping stop shares the one group, and endStop settles it once
  // the count returns to 0. Capturing the pre-group obligation here - not per
  // call - is what keeps an aborting stop from restoring a value another stop
  // still owns.
  function beginStop(ref: string): void {
    const existing = activeStops.get(ref);
    if (existing) {
      existing.count += 1;
      return;
    }
    const previousObligation = deps.threadsStore.getState().restartBlockingObligations.get(ref);
    const ownObligation = Symbol();
    activeStops.set(ref, { count: 1, previousObligation, ownObligation, signalled: false });
    markStopping(ref, true);
    deps.threadsStore.setState((state) => ({
      restartBlockingObligations: new Map(state.restartBlockingObligations).set(ref, ownObligation),
    }));
  }

  // Settle one member's return. `signalled` is true when the member reached
  // client.forceStop (even if the RPC then rejected: the signal may still have
  // reached the daemon). On the 1 -> 0 transition restore the pre-group obligation
  // only when no member of the group ever signalled; a group that signalled keeps
  // the fence armed until a later snapshot clears it, and no aborting member
  // writes back its own captured value over an entry a sibling still owns. The
  // ownership test is the group's own arming symbol, not merely "no sibling": a
  // hydration can arm a fresh fence during the aborting member's cancellation
  // await, and that newer fence must survive the abort untouched.
  function endStop(ref: string, signalled: boolean): void {
    const group = activeStops.get(ref);
    if (!group) return;
    if (signalled) group.signalled = true;
    group.count -= 1;
    if (group.count > 0) return;
    activeStops.delete(ref);
    markStopping(ref, false);
    if (group.signalled) return;
    deps.threadsStore.setState((state) => {
      // A hydration (publishAndReconcileThreadHydration) can arm a fresh
      // obligation during this aborting stop's cancellation await. Only a ref
      // still holding this group's own fence is the group's to restore; a newer
      // fence is left exactly as the hydration wrote it, rather than overwritten
      // with a stale captured value or deleted outright.
      if (state.restartBlockingObligations.get(ref) !== group.ownObligation) return {};
      const restartBlockingObligations = new Map(state.restartBlockingObligations);
      if (group.previousObligation === undefined) restartBlockingObligations.delete(ref);
      else restartBlockingObligations.set(ref, group.previousObligation);
      return { restartBlockingObligations };
    });
  }

  // The dispatch-only gate a graceful shutdown arms for the refs its cancellation
  // writes reach (#4552; Jesse's 2026-10-13 ruling). A Stop's cancellation write
  // is an await and is not itself a fence, so a dispatch already scheduled for the
  // ref can be admitted in that window and put the row the Stop is cancelling on
  // the wire. forceStop closes the window with stoppingRefs; a graceful shutdown
  // must NOT, because that fence also refuses a Send the user makes during the
  // window (isRecoveryFenced and isSendResumes read it). This gate is
  // read by currentDispatchClient ALONE, never by the Send faces, so only the
  // cancelled row is kept off the wire. The named ref's arm is held for the whole
  // shutdown; the resume-swap target's is released as soon as its own write
  // settles. Refcounted: two overlapping shutdowns must not clear each other's
  // arm.
  const shutdownDispatchGates = new Map<string, number>();

  function armShutdownDispatchGate(ref: string): () => void {
    shutdownDispatchGates.set(ref, (shutdownDispatchGates.get(ref) ?? 0) + 1);
    // The release is idempotent per call, so a call site can release an arm early
    // (the resume-swap target's arm covers only its own write) and still release
    // unconditionally in its outer finally without double-decrementing.
    let released = false;
    return () => {
      if (released) return;
      released = true;
      const count = shutdownDispatchGates.get(ref);
      if (count === undefined) return;
      if (count > 1) {
        shutdownDispatchGates.set(ref, count - 1);
        return;
      }
      shutdownDispatchGates.delete(ref);
      // The ref's dispatch was fenced for the gate's window, and a dispatch
      // scheduled inside it (a Send admitted during the shutdown, say) was
      // refused. Re-schedule on the way out rather than leave the row parked
      // until the next discovery scan finds it.
      const runtime = deps.getMutationRuntime();
      if (runtime) deps.scheduleMutationDispatch(runtime, [ref]);
    };
  }

  // The explicit Resume action is the one user intent that still starts a daemon
  // directly, and a Stop acknowledged while its reconnect or post-resume
  // hydration is in flight must cancel it. Production fences that action through
  // resumeStopBaseline below -- resume can return a NEW identity a per-ref fence
  // captured beforehand cannot name -- so this per-ref form now serves the
  // single-ref checks that remain (the tests pinning refreshThread's
  // beforePublish window among them) and delegates to the baseline's per-ref
  // compare rather than re-implementing it.
  function resumeStopFence(ref: string): () => void {
    const baseline = resumeStopBaseline();
    return () => baseline(ref);
  }

  // Resume can return a NEW identity, and that identity can be named by a Stop
  // before resumeThread resolves: any surface already tracking the resumed ref
  // (a prior load, a list row hydrated from hub state) records its Stop during
  // the reconnect window. A fence captured after the resolve would take that
  // Stop as its baseline and never fire. Snapshot every generation before the
  // resume starts instead; the returned check fences any ref -- the old one the
  // pane still shows and the new one the resume returns -- against its
  // pre-resume baseline.
  //
  // Called with NO ref, the check fences globally: any generation that has
  // increased since the snapshot throws. beforeRequest runs before the resumed
  // identity is knowable, so a per-ref fence cannot name it -- any ref's
  // acknowledged Stop in the reconnect window suppresses the resume RPC. Values
  // only grow (the page-wide sequence), so an increased entry is exactly a
  // landed Stop; a released ref's retained entry compares equal to its
  // snapshot, which is correct -- release is not a Stop.
  function resumeStopBaseline(): (ref?: string) => void {
    const generations = new Map(userIntentStopGenerations);
    return (ref?: string) => {
      if (ref === undefined) {
        for (const [stoppedRef, generation] of userIntentStopGenerations) {
          if (generation > (generations.get(stoppedRef) ?? 0)) throw new StopCanceledError();
        }
        return;
      }
      if ((userIntentStopGenerations.get(ref) ?? 0) !== (generations.get(ref) ?? 0)) throw new StopCanceledError();
    };
  }

  // The store-driven resume for the Send-resumes face (R09). A send on a fenced
  // ref parks in the durable outbox (enqueueMutationIntent admits its turn/start),
  // and this driver runs the same sequence the standalone Resume button ran
  // (Session.tsx's RestartRequiredNotice): snapshot every Stop generation before
  // the resume starts, launch the resume with that global fence as beforeRequest,
  // then re-hydrate the resumed identity behind a fence over BOTH refs - the old
  // one the pane still shows and the new one the resume returned, which can be
  // named by a Stop while the resume RPC or its hydration is in flight. The
  // hydration's reconciliation clears the obligation, and the dispatcher's tails
  // drain the parked row exactly once.
  //
  // Idempotent per ref: one resumeThread at a time (AppwireClient itself rejects a
  // second), so a second press while a drive is running parks its row and rides
  // the first drive's reconciliation. A failed drive publishes its reason for the
  // press surface to toast, and is re-drivable by the next press.
  let resumeFailureSeq = 0;
  // Per ref, the ONE in-flight drive. Concurrent callers (a second send, the
  // notice's Resume press) await the same promise, so they ride the same retarget,
  // hydration, and publication instead of starting a second resumeThread. The
  // owner fences both the source and resolved destination until that work ends.
  interface ResumeDrive {
    promise: Promise<void>;
    targetRef: string;
    // Whether the retry owner started this drive (no user press awaits it): its
    // failure updates the existing resumeFailures record in place, while a
    // press's own failure - or a drive a press joined - mints a new seq.
    automatic: boolean;
    // Set when a press that joined this drive arrived AFTER the Stop that
    // canceled it: the press is fresh intent, and once this drive settles its
    // own drive starts. Pre-Stop joins leave it unset - their Stop was the
    // user's last word, and the pressed rows stay parked.
    restartAfterSettle?: boolean;
    // The resumed identity this drive was armed to speak for, before adoption
    // gives it a targetRef of its own: a press joining the un-adopted drive
    // snapshots this identity's fences too, or a Stop of that identity reads
    // as fresh intent through the original ref's untouched fences.
    inheritedResumed?: ResumedStopFence;
  }
  const inFlightResumes = new Map<string, ResumeDrive>();

  // Waiters parked on a ref's Stop drain, settled by markStopping when the drain
  // ends. A resolver is not a store subscription: the only write that can end a
  // drain is markStopping's, so the waiters belong to that writer instead of
  // riding every unrelated store change for the drain's whole length.
  const drainWaiters = new KeyedWaiters<string, () => void>();

  function settleDrainWaiters(ref: string): void {
    const waiters = drainWaiters.take(ref);
    if (waiters === undefined) return;
    for (const resolve of waiters) resolve();
  }

  // Resolves once no Stop this page started is still draining for ref. The
  // caller re-reads the drain state rather than trusting a timer, because the
  // hub's admission turns on the drain itself.
  function waitForStopDrain(ref: string): Promise<void> {
    if (!deps.threadsStore.getState().stoppingRefs.has(ref)) return Promise.resolve();
    return new Promise((resolve) => {
      drainWaiters.add(ref, resolve);
    });
  }

  // `automatic` marks the retry owner's re-drive (not a user press). Its failure
  // updates the existing resumeFailures record in place - without a new seq - so
  // the press surface toasts the press's own failure once and the paced retries
  // behind it stay quiet. A press that JOINS an in-flight drive marks the drive
  // here, so that drive's failure mints a fresh seq - the joined press still
  // hears the failure as its own. The marker also snapshots the page's Stop
  // generations the press arrived at - the keyed ref's, and the drive target's
  // when it has already adopted another identity - so the drive's catch can
  // tell a press that arrived AFTER the Stop that canceled it (fresh intent:
  // generations unchanged since the press) from one the Stop superseded.
  // The marker also snapshots the page's Stop generations the press arrived
  // at and the durable epochs read the moment it joins. A Stop another tab
  // lands is invisible to the page's generations, so the epoch is the only
  // witness of one landing after the press - but a LOCAL Stop's durable write
  // can still be in flight when the press joins, and the join's epoch read
  // would then predate that Stop's own bump, so the epoch only arbitrates when
  // no local Stop was mid-flight at the join; the page's generations are the
  // exact witness for those.
  const pressJoinedResumes = new Map<
    string,
    {
      generation: number;
      target?: { ref: string; generation: number };
      // The inherited identity an un-adopted armed drive speaks for: a Stop of
      // it must be visible to the join check even though the drive's targetRef
      // is still the original ref.
      inheritedTarget?: { ref: string; generation: number };
      epoch: Promise<number | undefined>;
      targetEpoch?: Promise<number | undefined>;
      inheritedTargetEpoch?: Promise<number | undefined>;
    }
  >();

  // The durable Stop fences one resume attempt is issued against, inherited
  // from the armed retry that fired it: the original ref's stop epoch, and - for
  // an identity-changing resume - the resumed identity's Stop generation and
  // durable epoch. A drive that cannot even begin re-arms with the same fences
  // instead of none.
  interface InheritedStopFences {
    stopEpoch?: number;
    resumed?: ResumedStopFence;
  }

  // The resumed identity's Stop fences, captured when a drive adopts the
  // identity: a Stop of the resumed ref - from another pane of this page (its
  // generation) or another tab entirely (its durable epoch) - must retire the
  // armed retry the drive's failure leaves, or the retry re-drives the original
  // alias and restarts the session the user shut down.
  interface ResumedStopFence {
    ref: string;
    generation: number;
    epoch: number | undefined;
  }

  async function resumeFencedForSend(
    ref: string,
    automatic = false,
    inherited: InheritedStopFences = {},
  ): Promise<void> {
    const existing = inFlightResumes.get(ref);
    if (existing !== undefined) {
      if (!automatic) {
        // The drive a press joins speaks for the original ref always, the
        // identity it has already adopted (target), and - for a fired retry
        // that has not adopted yet - the inherited identity its arm carried.
        // The marker snapshots every one of those identities' fences, so a
        // Stop landing on ANY of them after the press is visible to the
        // restart check below.
        const joinedInherited =
          existing.targetRef === ref && existing.inheritedResumed !== undefined
            ? {
                ref: existing.inheritedResumed.ref,
                generation: userIntentStopGenerations.get(existing.inheritedResumed.ref) ?? 0,
              }
            : undefined;
        pressJoinedResumes.set(ref, {
          generation: userIntentStopGenerations.get(ref) ?? 0,
          target:
            existing.targetRef !== ref
              ? { ref: existing.targetRef, generation: userIntentStopGenerations.get(existing.targetRef) ?? 0 }
              : undefined,
          inheritedTarget: joinedInherited,
          epoch: readDurableStopEpoch(deps.getMutationRuntime(), ref),
          targetEpoch:
            existing.targetRef !== ref
              ? readDurableStopEpoch(deps.getMutationRuntime(), existing.targetRef)
              : undefined,
          inheritedTargetEpoch:
            joinedInherited !== undefined
              ? readDurableStopEpoch(deps.getMutationRuntime(), joinedInherited.ref)
              : undefined,
        });
      }
      return existing.promise;
    }
    const stopBaseline = resumeStopBaseline();
    const drive: ResumeDrive = {
      promise: Promise.resolve().then(() => runResumeFencedForSend(ref, drive, stopBaseline, inherited)),
      targetRef: ref,
      automatic,
      inheritedResumed: inherited.resumed,
    };
    // Install the owner before resumeThread can reconnect and publish ready.
    inFlightResumes.set(ref, drive);
    try {
      await drive.promise;
    } finally {
      if (inFlightResumes.get(ref) === drive) {
        inFlightResumes.delete(ref);
        // Reconciliation's dispatch attempt ran behind this owner's fence.
        // Release must wake same-identity sends too, with all other gates intact.
        deps.notifyReadyForMutationDispatch([ref, drive.targetRef]);
      }
      pressJoinedResumes.delete(ref);
      // A press that arrived after the Stop that canceled this drive survives
      // the cancellation: start the drive it asked for, now that this one has
      // settled and released the owner slot. Its baselines are captured fresh,
      // so the Stop that canceled this drive is part of the new drive's
      // baseline and only a Stop after the press can cancel the new drive.
      if (drive.restartAfterSettle === true) void resumeFencedForSend(ref, false);
    }
  }

  async function runResumeFencedForSend(
    ref: string,
    drive: ResumeDrive,
    stopBaseline: (ref?: string) => void,
    inherited: InheritedStopFences = {},
  ): Promise<void> {
    // Hoisted for the catch: which identity this drive reached, what its first
    // retarget moved, whether a Stop won the identity fence, whether this
    // drive registered a swap (it only does when the resume changed the ref).
    // The stop baseline is the
    // caller's, captured when the drive acquired ownership, so a Stop that
    // lands anywhere from acquisition to the last fence is visible to it.
    let resumedRef: string | undefined;
    let movedFirst: RetargetedMutations | null = null;
    let stopWon = false;
    let swapRegistered = false;
    // Whether a DURABLE epoch comparison did the canceling: a Stop another
    // tab landed, invisible to this page's generations. The joined-press
    // restart below arbitrates the durable epochs only in that shape - a
    // local Stop is witnessed exactly by the generations, and the press's own
    // epoch read may predate that Stop's still-in-flight durable write.
    let durableStopCanceled = false;
    // Whether this attempt only found that the connection is on its way back.
    let awaitsHub = false;
    // The durable stop epoch this attempt is issued against: inherited from the
    // fired retry's arm (so a drive whose storage read fails re-arms with the
    // SAME fence instead of none), then freshened from storage BEFORE the
    // readiness check and again before the resume request goes out: a drive
    // that never reaches the hub still arms carrying the ref's current epoch,
    // so a Stop another tab lands while the retry waits retires it at fire
    // instead of leaving an arm no fence can ever mismatch. A Stop from another
    // tab that lands while the attempt is in flight bumps the epoch past this
    // baseline, so the retry armed from this attempt's failure retires at fire
    // instead of adopting that Stop as its baseline and re-driving a session
    // the user stopped. An unreadable store leaves the inherited fence in
    // place: the same store cannot have recorded the Stop either.
    let attemptStopEpoch = inherited.stopEpoch;
    // The resumed identity's fences this attempt captured at adoption, for the
    // arm its failure may leave. Seeded from the inherited fence: an attempt
    // that fails before any resume answer - the hub goes away, the readiness
    // check throws - never adopts, and its re-arm must keep fencing the
    // identity the fired arm already carried. A later adoption replaces the
    // seed with its own fresh captures.
    let attemptResumedFence: ResumedStopFence | undefined = inherited.resumed;
    try {
      const attemptRuntime = deps.getMutationRuntime();
      if (attemptRuntime !== null) {
        const freshStopEpoch = await readDurableStopEpoch(attemptRuntime, ref);
        // An automatic attempt inherits the fence its fired arm carried, and a
        // fresh epoch that has moved past that fence is a Stop from another tab
        // landing between the fire's own read and this one - invisible to this
        // page's Stop generations. The user already reversed this attempt:
        // surface it as the Stop cancellation it is (the attempt aborts and arms
        // nothing) instead of rebasing the fence onto the Stop's own bump and
        // re-driving the session it stopped. A read that failed is not a Stop:
        // the attempt keeps the inherited fence.
        if (drive.automatic && stopEpochMoved(freshStopEpoch, inherited.stopEpoch)) {
          durableStopCanceled = true;
          throw new StopCanceledError();
        }
        attemptStopEpoch = freshStopEpoch ?? inherited.stopEpoch;
        // An identity-changing arm carried the resumed identity, and this
        // attempt's request is the one that restarts the daemon under it: a
        // Stop of that identity since the arm - another pane of this page moves
        // its generation, another tab moves its durable epoch - must abort
        // BEFORE the request goes out, not at the adoption that follows it.
        if (drive.automatic && inherited.resumed !== undefined) {
          if ((userIntentStopGenerations.get(inherited.resumed.ref) ?? 0) !== inherited.resumed.generation) {
            throw new StopCanceledError();
          }
          const freshResumedEpoch = await readDurableStopEpoch(attemptRuntime, inherited.resumed.ref);
          if (stopEpochMoved(freshResumedEpoch, inherited.resumed.epoch)) {
            durableStopCanceled = true;
            throw new StopCanceledError();
          }
        }
      }
      const client = getWiredClient();
      if (client === null || client.state !== "ready") {
        awaitsHub = client !== null && connectsByItself(client);
        throw new Error("Connect to the hub before resuming this session.");
      }
      // The baseline was taken when the drive acquired ownership, BEFORE the drain wait: a Stop that lands during the
      // wait is a person canceling the message this drive would send, and a
      // baseline captured after it would treat that Stop as already accounted for
      // and resume anyway.
      // A Stop this page started holds Stopping > 0 and the hub refuses even
      // turn/start for that window, so wait the drain out before resuming. Send
      // stays the single recovery action: the press parks its row and this drive
      // runs once the drain settles, instead of the user meeting a Resume button.
      // Only a drain in progress waits for another user action to settle.
      while (deps.threadsStore.getState().stoppingRefs.has(ref)) await waitForStopDrain(ref);
      // The reconnect this resume forces is a window the attempt's own reads
      // cannot see: another tab's Stop can land after the attempt's epoch read
      // and before the replacement connection is admitted, and a connection
      // admitted after the Stop passes the hub's freshness guard - the request
      // would restart the session the other tab's user just stopped. The hook
      // below runs exactly there, after the reconnect settles and before the
      // request, so the automatic attempt re-reads both durable epochs and
      // cancels on a confirmed mismatch. A press keeps only its page-local
      // fence - it is this page's live intent, and only this page's own Stops
      // reverse it.
      const revalidateDurableStops = async (): Promise<void> => {
        const freshEpoch = await readDurableStopEpoch(deps.getMutationRuntime(), ref);
        if (stopEpochMoved(freshEpoch, attemptStopEpoch)) {
          durableStopCanceled = true;
          throw new StopCanceledError();
        }
        if (inherited.resumed !== undefined) {
          const freshResumedEpoch = await readDurableStopEpoch(deps.getMutationRuntime(), inherited.resumed.ref);
          if (stopEpochMoved(freshResumedEpoch, inherited.resumed.epoch)) {
            durableStopCanceled = true;
            throw new StopCanceledError();
          }
        }
        // A same-page shutdown can commit while those reads are in flight - a
        // snapshot predating the Stop's own durable write passes the epoch
        // comparisons above - so the page-local fence runs again here, the
        // last check before the request it guards.
        stopBaseline();
      };
      const { thread } = await client.resumeThread(ref, {
        beforeRequest: () => {
          // The page-local fence stays first and synchronous, exactly as
          // before: any acknowledged Stop on this page since the drive
          // acquired suppresses the request. A press's hook returns nothing
          // more - it is this page's live intent, fenced only by this page's
          // own Stops - so its request timing is what it always was.
          stopBaseline();
          // A press's request is on its way; an automatic retry revalidates the
          // durable fences first, so a Stop landing in the reconnect window still
          // cancels it before anything reaches the hub.
          if (!drive.automatic) return;
          return revalidateDurableStops();
        },
      });
      resumedRef = thread.evener.ref;
      drive.targetRef = resumedRef;
      // The resumed identity's Stop fences, captured at adoption: a Stop of the
      // resumed ref - from another pane of this page (its generation) or another
      // tab entirely (its durable epoch) - must retire the armed retry this
      // drive's failure leaves. An automatic attempt compares its fresh capture
      // with the fences it inherited: a Stop landing between the two is the user
      // reversing the resume this attempt serves, so the attempt aborts rather
      // than rebasing its fences onto the Stop's own bumps. A press's own drive
      // captures the fences with nothing inherited to compare.
      if (resumedRef !== ref) {
        const resumedGeneration = userIntentStopGenerations.get(resumedRef) ?? 0;
        const resumedEpoch = await readDurableStopEpoch(deps.getMutationRuntime(), resumedRef);
        if (
          drive.automatic &&
          inherited.resumed !== undefined &&
          inherited.resumed.ref === resumedRef &&
          (inherited.resumed.generation !== resumedGeneration || stopEpochMoved(resumedEpoch, inherited.resumed.epoch))
        ) {
          if (stopEpochMoved(resumedEpoch, inherited.resumed.epoch)) durableStopCanceled = true;
          throw new StopCanceledError();
        }
        // An unread store cancels nothing: when this is the identity the
        // inherited fence already named, its known epoch survives the failed
        // read, so a Stop another tab lands in this window still has a fence
        // to compare at the next fire. A genuinely new identity has no known
        // epoch to keep.
        let armedResumedEpoch = resumedEpoch;
        if (
          armedResumedEpoch === undefined &&
          inherited.resumed !== undefined &&
          inherited.resumed.ref === resumedRef
        ) {
          armedResumedEpoch = inherited.resumed.epoch;
        }
        attemptResumedFence = { ref: resumedRef, generation: resumedGeneration, epoch: armedResumedEpoch };
      }
      // The token the daemon's instance fence compares (server/appwire_thread_settings.go's
      // expectedInstanceID vs appThreadID), read the same fused way a fresh send
      // derives it (instanceId ?? threadId). Taken off the resume RESPONSE: the
      // resumed ref is usually not tracked yet, so the store has no model for it.
      const resumedIdentity = { threadId: thread.id, instanceId: thread.evener.instanceId };
      // The fence over BOTH refs runs before and after the hydration, exactly as
      // the button's own identityFence did: a Stop against either ref cancels the
      // publish. The pane only follows the new identity once the hydration has
      // survived that fence, so a canceled resume leaves it where it was. It is
      // also the drive's Stop signal: whichever evaluation throws - here, or the
      // one refreshThread runs before and after publication - records that a Stop
      // won, so the catch distinguishes a Stop from a transport failure without
      // matching error text.
      const identityFence = () => {
        try {
          stopBaseline(ref);
          stopBaseline(resumedRef);
        } catch (error) {
          stopWon = true;
          throw error;
        }
      };
      identityFence();
      // The old identity is superseded: move every row still parked under it to
      // the resumed ref BEFORE the hydrated read, so that read reconciles the rows
      // and the dispatch tails drain the pressed send exactly once under the new
      // identity. The swap is registered BEFORE the move, so a Stop landing inside
      // the move's window still reaches the resumed ref through it.
      if (resumedRef !== ref) {
        registerResumeSwap(ref, resumedRef);
        swapRegistered = true;
        movedFirst = await retargetParkedMutations(ref, resumedRef, resumedIdentity);
      }
      await deps.threadsStore.getState().refreshThread(resumedRef, identityFence);
      identityFence();
      if (resumedRef !== ref) {
        // A send enqueued after the first snapshot while this drive was in flight
        // rode this same promise and parked under the old ref. Move those late
        // rows too, draining until a pass moves nothing.
        //
        // The old ref's restart obligation is NOT cleared by this drive:
        // publishThreadHydration clears only the HYDRATED ref's obligation
        // (threads.ts's reconciliation tail), and the hydration here is the
        // resumed ref. So a concurrent send on the old ref can still be admitted
        // and park while we drain. The inline loop stops at the first pass that
        // moves nothing, but a row committed inside THAT pass's own read window is
        // not in its snapshot, so the trailing pass below is scheduled
        // unconditionally - not only when the loop reaches its cap.
        for (let pass = 0; pass < RETARGET_DRAIN_PASSES; pass += 1) {
          if ((await retargetParkedMutations(ref, resumedRef, resumedIdentity)) === null) break;
        }
        // scheduleRetargetDrain queues a microtask, and this drive's remaining
        // synchronous work (the resumedIdentities publication just below, then the
        // return) completes before the microtask can run - so the trailing pass
        // fires after this drive has published the identity, and it is the last
        // drain this drive performs (it re-schedules itself only while rows keep
        // moving). Navigation is a later React effect, so the trailing pass can
        // still precede the pane swap; a press that lands after it starts a fresh
        // drive once this one has settled, so its row is still moved.
        scheduleRetargetDrain(ref, resumedRef, resumedIdentity);
        const swapTo = resumedRef;
        deps.threadsStore.setState((state) => ({
          resumedIdentities: new Map(state.resumedIdentities).set(ref, swapTo),
        }));
      }
      // The drive succeeded: drop any earlier failure for this ref so a later
      // composer mount does not re-toast a superseded one, and retire the retry
      // owner - one landed resume is the whole recovery.
      retireResumeRetry(ref);
      deps.threadsStore.setState((state) => {
        if (!state.resumeFailures.has(ref)) return {};
        const resumeFailures = new Map(state.resumeFailures);
        resumeFailures.delete(ref);
        return { resumeFailures };
      });
    } catch (error) {
      // A Stop that won after the first retarget had already moved rows: the Stop's
      // own cancel named the old ref, so without this the moved rows would still
      // deliver while the toast says canceled. Cancel exactly that work under the
      // resumed ref so the UI and the wire agree. A NON-stop failure is
      // deliberately different: the moved rows are preserved work queued under the
      // resumed identity, and they deliver when it reconnects - canceling them
      // there would lose the user's message.
      if (stopWon && movedFirst !== null && resumedRef !== undefined) {
        await deps.cancelUnattemptedMutations(resumedRef).catch(() => {});
      }
      if (swapRegistered) endResumeSwap(ref);
      const message = error instanceof Error ? error.message : String(error);
      let stopCanceled = error instanceof StopCanceledError;
      // A Stop that lands mid-drive can surface here as a plain transport
      // failure - the Stop is killing the very daemon the resume reaches - so
      // the error type alone cannot be the Stop signal. Whatever the error, the
      // catch re-runs the drive's acquisition-time baseline: a Stop generation
      // that moved since the drive acquired ownership is a Stop that won, and
      // re-driving the resume would fight it. An identity-changing resume moved
      // the user's work under the resumed ref, so BOTH identities are fenced -
      // a Stop of the resumed ref must not leave the original ref's retry
      // re-driving a session the user shut down.
      if (!stopCanceled) {
        try {
          stopBaseline(ref);
          if (resumedRef !== undefined) stopBaseline(resumedRef);
        } catch {
          stopCanceled = true;
        }
      }
      // An automatic retry's failure keeps the record - and its seq, the press
      // surface's toast identity - updating only what it learned. A press's own
      // failure (or the first failure after a success cleared the record) mints
      // a new record and a new seq - and so does an automatic drive a press
      // joined, because that press still expects to hear the failure as its own.
      // The seq is read and minted outside the setter so the updater stays pure.
      // An attempt that waits for the hub is no failure: the message is safe in
      // the outbox, and the retry resumes the session once the hub is back.
      if (!awaitsHub || stopCanceled) {
        const existing = deps.threadsStore.getState().resumeFailures.get(ref);
        const seq =
          drive.automatic && !pressJoinedResumes.has(ref) && existing !== undefined ? existing.seq : ++resumeFailureSeq;
        deps.threadsStore.setState((state) => {
          const resumeFailures = new Map(state.resumeFailures);
          resumeFailures.set(ref, { seq, message, stopCanceled });
          return { resumeFailures };
        });
      }
      // A Stop that won is the user's own reversal of this drive - re-driving it
      // would fight the Stop - so only every other failure keeps the retry owner
      // armed while the obligation stands. The fire-time re-check retires the
      // retry if the fence cleared some other way first. The armed retry carries
      // the durable stop epoch captured BEFORE this attempt began, and - for an
      // identity-changing resume - the resumed identity's generation and durable
      // epoch captured at adoption, so a Stop from another tab or another pane of
      // this page, on either identity, retires it at fire too. A capture the
      // wedged store could not read arms without that durable fence: the same
      // store cannot have recorded the Stop either.
      if (!stopCanceled) {
        scheduleResumeRetryForFence(ref, attemptStopEpoch, attemptResumedFence, awaitsHub);
      } else {
        const join = pressJoinedResumes.get(ref);
        // A press that arrived AFTER the Stop that canceled this drive is
        // fresh user intent: the Send pressed on an already-stopped session
        // asks for a resume of its own, and its row must not park forever
        // because it happened to ride this doomed drive. The join's snapshot
        // separates the two: every identity the drive spoke for - the
        // original ref, the identity it had already adopted, and the inherited
        // identity its armed retry carried before adoption - fences the press
        // once the press snapshotted it, so a Stop landing on ANY of them
        // after the press reads as the user's later word and keeps the press
        // canceled. An identity the drive adopted only after the press joined
        // is not in the snapshot - the Stop that canceled on it may predate
        // the press, unknowably - so that press stays canceled.
        const joinIdentity = resumedRef ?? ref;
        if (join !== undefined) {
          const snapshottedIdentities = [join.target, join.inheritedTarget];
          const adoptedKnown =
            joinIdentity === ref
              ? join.target === undefined
              : snapshottedIdentities.some((entry) => entry !== undefined && entry.ref === joinIdentity);
          // A Stop another tab lands is invisible to the page's generations:
          // it is visible only in the durable epoch, so when a durable check
          // did the canceling the press survives only if the epochs it
          // arrived at are also unchanged since it, on every snapshotted
          // identity. A local Stop never reaches this comparison: the
          // generations arbitrate it exactly, and the press's own epoch read
          // may predate that Stop's still-in-flight durable write. Unread
          // epochs on both sides compare equal - the same store cannot have
          // recorded a Stop an unread snapshot missed.
          const epochsUnchanged = durableStopCanceled
            ? (await join.epoch) === (await readDurableStopEpoch(deps.getMutationRuntime(), ref)) &&
              (join.target === undefined || join.targetEpoch === undefined
                ? true
                : (await join.targetEpoch) ===
                  (await readDurableStopEpoch(deps.getMutationRuntime(), join.target.ref))) &&
              (join.inheritedTarget === undefined || join.inheritedTargetEpoch === undefined
                ? true
                : (await join.inheritedTargetEpoch) ===
                  (await readDurableStopEpoch(deps.getMutationRuntime(), join.inheritedTarget.ref)))
            : true;
          // The generation comparison runs AFTER those awaited reads: a Stop
          // this page lands while one of them is in flight is invisible to the
          // read's snapshot but moves the generations immediately, and running
          // this check before them would miss it - the restart drive would then
          // capture the newer Stop as its own baseline and resume over it.
          const generationsUnchanged =
            join.generation === (userIntentStopGenerations.get(ref) ?? 0) &&
            adoptedKnown &&
            snapshottedIdentities.every(
              (entry) => entry === undefined || entry.generation === (userIntentStopGenerations.get(entry.ref) ?? 0),
            );
          if (generationsUnchanged && epochsUnchanged) {
            drive.restartAfterSettle = true;
          }
        }
      }
    }
  }

  // The late-row drain's in-line bound: enough passes for the common case. The
  // scheduled trailing pass runs regardless, so the bound never exits silently.
  const RETARGET_DRAIN_PASSES = 3;

  // A resume that changed identity is mid-swap: the rows it moved to the resumed
  // ref are still the user's to cancel with a Stop pressed on the ref they are
  // looking at, but a Stop's own durable cancel names only that ref. This map
  // (old ref -> resumed ref) is the registration that closes the gap, live from
  // the moment the resume response names the differing ref until the pane follows
  // the identity that drive published (Session.tsx's effect, which clears the
  // resumed identity) or the drive fails.
  //
  // It is NOT ended when the retarget machinery goes quiet: an empty drain pass
  // proves only that no rows remain parked under the OLD ref - not that the rows
  // already moved to the resumed ref were delivered, and not that the pane has
  // followed (the follow is a later React commit). With the resumed ref itself
  // fenced, the moved rows sit unattempted under it, and a Stop on the
  // still-displayed old ref in that pre-navigation sliver would find no
  // registration and let the message dispatch when the resumed ref clears.
  const resumeSwapTargets = new Map<string, string>();

  function registerResumeSwap(fromRef: string, toRef: string): void {
    resumeSwapTargets.set(fromRef, toRef);
  }

  // The registration ends at the pane's follow (clearResumedIdentity: the user is
  // now looking at the resumed ref, so a Stop names it directly) or at this
  // drive's failure (a failed drive publishes no identity, so no pane will ever
  // follow to clear it). Idempotent: deleting an absent entry is a no-op.
  function endResumeSwap(fromRef: string): void {
    resumeSwapTargets.delete(fromRef);
  }

  // The target a Stop pressed on `ref` must also cancel, read SYNCHRONOUSLY at the
  // press: the pane's follow effect ends the registration, and forceStop and
  // shutdown await their own cancellation write before they reach the cancel - a
  // Stop pressed while the pane still showed `ref` must still cancel the rows the
  // drive moved, even if the follow lands inside that await.
  function resumeSwapTargetFor(ref: string): string | undefined {
    return resumeSwapTargets.get(ref);
  }

  // The Stop call sites' second cancel: while `ref` is mid-swap (the captured
  // target is defined), a Stop pressed on it must also cancel the unattempted rows
  // the drive moved to the resumed ref. Once the pane has followed the identity,
  // a Stop is about the resumed ref's own rows (a Stop there names it directly)
  // and the registration is gone, so the captured target is undefined.
  async function cancelResumeSwapTarget(toRef: string | undefined): Promise<void> {
    if (toRef === undefined) return;
    await deps.cancelUnattemptedMutations(toRef);
  }

  // One more drain pass, on a later task, re-scheduling itself while passes keep
  // moving rows. The old ref's restart obligation is not cleared by the drive (see
  // the drain loop's comment), so a concurrent send can park during the drain;
  // this converges on a clean snapshot without blocking the event loop. The pass
  // that moves nothing does NOT settle the Stop registration: it proves only that
  // no rows remain parked under the old ref, not that the rows already moved to
  // the resumed ref were delivered or that the pane has followed. The
  // registration ends with that follow (endResumeSwap, from clearResumedIdentity)
  // or with this drive's failure.
  function scheduleRetargetDrain(
    fromRef: string,
    toRef: string,
    identity: { threadId?: string; instanceId?: string },
  ): void {
    queueMicrotask(() => {
      void retargetParkedMutations(fromRef, toRef, identity)
        .then((moved) => {
          if (moved !== null) scheduleRetargetDrain(fromRef, toRef, identity);
        })
        // Silence is deliberate, like the store's other fire-and-forget tails: the
        // resume itself already succeeded, so a resume-failure toast would be
        // wrong. A storage failure here just leaves the straggler parked under the
        // old ref - the pre-move behavior - where a later drive or a fresh
        // discovery retries it. The registration is deliberately NOT settled here
        // either: rows an earlier pass already moved to the resumed ref are still
        // the old ref's Stop to cancel while the pane has not followed.
        .catch(() => {});
    });
  }

  // Move the rows a resume left parked under its superseded ref onto the resumed
  // ref, through the storage's retarget transaction, rewriting the rows' identity
  // fields to `identity` so the daemon's instance fence accepts them under the
  // resumed identity. The outbox bookkeeping the store keeps per ref moves with
  // them: the old ref's undelivered ids are resolved and re-registered under the
  // new ref, the new ref is pinned and armed for dispatch, and the old ref's arm
  // is dropped if it is now idle. Returns what moved (null when nothing did) - an
  // optimistic-only or recovery-only identity change still needs the new ref
  // pinned and armed, and the drive needs the moved set to cancel that work if a
  // Stop wins the swap.
  async function retargetParkedMutations(
    fromRef: string,
    toRef: string,
    identity: { threadId?: string; instanceId?: string },
  ): Promise<RetargetedMutations | null> {
    const runtime = deps.getMutationRuntime();
    if (!runtime) return null;
    const moved = await runtime.storage.retargetOutbox(fromRef, toRef, identity);
    if (moved.outbox.length === 0 && moved.optimistic.length === 0 && moved.recovery.length === 0) return null;
    for (const record of moved.outbox) {
      deps.noteHandledMutation(record.clientMutationId);
      deps.noteUndeliveredMutation(toRef, record.clientMutationId);
    }
    deps.noteMutationStateChange(fromRef);
    deps.noteMutationStateChange(toRef);
    disarmQuiescedMutationArm(
      fromRef,
      deps.hasUndeliveredMutation,
      deps.inflightDurableEnqueues,
      deps.deleteDispatchableRef,
    );
    pinMutationRef(toRef, deps.watchRefCounts, deps.syncTranscriptResidencyOwners);
    if (deps.dispatchReplayGateOpen(toRef)) deps.dispatchableMutationRefs.add(toRef);
    // BOTH refs: the destination's projection must show the moved rows, and the
    // superseded ref's projection still holds them (retargetOutbox removed them
    // from storage), so it must re-read and clear to the honest state. Dispatch is
    // scheduled for the destination only - the old ref has no rows left, so a
    // schedule there would be a no-op drain.
    deps.notifyMutationPersistence([fromRef, toRef]);
    deps.scheduleMutationDispatch(runtime, [toRef]);
    return moved;
  }

  return {
    get hydrationRetryScheduler() {
      return hydrationRetryScheduler;
    },
    get backpressureRetryScheduler() {
      return backpressureRetryScheduler;
    },
    get resumeRetryScheduler() {
      return resumeRetryScheduler;
    },
    installHydrationRetrySchedulerForTests,
    installBackpressureRetrySchedulerForTests,
    installResumeRetrySchedulerForTests,
    resumeRetries,
    userIntentStopGenerations,
    get userIntentStopSequence() {
      return userIntentStopSequence;
    },
    activeStops,
    shutdownDispatchGates,
    inFlightResumes,
    pressJoinedResumes,
    resumeSwapTargets,
    cancelPendingUserIntents,
    markStopping,
    beginStop,
    endStop,
    armShutdownDispatchGate,
    resumeStopFence,
    resumeStopBaseline,
    resumeFencedForSend,
    endResumeSwap,
    resumeSwapTargetFor,
    cancelResumeSwapTarget,
    reset() {
      userIntentStopGenerations.clear();
      userIntentStopSequence = 0;
      activeStops.clear();
      shutdownDispatchGates.clear();
      inFlightResumes.clear();
      pressJoinedResumes.clear();
      resumeSwapTargets.clear();
      for (const retry of resumeRetries.values()) retry.cancel?.();
      resumeRetries.clear();
    },
  };
}

import type { AppwireClientLike } from "./clientLike";
import { isOutlineUnsupportedError, isStaleCursorError } from "./errors";
import type { AnyNotification, ThreadReadParams, ThreadReadResponse, ThreadStatus } from "./types.gen";

export type ThreadSubscriptionClient = Pick<
  AppwireClientLike,
  "request" | "onNotification" | "onStateChange" | "state"
>;
export type ThreadSubscriptionReadParams = Omit<ThreadReadParams, "ref" | "subscribe" | "replaceSubscription">;
export interface ThreadSubscriptionMetadata {
  readonly threadId: string;
  readonly sessionId: string;
  readonly status: ThreadStatus;
  /** A pending question is actionable attention even while the status rests. */
  readonly askPending?: boolean;
  /** An accepted send_and_await_answer stop is actionable attention even while resting. */
  readonly awaitingAnswer?: boolean;
  /** A pending sandbox escalation is actionable attention. */
  readonly approvalPending?: boolean;
  /** The escalations still pending, so multiple approvals clear one at a time. */
  readonly pendingEscalationIds?: readonly string[];
}
export interface ThreadSubscriptionLease {
  ensure(): Promise<void>;
  read(params: ThreadSubscriptionReadParams): Promise<ThreadReadResponse>;
  /** Activity scopes recovering from the same resync share the pending snapshot. */
  refreshMetadata(): Promise<ThreadReadResponse>;
  metadata(): ThreadSubscriptionMetadata | null;
  /**
   * Marks this lease's pending acquisition as abandoned by its reader. A later
   * read issues its own subscribe instead of joining that acquisition, even
   * while other holders keep the membership alive.
   */
  retirePendingAcquisition(): void;
  release(): void;
}

function copyStatus(status: ThreadStatus): ThreadStatus {
  return { type: status.type, ...(status.activeFlags ? { activeFlags: [...status.activeFlags] } : {}) };
}

/** Equal statuses let a status frame keep the metadata object it already has. */
export function sameThreadStatus(left: ThreadStatus, right: ThreadStatus): boolean {
  if (left.type !== right.type) return false;
  const leftFlags = left.activeFlags ?? [];
  const rightFlags = right.activeFlags ?? [];
  return leftFlags.length === rightFlags.length && leftFlags.every((flag, index) => flag === rightFlags[index]);
}

/** Whether a failed acquisition refused only the transcript view or held
 * snapshot its own read asked for. That says nothing about the thread, so a
 * reader joined on it goes on to ask for itself; it shares any other failure. */
function refusesOnlyAskedTranscript(error: unknown): boolean {
  return isOutlineUnsupportedError(error) || isStaleCursorError(error);
}

interface Membership {
  ref: string;
  holders: number;
  /** What each live holder that asked runs once a read subscribes. */
  onSubscribed: Set<() => void>;
  subscribed: boolean;
  transition: Promise<void> | null;
  // The acquisition whose transition is pending, and the one whose last
  // holder departed while it was still pending. A fresh epoch supersedes a
  // retired one; a held transition (its holders never all departed) keeps
  // joining regardless, preserving the concurrent-mount dedup.
  transitionEpoch: number;
  retiredEpoch: number;
  // Acquisitions still outstanding on the wire, superseded ones included:
  // the membership must not be deleted while any may still land, and a
  // superseded success may be the only thing holding the wire subscription.
  outstandingAcquisitions: number;
  // A superseded acquisition's request succeeded after the current one
  // failed: the wire holds a subscription the membership never recorded,
  // and the next empty release must unsubscribe it.
  orphanedSubscribe: boolean;
  metadata: ThreadSubscriptionMetadata | null;
  // The newest thread/status/changed admitted for this membership and the
  // thread it named. A read issued before that revision carries an older
  // snapshot and must not revert the shared status (issue #4878 PAR).
  statusRevision: number;
  statusThreadId: string;
  // askPending or awaitingAnswer flags can arrive before the first read admits
  // metadata. Keep the newest ones, keyed by their thread, and apply them when
  // that read lands.
  pendingStatus?: { threadId: string; askPending?: boolean; awaitingAnswer?: boolean; status: ThreadStatus };
  // True while a live status frame's flag is newer than snapshots. A resync or
  // a replacement thread retires it so snapshots can seed the value; a status
  // frame that explicitly carries the flag sets it again.
  askAuthoritative: boolean;
  awaitingAnswerAuthoritative: boolean;
  // Reads started before the latest resync cannot admit their snapshots after
  // it; the recovery read is the one that gets to seed the retired answers.
  resyncRevision: number;
  metadataRefresh?: {
    response: Promise<ThreadReadResponse>;
    statusRevision: number;
    admitted: boolean;
  };
  // Escalation frames received before or during a read. The snapshot seeds the
  // set and these frame facts overlay it, so a resolved(A) before the response
  // cannot discard a still-pending B from that response.
  requestedEscalations: Set<string>;
  resolvedEscalations: Set<string>;
  pendingEscalations: Set<string>;
}

// All owners of a connection join this membership table. Transcript hydration
// and independent rich reads remain with their callers.
class ThreadSubscriptions {
  private members = new Map<string, Membership>();
  private generation = 0;
  private stopState: () => void;
  private stopNotifications: () => void;

  constructor(
    private readonly client: ThreadSubscriptionClient,
    // A registry wired by the connection owner lives for that connection: it
    // keeps its listeners while its last member departs, so a later store
    // action does not re-register them (the lazy per-action wiring the
    // threads store's wiring test forbids). A registry created by a bare
    // acquisition retires with its last member.
    private readonly connectionOwned = false,
  ) {
    this.stopState = client.onStateChange((state) => {
      if (state === "ready") return;
      this.generation += 1;
      for (const member of this.members.values()) {
        member.subscribed = false;
        member.transition = null;
        member.metadata = null;
        member.statusRevision = 0;
        member.statusThreadId = "";
        member.pendingStatus = undefined;
        member.askAuthoritative = false;
        member.awaitingAnswerAuthoritative = false;
        member.resyncRevision = 0;
        member.metadataRefresh = undefined;
        member.requestedEscalations.clear();
        member.resolvedEscalations.clear();
        member.pendingEscalations.clear();
        member.orphanedSubscribe = false;
        this.releaseEmpty(member);
      }
    });
    // The shared status is the one view a re-acquired store has before its
    // first read: a released turn's idle frame must land here too, or a
    // reopened viewer falls back to the status the original read admitted
    // (issue #4878).
    this.stopNotifications = client.onNotification((notification) => {
      if (notification.method === "thread/status/changed") this.admitStatus(notification);
      else if (
        notification.method === "evener/sandbox/escalation/requested" ||
        notification.method === "evener/sandbox/escalation/resolved"
      )
        this.admitEscalation(notification);
      else if (notification.method === "evener/thread/resync") this.admitResync(notification);
    });
  }

  private admitStatus(notification: Extract<AnyNotification, { method: "thread/status/changed" }>): void {
    const { ref, threadId, status, askPending, awaitingAnswer } = notification.params;
    const direct = this.members.get(ref);
    if (direct?.metadata) this.admitMemberStatus(direct, threadId, status, askPending, awaitingAnswer);
    else if (direct && (askPending !== undefined || awaitingAnswer !== undefined)) {
      direct.statusRevision += 1;
      direct.statusThreadId = threadId;
      const prior = direct.pendingStatus?.threadId === threadId ? direct.pendingStatus : undefined;
      const nextAsk = askPending ?? prior?.askPending;
      const nextAwaiting = awaitingAnswer ?? prior?.awaitingAnswer;
      direct.pendingStatus = {
        threadId,
        status: copyStatus(status),
        ...(nextAsk === undefined ? {} : { askPending: nextAsk }),
        ...(nextAwaiting === undefined ? {} : { awaitingAnswer: nextAwaiting }),
      };
      if (askPending !== undefined) direct.askAuthoritative = true;
      if (awaitingAnswer !== undefined) direct.awaitingAnswerAuthoritative = true;
    }
    for (const member of this.members.values()) {
      if (member !== direct && member.metadata?.threadId === threadId)
        this.admitMemberStatus(member, threadId, status, askPending, awaitingAnswer);
    }
  }

  private admitMemberStatus(
    member: Membership,
    threadId: string,
    status: ThreadStatus,
    askPending: boolean | undefined,
    awaitingAnswer: boolean | undefined,
  ): void {
    if (!member.metadata) return;
    member.statusRevision += 1;
    member.statusThreadId = threadId;
    member.pendingStatus = undefined;
    if (askPending !== undefined) member.askAuthoritative = true;
    if (awaitingAnswer !== undefined) member.awaitingAnswerAuthoritative = true;
    // A status frame that changes nothing keeps the shared metadata object, so
    // subscribers and selectors keyed on it do not wake or re-render for a
    // restatement of the status they already hold.
    if (
      member.metadata.threadId === threadId &&
      sameThreadStatus(member.metadata.status, status) &&
      (askPending === undefined || member.metadata.askPending === askPending) &&
      (awaitingAnswer === undefined || member.metadata.awaitingAnswer === awaitingAnswer)
    )
      return;
    member.metadata = {
      ...member.metadata,
      status: copyStatus(status),
      ...(askPending === undefined ? {} : { askPending }),
      ...(awaitingAnswer === undefined ? {} : { awaitingAnswer }),
    };
  }

  private admitEscalation(
    notification: Extract<
      AnyNotification,
      { method: "evener/sandbox/escalation/requested" | "evener/sandbox/escalation/resolved" }
    >,
  ): void {
    const { ref, threadId, escalationId } = notification.params;
    for (const member of this.members.values()) {
      if (member.ref !== ref && member.metadata?.threadId !== threadId) continue;
      if (notification.method === "evener/sandbox/escalation/requested") {
        member.requestedEscalations.add(escalationId);
        member.resolvedEscalations.delete(escalationId);
        member.pendingEscalations.add(escalationId);
      } else {
        member.requestedEscalations.delete(escalationId);
        member.resolvedEscalations.add(escalationId);
        member.pendingEscalations.delete(escalationId);
      }
      if (member.metadata) member.metadata = this.approvalMetadata(member, member.metadata);
    }
  }

  private approvalMetadata(member: Membership, metadata: ThreadSubscriptionMetadata): ThreadSubscriptionMetadata {
    const ids = [...member.pendingEscalations].sort();
    return {
      ...metadata,
      ...(ids.length
        ? { approvalPending: true, pendingEscalationIds: ids }
        : { approvalPending: false, pendingEscalationIds: [] }),
    };
  }

  private admitResync(notification: Extract<AnyNotification, { method: "evener/thread/resync" }>): void {
    const { ref, threadId } = notification.params;
    for (const member of this.members.values()) {
      if (member.ref !== ref && member.metadata?.threadId !== threadId) continue;
      // The source is authoritative again: requests from before the
      // interruption may have resolved while the relay was down. Retire both
      // cached answers and re-read the thread; a request/resolution frame
      // arriving after this resync overlays that read.
      member.requestedEscalations.clear();
      member.resolvedEscalations.clear();
      member.pendingStatus = undefined;
      member.askAuthoritative = false;
      member.awaitingAnswerAuthoritative = false;
      member.resyncRevision += 1;
      member.metadataRefresh = undefined;
    }
  }

  acquire(ref: string, onSubscribed?: () => void): ThreadSubscriptionLease {
    let member = this.members.get(ref);
    if (!member) {
      member = {
        ref,
        holders: 0,
        onSubscribed: new Set(),
        subscribed: false,
        transition: null,
        transitionEpoch: 0,
        retiredEpoch: 0,
        outstandingAcquisitions: 0,
        orphanedSubscribe: false,
        metadata: null,
        statusRevision: 0,
        statusThreadId: "",
        pendingStatus: undefined,
        askAuthoritative: false,
        awaitingAnswerAuthoritative: false,
        resyncRevision: 0,
        requestedEscalations: new Set(),
        resolvedEscalations: new Set(),
        pendingEscalations: new Set(),
      };
      this.members.set(ref, member);
    }
    const held = member;
    held.holders += 1;
    if (onSubscribed) held.onSubscribed.add(onSubscribed);
    let released = false;
    const active = () => {
      if (released) throw new Error("Thread subscription lease has been released");
      if (this.client.state !== "ready") throw new Error("Thread subscription connection is not ready");
    };
    const read = async (params: ThreadSubscriptionReadParams, refresh = false): Promise<ThreadReadResponse> => {
      active();
      // A held transition joins (concurrent first reads share one subscribe);
      // a retired one — whose last holder departed while it was pending — is
      // skipped: this read issues its own subscribe rather than waiting out a
      // request nobody remains to answer for.
      if (held.transition && held.transitionEpoch !== held.retiredEpoch) {
        try {
          await held.transition;
        } catch (error) {
          if (!refusesOnlyAskedTranscript(error)) throw error;
        }
        return read(params, refresh);
      }
      if (!held.subscribed) return this.acquireWire(held, params);
      const generation = this.generation;
      const resyncRevision = held.resyncRevision;
      const pending = (refresh && held.metadataRefresh) || {
        statusRevision: held.statusRevision,
        admitted: false,
        response: this.client.request("thread/read", { ...params, ref, subscribe: false, replaceSubscription: false }),
      };
      if (refresh) held.metadataRefresh = pending;
      try {
        const response = await pending.response;
        // The first reader can leave before the reply. Any surviving reader
        // admits it once, against the status revision at dispatch, not join.
        if (!released && !pending.admitted) {
          pending.admitted = true;
          this.admitMetadata(held, response, generation, pending.statusRevision, resyncRevision);
        }
        return response;
      } finally {
        if (held.metadataRefresh === pending) held.metadataRefresh = undefined;
      }
    };
    return {
      ensure: async () => {
        active();
        await this.ensure(held);
      },
      read: (params) => read(params),
      refreshMetadata: () => read({ includeTurns: false }, true),
      metadata: () => (released || this.client.state !== "ready" ? null : held.metadata),
      retirePendingAcquisition: () => {
        if (released) return;
        if (held.transition) held.retiredEpoch = held.transitionEpoch;
      },
      release: () => {
        if (released) return;
        released = true;
        held.holders -= 1;
        if (onSubscribed) held.onSubscribed.delete(onSubscribed);
        if (held.holders === 0) {
          held.metadata = null;
          held.metadataRefresh = undefined;
          // The last holder departed while the acquisition is still on the
          // wire: no one remains to consume it, and a reopened reader must
          // not queue behind a request whose owner is gone — it supersedes
          // the dead acquisition with its own subscribe instead.
          if (held.transition) held.retiredEpoch = held.transitionEpoch;
        }
        this.releaseEmpty(held);
      },
    };
  }

  private async ensure(member: Membership): Promise<void> {
    // The same retired-acquisition rule as read(): a held transition joins;
    // one whose last holder departed is superseded by a fresh acquisition —
    // a reopened activity must neither wait on the departed request nor
    // inherit its failure.
    if (member.transition && member.transitionEpoch !== member.retiredEpoch) {
      try {
        await member.transition;
      } catch (error) {
        // A newer read that already subscribed outranks the failure of the one
        // it superseded.
        if (!member.subscribed && !refusesOnlyAskedTranscript(error)) throw error;
      }
      if (member.holders > 0) await this.ensure(member);
      return;
    }
    if (member.subscribed || member.holders === 0) return;
    await this.acquireWire(member, { includeTurns: false });
  }

  private acquireWire(member: Membership, params: ThreadSubscriptionReadParams): Promise<ThreadReadResponse> {
    const generation = this.generation;
    const epoch = ++member.transitionEpoch;
    const statusRevision = member.statusRevision;
    const resyncRevision = member.resyncRevision;
    member.outstandingAcquisitions += 1;
    const response = this.client.request("thread/read", {
      ...params,
      ref: member.ref,
      subscribe: true,
      replaceSubscription: false,
    });
    const transition = response.then((result) => {
      // Only the CURRENT acquisition may flip membership state: a request
      // superseded by a fresh subscribe (its owner departed, or a newer
      // acquisition replaced it) settles into nothing — except that its
      // success still holds the wire subscription, which nobody else
      // recorded: remember it so the next empty release tears it down.
      // A failure propagates: reads joined on this transition must see it, and
      // judge whether it answers them (refusesOnlyAskedTranscript).
      if (generation === this.generation && epoch === member.transitionEpoch) {
        member.subscribed = true;
        this.admitMetadata(member, result, generation, statusRevision, resyncRevision);
        for (const notify of [...member.onSubscribed]) notify();
        return;
      }
      if (generation !== this.generation || member.subscribed) return;
      member.orphanedSubscribe = true;
    });
    // The acquisition's own settle: superseded requests keep teardown
    // ownership until they land, so the membership cannot be deleted out
    // from under a flight that may still subscribe on the wire. The
    // empty-membership cleanup runs after every settle — a stale generation
    // only means the connection changed: releaseEmpty self-gates on live
    // holders and pending transitions, and its wire action is fenced by
    // the ready state, so a stale settle can only complete the table
    // cleanup the disconnect could not (round-21 low).
    const settled = () => {
      member.outstandingAcquisitions -= 1;
      if (member.transition === transition) return;
      this.releaseEmpty(member);
    };
    void transition.then(settled, settled);
    this.track(member, transition, generation);
    return response;
  }

  private admitMetadata(
    member: Membership,
    { thread }: ThreadReadResponse,
    generation: number,
    readStatusRevision: number,
    readResyncRevision: number,
  ): void {
    if (generation !== this.generation || this.client.state !== "ready" || member.holders === 0) return;
    if (readResyncRevision !== member.resyncRevision) return;
    // A status frame that landed after this read was issued is newer than the
    // read's snapshot: keep it rather than letting the late read revert the
    // status a re-acquired store would see.
    const newer = member.statusRevision > readStatusRevision && member.statusThreadId === thread.id;
    // The same rule protects the pending-question and awaiting-answer flags: a
    // status frame that carried either flag (true or false) is newer than this
    // read's snapshot. Once metadata has an explicit value, later snapshots
    // cannot revert it; a fresh status frame is what changes the state.
    const pending = member.pendingStatus?.threadId === thread.id ? member.pendingStatus : undefined;
    const earlyAsk = pending?.askPending;
    const earlyAwaitingAnswer = pending?.awaitingAnswer;
    member.pendingStatus = undefined;
    if (member.metadata?.threadId !== thread.id && member.statusThreadId !== thread.id) {
      member.askAuthoritative = false;
      member.awaitingAnswerAuthoritative = false;
    }
    const askPending =
      earlyAsk !== undefined
        ? earlyAsk
        : member.askAuthoritative && member.metadata?.askPending !== undefined
          ? member.metadata.askPending
          : thread.evener?.askPending === true;
    const awaitingAnswer =
      earlyAwaitingAnswer !== undefined
        ? earlyAwaitingAnswer
        : member.awaitingAnswerAuthoritative && member.metadata?.awaitingAnswer !== undefined
          ? member.metadata.awaitingAnswer
          : thread.evener?.awaitingAnswer === true;
    // Seed from the snapshot, then overlay every escalation frame received
    // before this response. Keeping the frame facts also fences later stale
    // reads: a resolved id never comes back, and a requested id a snapshot
    // predates is added back.
    const hadApprovals = member.metadata?.approvalPending !== undefined || member.pendingEscalations.size > 0;
    member.pendingEscalations.clear();
    for (const escalation of thread.evener?.pendingEscalations ?? [])
      member.pendingEscalations.add(escalation.escalationId);
    for (const escalationId of member.requestedEscalations) member.pendingEscalations.add(escalationId);
    for (const escalationId of member.resolvedEscalations) member.pendingEscalations.delete(escalationId);
    const metadata: ThreadSubscriptionMetadata = {
      threadId: thread.id,
      sessionId: thread.sessionId ?? thread.id,
      status: copyStatus((newer ? (member.metadata?.status ?? pending?.status) : undefined) ?? thread.status),
      askPending,
      awaitingAnswer,
    };
    member.metadata =
      hadApprovals || member.pendingEscalations.size > 0 ? this.approvalMetadata(member, metadata) : metadata;
  }

  private track(member: Membership, transition: Promise<void>, generation: number): void {
    member.transition = transition;
    const settled = () => {
      if (generation !== this.generation || member.transition !== transition) return;
      member.transition = null;
      this.releaseEmpty(member);
    };
    void transition.then(settled, settled);
  }

  private releaseEmpty(member: Membership): void {
    if (member.holders > 0 || member.transition || member.outstandingAcquisitions > 0) return;
    if ((member.subscribed || member.orphanedSubscribe) && this.client.state === "ready") {
      member.subscribed = false;
      member.orphanedSubscribe = false;
      // Local release is final. Failed wire cleanup is contained by the
      // server's connection-close cleanup; a new owner always re-subscribes.
      const transition = this.client.request("thread/unsubscribe", { ref: member.ref }).then(
        () => {},
        () => {},
      );
      this.track(member, transition, this.generation);
      return;
    }
    if (this.members.get(member.ref) === member) this.members.delete(member.ref);
    if (!this.connectionOwned && this.members.size === 0) this.retire();
  }

  /** The connection owner is letting go of the client: every member goes with
   * it, and its handlers stop. The status feed goes first and the connection
   * listener last, so a caller observing the connection listener's release
   * sees the retired registry's final handler leave with it. */
  retire(): void {
    this.members.clear();
    this.stopNotifications();
    this.stopState();
    registries.delete(this.client);
  }
}

const registries = new WeakMap<ThreadSubscriptionClient, ThreadSubscriptions>();

/** Wire a connection's shared subscription registry at connect time, before
 * any thread is acquired: the registry's state/notification handlers belong
 * to the connection, not to whichever store action happens to subscribe
 * first. Idempotent for one client. */
export function wireThreadSubscriptions(client: ThreadSubscriptionClient): void {
  if (registries.has(client)) return;
  registries.set(client, new ThreadSubscriptions(client, true));
}

/** Retire a connection's registry when its owner lets go of the client. */
export function retireThreadSubscriptions(client: ThreadSubscriptionClient): void {
  registries.get(client)?.retire();
}

/** Acquire one additive thread subscription lifetime. Every transcript and
 * activity owner of this connection must join, rather than unsubscribe or
 * replace another owner's membership directly. `onSubscribed` runs each time a
 * read by any owner subscribes, until this lease is released. */
export function acquireThreadSubscription(
  client: ThreadSubscriptionClient,
  ref: string,
  onSubscribed?: () => void,
): ThreadSubscriptionLease {
  if (!ref.trim()) throw new TypeError("Thread subscription requires a session ref");
  let registry = registries.get(client);
  if (!registry) {
    registry = new ThreadSubscriptions(client);
    registries.set(client, registry);
  }
  return registry.acquire(ref, onSubscribed);
}

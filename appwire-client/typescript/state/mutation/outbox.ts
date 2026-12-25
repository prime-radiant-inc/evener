// Durable-intent discovery: the half of a mutation outbox that is the same on
// every host.
//
// A submission is written to storage before it is dispatched, so the record —
// not the call stack — is what survives a reload, a lost connection or a
// closed app. Something then has to notice the records that are waiting and
// tell the consumer to dispatch them. That noticing is this class: it enqueues
// through a storage port, announces the commit to sibling clients, and
// re-scans on the moments a host can say "now would be a good time"
// (connection ready, the app came back, a timer).
//
// What it deliberately does NOT do: settle, reclassify or retry anything.
// Authoritative RPC outcomes are the only callers allowed to change a record's
// state; discovery only announces records the storage already holds.
//
// Every host-shaped capability is an option: the storage itself
// (MutationOutboxStorage — IndexedDB on the web, SQLite on native), the
// sibling-client channel, the lifecycle events, and the timer. None of them
// default to a browser global, so this module names no DOM type and a host
// that has no siblings or no lifecycle passes nothing and gets nothing.
//
// NativeMutationRuntime constructs this outbox and the shared dispatcher over
// MutationOutboxSQLite. Durable mutation records remain separate from the
// native draft document and its in-flight UI state.
import type { AppwireClientLike } from "../../clientLike";
import type {
  MutationAttachmentRef,
  MutationIntent,
  MutationOptimisticRecord,
  MutationOutboxRecord,
  MutationRecord,
  MutationRecoveryKind,
  MutationRecoveryRecord,
} from "./records";
import { tryOrUndefined } from "./secureUUID";

// The one readiness notion this subpath owns, shared by the outbox's discovery
// gate and the dispatcher's per-ref loop. A host answers for a target ref, or
// ref-less for "the runtime's current client" — the same call it wires into
// both halves, so the two can no longer be derived from facts that drift.
export type MutationClientLookup = (targetRef?: string) => AppwireClientLike | null | undefined;

// What "ready" means for both: a live client whose state is "ready". A
// missing client (no connection, a retired runtime) is never ready.
export function isClientReady(client: AppwireClientLike | null | undefined): client is AppwireClientLike {
  return client?.state === "ready";
}

// Why discovery ran, carried through to the consumer so a scan can be
// explained (and, in tests, asserted) rather than guessed at.
export type MutationDiscoveryReason =
  | "startup"
  | "enqueue"
  | "broadcast"
  | "ready"
  | "online"
  | "focus"
  | "visibility"
  | "interval";

export interface MutationTargetScan {
  targetRefs: string[];
  hasWaitingWork: boolean;
  // A host may identify parked work from the same read. Equal keys let the
  // consumer pace repeat recovery, never settle a row or authorize dispatch.
  idleKeys?: ReadonlyMap<string, string>;
}

// The click-time half of a host's durable stop barrier: the ref's durable
// stop epoch as the submitting click observed it. A host whose Stop cancels
// rows durably bumps that epoch in the same transaction, and passes this
// capture to the enqueue so a Stop landing while the submission was in
// flight - after the click, before the commit - makes the record commit
// already canceled instead of live. The comparison is commit-order, not
// click-order: a Stop whose durable write lands after a later send's capture
// still cancels that send, which is the conservative, retryable direction.
export interface MutationStopBarrier {
  stopEpoch: number;
}

// The capture PAIR a click that reauthorizes a row carries: the destination
// half every barrier already holds, plus the still-displayed ref's epoch for a
// retargeted send that crosses one (and that ref's own name where the fence
// stamps it on the row). Hosts without displayed-ref rows capture the
// destination half alone; the optional halves read as absent and their fence
// comparisons conservatively skip them.
export interface MutationStopCapture extends MutationStopBarrier {
  displayedStopEpoch?: number;
  displayedRef?: string;
}

// The storage this layer needs, as an interface rather than a class: the web's
// MutationOutboxIndexedDB implements it and stays where it is (it is IndexedDB
// through and through), and another host implements the same 15 calls over
// whatever it has. Three of them are this class's own (enqueueIntent,
// enqueueInterruptAndCancel, listTargetRefs); the rest are what the dispatcher
// calls, declared here so one port describes the contract rather than two
// halves of it.
//
// Every method is async because durable storage is: a host with a synchronous
// store returns resolved promises.
export interface MutationOutboxStorage<A extends MutationAttachmentRef = MutationAttachmentRef> {
  // --- used by MutationOutbox ---
  // The optional barrier is the host's click-time stop-epoch capture (see
  // MutationStopBarrier): a storage that honors it commits the record
  // canceled when a Stop landed between the capture and this transaction.
  //
  // The generated clientMutationId must be unique across ALL THREE active
  // stores (outbox, optimistic, recovery), not merely within the outbox: a
  // record that has already moved on to optimistic or recovery still owns its
  // id, and a second active record holding it would let a settlement keyed on
  // the id overwrite or discard that older one. An enqueue that collides with
  // any of the three rejects in the same transaction - rolling the record's
  // sequence allocation back with it - and never silently regenerates the id
  // unless a host deliberately chooses that policy.
  //
  // takenBack is the queued message a queue cancel takes back for editing. A
  // host that edits through its outbox saves it in the same transaction, tied
  // to the cancel: it is the person's again only once the cancel is accepted.
  enqueueIntent(
    intent: MutationIntent<A>,
    barrier?: MutationStopBarrier,
    takenBack?: MutationIntent<A>,
  ): Promise<MutationOutboxRecord<A>>;
  // Stop's combined durable write: cancel the ref's non-attempted rows and
  // enqueue the interrupt record in one transaction — both or neither.
  // The generated id obeys enqueueIntent's cross-store uniqueness invariant.
  enqueueInterruptAndCancel(intent: MutationIntent<A>): Promise<MutationOutboxRecord<A>>;
  // Every ref with a record still waiting, for a full scan.
  listTargetRefs(): Promise<string[]>;
  // The same scan in one read, plus whether anything can still move on its
  // own. A host that retains display-only rows (canceled, superseded) keeps
  // their refs discoverable and answers false when they are all it holds.
  scanTargetRefs?(reason?: MutationDiscoveryReason): Promise<MutationTargetScan>;
  // --- used by the dispatcher ---
  getOutbox(clientMutationId: string): Promise<MutationOutboxRecord<A> | undefined>;
  getOptimistic(clientMutationId: string): Promise<MutationOptimisticRecord<A> | undefined>;
  listOptimistic(targetRef?: string): Promise<MutationOptimisticRecord<A>[]>;
  getRecovery(clientMutationId: string): Promise<MutationRecoveryRecord<A> | undefined>;
  // The next record for one ref that is still waiting to be dispatched.
  nextDispatchable(targetRef: string): Promise<MutationOutboxRecord<A> | undefined>;
  markAttempted(clientMutationId: string): Promise<boolean>;
  // Rolls the refused attempt's pre-transport evidence back after the hub
  // authoritatively refused the attempt in band without queueing it
  // (connectionBackpressure). Resolves to true only when the row returns to
  // its never-attempted dispatchable shape, so each host's reconnect
  // reconcile onlyAttempted-guarded park skips it and the ordinary flush
  // rediscovers it. Evidence of an earlier or concurrent unresolved attempt
  // survives (attempted stays true); a row parked blockedUnknown while its
  // only attempt was in flight reopens, because the refusal is authoritative
  // proof that park's uncertainty resolves, while one parked with earlier
  // evidence stays parked. Authoritative outcomes own every other state.
  unmarkAttempted(clientMutationId: string): Promise<boolean>;
  // The state an uncertain-outcome write may move a record to is exactly
  // "blockedUnknown" - the literal type is deliberate, so the type system
  // rejects asking this method for any other state. "canceled" especially is
  // the user's durable decision (only an explicit user Retry releases it), and
  // "submitting" is the settle/reopen paths' verdict, never this one's.
  markUnknown(
    clientMutationId: string,
    state: "blockedUnknown",
    options?: { onlyAttempted: boolean },
  ): Promise<boolean>;
  // Records an authoritative receipt. One semantic side effect is part of the
  // contract, not a host extra: settling a notes/human/set record must, in the
  // SAME transaction, discard the ref's earlier notes/human/set recovery rows -
  // those with the same targetRef and a lower intentSequence, whatever their
  // recoveryKind - because the user's later save is the note editor's only
  // retry. Every other method, every other target, and every newer row (a note
  // saved after this one) is preserved. The port declares no separate discard
  // method for this: it is the settlement's own side effect, so structural
  // interface conformance alone does not prove it.
  settleReceipt(clientMutationId: string, projectionState: string, queueEntryIds?: readonly string[]): Promise<boolean>;
  // Records an authoritative apply, with the same notes/human/set supersede
  // side effect as settleReceipt. Returns the record the settlement resolved
  // as its subject - the row the id names, else a carrier of the id's wire
  // identity (a minted replacement, its retained accepted copy, or the
  // wire's remaining recovery carrier) - so a consumer that must react to
  // the reconciled composition (the note-draft acknowledgement) reads the
  // answer from the settlement, the one home of wire-family resolution,
  // rather than enumerating stores by wire id. Undefined when nothing
  // carrying the id, by key or by wire, settled.
  settleApplied(
    clientMutationId: string,
    options?: { retainDisplayCopy?: boolean; queueEntryIds?: readonly string[] },
  ): Promise<MutationRecord<A> | undefined>;
  // Records the authoritative snapshot proves never landed, re-queued for
  // another dispatch attempt; returns the ROWS this pass re-queued (a host
  // may reopen the record in place or mint a fresh row for its work - the
  // returned row is what dispatches, or the canceled verdict a crossed Stop
  // made of it) so a host can transfer each re-queued row's in-memory
  // delivery registration synchronously, before any background read
  // re-computes it. A re-queued record keeps its place in its target's order:
  // no person moved it, so records written later stay behind it.
  restoreProvenAbsent(targetRef: string, authoritativeIds: ReadonlySet<string>): Promise<MutationOutboxRecord[]>;
  // Retires an UNEDITED refused promote recovery whose queue entry an
  // authoritative response proves SETTLED: delivered (a recorded item's own
  // id, or the lineage a recorded replacement carries) or confirmed canceled
  // (an input the daemon names retired will never deliver, so a removed
  // message must not resurrect as refused work). Render-side suppression
  // alone would resurrect the row once a bounded transcript window drops the
  // delivery proof; an edited composition survives every sweep. Returns the
  // retired records' ids. A host whose storage can hold same-wire superseded
  // siblings of the recovery (the web outbox's mint leaves them) retires
  // them in the same write, by its own wire-family rule, so a delayed
  // terminal refusal of a sibling cannot resurrect the composition.
  retireDeliveredPromoteRecoveries(targetRef: string, settledSourceIds: ReadonlySet<string>): Promise<string[]>;
  // The optional marker a refusal that never reached the daemon sets: the
  // wire may still be applied by an outstanding attempt, so a host that
  // resends the recovery under a fresh wire identity would let the
  // composition apply twice. Hosts that resubmit inherit the wire id for
  // marked recoveries (the daemon's journal replays a re-submission from the
  // record); a journaled rejection resolves the wire authoritatively and
  // keeps the fresh id.
  transferToRecovery(
    clientMutationId: string,
    recoveryKind: MutationRecoveryKind,
    recoveryReason?: string,
    options?: { wireDeliveryUncertain?: boolean },
  ): Promise<MutationRecoveryRecord<A> | undefined>;
}

// A channel to sibling clients of the same storage: one browser tab telling
// the others a record just landed. Structural, so a BroadcastChannel satisfies
// it and a host with no siblings passes nothing.
//
// Deliberately NOT the frontend's `stores/versionedChannel.ts` helper:
// that helper's envelope requires a sourceId, so adopting it would change this
// source-less wakeup wire — and mid-deploy a new receiver would reject old
// tabs' sends — while the policies that differ (validation, own-source
// skipping, lifetime/epoch gates) are the bulk of the code. A transport-only
// core is possible (an injected factory needs no DOM naming), but it would
// share only the lifecycle sliver while this module keeps its own start/stop
// gating and lifecycle listeners.
export interface MutationOutboxChannel {
  postMessage(message: unknown): void;
  close(): void;
  // The listener takes `unknown` so a real EventTarget (a BroadcastChannel, or
  // a test double extending EventTarget) satisfies this without the DOM's
  // Event type reaching this module; the handler narrows what it needs.
  addEventListener(type: string, listener: (event: unknown) => void): void;
  removeEventListener(type: string, listener: (event: unknown) => void): void;
}

// The "the app might have missed something" events: a browser window's online
// and focus, a phone's foreground. A host passes what it has.
export interface MutationLifecycleTarget {
  addEventListener(type: string, listener: () => void): void;
  removeEventListener(type: string, listener: () => void): void;
}

// The same, plus the readable flag a visibility event carries.
export interface MutationVisibilityTarget extends MutationLifecycleTarget {
  readonly visibilityState: string;
}

export interface MutationOutboxOptions {
  // The same client lookup the dispatcher takes. Asked ref-less, it answers
  // with the runtime's current client, and discovery announces nothing unless
  // that client is ready (a live connection, this runtime still current).
  getClient: MutationClientLookup;
  onDiscover: (
    targetRefs: string[],
    reason: MutationDiscoveryReason,
    idleKeys?: ReadonlyMap<string, string>,
  ) => void | Promise<void>;
  // A sibling removed these rows from the shared storage because its session
  // history names the messages. They may not have reached this client's own model
  // yet, and storage no longer holds them. Ids are wire identities.
  onRecordedElsewhere?: (targetRef: string, clientMutationIds: string[]) => void;
  createBroadcastChannel?: (name: string) => MutationOutboxChannel;
  lifecycleWindow?: MutationLifecycleTarget;
  lifecycleDocument?: MutationVisibilityTarget;
  // A timer is a PAIR: scheduling what cannot be cancelled would keep scanning
  // an outbox that has stopped. Pass both or neither — one alone is no timer.
  setInterval?: (callback: () => void, milliseconds: number) => number;
  clearInterval?: (intervalId: number) => void;
}

const CHANNEL_NAME = "evener-mutation-outbox-v1";
// How often a host with a timer re-scans — the interval the web's oracle pins.
const SCAN_INTERVAL_MS = 2000;
// Idle scans double their spacing from SCAN_INTERVAL_MS to this many intervals
// (2s, 4s, 8s, 16s, 32s, 60s) while storage reports no waiting work. Activity,
// a committed intent, or a target ref found by the previous scan resets the
// cadence, so a fresh mutation is never held behind an idle delay.
const MAX_IDLE_SCAN_TICKS = 30;

interface MutationOutboxWakeup {
  version: 1;
  targetRef: string;
  // The wire ids whose rows the sender removed because its history names them.
  // Optional both ways: a sender may leave it out, a receiver may ignore it.
  recorded?: readonly string[];
}

function isMutationOutboxWakeup(value: unknown): value is MutationOutboxWakeup {
  if (typeof value !== "object" || value === null) return false;
  const message = value as Partial<MutationOutboxWakeup>;
  return message.version === 1 && typeof message.targetRef === "string" && message.targetRef.length > 0;
}

function recordedIn(message: MutationOutboxWakeup): string[] {
  const recorded: unknown = message.recorded;
  return Array.isArray(recorded) ? recorded.filter((id) => typeof id === "string" && id !== "") : [];
}

// MutationOutbox owns durable-intent discovery. Its interval and lifecycle
// hooks only announce records already stored by the adapter; authoritative RPC
// outcomes are the only callers allowed to settle or reclassify them.
export class MutationOutbox<A extends MutationAttachmentRef = MutationAttachmentRef> {
  readonly #storage: MutationOutboxStorage<A>;
  readonly #getClient: MutationClientLookup;
  readonly #onDiscover: MutationOutboxOptions["onDiscover"];
  readonly #onRecordedElsewhere: MutationOutboxOptions["onRecordedElsewhere"];
  readonly #createChannel: ((name: string) => MutationOutboxChannel) | undefined;
  readonly #lifecycleTarget: MutationLifecycleTarget | undefined;
  readonly #visibilityTarget: MutationVisibilityTarget | undefined;
  readonly #setInterval: ((callback: () => void, milliseconds: number) => number) | undefined;
  readonly #clearInterval: ((intervalId: number) => void) | undefined;
  #channel: MutationOutboxChannel | undefined;
  #intervalId: number | undefined;
  #started = false;
  #pendingDiscovery: Promise<unknown> = Promise.resolve();
  #discoveryFailed = false;
  readonly #scheduledReadyScans = new Set<MutationDiscoveryReason>();
  // Bumped by every activity event; an interval scan that started before a
  // reset must not re-impose its backed-off cadence over the reset.
  #activityEpoch = 0;
  #scanPeriodTicks = 1;
  #ticksUntilScan = 0;

  readonly #handleBroadcast = (event: unknown) => {
    const message = (event as { data?: unknown } | null)?.data;
    if (!isMutationOutboxWakeup(message)) return;
    const recorded = recordedIn(message);
    if (recorded.length > 0 && this.#onRecordedElsewhere) {
      // A finished removal leaves no work to discover here.
      this.#onRecordedElsewhere(message.targetRef, recorded);
      return;
    }
    this.#noteActivity();
    this.#scheduleDiscovery([message.targetRef], "broadcast");
  };

  readonly #handleOnline = () => {
    this.#noteActivity();
    this.#scheduleReadyScan("online");
  };

  readonly #handleFocus = () => {
    this.#noteActivity();
    this.#scheduleReadyScan("focus");
  };

  readonly #handleVisibility = () => {
    if (this.#visibilityTarget?.visibilityState !== "visible") return;
    this.#noteActivity();
    this.#scheduleReadyScan("visibility");
  };

  constructor(storage: MutationOutboxStorage<A>, options: MutationOutboxOptions) {
    this.#storage = storage;
    this.#getClient = options.getClient;
    this.#onDiscover = options.onDiscover;
    this.#onRecordedElsewhere = options.onRecordedElsewhere;
    this.#createChannel = options.createBroadcastChannel;
    this.#lifecycleTarget = options.lifecycleWindow;
    this.#visibilityTarget = options.lifecycleDocument;
    const cancellableTimer = options.setInterval !== undefined && options.clearInterval !== undefined;
    this.#setInterval = cancellableTimer ? options.setInterval : undefined;
    this.#clearInterval = cancellableTimer ? options.clearInterval : undefined;
  }

  // Startup is transactional. Every listener, channel and timer is acquired
  // first, the started state published only after all of them succeed, and a
  // setup step that throws - an injected timer port's first call, say - unwinds
  // whatever it acquired. Nothing stays live and nothing stays latched, so the
  // next start runs the whole setup again instead of returning early on a
  // half-initialized outbox.
  async start(): Promise<void> {
    if (this.#started) return;
    try {
      this.#channel = this.#createChannel?.(CHANNEL_NAME);
      this.#channel?.addEventListener("message", this.#handleBroadcast);
      this.#lifecycleTarget?.addEventListener("online", this.#handleOnline);
      this.#lifecycleTarget?.addEventListener("focus", this.#handleFocus);
      this.#visibilityTarget?.addEventListener("visibilitychange", this.#handleVisibility);
      this.#intervalId = this.#setInterval?.(this.#handleInterval, SCAN_INTERVAL_MS);
    } catch (error) {
      this.#releaseAcquired();
      throw error;
    }
    this.#started = true;
    this.#noteActivity();
    // Submissions need the runtime's listeners, not a scan of earlier work.
    // Queue startup discovery so a stalled read cannot delay their own commit.
    this.#schedule(() => this.#discoverAll("startup", this.#activityEpoch));
  }

  async stop(): Promise<void> {
    if (!this.#started) {
      await this.#pendingDiscovery;
      return;
    }
    this.#started = false;
    this.#releaseAcquired();
    await this.#pendingDiscovery;
  }

  // Releases every resource start() acquires, shared by stop() and start()'s
  // failure path so a newly acquired resource is torn down by both.
  #releaseAcquired(): void {
    this.#channel?.removeEventListener("message", this.#handleBroadcast);
    this.#channel?.close();
    this.#channel = undefined;
    this.#lifecycleTarget?.removeEventListener("online", this.#handleOnline);
    this.#lifecycleTarget?.removeEventListener("focus", this.#handleFocus);
    this.#visibilityTarget?.removeEventListener("visibilitychange", this.#handleVisibility);
    if (this.#intervalId !== undefined) this.#clearInterval?.(this.#intervalId);
    this.#intervalId = undefined;
  }

  async enqueueIntent(
    intent: MutationIntent<A>,
    onCommitted?: (record: MutationOutboxRecord<A>) => void,
    barrier?: MutationStopBarrier,
    takenBack?: MutationIntent<A>,
  ): Promise<MutationOutboxRecord<A>> {
    const record = await this.#storage.enqueueIntent(intent, barrier, takenBack);
    this.#announceCommit(record, onCommitted);
    return record;
  }

  // The same announce-and-discover tail as enqueueIntent, over the storage's
  // combined Stop write: cancellation and the interrupt record commit together.
  async enqueueInterruptAndCancel(
    intent: MutationIntent<A>,
    onCommitted?: (record: MutationOutboxRecord<A>) => void,
  ): Promise<MutationOutboxRecord<A>> {
    const record = await this.#storage.enqueueInterruptAndCancel(intent);
    this.#announceCommit(record, onCommitted);
    return record;
  }

  #announceCommit(record: MutationOutboxRecord<A>, onCommitted?: (record: MutationOutboxRecord<A>) => void): void {
    onCommitted?.(record);
    // A committed intent must not wait out an idle backoff's remaining ticks.
    this.#noteActivity();
    // The commit owns the message. Lifecycle scans also discover it if a
    // closing client cannot broadcast; that cannot turn acceptance into failure.
    tryOrUndefined(() =>
      this.#channel?.postMessage({
        version: 1,
        targetRef: record.targetRef,
      } satisfies MutationOutboxWakeup),
    );
    if (this.#isReady()) this.#scheduleDiscovery([record.targetRef], "enqueue");
  }

  // Wake sibling tabs into discovery for work this tab already settled locally:
  // a retire deletes shared rows (a recovery this tab will never re-project),
  // and only the siblings still cache the stale projection. Best effort, like
  // a commit's announce: a sibling that never gets the wake keeps the row, whose
  // deletion means no storage scan re-names the ref afterwards, so the
  // sibling's own reconnect re-read or pane remount is what clears the row.
  // `recorded` names the removed rows this client's history shows, and only
  // those: a removal by the person names nothing.
  announceCrossTabWork(targetRef: string, recorded: readonly string[] = []): void {
    tryOrUndefined(() =>
      this.#channel?.postMessage({
        version: 1,
        targetRef,
        ...(recorded.length > 0 ? { recorded } : {}),
      } satisfies MutationOutboxWakeup),
    );
  }

  async connectionReady(): Promise<void> {
    if (!this.#mayDiscover("ready")) return;
    this.#noteActivity();
    try {
      await this.#queueDiscovery(() => this.#discoverAll("ready", this.#activityEpoch));
    } catch {
      // Readiness is a lifecycle notification, not a submission result.
      // Durable work remains available for the next discovery scan.
    }
  }

  // May this outbox still discover, right now? Discovery is serialized, so a scan
  // can be queued while everything is fine and RUN after stop() drained the queue
  // or after the connection dropped — which is why every entry asks this and the
  // execution path asks it again, rather than four ad-hoc checks that each cover
  // one moment. Three exceptions, all deliberate:
  //
  //   - "enqueue": a commit that just landed is durable and announcing it costs
  //     nothing, so it is allowed even as the outbox stops (enqueueIntent owns
  //     the readiness decision for it);
  //   - "startup": the first scan runs whether or not the host is ready, so an
  //     app that opens offline still learns what is waiting;
  //   - "broadcast": a peer may write while no connection is ready, and the
  //     next message here must be ordered behind the peer's.
  #mayDiscover(reason: MutationDiscoveryReason): boolean {
    if (reason === "enqueue") return true;
    return this.#started && (reason === "startup" || reason === "broadcast" || this.#isReady());
  }

  // Whether dispatching is possible at all right now, read off the one client
  // lookup rather than a flag a host could wire independently of the
  // dispatcher's per-ref readiness.
  #isReady(): boolean {
    return isClientReady(this.#getClient());
  }

  readonly #handleInterval = () => {
    if (this.#ticksUntilScan > 0) {
      this.#ticksUntilScan -= 1;
      return;
    }
    this.#scheduleReadyScan("interval");
  };

  // Activity is any signal that work or a reader may now exist: a broadcast,
  // a focus/online/visibility wake, a connection becoming ready, or a commit.
  // Resetting makes the next interval tick scan, so an idle cadence never
  // delays a newly-enqueued mutation's discovery.
  #noteActivity(): void {
    this.#activityEpoch += 1;
    this.#scanPeriodTicks = 1;
    this.#ticksUntilScan = 0;
  }

  // A scan that found nothing doubles the spacing up to MAX_IDLE_SCAN_TICKS;
  // one that found waiting work restores the base cadence. A reset that landed
  // while this scan ran owns the cadence instead.
  #noteIntervalScan(hasWaitingWork: boolean, epoch: number): void {
    if (epoch !== this.#activityEpoch) return;
    if (hasWaitingWork) {
      this.#scanPeriodTicks = 1;
      this.#ticksUntilScan = 0;
      return;
    }
    this.#scanPeriodTicks = Math.min(this.#scanPeriodTicks * 2, MAX_IDLE_SCAN_TICKS);
    this.#ticksUntilScan = this.#scanPeriodTicks - 1;
  }

  #scheduleReadyScan(reason: MutationDiscoveryReason): void {
    if (!this.#mayDiscover(reason) || this.#scheduledReadyScans.has(reason)) return;
    this.#scheduledReadyScans.add(reason);
    const epoch = this.#activityEpoch;
    this.#schedule(async () => {
      try {
        await this.#discoverAll(reason, epoch);
      } finally {
        this.#scheduledReadyScans.delete(reason);
      }
    });
  }

  #scheduleDiscovery(targetRefs: string[], reason: MutationDiscoveryReason): void {
    if (!this.#mayDiscover(reason)) return;
    this.#schedule(() => this.#discover(targetRefs, reason));
  }

  #schedule(discovery: () => Promise<unknown>): void {
    void this.#queueDiscovery(discovery).catch(() => {
      // Durable work remains in storage and the next lifecycle scan retries discovery.
    });
  }

  #queueDiscovery(discovery: () => Promise<unknown>): Promise<unknown> {
    const current = this.#pendingDiscovery.then(discovery);
    this.#pendingDiscovery = current.catch(() => {
      // A failed wake never reached the consumer to invalidate its idle keys.
      this.#discoveryFailed = true;
    });
    return current;
  }

  async #discoverAll(reason: MutationDiscoveryReason, epoch: number): Promise<void> {
    // Asked again here, at execution time: this call may have waited behind a
    // slower scan, and there is no point reading storage for an outbox that has
    // stopped or a connection that has dropped.
    if (!this.#mayDiscover(reason)) return;
    const scan = await this.#scanTargetRefs(reason);
    await this.#discover(scan.targetRefs, reason, this.#discoveryFailed ? undefined : scan.idleKeys);
    this.#discoveryFailed = false;
    // Only an interval scan owns the cadence; every other reason is an event.
    if (reason === "interval") this.#noteIntervalScan(scan.hasWaitingWork, epoch);
  }

  async #scanTargetRefs(reason: MutationDiscoveryReason): Promise<MutationTargetScan> {
    const scan = await this.#storage.scanTargetRefs?.(reason);
    if (scan !== undefined) return scan;
    // A host that cannot tell display-only rows apart keeps counting every
    // discovered ref as work.
    const targetRefs = await this.#storage.listTargetRefs();
    return { targetRefs, hasWaitingWork: targetRefs.length > 0 };
  }

  async #discover(
    targetRefs: string[],
    reason: MutationDiscoveryReason,
    idleKeys?: ReadonlyMap<string, string>,
  ): Promise<void> {
    // The one place onDiscover is called, so the one place the answer must hold:
    // the storage read above can itself take long enough for the outbox to stop.
    if (!this.#mayDiscover(reason)) return;
    // The consumer may still own failed reconciliation after its last durable record settled.
    await this.#onDiscover(targetRefs, reason, idleKeys);
  }
}

// Dispatching a durable mutation: one at a time per thread, and never a blind
// replay.
//
// A record is already committed to storage before this class sees it, so the
// question here is not "did the user ask for this" but "has the hub applied it
// yet, and if the answer is unknown, what may this client do next". The rules
// that answer it are the same on every host and are what this module carries:
// serialized dispatch per target ref (a second submission for the same thread
// waits rather than racing), a receipt reconciled into storage before the next
// attempt, a terminal refusal turned into a recovery record with the daemon's
// own reason, a transient backpressure refusal kept queued for a later event,
// and an outcome nobody can vouch for left blockedUnknown — never
// retried until an authoritative read has settled it.
//
// Everything host-shaped is a parameter: the storage is D26's
// MutationOutboxStorage port, and the surfaces that react to an outcome
// (toasts, a clear's response, a shared note's authority) are callbacks the
// app supplies. No clock, no timer, no DOM.
import type { AppwireClientLike } from "../../clientLike";
import { inputHasFileItems, inputHasImageItems } from "../../composerInput";
import {
  isMethodNotFound,
  mutationErrorData,
  refusedAsUnavailable,
  refusedBeforeRunning,
  refusedStopAsIdle,
  WireError,
} from "../../errors";
import { servedWithoutDaemon } from "../../historyServing";
import { isInProgressStatus } from "../../itemFailure";
import {
  RETRY_SAFE_MUTATION_METHODS as GENERATED_RETRY_SAFE_MUTATION_METHODS,
  type InputItem,
  type MethodName,
  type MutationReceipt,
  type NotesHumanSetResponse,
  type ThreadClearResponse,
  type ThreadReadResponse,
} from "../../types.gen";
import { PENDING_TURN_METHODS } from "./composerMethods";
import { isClientReady, type MutationOutboxStorage } from "./outbox";
import { neverLeftClient } from "./queuedMessages";
import { effectiveWireId, type MutationAttachmentRef, type MutationOutboxRecord, type MutationRecord } from "./records";

// A hydrator's failure, classified by whether the same record can ever be
// hydrated. The dispatcher must not mark a permanent failure as an attempt:
// nothing was sent, and no later retry of the same record can succeed.
export type HydrationErrorKind = "permanent" | "transient";

export class HydrationError extends Error {
  readonly kind: HydrationErrorKind;

  constructor(kind: HydrationErrorKind, message: string) {
    super(message);
    this.name = "HydrationError";
    this.kind = kind;
  }
}

// The daemon caps one status request at 64 ids; a larger reconnect splits into
// several asks rather than being refused whole.
const MUTATION_STATUS_BATCH_SIZE = 64;

// The wire id this row dispatches under: the payload's clientMutationId when
// it carries one, the record's own otherwise. They are the same id for every
// row an enqueue minted; a row MINTED from a blockedUnknown predecessor
// deliberately keeps the predecessor's id inside its payload - the daemon
// journals client mutations by id and renders a re-submission from that
// record with disposition "replayed" (a replayed disposition carries the same
// ids the first execution did) - so a receipt or refusal names the wire id,
// and the dispatch loop must judge and settle the row by it, while every
// storage settle stays keyed on the row's own (fresh) id.
function wireMutationId(record: MutationRecord): string {
  return effectiveWireId(record);
}

// One status call names one session's journal, so a batch of records splits by
// the threadId each row was enqueued against. Rows written before the field
// existed keep the ref-only ask, in their own group. Groups stay in first-seen
// order so a settled run reads its journals in submission order.
function groupByThreadId(
  records: readonly MutationRecord[],
): readonly { threadId: string | undefined; records: readonly MutationRecord[] }[] {
  const groups = new Map<string | undefined, MutationRecord[]>();
  for (const record of records) {
    const threadId = record.threadId?.trim() || undefined;
    const group = groups.get(threadId);
    if (group) group.push(record);
    else groups.set(threadId, [record]);
  }
  return [...groups].map(([threadId, groupRecords]) => ({ threadId, records: groupRecords }));
}

// Whether a record is a Stop that went out and got no answer. One that carries
// another record's wire id repeats a request that went out.
export function isUnansweredStop<A extends MutationAttachmentRef>(record: MutationOutboxRecord<A>): boolean {
  return (
    record.method === "turn/interrupt" &&
    record.state !== "canceled" &&
    (record.attempted !== false || effectiveWireId(record) !== record.clientMutationId)
  );
}

// The Stops with no answer among one target's records that hold a record
// behind them that is still to be done. One behind them that went out before is
// there because the person released it after the Stop.
export function unansweredStopsHoldingUnsent<A extends MutationAttachmentRef>(
  records: readonly MutationOutboxRecord<A>[],
): MutationOutboxRecord<A>[] {
  const lastWaiting = Math.max(
    ...records
      .filter(
        (record) =>
          record.method !== "turn/interrupt" && (record.state === "submitting" || record.state === "blockedUnknown"),
      )
      .map((record) => record.intentSequence),
  );
  return records.filter((record) => isUnansweredStop(record) && record.intentSequence < lastWaiting);
}

// Whether a live read shows that a turn is over. A daemon that has just
// started runs nothing yet, but its read names the turn it is about to run
// again: unfinished in the history, or by its pending input.
function showsTurnEnded(response: ThreadReadResponse, turnId: string): boolean {
  const { activeTurnId, pendingMutations } = response.thread.evener;
  if (activeTurnId) return activeTurnId !== turnId;
  if (pendingMutations?.some((pending) => pending.turnId === turnId)) return false;
  const turns = [...(response.thread.turns ?? []), ...(response.changes?.turns ?? [])];
  const recorded = turns.find((turn) => turn.id === turnId);
  // A read that carries changes alone leaves out a turn that has none.
  return recorded === undefined ? response.deltaOnly !== true : !isInProgressStatus(recorded.status);
}

// The dispatcher always supplies a target ref, so its lookup requires one.
// That is deliberately narrower than the outbox's ref-less MutationClientLookup
// (which asks for the runtime's current client): keeping the parameter required
// preserves assignability for a consumer that already implements
// `(targetRef: string) => ...`.
//
// `method` names the record the dispatcher is about to send for `targetRef`, so
// a host can fence a queued verb the daemon would refuse while admitting the
// others (the hub's recovery admission carves only turn/start out of the
// resume-only fence). Optional, so a lookup that answers for the ref alone
// (`(targetRef: string) => ...`) stays assignable and keeps its previous
// answer.
export type MutationDispatchClientLookup = (targetRef: string, method?: string) => AppwireClientLike | null | undefined;

// Why a storage change notification fired. The transient refusal's rollback
// reverted only attempt evidence - fields no queue projection carries - so
// the projected queue is unchanged (`projectedShapeUnchanged`); a fence-held
// rollback canceled the row, which every projection renders, and a row
// settled out from under the attempt is gone from view (both changed). A
// host whose projection refresh would read an identical queue can skip it;
// native's consumer re-reads regardless, keeping the round-6 contract that
// the transient branch publishes like every other outcome.
export interface MutationStorageChangeCause {
  kind: "transientRefusal";
  projectedShapeUnchanged: boolean;
}

export interface MutationDispatcherOptions<A extends MutationAttachmentRef = MutationAttachmentRef> {
  getClient: MutationDispatchClientLookup;
  // Reconnect replay asks the daemon about an accepted copy, not about
  // dispatching outbox work. It keeps the connection and recovery fences but
  // does not require the ref's dispatch arm, which a multi-ref reconnect can
  // clear while another ref is still hydrating.
  getReplayClient?: MutationDispatchClientLookup;
  onStorageChange?: (targetRefs: string[], cause?: MutationStorageChangeCause) => void;
  onBlockedMutation?: (targetRef: string, client: AppwireClientLike) => void;
  // Fired when the hub refused an attempt in band as transient
  // backpressure (notAccepted plus an automatic retry disposition) — the
  // record stays queued and this callback owns surfacing the busy state and
  // pacing the next attempt. The error is the hub's own refusal, so a host
  // can show its message; the dispatcher itself stops the loop rather than
  // spinning on the refusal.
  onTransientRefusal?: (record: MutationOutboxRecord<A>, error: WireError) => void;
  // Fired when the hub refused a record for good and no attempt of it can
  // have landed or still go out. A refusal that leaves either open is silent.
  onRefused?: (record: MutationOutboxRecord<A>) => void;
  // May be async: the clear's model publication owns the response's side
  // effects (including any best-effort cleanup the host awaits before
  // publishing), and the attempt does not settle the clear's own record
  // until that has happened. The record names the instance the clear closed: a
  // replayed response describes the replacement as it first stood, and the
  // host may already hold something newer.
  onClearResponse?: (
    targetRef: string,
    response: ThreadClearResponse,
    record: MutationOutboxRecord<A>,
  ) => void | Promise<void>;
  // Capture response authority immediately before each transport attempt,
  // after any reconnect hydration, rather than once at durable enqueue.
  prepareHumanNoteResponse?: (record: MutationOutboxRecord<A>) => (response: NotesHumanSetResponse) => void;
  onHumanNoteReconciled?: (record: MutationRecord<A>) => void;
  // Fired when a receipt proves the record's delivery, before any of the
  // settlement's writes, so a host knows it even when storage refuses them.
  onDelivered?: (record: MutationOutboxRecord<A>) => void;
  // Turns a dehydrated record into the payload a dispatch or replay would
  // send. Runs before any attempt evidence is written, so a record whose bytes
  // cannot be hydrated is judged on its own merits instead of looking like a
  // send that might have reached the daemon.
  hydratePayload?: (record: MutationRecord<A>) => Promise<Record<string, unknown>>;
}

export class MutationDispatcher<A extends MutationAttachmentRef = MutationAttachmentRef> {
  readonly #storage: MutationOutboxStorage<A>;
  readonly #getClient: MutationDispatcherOptions<A>["getClient"];
  readonly #getReplayClient: MutationDispatchClientLookup;
  readonly #onStorageChange: NonNullable<MutationDispatcherOptions<A>["onStorageChange"]>;
  readonly #onBlockedMutation: NonNullable<MutationDispatcherOptions<A>["onBlockedMutation"]>;
  readonly #onTransientRefusal: NonNullable<MutationDispatcherOptions<A>["onTransientRefusal"]>;
  readonly #onRefused: NonNullable<MutationDispatcherOptions<A>["onRefused"]>;
  readonly #onClearResponse: NonNullable<MutationDispatcherOptions<A>["onClearResponse"]>;
  readonly #prepareHumanNoteResponse: NonNullable<MutationDispatcherOptions<A>["prepareHumanNoteResponse"]>;
  readonly #onHumanNoteReconciled: NonNullable<MutationDispatcherOptions<A>["onHumanNoteReconciled"]>;
  readonly #onDelivered: NonNullable<MutationDispatcherOptions<A>["onDelivered"]>;
  readonly #hydratePayload: MutationDispatcherOptions<A>["hydratePayload"];
  readonly #dispatching = new Map<string, Promise<void>>();
  readonly #requestedRuns = new Map<string, number>();
  readonly #acceptedCopyReplays = new Map<string, Promise<void>>();
  readonly #acceptedCopyReplayAuthority = new Map<string, ReadonlySet<string>>();
  readonly #acceptedCopyReplayStatusOnly = new Map<string, boolean>();
  // The records whose request is out and may still be answered.
  readonly #attempting = new Set<string>();
  // The turn that ran when the person last pressed each waiting Stop, where the
  // client knew it, by the id the daemon knows the Stop under: every copy of it
  // carries that one. No record holds the turn, so it is unknown to any other
  // page and after a restart.
  readonly #stoppedTurns = new Map<string, string>();
  // The Stops that the person pressed again and that have not gone out since,
  // by the same id.
  readonly #pressedAgain = new Set<string>();

  constructor(storage: MutationOutboxStorage<A>, options: MutationDispatcherOptions<A>) {
    this.#storage = storage;
    this.#getClient = options.getClient;
    this.#getReplayClient = options.getReplayClient ?? options.getClient;
    this.#onStorageChange = options.onStorageChange ?? (() => undefined);
    this.#onBlockedMutation = options.onBlockedMutation ?? (() => undefined);
    this.#onTransientRefusal = options.onTransientRefusal ?? (() => undefined);
    this.#onRefused = options.onRefused ?? (() => undefined);
    this.#onClearResponse = options.onClearResponse ?? (() => undefined);
    this.#prepareHumanNoteResponse = options.prepareHumanNoteResponse ?? (() => () => undefined);
    this.#onHumanNoteReconciled = options.onHumanNoteReconciled ?? (() => undefined);
    this.#onDelivered = options.onDelivered ?? (() => undefined);
    this.#hydratePayload = options.hydratePayload;
  }

  // Remembers which turn a Stop was pressed against.
  noteStoppedTurn(stop: MutationOutboxRecord<A>, turnId: string | undefined): void {
    if (turnId) this.#stoppedTurns.set(wireMutationId(stop), turnId);
    else this.#stoppedTurns.delete(wireMutationId(stop));
  }

  // The person's Retry of a Stop is a new press: the Stop goes out at the next
  // live read, whatever runs then, and is meant for `turnId` from there on.
  noteStopPressedAgain(stop: MutationOutboxRecord<A>, turnId: string | undefined): void {
    this.noteStoppedTurn(stop, turnId);
    this.#pressedAgain.add(wireMutationId(stop));
  }

  #forgetStop(wireId: string): void {
    this.#stoppedTurns.delete(wireId);
    this.#pressedAgain.delete(wireId);
  }

  async dispatchTargets(targetRefs: Iterable<string>): Promise<void> {
    await Promise.all([...new Set(targetRefs)].map((targetRef) => this.#dispatchTarget(targetRef)));
  }

  // Reopen unresolved records beside receipt reconciliation. A live snapshot
  // may omit accepted work, so dispatch preserves each original mutation ID
  // and payload for journal replay and instance-fence validation.
  async restoreProvenAbsent(targetRef: string, authoritativeIds: ReadonlySet<string>): Promise<MutationOutboxRecord[]> {
    const restored = await this.#storage.restoreProvenAbsent(targetRef, authoritativeIds);
    if (restored.length > 0) this.#onStorageChange([targetRef]);
    return restored;
  }

  // Resolves to the records it settled.
  async reconcileIdentities(
    clientMutationIds: Iterable<string>,
    options?: {
      retainDisplayCopy?: boolean;
      queueEntryIdsById?: ReadonlyMap<string, readonly string[]>;
    },
  ): Promise<MutationRecord<A>[]> {
    const settled: MutationRecord<A>[] = [];
    await Promise.all(
      [...new Set(clientMutationIds)].map(async (clientMutationId) => {
        // The id an authoritative feed names may be a WIRE identity whose
        // own durable row is already gone - a requeue's retention bound
        // retires the original keys, and the surviving generations carry
        // the id only inside their payloads. The settlement itself resolves
        // the id to the record it reconciles (the row the id names, else a
        // wire carrier), so the note acknowledgement reads its answer from
        // the one home of wire-family resolution and fires only for a
        // settlement that actually proved the composition applied.
        const settlementOptions = options?.queueEntryIdsById
          ? {
              retainDisplayCopy: options.retainDisplayCopy,
              queueEntryIds: options.queueEntryIdsById.get(clientMutationId),
            }
          : options;
        const record = await this.#storage.settleApplied(clientMutationId, settlementOptions);
        this.#forgetStop(record ? wireMutationId(record) : clientMutationId);
        if (record?.method === "notes/human/set") this.#onHumanNoteReconciled(record);
        if (record) settled.push(record);
      }),
    );
    if (settled.length > 0) this.#onStorageChange([...new Set(settled.map((record) => record.targetRef))]);
    return settled;
  }

  // Settles the Stops with no answer that must not go out again. Their request
  // names no turn, so one whose turn is over, or unknown to this client, could
  // end a later turn. Where the read establishes that no daemon runs the
  // session, so do the Stops that hold a record: they would hold it until a
  // daemon answers, and only the record can start one. Any other Stop stays:
  // its turn runs, or runs again when the session next starts. One that the
  // person pressed again is for what runs now, so a live read lets it go out
  // and a session without a daemon has nothing for it. `live` says that a daemon
  // answered with its complete state; a read that is neither settles nothing.
  async settleUnansweredStops(
    response: ThreadReadResponse,
    live: boolean,
    listRecords: () => Promise<readonly MutationOutboxRecord<A>[]>,
  ): Promise<void> {
    if (!live && !servedWithoutDaemon(response)) return;
    const records = await listRecords();
    const settled = records.filter((record) => {
      // One whose request is still out waits for that answer.
      if (!isUnansweredStop(record) || this.#attempting.has(record.clientMutationId)) return false;
      const wireId = wireMutationId(record);
      if (!live) this.#pressedAgain.delete(wireId);
      if (this.#pressedAgain.has(wireId)) return false;
      const turnId = this.#stoppedTurns.get(wireId);
      // A copy that has not gone out may be another page's press.
      if (turnId === undefined) return record.attempted !== false;
      return live && showsTurnEnded(response, turnId);
    });
    if (!live) settled.push(...unansweredStopsHoldingUnsent(records));
    await this.reconcileIdentities(settled.map((record) => record.clientMutationId));
  }

  // A retained accepted copy is display-only after its outbox row settled. A
  // snapshot that names neither the copy nor its transcript item can mean
  // "delivered beyond this page" or "cancelled by another client while this
  // one was offline". Replaying the original mutation asks the daemon's
  // journal which one it is; only a terminal projection retires the copy.
  async reconcileAcceptedCopies(
    targetRef: string,
    authoritativeIds: ReadonlySet<string>,
    options?: { statusOnly?: boolean },
  ): Promise<void> {
    // Two boundaries (a tracked publication and a repository read) can ask for
    // the same ref in the same step. Each replay is a journal round trip, so
    // join the one already running instead of asking twice. A later caller
    // whose snapshot proved more records authoritative still needs its pass,
    // so record the wider set and let the running loop take it next.
    const statusOnly = options?.statusOnly === true;
    const running = this.#acceptedCopyReplays.get(targetRef);
    if (running) {
      this.#acceptedCopyReplayAuthority.set(targetRef, authoritativeIds);
      // A joining pass that may replay payloads widens the running one.
      this.#acceptedCopyReplayStatusOnly.set(
        targetRef,
        (this.#acceptedCopyReplayStatusOnly.get(targetRef) ?? true) && statusOnly,
      );
      return running;
    }
    this.#acceptedCopyReplayStatusOnly.set(targetRef, statusOnly);
    const replay = this.#reconcileAcceptedCopiesLoop(targetRef, authoritativeIds);
    this.#acceptedCopyReplays.set(targetRef, replay);
    try {
      await replay;
    } finally {
      this.#acceptedCopyReplays.delete(targetRef);
      this.#acceptedCopyReplayAuthority.delete(targetRef);
      this.#acceptedCopyReplayStatusOnly.delete(targetRef);
    }
  }

  // An accepted copy enqueued against a session instance an authoritative
  // read proves replaced: the replacement's fence rejects any replay of the
  // old payload before the journal is asked, so the copy retires here instead.
  async retireReplacedInstanceAcceptedCopies(targetRef: string, currentInstance: string): Promise<void> {
    const accepted = await this.#storage.listOptimistic(targetRef).catch(() => undefined);
    if (!accepted) return;
    const obsolete = accepted
      .filter((record) => PENDING_TURN_METHODS.includes(record.method))
      .filter((record) => {
        const enqueuedInstance = record.instanceId ?? record.threadId;
        return enqueuedInstance !== undefined && enqueuedInstance !== currentInstance;
      })
      .map((record) => record.clientMutationId);
    if (obsolete.length === 0) return;
    await this.reconcileIdentities(obsolete);
  }

  async #reconcileAcceptedCopiesLoop(targetRef: string, first: ReadonlySet<string>): Promise<void> {
    let ids = first;
    for (;;) {
      const failed = await this.#reconcileAcceptedCopiesNow(
        targetRef,
        ids,
        this.#acceptedCopyReplayStatusOnly.get(targetRef) === true,
      );
      // A pass whose journal ask failed resolved nothing for the copy it
      // tried: report the failure to the caller (the store's replay memo)
      // rather than resolving as though the replay had settled.
      if (failed) throw new Error("accepted-copy replay failed");
      const next = this.#acceptedCopyReplayAuthority.get(targetRef);
      this.#acceptedCopyReplayAuthority.delete(targetRef);
      // Every caller passes a freshly built set, so identity never proves
      // equality. A pass that changes nothing has nothing left to replay - but
      // a SHRINKING set changes the answer too: an id it drops becomes
      // eligible for the replay the previous pass skipped it in.
      if (!next) return;
      const sameSize = next.size === ids.size;
      const changed = !sameSize || [...next].some((id) => !ids.has(id));
      if (!changed) return;
      ids = next;
    }
  }

  async #reconcileAcceptedCopiesNow(
    targetRef: string,
    authoritativeIds: ReadonlySet<string>,
    statusOnly: boolean,
  ): Promise<boolean> {
    const accepted = await this.#storage.listOptimistic(targetRef).catch(() => "unavailable" as const);
    if (accepted === "unavailable") {
      // A storage read that failed proves nothing either way: report it as a
      // failed pass so the caller clears its replay memo and a later read
      // with the same identities asks the journal again once storage returns.
      return true;
    }
    if (!accepted) return false;
    const candidates = accepted.filter(
      (record) => !authoritativeIds.has(record.clientMutationId) && PENDING_TURN_METHODS.includes(record.method),
    );
    if (candidates.length === 0) return false;
    // Group by the client that will answer, so one connection's status call
    // carries every copy it can settle.
    const groups = new Map<AppwireClientLike, MutationRecord<A>[]>();
    let failed = false;
    for (const record of candidates) {
      const client = this.#getReplayClient(targetRef, record.method);
      if (!client || !isClientReady(client)) {
        // A copy nobody was asked about is as unresolved as a failed ask.
        failed = true;
        continue;
      }
      const group = groups.get(client) ?? [];
      group.push(record);
      groups.set(client, group);
    }
    await Promise.all(
      [...groups].map(async ([client, records]) => {
        if (client.initializeResult?.features?.mutationStatusV1 === true) {
          const outcome = await this.#settleAcceptedCopiesFromStatus(client, targetRef, records);
          if (outcome.kind === "settled") return;
          if (outcome.kind === "failed") {
            // No terminal evidence: keep the display copies for the next read.
            failed = true;
            return;
          }
          // An older hub never learned the status verb: replay what the status
          // call did not already settle.
          if (outcome.remaining.length === 0) return;
          records = outcome.remaining;
        }
        // A saved session published no live mutation authority, so a payload
        // replay is unproven there: keep the copy until a live read or a status
        // receipt settles it. A hub without the status verb answered nothing.
        if (statusOnly) {
          failed = true;
          return;
        }
        // A legacy hub's journal replay is the only settlement. Skip records
        // carrying a file: no older daemon accepted `type: "file"`, so a
        // replay could never settle one and might refuse the request instead.
        if (await this.#replayAcceptedCopies(client, records)) failed = true;
      }),
    );
    return failed;
  }

  // Asks a status-capable hub by id. No payload bytes travel, so a record
  // whose attachments this client can no longer hydrate can still settle.
  async #settleAcceptedCopiesFromStatus(
    client: AppwireClientLike,
    targetRef: string,
    records: readonly MutationRecord<A>[],
  ): Promise<{ kind: "settled" } | { kind: "failed" } | { kind: "methodNotFound"; remaining: MutationRecord<A>[] }> {
    const request = client.request as unknown as (
      requestMethod: MethodName,
      params: Record<string, unknown>,
    ) => Promise<unknown>;
    let failed = false;
    for (let offset = 0; offset < records.length; offset += MUTATION_STATUS_BATCH_SIZE) {
      const batch = records.slice(offset, offset + MUTATION_STATUS_BATCH_SIZE);
      // One call names one session. Clear keeps the client's ref while the
      // replacement session gets a new ID, so a call carrying only the ref
      // reads the pre-Clear session's journal; the record's own threadId is
      // the session that holds its receipt. A batch spanning both (an
      // unsettled pre-Clear row beside a replacement row) splits into one call
      // per session rather than settling either from the other's journal.
      for (const group of groupByThreadId(batch)) {
        try {
          const statusParams: Record<string, unknown> = {
            ref: targetRef,
            clientMutationIds: group.records.map((record) => wireMutationId(record)),
          };
          if (group.threadId !== undefined) statusParams.threadId = group.threadId;
          const result = await request.call(client, "evener/mutation/status", statusParams);
          const receipts = mutationStatusReceipts(result);
          const settled = group.records
            .filter((record) => {
              const receipt = receipts.get(wireMutationId(record));
              return (
                receipt !== undefined &&
                (receipt.projectionState === "removed" || receipt.projectionState === "reflected")
              );
            })
            .map((record) => record.clientMutationId);
          if (settled.length > 0) await this.reconcileIdentities(settled);
        } catch (error) {
          // A chunk that failed before this one already told the caller to retry,
          // so the missing method must not hide that failure.
          if (isMethodNotFound(error)) {
            return failed ? { kind: "failed" } : { kind: "methodNotFound", remaining: records.slice(offset) };
          }
          failed = true;
        }
      }
    }
    return failed ? { kind: "failed" } : { kind: "settled" };
  }

  async #replayAcceptedCopies(client: AppwireClientLike, records: readonly MutationRecord<A>[]): Promise<boolean> {
    const request = client.request as unknown as (
      requestMethod: MethodName,
      params: Record<string, unknown>,
    ) => Promise<unknown>;
    let failed = false;
    await Promise.all(
      records.map(async (record) => {
        const input = mutationInput(record);
        if (inputHasFileItems(input)) return;
        try {
          const method = mutationMethod(record.method);
          const payload =
            this.#hydratePayload && inputHasImageItems(input) ? await this.#hydratePayload(record) : record.payload;
          const result = await request.call(client, method, payload);
          const receipt = mutationReceipt(result);
          if (!receipt || receipt.clientMutationId !== wireMutationId(record)) return;
          if (receipt.projectionState !== "removed" && receipt.projectionState !== "reflected") return;
          await this.reconcileIdentities([record.clientMutationId]);
        } catch {
          // No terminal evidence: keep the display copy for the next read.
          failed = true;
        }
      }),
    );
    return failed;
  }

  #dispatchTarget(targetRef: string): Promise<void> {
    this.#requestedRuns.set(targetRef, (this.#requestedRuns.get(targetRef) ?? 0) + 1);
    const existing = this.#dispatching.get(targetRef);
    if (existing) return existing;

    const dispatch = this.#runTarget(targetRef);
    this.#dispatching.set(targetRef, dispatch);
    return dispatch;
  }

  async #runTarget(targetRef: string): Promise<void> {
    try {
      let observedRun = 0;
      do {
        observedRun = this.#requestedRuns.get(targetRef) ?? 0;
        const canRerun = await this.#drainTarget(targetRef);
        // A transport outcome owns its stop, even if discovery requested work
        // during the attempt. Readiness/empty exits may honor a newer wake.
        if (!canRerun) return;
      } while (observedRun !== (this.#requestedRuns.get(targetRef) ?? 0));
    } finally {
      // Retire in the same continuation as the final requested-run check.
      // A separate promise.finally leaves a completed run registered long
      // enough for a readiness wake to join it and disappear.
      this.#dispatching.delete(targetRef);
      this.#requestedRuns.delete(targetRef);
    }
  }

  // True permits another pass ONLY for a newer dispatch request. A closed
  // readiness gate is not a failed attempt, and must not swallow its release.
  // False preserves pacing/readback after transient or uncertain outcomes.
  async #drainTarget(targetRef: string): Promise<boolean> {
    for (;;) {
      const client = this.#getClient(targetRef);
      if (!isClientReady(client)) return true;
      const loaded = await this.#storage.nextDispatchable(targetRef);
      if (!loaded) return true;

      // Another tab may have settled or reclassified the record after this
      // tab's list read. Sending is allowed only after an extant-state recheck.
      const current = await this.#storage.getOutbox(loaded.clientMutationId);
      if (current?.state !== "submitting") continue;
      // The method-aware recheck: the top-of-loop lookup answered for the ref
      // alone (it runs before nextDispatchable picks a record), so a host that
      // fences one queued verb must still be able to park THIS record here.
      if (this.#getClient(targetRef, current.method) !== client) return true;

      // Hydration precedes attempt evidence. A record whose bytes cannot be
      // loaded was never sent, and a permanent failure can never become a send
      // later, so it moves to recovery with the wire uncertainty computed from
      // what this client actually knows about earlier attempts.
      let payload: Record<string, unknown> | undefined;
      if (this.#hydratePayload) {
        try {
          payload = await this.#hydratePayload(current);
        } catch (error) {
          if (!(error instanceof HydrationError) || error.kind === "transient") {
            // Transient (or unrecognized): leave the row untouched, mark no
            // attempt, and let a later ready/discovery event try again.
            return false;
          }
          const wireDeliveryUncertain = !neverLeftClient(current);
          const message = error.message.trim();
          await this.#storage.transferToRecovery(
            current.clientMutationId,
            "rejected",
            message === "" ? undefined : message,
            { wireDeliveryUncertain },
          );
          this.#onStorageChange([targetRef]);
          // The record is terminal for this client; the FIFO moves on rather
          // than deadlocking on a row that can never dispatch.
          continue;
        }
      }

      if (!(await this.#storage.markAttempted(current.clientMutationId))) continue;
      // Keep the committed attempt evidence if this client was retired: another
      // tab may have dispatched the same record, so absence of this send is not
      // proof of non-delivery. Live recovery retries the original payload.
      if (this.#getClient(targetRef, current.method) !== client) return true;
      this.#attempting.add(current.clientMutationId);
      this.#pressedAgain.delete(wireMutationId(current));
      try {
        if ((await this.#attempt(client, current, payload)) === "stop") return false;
      } finally {
        this.#attempting.delete(current.clientMutationId);
      }
      this.#forgetStop(wireMutationId(current));
    }
  }

  // Moves a refused record to recovery and reports it once nothing of it is
  // left open: the daemon journaled the rejection, or the refused attempt is
  // the only one its wire id ever had and no other row carries it on.
  async #recoverRefused(
    record: MutationOutboxRecord<A>,
    reason: string | undefined,
    wireDeliveryUncertain: boolean,
  ): Promise<void> {
    const recovery = await this.#storage.transferToRecovery(record.clientMutationId, "rejected", reason, {
      wireDeliveryUncertain,
    });
    this.#onStorageChange([record.targetRef]);
    if (!recovery) return;
    const onlyAttempt =
      recovery.clientMutationId === record.clientMutationId &&
      recovery.state !== "superseded" &&
      recovery.unresolvedAttempts === 1 &&
      neverLeftClient(record);
    if (!wireDeliveryUncertain || onlyAttempt) this.#onRefused(record);
  }

  async #attempt(
    client: AppwireClientLike,
    record: MutationOutboxRecord<A>,
    payload: Record<string, unknown> | undefined,
  ): Promise<"advance" | "stop"> {
    try {
      const method = mutationMethod(record.method);
      const request = client.request as unknown as (
        requestMethod: MethodName,
        params: Record<string, unknown>,
      ) => Promise<unknown>;
      const applyHumanNoteResponse = method === "notes/human/set" ? this.#prepareHumanNoteResponse(record) : undefined;
      const result = await request.call(client, method, payload ?? record.payload);
      const receipt = mutationReceipt(result);
      if (
        !receipt ||
        receipt.clientMutationId !== wireMutationId(record) ||
        (receipt.disposition !== "applied" && receipt.disposition !== "replayed")
      ) {
        return "stop";
      }
      if (method === "thread/clear") {
        const response = clearResponse(result, record.targetRef);
        if (!response) return "stop";
        await this.#onClearResponse(record.targetRef, response, record);
      }
      if (method === "notes/human/set") {
        if (!result || typeof result !== "object" || !("note" in result) || typeof result.note !== "string")
          return "stop";
        applyHumanNoteResponse?.({ note: result.note, receipt });
      }
      this.#onDelivered(record);
      // A drain's own receipt names the queue intents it consumed (durable
      // across a replay, unlike a live push): settle them the same way any
      // other authoritative feed does, through reconcileIdentities -- BEFORE
      // the drain's own record settles. A failure here (a transient
      // IndexedDB error, say) then throws out of this whole attempt with the
      // drain record still "submitting": the next dispatch resends it, the
      // server replays it, and the replay's own receipt carries the same
      // consumed ids again. Settling the drain first would durably remove
      // the one record whose receipt names them, with no path left to retry.
      // Scoped to the transitions that consume a queue entry: the field means
      // "consumed by THIS transition," never "consumed by whatever this receipt
      // happens to be for" -- a well-formed array riding a different mutation's
      // receipt must settle nothing.
      if (method === "turn/drainAsSteer" || method === "turn/cancelQueued" || method === "turn/promoteQueuedAsSteer") {
        const consumed = validConsumedClientMutationIds(receipt.consumedClientMutationIds);
        if (consumed.length > 0) await this.reconcileIdentities(consumed);
      }
      await this.#storage.settleReceipt(record.clientMutationId, receipt.projectionState, receipt.queueEntryIds);
      this.#onStorageChange([record.targetRef]);
      return "advance";
    } catch (error) {
      const data = mutationErrorData(error);
      if (data?.clientMutationId !== wireMutationId(record)) {
        // A rejection that names a DIFFERENT mutation is not this record's to
        // judge. One that names none can still be terminal: the appwire
        // client correlates this rejection to THIS request, and an
        // invalid-params / invalid-request code means the server refused the
        // payload's shape without executing it (the hub validates before
        // forwarding, appwire.InvalidParams, which names no clientMutationId)
        // — an identical retry can never succeed. Retaining "submitting"
        // here turned one malformed intent at the FIFO head into a
        // permanently parked thread. Recovery preserves the text
        // and surfaces the failure; the FIFO advances. A Clear that the hub
        // finds unavailable is terminal in the same way: what keeps it out,
        // such as a question to the person, can need the work queued behind it.
        if (
          data?.clientMutationId === undefined &&
          (refusedBeforeRunning(error) || (record.method === "thread/clear" && refusedAsUnavailable(error)))
        ) {
          // The refusal never reached the daemon - the hub refused the
          // request's shape before any execution, so the daemon journaled
          // nothing for the wire and an outstanding attempt of the same wire
          // can still apply. The recovery carries the uncertainty so its
          // resend inherits the wire identity and the journal replays.
          await this.#recoverRefused(record, rejectionReason(error, data), true);
          return "advance";
        }
        return "stop";
      }
      if (data?.mutationOutcome === "notAccepted" && data.retryDisposition === "automatic") {
        // The hub refused the attempt in band without queueing it —
        // this attempt never reached the queue, so it stays rolled back in
        // the FIFO while any earlier or concurrent unresolved attempt's
        // evidence survives. The busy surface and the pacing arm only when
        // the row comes back to its never-attempted dispatchable shape (so
        // a reconnect reconcile's onlyAttempted-guarded park skips it and
        // the ordinary flush rediscovers it): a refusal that leaves
        // residual evidence — or finds the row already parked or settled
        // elsewhere — hands the row to its ordinary uncertain treatment
        // instead. This loop stops rather than spinning on the refusal.
        // mutationErrorData answers only WireErrors, so the data this branch
        // matched on proves the error's shape.
        // The row's pre-rollback state tells the true shapes apart: the
        // rollback's `true` covers both a clean submitting rollback (the
        // projected queue unchanged) and a blockedUnknown reopen (the
        // reconcile parked the row while its request was pending, and the
        // refusal's proof of non-delivery moves it back where every
        // projection renders it). A concurrent park in the read-to-rollback
        // window misclassifies once, and the next notification or
        // discovery refresh self-heals - the same bounded cross-tab
        // interleaving the attempt counts already tolerate.
        const beforeRollback = await this.#storage.getOutbox(record.clientMutationId);
        const rolledBackClean = await this.#storage.unmarkAttempted(record.clientMutationId);
        if (rolledBackClean) {
          this.#onTransientRefusal(record, error as WireError);
        }
        // The false outcomes split: a fence-held rollback canceled the row
        // (every projection renders the state change) while residual
        // evidence or a concurrent settlement left no projected change at
        // all. One read classifies - the refusal is a saturation-time
        // event, so the read costs nothing on the healthy path. The
        // rollback can still move the row where projections see it, and
        // hosts whose projections refresh through storage notifications
        // have no other observer for those transitions.
        let projectedShapeUnchanged = rolledBackClean && beforeRollback?.state === "submitting";
        if (!rolledBackClean) {
          const row = await this.#storage.getOutbox(record.clientMutationId);
          projectedShapeUnchanged = row !== undefined && row.state !== "canceled";
        }
        this.#onStorageChange([record.targetRef], { kind: "transientRefusal", projectedShapeUnchanged });
        return "stop";
      }
      if (record.method === "turn/interrupt" && refusedStopAsIdle(error)) {
        await this.#storage.settleApplied(record.clientMutationId);
        this.#onStorageChange([record.targetRef]);
        return "advance";
      }
      if (data?.mutationOutcome === "notAccepted") {
        // Round-14 polarity: only the daemon's OWN journaled rejections -
        // positively stamped with the journaledRejection cause at the
        // rejectClientMutation choke point, so both the in-band response and
        // a journal replay carry it - are certain for the wire. Every other
        // named notAccepted is delivery-uncertain by DEFAULT: the producer
        // set of pre-journal refusals grows with main (server admission, a
        // daemon-down entry error on any verb), nothing was recorded for the
        // wire, an outstanding attempt of the same wire can still apply, and
        // a fresh-id resend would double-deliver (round-6 H). Forgetting to
        // stamp is harmless now: unmarked means uncertain, inherit, replay.
        await this.#recoverRefused(record, rejectionReason(error, data), data?.cause !== "journaledRejection");
        return "advance";
      }
      if (data?.mutationOutcome === "targetDeleted") {
        await this.#storage.transferToRecovery(record.clientMutationId, "orphaned");
        this.#onStorageChange([record.targetRef]);
        return "advance";
      }
      if (
        data?.mutationOutcome === "unknown" &&
        (data.cause === "persistenceUnavailable" || data.retryDisposition === "blocked")
      ) {
        try {
          await this.#storage.markUnknown(record.clientMutationId, "blockedUnknown");
          this.#onStorageChange([record.targetRef]);
        } finally {
          this.#onBlockedMutation(record.targetRef, client);
        }
      }
      // Request timeouts, transport failures, and automatically retryable
      // unknown outcomes retain submitting. A later ready/discovery event
      // starts the next attempt; this loop never spins on an ambiguous result.
      return "stop";
    }
  }
}

// The retry-safe methods the dispatcher can settle. urls/remove is retry-safe
// on the wire, but its response carries no mutation receipt, so a queued
// record for it could never settle; its callers resend it directly.
export const RETRY_SAFE_MUTATION_METHODS: ReadonlySet<string> = new Set(
  GENERATED_RETRY_SAFE_MUTATION_METHODS.filter((method) => method !== "urls/remove"),
);

// rejectionReason extracts what to show a user whose control was refused.
// Preference order: the daemon's own structured explanation, then the wire
// error message, then nothing -- a row with no reason is still better than a
// row that claims a reason it does not have.
//
// This is the storage side of surfacing refusals. A refused Steer or Stop rendered as a
// bare recovery row is indistinguishable from a queued one, which is how five
// rejections in a mutation journal produced nothing on screen.
function rejectionReason(error: unknown, data: ReturnType<typeof mutationErrorData>): string | undefined {
  if (error instanceof WireError) {
    // The message is the daemon's own sentence -- "turn is not active". Prefer
    // it over evenerErrorInfo, which is a CATEGORY (appwire.ErrorInfo:
    // "sessionUnavailable", "conflict"); showing the category tells the user
    // the class of failure instead of the failure.
    const message = error.message.trim();
    if (message) return message;
    const category = error.evenerErrorInfo?.trim();
    if (category) return category;
  }
  return data?.mutationOutcome;
}

function mutationMethod(method: string): MethodName {
  if (!RETRY_SAFE_MUTATION_METHODS.has(method)) throw new Error(`Unknown mutation method: ${method}`);
  return method as MethodName;
}

// validConsumedClientMutationIds treats anything that is not an array of
// non-empty strings as though the field were absent, never guessing. A
// string is itself iterable character-by-character, so an unguarded spread
// of a malformed value would silently settle records named by coincidence
// rather than by the daemon.
export function validConsumedClientMutationIds(value: unknown): string[] {
  if (!Array.isArray(value)) return [];
  return value.every((id): id is string => typeof id === "string" && id.trim() !== "") ? value : [];
}

function mutationReceipt(result: unknown): MutationReceipt | undefined {
  if (!result || typeof result !== "object" || !("receipt" in result)) return undefined;
  return validMutationReceipt((result as { receipt?: unknown }).receipt);
}

// A status response carries receipt-shaped objects per id rather than one
// nested receipt. The same field checks apply, and an entry that fails them
// settles nothing rather than guessing.
function validMutationReceipt(value: unknown): MutationReceipt | undefined {
  if (!value || typeof value !== "object") return undefined;
  const receipt = value as unknown as Partial<MutationReceipt>;
  if (
    typeof receipt.clientMutationId !== "string" ||
    typeof receipt.disposition !== "string" ||
    typeof receipt.threadId !== "string" ||
    typeof receipt.projectionState !== "string"
  ) {
    return undefined;
  }
  return receipt as MutationReceipt;
}

function mutationStatusReceipts(result: unknown): Map<string, MutationReceipt> {
  const receipts = new Map<string, MutationReceipt>();
  if (!result || typeof result !== "object" || !("receipts" in result)) return receipts;
  const values = (result as { receipts?: unknown }).receipts;
  if (!Array.isArray(values)) return receipts;
  for (const value of values) {
    const receipt = validMutationReceipt(value);
    if (receipt) receipts.set(receipt.clientMutationId, receipt);
  }
  return receipts;
}

// The composition a record carries for display, then its wire payload. A legacy
// replay needs the input to decide whether the daemon can accept it, and no
// typed field names it: optimisticDisplay is the host's opaque projection.
function mutationInput(record: MutationRecord): readonly InputItem[] | undefined {
  const display = record.optimisticDisplay;
  if (display !== null && typeof display === "object" && "input" in display && Array.isArray(display.input)) {
    return display.input as InputItem[];
  }
  const input = record.payload.input;
  return Array.isArray(input) ? (input as InputItem[]) : undefined;
}

function clearResponse(result: unknown, targetRef: string): ThreadClearResponse | undefined {
  if (!result || typeof result !== "object") return undefined;
  const candidate = result as Partial<ThreadClearResponse>;
  if (candidate.ref !== targetRef || typeof candidate.ref !== "string") return undefined;
  if (!candidate.thread || typeof candidate.thread !== "object") return undefined;
  const thread = candidate.thread;
  if (typeof thread.id !== "string" || thread.id === "") return undefined;
  if (!thread.evener || typeof thread.evener !== "object") return undefined;
  if (thread.evener.ref !== targetRef) return undefined;
  return candidate as ThreadClearResponse;
}

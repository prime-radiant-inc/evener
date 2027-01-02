import type { ComposerMention, ImageMarkerRange, InputItem } from "@evener/appwire-client";
import type {
  MutationDiscoveryReason,
  MutationTargetScan,
  WebQueuedMessageStorage,
} from "@evener/appwire-client/state/mutation";
import { IDBConnection, requestResult, transactionCompletion, tryAbortTransaction } from "./idbConnection";
import type {
  MutationAttachment,
  MutationIntent,
  MutationOptimisticRecord,
  MutationOutboxRecord,
  MutationRecord,
  MutationRecoveryKind,
  MutationRecoveryRecord,
  MutationRetryCapture,
  MutationStopBarrier,
} from "./mutationOutbox";
import { markAttempted, markUnknown, restoreProvenAbsent, unmarkAttempted } from "./mutationOutboxIDBAttempts";
import {
  cancelUnattempted,
  discardCanceled,
  discardCanceledOfInstance,
  enqueueIntent,
  enqueueInterruptAndCancel,
  mintRetryFromRow,
  moveMessagesBehindClear,
  retargetOutbox,
} from "./mutationOutboxIDBEnqueue";
import {
  editQueuedMessage,
  removeQueuedMessage,
  retireDeliveredPromoteRecoveries,
  transferToRecovery,
} from "./mutationOutboxIDBQueuedEdit";
import {
  discardRecovery,
  preserveRecoveryComposition,
  resendRecoveryResult,
  updateRecoveryInput,
} from "./mutationOutboxIDBRecovery";
import {
  DATABASE_NAME,
  DATABASE_VERSION,
  DEFAULT_OPEN_DIAGNOSTIC,
  type DisplayedRecoveryStopCapture,
  isStorageRefusal,
  type MutationOutboxIDBRuntime,
  type MutationOutboxIndexedDBOptions,
  type MutationOutboxOpenDiagnostic,
  type MutationOutboxOpenDiagnosticPath,
  type MutationOutboxOperation,
  type MutationRecoveryResendResult,
  MutationStorageError,
  MutationStorageTimeoutError,
  OPTIMISTIC_STORE,
  OUTBOX_STORE,
  RECOVERY_STORE,
  type RetargetedMutations,
  SEQUENCE_STORE,
  STORAGE_WAIT_MS,
  stopEpochOf,
  type TargetSequence,
  upgradeMutationOutboxSchema,
  warnOpenDiagnostic,
} from "./mutationOutboxIDBSchema";
import { settleAppliedResult, settleReceiptResult } from "./mutationOutboxIDBSettle";
import { dispatchHead, idleRecoveryKeys } from "./mutationOutboxIDBShape";
import { trackProjectionWork } from "./projectionWork";
import { createSecureUUID } from "./secureUUID";

export {
  DATABASE_VERSION,
  DEFAULT_OPEN_DIAGNOSTIC,
  type DisplayedRecoveryStopCapture,
  isStorageRefusal,
  type MutationOutboxIndexedDBOptions,
  type MutationOutboxOpenDiagnostic,
  type MutationOutboxOpenDiagnosticPath,
  type MutationRecoveryResendResult,
  MutationStorageError,
  MutationStorageTimeoutError,
  type RetargetedMutations,
  warnOpenDiagnostic,
};

// MutationOutboxIndexedDB serializes sequence allocation with each durable
// transition. Cross-tab correctness comes from IndexedDB readwrite transaction
// ordering rather than a browser lease or leader election.
export class MutationOutboxIndexedDB implements WebQueuedMessageStorage<MutationAttachment> {
  readonly #connection: IDBConnection;
  readonly #databaseName: string;
  readonly #createMutationId: () => string;
  readonly #createPresentationId: () => string;
  readonly #now: () => number;
  readonly #beforeCommit: ((operation: MutationOutboxOperation) => void) | undefined;
  readonly #onWriteStalled: ((waiting: boolean) => void) | undefined;
  readonly #onOpenDiagnostic: (diagnostic: MutationOutboxOpenDiagnostic) => void;
  readonly #runtime: MutationOutboxIDBRuntime;
  #supersededDiscardListener: ((targetRef: string) => void) | undefined;
  #settledListener: ((targetRef: string) => void) | undefined;
  // The wire sweep's retired ids, fired inside the settlement itself so a
  // host can resolve in-memory bookkeeping synchronously - before any
  // trailing read could fail and leave it armed on retired rows.
  #retiredIdsListener: ((retiredIds: string[]) => void) | undefined;
  #stalledWrites = 0;

  constructor(options: MutationOutboxIndexedDBOptions = {}) {
    const factory = options.indexedDB ?? globalThis.indexedDB;
    if (!factory) throw new Error("IndexedDB is unavailable");
    this.#databaseName = options.databaseName ?? DATABASE_NAME;
    this.#createMutationId = options.createMutationId ?? createSecureUUID;
    this.#createPresentationId = options.createPresentationId ?? createSecureUUID;
    this.#now = options.now ?? Date.now;
    this.#beforeCommit = options.beforeCommit;
    this.#onWriteStalled = options.onWriteStalled;
    this.#onOpenDiagnostic = options.onOpenDiagnostic ?? DEFAULT_OPEN_DIAGNOSTIC;
    this.#connection = new IDBConnection({
      indexedDB: factory,
      databaseName: this.#databaseName,
      databaseVersion: DATABASE_VERSION,
      waitMs: STORAGE_WAIT_MS,
      upgrade: (database) => upgradeMutationOutboxSchema(database),
      errors: {
        open: () => new MutationStorageError(new Error("Unable to open mutation outbox")),
        superseded: () => new MutationStorageError(new Error("Mutation outbox connection was closed")),
        timeout: () => new MutationStorageTimeoutError(),
        blocked: () => new MutationStorageError(new Error("Mutation outbox upgrade is blocked")),
      },
      reportDiagnostic: (path, active) => this.#reportOpenDiagnostic(path, active),
    });
    this.#runtime = {
      write: (stores, operation, body) => this.#write(stores, operation, body),
      createMutationId: () => this.#createMutationId(),
      createPresentationId: () => this.#createPresentationId(),
      now: () => this.#now(),
      notifyQuietly: (notify) => this.#notifyQuietly(notify),
      emitSettled: (targetRef) => this.#settledListener?.(targetRef),
      emitRetiredIds: (retiredIds) => this.#retiredIdsListener?.(retiredIds),
      emitSupersededDiscard: (targetRef) => this.#supersededDiscardListener?.(targetRef),
    };
  }

  close(): void {
    this.#connection.close();
  }

  // §6's note-row supersede discard is the one write this class performs
  // fire-and-forget: it commits after the settle that spawned it has already
  // notified, so without a listener of its own its removal would be invisible
  // to the owning runtime's projections and pins until some unrelated storage
  // event happens to fire. The owning runtime registers here; the listener
  // fires when the cleanup's write completes, zero deletions included (another
  // tab may have removed the rows first — this tab's cached projection and pin
  // are exactly what zero leaves stale). A failed write stays silent: the rows
  // remain for the next settle, clear, or delete, the discard's own best-effort
  // boundary.
  setSupersededDiscardListener(listener: ((targetRef: string) => void) | undefined): void {
    this.#supersededDiscardListener = listener;
  }

  // Every successful settle, with the settled record's own targetRef: the
  // record that proved delivery is the one authority on which ref's state
  // changed, so callers do not have to derive it from the row id.
  setSettledListener(listener: ((targetRef: string) => void) | undefined): void {
    this.#settledListener = listener;
  }

  setRetiredIdsListener(listener: ((retiredIds: string[]) => void) | undefined): void {
    this.#retiredIdsListener = listener;
  }

  async enqueueIntent(
    intent: MutationIntent,
    barrier?: MutationStopBarrier,
    takenBack?: MutationIntent,
  ): Promise<MutationOutboxRecord> {
    return enqueueIntent(this.#runtime, intent, barrier, takenBack);
  }

  // The click-time half of §4's stop barrier: what an enqueuing tab reads at
  // its user's click, before its durable write issues. Fresh from the
  // ref's sequence row, never cached - another tab's Stop is invisible to
  // this tab's memory.
  //
  // This read is the click's first storage observation, and it is never
  // retried: a retry could answer later with an epoch a Stop had since bumped,
  // which is exactly the fence this capture exists to hold. A timeout rejects
  // it - a composer send then proceeds through threads.ts's direct fallback
  // with no click-time epoch, while every other durable write fails closed.
  async readStopEpoch(targetRef: string): Promise<number> {
    return this.#read(SEQUENCE_STORE, (transaction) => stopEpochOf(transaction, targetRef));
  }

  async getOutbox(clientMutationId: string): Promise<MutationOutboxRecord | undefined> {
    return this.#read(OUTBOX_STORE, async (transaction) => {
      return requestResult<MutationOutboxRecord | undefined>(
        transaction.objectStore(OUTBOX_STORE).get(clientMutationId),
      );
    });
  }

  // The Retry click's capture, §4's stop barrier on the release path: the row
  // AND the ref's stop epoch read in ONE readonly transaction, so the release
  // can compare against a snapshot no cross-tab Stop can slip inside. The
  // caller REQUESTS this read in the click's own synchronous prefix - the
  // enqueue barrier's own rule - because the ref is unknown until the row is
  // read: the capture rides the very read that tells the click which ref it
  // is retrying on, making it the click's first storage observation. Both
  // requests issue synchronously, before either is awaited: the pair is the
  // transaction's whole workload from creation, a readonly transaction reads
  // one consistent snapshot for both stores, and no continuation can ever
  // issue a request on a transaction that auto-committed underneath a held
  // event delivery (the retry-lookup seams the note-draft tests hold).
  async getOutboxWithStopEpoch(
    clientMutationId: string,
  ): Promise<{ record: MutationOutboxRecord | undefined; stopEpoch: number; displayedStopEpoch: number }> {
    return this.#rowWithStopEpoch(OUTBOX_STORE, clientMutationId, (record) => record?.displayedRef);
  }

  // A recovery Send's press-time capture, the recovery-row twin of
  // getOutboxWithStopEpoch above: the row, its durable destination's stop
  // epoch, AND the still-displayed ref's - the press's whole capture pair in
  // ONE readonly snapshot, so the press opens one transaction instead of two
  // and both fence halves read one consistent baseline. The Send press
  // requests it in its own synchronous prefix because the row may be
  // retargeted by a peer while the Send waits on its persistence or on
  // destination hydration - the snapshot's destination and its epoch are the
  // fence's baseline, so a Stop pressed after the press stays in that fence's
  // future, never its baseline.
  async getRecoveryWithStopEpoch(
    clientMutationId: string,
    displayedRef?: string,
  ): Promise<{ record: MutationRecoveryRecord | undefined; stopEpoch: number; displayedStopEpoch: number }> {
    return this.#rowWithStopEpoch(RECOVERY_STORE, clientMutationId, () => displayedRef);
  }

  async enqueueInterruptAndCancel(intent: MutationIntent): Promise<MutationOutboxRecord> {
    return enqueueInterruptAndCancel(this.#runtime, intent);
  }

  async cancelUnattempted(targetRef: string): Promise<string[]> {
    return cancelUnattempted(this.#runtime, targetRef);
  }

  async discardCanceled(targetRef: string): Promise<string[]> {
    return discardCanceled(this.#runtime, targetRef);
  }

  async discardCanceledOfInstance(targetRef: string, supersededInstanceId: string): Promise<string[]> {
    return discardCanceledOfInstance(this.#runtime, targetRef, supersededInstanceId);
  }

  async mintRetryFromRow(
    clientMutationId: string,
    capture: MutationRetryCapture,
  ): Promise<MutationOutboxRecord | undefined> {
    return mintRetryFromRow(this.#runtime, clientMutationId, capture);
  }

  async listOutbox(targetRef?: string): Promise<MutationOutboxRecord[]> {
    return this.#read(OUTBOX_STORE, async (transaction) => {
      const records = await requestResult<MutationOutboxRecord[]>(transaction.objectStore(OUTBOX_STORE).getAll());
      return records
        .filter((record) => targetRef === undefined || record.targetRef === targetRef)
        .sort((left, right) => left.intentSequence - right.intentSequence);
    });
  }

  // The displayed-ref half of the persistence read: a retargeted row's
  // durable destination is the resumed ref, but the pane that surfaces it -
  // the pending stack's projection - is the displayed one it was
  // retargeted from. This read lists the outbox rows whose displayedRef
  // names the given ref, whatever their destination; rows whose own
  // targetRef is the ref are listOutbox's, so callers merge without
  // duplicating them.
  async listOutboxDisplayedAt(targetRef: string): Promise<MutationOutboxRecord[]> {
    return this.#read(OUTBOX_STORE, async (transaction) => {
      const records = await requestResult<MutationOutboxRecord[]>(transaction.objectStore(OUTBOX_STORE).getAll());
      return records
        .filter((record) => record.displayedRef === targetRef)
        .sort((left, right) => left.intentSequence - right.intentSequence);
    });
  }

  async listTargetRefs(): Promise<string[]> {
    return (await this.scanTargetRefs()).targetRefs;
  }

  // Canceled and superseded rows are retained for display - a canceled one
  // only until an explicit Retry - and can never move on their own, so their
  // refs stay discoverable while they answer no waiting work.
  async scanTargetRefs(reason?: MutationDiscoveryReason): Promise<MutationTargetScan> {
    const stores = [OUTBOX_STORE, OPTIMISTIC_STORE];
    if (reason === "interval") stores.push(RECOVERY_STORE);
    return this.#read(stores, async (transaction) => {
      const [outbox, optimistic] = await Promise.all([
        requestResult<MutationOutboxRecord[]>(transaction.objectStore(OUTBOX_STORE).getAll()),
        requestResult<MutationOptimisticRecord[]>(transaction.objectStore(OPTIMISTIC_STORE).getAll()),
      ]);
      const targetRefs = [...new Set([...outbox, ...optimistic].map((record) => record.targetRef))].sort();
      const waiting = outbox.some((record) => record.state !== "canceled" && record.state !== "superseded");
      const scan: MutationTargetScan = { targetRefs, hasWaitingWork: waiting || optimistic.length > 0 };
      if (reason === "interval" && outbox.some((row) => row.state === "blockedUnknown")) {
        const recovery = await requestResult<MutationRecoveryRecord[]>(
          transaction.objectStore(RECOVERY_STORE).getAll(),
        );
        scan.idleKeys = idleRecoveryKeys(outbox, optimistic, recovery);
      }
      return scan;
    });
  }

  async retargetOutbox(
    fromRef: string,
    toRef: string,
    identity: { threadId?: string; instanceId?: string },
  ): Promise<RetargetedMutations> {
    return retargetOutbox(this.#runtime, fromRef, toRef, identity);
  }

  async moveMessagesBehindClear(
    clearWireId: string,
    replacement: { threadId?: string; instanceId?: string },
  ): Promise<void> {
    return moveMessagesBehindClear(this.#runtime, clearWireId, replacement);
  }

  async getOptimistic(clientMutationId: string): Promise<MutationOptimisticRecord | undefined> {
    return this.#read(OPTIMISTIC_STORE, async (transaction) => {
      return requestResult<MutationOptimisticRecord | undefined>(
        transaction.objectStore(OPTIMISTIC_STORE).get(clientMutationId),
      );
    });
  }

  async listOptimistic(targetRef?: string): Promise<MutationOptimisticRecord[]> {
    return this.#read(OPTIMISTIC_STORE, async (transaction) => {
      const records = await requestResult<MutationOptimisticRecord[]>(
        transaction.objectStore(OPTIMISTIC_STORE).getAll(),
      );
      return records
        .filter((record) => targetRef === undefined || record.targetRef === targetRef)
        .sort((left, right) => left.intentSequence - right.intentSequence);
    });
  }

  async settleReceipt(
    clientMutationId: string,
    projectionState: string,
    queueEntryIds?: readonly string[],
  ): Promise<boolean> {
    return (await this.settleReceiptResult(clientMutationId, projectionState, queueEntryIds)).settled;
  }

  async settleReceiptResult(
    clientMutationId: string,
    projectionState: string,
    queueEntryIds?: readonly string[],
  ): Promise<{ settled: boolean; retiredIds: string[] }> {
    return settleReceiptResult(this.#runtime, clientMutationId, projectionState, queueEntryIds);
  }

  async settleApplied(
    clientMutationId: string,
    options?: { retainDisplayCopy?: boolean; queueEntryIds?: readonly string[] },
  ): Promise<MutationRecord | undefined> {
    return (await this.settleAppliedResult(clientMutationId, options)).record;
  }

  async settleAppliedResult(
    clientMutationId: string,
    options?: { retainDisplayCopy?: boolean; queueEntryIds?: readonly string[] },
  ): Promise<{ settled: boolean; retiredIds: string[]; record?: MutationRecord }> {
    return settleAppliedResult(this.#runtime, clientMutationId, options);
  }

  async markAttempted(clientMutationId: string): Promise<boolean> {
    return markAttempted(this.#runtime, clientMutationId);
  }

  async unmarkAttempted(clientMutationId: string): Promise<boolean> {
    return unmarkAttempted(this.#runtime, clientMutationId);
  }

  async markUnknown(
    clientMutationId: string,
    state: "blockedUnknown",
    options?: { onlyAttempted: boolean },
  ): Promise<boolean> {
    return markUnknown(this.#runtime, clientMutationId, state, options);
  }

  async restoreProvenAbsent(targetRef: string, authoritativeIds: ReadonlySet<string>): Promise<MutationOutboxRecord[]> {
    return restoreProvenAbsent(this.#runtime, targetRef, authoritativeIds);
  }

  async transferToRecovery(
    clientMutationId: string,
    recoveryKind: MutationRecoveryKind,
    recoveryReason?: string,
    options?: { wireDeliveryUncertain?: boolean },
  ): Promise<MutationRecoveryRecord | undefined> {
    return transferToRecovery(this.#runtime, clientMutationId, recoveryKind, recoveryReason, options);
  }

  async editQueuedMessage(
    expected: MutationOutboxRecord,
    barrier: MutationStopBarrier,
  ): Promise<MutationRecoveryRecord | undefined> {
    return editQueuedMessage(this.#runtime, expected, barrier);
  }

  async removeQueuedMessage(expected: MutationOutboxRecord, barrier: MutationStopBarrier): Promise<boolean> {
    return removeQueuedMessage(this.#runtime, expected, barrier);
  }

  async getRecovery(clientMutationId: string): Promise<MutationRecoveryRecord | undefined> {
    return this.#read(RECOVERY_STORE, async (transaction) => {
      return requestResult<MutationRecoveryRecord | undefined>(
        transaction.objectStore(RECOVERY_STORE).get(clientMutationId),
      );
    });
  }

  // The displayed-ref half of the recovery read: an edited retargeted row's
  // recovery row carries the resumed ref as its durable destination while
  // the pane that must show it - the tray the pending stack's own Edit opened - is
  // the displayed ref it was retargeted from.
  async listRecoveryDisplayedAt(targetRef: string): Promise<MutationRecoveryRecord[]> {
    return this.#read(RECOVERY_STORE, async (transaction) => {
      const records = await requestResult<MutationRecoveryRecord[]>(transaction.objectStore(RECOVERY_STORE).getAll());
      return records
        .filter((record) => record.displayedRef === targetRef)
        .sort((left, right) => left.intentSequence - right.intentSequence);
    });
  }

  async listRecovery(targetRef?: string): Promise<MutationRecoveryRecord[]> {
    return this.#read(RECOVERY_STORE, async (transaction) => {
      const records = await requestResult<MutationRecoveryRecord[]>(transaction.objectStore(RECOVERY_STORE).getAll());
      return records
        .filter((record) => targetRef === undefined || record.targetRef === targetRef)
        .sort((left, right) => left.intentSequence - right.intentSequence);
    });
  }

  async retireDeliveredPromoteRecoveries(targetRef: string, settledSourceIds: ReadonlySet<string>): Promise<string[]> {
    return retireDeliveredPromoteRecoveries(this.#runtime, targetRef, settledSourceIds);
  }

  async updateRecoveryInput(
    clientMutationId: string,
    input: InputItem[],
    attachments?: MutationAttachment[],
    composerText?: string,
    composerMentions?: readonly ComposerMention[],
    consumeRecoveryIds?: readonly string[],
    localDraftRevisionId?: string,
    expectedCompositionRevision?: number,
    expectedRecoveryRevisions?: Readonly<Record<string, number>>,
    compositionOwnerId?: string,
    adoptedImageMarkers?: readonly number[],
    adoptedImageRanges?: readonly ImageMarkerRange[],
  ): Promise<MutationRecoveryRecord | undefined> {
    return updateRecoveryInput(
      this.#runtime,
      clientMutationId,
      input,
      attachments,
      composerText,
      composerMentions,
      consumeRecoveryIds,
      localDraftRevisionId,
      expectedCompositionRevision,
      expectedRecoveryRevisions,
      compositionOwnerId,
      adoptedImageMarkers,
      adoptedImageRanges,
    );
  }

  async preserveRecoveryComposition(
    base: MutationRecoveryRecord,
    input: InputItem[],
    attachments: MutationAttachment[],
    composerText: string,
    composerMentions?: readonly ComposerMention[],
    compositionOwnerId?: string,
    localDraftRevisionId?: string,
    adoptedImageMarkers?: readonly number[],
    adoptedImageRanges?: readonly ImageMarkerRange[],
  ): Promise<MutationRecoveryRecord | undefined> {
    return preserveRecoveryComposition(
      this.#runtime,
      base,
      input,
      attachments,
      composerText,
      composerMentions,
      compositionOwnerId,
      localDraftRevisionId,
      adoptedImageMarkers,
      adoptedImageRanges,
    );
  }

  async discardRecovery(
    clientMutationId: string,
    shouldDiscard?: () => boolean,
    expectedCompositionRevision?: number,
  ): Promise<boolean> {
    return discardRecovery(this.#runtime, clientMutationId, shouldDiscard, expectedCompositionRevision);
  }

  async resendRecovery(
    sourceIds: string | readonly string[],
    intent: MutationIntent,
    barrier?: MutationStopBarrier,
    expectedRecoveryRevisions?: Readonly<Record<string, number>>,
    compositionOwnerId?: string,
    displayedBarrier?: DisplayedRecoveryStopCapture,
  ): Promise<MutationOutboxRecord | undefined> {
    const result = await this.resendRecoveryResult(
      sourceIds,
      intent,
      barrier,
      expectedRecoveryRevisions,
      compositionOwnerId,
      displayedBarrier,
    );
    return result.status === "sent" ? result.record : undefined;
  }

  async resendRecoveryResult(
    sourceIds: string | readonly string[],
    intent: MutationIntent,
    barrier?: MutationStopBarrier,
    expectedRecoveryRevisions?: Readonly<Record<string, number>>,
    compositionOwnerId?: string,
    displayedBarrier?: DisplayedRecoveryStopCapture,
  ): Promise<MutationRecoveryResendResult> {
    return resendRecoveryResult(
      this.#runtime,
      sourceIds,
      intent,
      barrier,
      expectedRecoveryRevisions,
      compositionOwnerId,
      displayedBarrier,
    );
  }

  async nextDispatchable(targetRef: string): Promise<MutationOutboxRecord | undefined> {
    const head = dispatchHead(await this.listOutbox(targetRef));
    return head?.state === "submitting" ? head : undefined;
  }

  // Record one open failure path. The try/catch is the whole contract: a
  // throwing reporter cannot change the durable open or upgrade outcome.
  #reportOpenDiagnostic(path: MutationOutboxOpenDiagnosticPath, versionchangeTransaction: boolean): void {
    try {
      this.#onOpenDiagnostic({
        database: this.#databaseName,
        version: DATABASE_VERSION,
        path,
        versionchangeTransaction,
      });
    } catch {
      // A diagnostic sink cannot change the storage outcome.
    }
  }

  async #read<T>(stores: string | string[], body: (transaction: IDBTransaction) => Promise<T>): Promise<T> {
    return this.#transaction(stores, "readonly", undefined, body);
  }

  async #write<T>(
    stores: string | string[],
    operation: MutationOutboxOperation | undefined,
    body: (transaction: IDBTransaction) => Promise<T>,
  ): Promise<T> {
    return this.#transaction(stores, "readwrite", operation, body);
  }

  // Every transaction registers with the projection work tracker when it
  // starts, which is what lets a flush wait for durable work whoever began it:
  // a Force stop's cancellation, a queue action, the dispatcher settling a
  // receipt once its RPC answers. No caller has to register the storage work
  // itself.
  #transaction<T>(
    stores: string | string[],
    mode: "readonly" | "readwrite",
    operation: MutationOutboxOperation | undefined,
    body: (transaction: IDBTransaction) => Promise<T>,
  ): Promise<T> {
    return trackProjectionWork(
      this.#runTransaction(stores, mode, operation, body).catch((error: unknown) => {
        // Every caller may show what it rejects with, so storage's refusal
        // leaves here as the outbox's own error, not the browser's.
        throw isStorageRefusal(error) ? new MutationStorageError(error) : error;
      }),
    );
  }

  async #runTransaction<T>(
    stores: string | string[],
    mode: "readonly" | "readwrite",
    operation: MutationOutboxOperation | undefined,
    body: (transaction: IDBTransaction) => Promise<T>,
  ): Promise<T> {
    // One attempt: a timeout fails this call (the caller retries by acting
    // again), and every later call attempts the open afresh.
    const database = await this.#connection.open();
    const transaction = database.transaction(stores, mode);
    const completed = transactionCompletion(transaction);
    let timer: ReturnType<typeof setTimeout> | undefined;
    let stalledWrite = false;
    const deadline = new Promise<never>((_resolve, reject) => {
      timer = setTimeout(() => {
        this.#connection.retire(database);
        if (!tryAbortTransaction(transaction) && mode === "readwrite") {
          // abort() refuses a committing/finished transaction. A deadline
          // cannot prove rollback: keep the original submission pending
          // until its complete/abort event establishes its outcome.
          stalledWrite = true;
          this.#stalledWrites += 1;
          if (this.#stalledWrites === 1) this.#notifyWriteStalled(true);
          return;
        }
        reject(new MutationStorageTimeoutError());
      }, STORAGE_WAIT_MS);
    });
    try {
      // Bodies only await requests in this transaction, never timers or external
      // work. Their continuations (and this synchronous fault seam) run before
      // automatic commit, while failures can still abort the transaction.
      const work = body(transaction).then((result) => {
        if (operation) this.#beforeCommit?.(operation);
        return result;
      });
      // Promise.all rejects on either failure without waiting for the other
      // input. A terminal abort therefore releases even a stalled body, while
      // success requires both the result and the durable commit event.
      const [result] = await Promise.race([Promise.all([work, completed]), deadline]);
      return result;
    } catch (error) {
      tryAbortTransaction(transaction);
      throw error;
    } finally {
      clearTimeout(timer);
      if (stalledWrite) {
        this.#stalledWrites -= 1;
        if (this.#stalledWrites === 0) this.#notifyWriteStalled(false);
      }
    }
  }

  #notifyWriteStalled(waiting: boolean): void {
    this.#notifyQuietly(() => this.#onWriteStalled?.(waiting));
  }

  #notifyQuietly(notify: () => void): void {
    try {
      notify();
    } catch {
      // Status subscribers cannot change the durable transaction outcome.
    }
  }

  // The ONE press-time capture both capture methods serve: a row (from
  // whichever store) and the stop epochs of its destination and displayed
  // refs, from ONE readonly snapshot. The sequences row is keyed by the ref,
  // which only the row read carries - but the pair must issue together, so
  // the epoch side reads the whole (small, one-row-per-ref) store and picks
  // the refs out of the result. It issues first so the pair cannot leave one
  // request's promise unconsumed: the row read is the request a caller's
  // abort seam can strike mid-creation, and both promises always meet
  // Promise.all. A missing row has no ref to fence (the caller's absent-row
  // refusal never reaches the comparison), and a missing displayed ref reads
  // zero - a capture consumer can compare both halves unconditionally.
  async #rowWithStopEpoch<R extends { targetRef: string }>(
    storeName: typeof OUTBOX_STORE | typeof RECOVERY_STORE,
    clientMutationId: string,
    displayedRefOf: (record: R | undefined) => string | undefined,
  ): Promise<{ record: R | undefined; stopEpoch: number; displayedStopEpoch: number }> {
    return this.#read([storeName, SEQUENCE_STORE], async (transaction) => {
      const sequencesRequest = requestResult<TargetSequence[]>(transaction.objectStore(SEQUENCE_STORE).getAll());
      const recordRequest = requestResult<R | undefined>(transaction.objectStore(storeName).get(clientMutationId));
      const [record, sequences] = await Promise.all([recordRequest, sequencesRequest]);
      const displayedRef = displayedRefOf(record);
      const stopEpoch = record
        ? (sequences.find((sequence) => sequence.targetRef === record.targetRef)?.stopEpoch ?? 0)
        : 0;
      const displayedStopEpoch = displayedRef
        ? (sequences.find((sequence) => sequence.targetRef === displayedRef)?.stopEpoch ?? 0)
        : 0;
      return { record, stopEpoch, displayedStopEpoch };
    });
  }
}

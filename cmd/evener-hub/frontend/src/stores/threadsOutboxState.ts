// Module-private durable outbox runtime state, dispatch readiness markers,
// reconciliation tracking, and persistence/acknowledgement listener sets for
// the threads store. All collections stay private; callers use narrow methods.

import type { AppwireClientLike } from "@evener/appwire-client";
import type { MutationOutboxOptions, MutationRecord } from "./mutationOutbox";
import type { MutationOutboxIndexedDB } from "./mutationOutboxIndexedDB";
import type { MutationRuntime } from "./threadsSend";
import type { MutationPersistenceListener, UnsentMessageListener } from "./threadsTypes";

export interface FailedAcceptedCopyReplay {
  failures: number;
  retryAt: number;
}

export interface DaemonlessResendState {
  pauseMs: number;
  dueAt: number;
}

const daemonlessResends = new Map<string, DaemonlessResendState>();
const dispatchableMutationRefs = new Set<string>();
const failedAcceptedCopyReplays = new Map<string, FailedAcceptedCopyReplay>();
const acceptedCopyReplayKeys = new Map<string, string>();
const undeliveredMutationIds = new Map<string, Set<string>>();
const mutationStateGenerations = new Map<string, number>();
const discoveryReadGenerations = new Map<string, number>();
const pendingMutationReconciliations = new Map<string, Promise<void>>();
const inflightDurableEnqueues = new Map<string, number>();

const mutationPersistenceListeners = new Set<MutationPersistenceListener>();
const unsentMessageListeners = new Set<UnsentMessageListener>();
const humanNoteAckListeners = new Set<(record: MutationRecord, note: string) => void>();

let mutationRuntime: MutationRuntime | null = null;
let mutationStorageForTests: MutationOutboxIndexedDB | null = null;
let createMutationBroadcastChannelForTests: NonNullable<MutationOutboxOptions["createBroadcastChannel"]> | undefined;
let dispatchReadyClient: AppwireClientLike | null = null;
let dispatchReadyEpoch = -1;

export function getMutationRuntime(): MutationRuntime | null {
  return mutationRuntime;
}

export function setMutationRuntime(runtime: MutationRuntime | null): void {
  mutationRuntime = runtime;
}

export function getMutationStorageForTests(): MutationOutboxIndexedDB | null {
  return mutationStorageForTests;
}

export function setMutationStorageForTestsInternal(storage: MutationOutboxIndexedDB | null): void {
  mutationStorageForTests = storage;
}

export function getMutationBroadcastChannelFactoryForTests():
  | NonNullable<MutationOutboxOptions["createBroadcastChannel"]>
  | undefined {
  return createMutationBroadcastChannelForTests;
}

export function setMutationBroadcastChannelFactoryForTests(
  factory: NonNullable<MutationOutboxOptions["createBroadcastChannel"]> | undefined,
): void {
  createMutationBroadcastChannelForTests = factory;
}

export function getDispatchReadyClient(): AppwireClientLike | null {
  return dispatchReadyClient;
}

export function getDispatchReadyEpoch(): number {
  return dispatchReadyEpoch;
}

export function setDispatchReady(client: AppwireClientLike | null, epoch: number): void {
  dispatchReadyClient = client;
  dispatchReadyEpoch = epoch;
}

export function getDaemonlessResend(ref: string): DaemonlessResendState | undefined {
  return daemonlessResends.get(ref);
}

export function setDaemonlessResend(ref: string, state: DaemonlessResendState): void {
  daemonlessResends.set(ref, state);
}

export function deleteDaemonlessResend(ref: string): void {
  daemonlessResends.delete(ref);
}

export function clearDaemonlessResends(): void {
  daemonlessResends.clear();
}

export function isDispatchableMutationRef(ref: string): boolean {
  return dispatchableMutationRefs.has(ref);
}

export function addDispatchableMutationRef(ref: string): void {
  dispatchableMutationRefs.add(ref);
}

export function deleteDispatchableRef(ref: string): void {
  dispatchableMutationRefs.delete(ref);
}

export function dispatchableMutationRefList(): string[] {
  return [...dispatchableMutationRefs];
}

export function clearDispatchableMutationRefs(): void {
  daemonlessResends.clear();
  dispatchableMutationRefs.clear();
}

export function getAcceptedCopyReplayKey(ref: string): string | undefined {
  return acceptedCopyReplayKeys.get(ref);
}

export function setAcceptedCopyReplayKey(ref: string, key: string): void {
  acceptedCopyReplayKeys.set(ref, key);
}

export function clearAcceptedCopyReplayKey(ref: string): void {
  acceptedCopyReplayKeys.delete(ref);
}

export function getFailedAcceptedCopyReplay(ref: string): FailedAcceptedCopyReplay | undefined {
  return failedAcceptedCopyReplays.get(ref);
}

export function setFailedAcceptedCopyReplay(ref: string, entry: FailedAcceptedCopyReplay): void {
  failedAcceptedCopyReplays.set(ref, entry);
}

export function deleteFailedAcceptedCopyReplay(ref: string): void {
  failedAcceptedCopyReplays.delete(ref);
}

export function hasFailedAcceptedCopyReplay(ref: string): boolean {
  return failedAcceptedCopyReplays.has(ref);
}

export function failedAcceptedCopyReplayEntries(): [string, FailedAcceptedCopyReplay][] {
  return [...failedAcceptedCopyReplays.entries()];
}

export function clearFailedAcceptedCopyReplays(): void {
  failedAcceptedCopyReplays.clear();
}

export function hasUndeliveredMutation(ref: string): boolean {
  return (undeliveredMutationIds.get(ref)?.size ?? 0) > 0;
}

export function noteUndeliveredMutation(ref: string, clientMutationId: string): void {
  const ids = undeliveredMutationIds.get(ref) ?? new Set<string>();
  ids.add(clientMutationId);
  undeliveredMutationIds.set(ref, ids);
}

export function noteHandledMutation(clientMutationId: string): void {
  for (const [ref, ids] of undeliveredMutationIds) {
    if (!ids.delete(clientMutationId)) continue;
    if (ids.size === 0) undeliveredMutationIds.delete(ref);
  }
}

export function replaceUndeliveredMutations(ref: string, clientMutationIds: Iterable<string>): void {
  const ids = new Set(clientMutationIds);
  if (ids.size === 0) undeliveredMutationIds.delete(ref);
  else undeliveredMutationIds.set(ref, ids);
}

export function getMutationStateGeneration(ref: string): number {
  return mutationStateGenerations.get(ref) ?? 0;
}

export function noteMutationStateChange(ref: string): void {
  acceptedCopyReplayKeys.delete(ref);
  mutationStateGenerations.set(ref, (mutationStateGenerations.get(ref) ?? 0) + 1);
}

export function getDiscoveryReadGeneration(ref: string): number | undefined {
  return discoveryReadGenerations.get(ref);
}

export function setDiscoveryReadGeneration(ref: string, generation: number): void {
  discoveryReadGenerations.set(ref, generation);
}

export function deleteDiscoveryReadGeneration(ref: string): void {
  discoveryReadGenerations.delete(ref);
}

export function discoveryReadIsCurrent(ref: string): boolean {
  return discoveryReadGenerations.get(ref) === (mutationStateGenerations.get(ref) ?? 0);
}

export function getPendingMutationReconciliation(ref: string): Promise<void> | undefined {
  return pendingMutationReconciliations.get(ref);
}

export function setPendingMutationReconciliation(ref: string, reconciliation: Promise<void>): void {
  pendingMutationReconciliations.set(ref, reconciliation);
}

export function deletePendingMutationReconciliation(ref: string): void {
  pendingMutationReconciliations.delete(ref);
}

export function hasPendingMutationReconciliation(ref: string): boolean {
  return pendingMutationReconciliations.has(ref);
}

export function pendingMutationReconciliationCount(): number {
  return pendingMutationReconciliations.size;
}

export function pendingMutationReconciliationEntries(): [string, Promise<void>][] {
  return [...pendingMutationReconciliations.entries()];
}

export function getInflightDurableEnqueueCount(ref: string): number {
  return inflightDurableEnqueues.get(ref) ?? 0;
}

export function incrementInflightDurableEnqueue(ref: string): void {
  inflightDurableEnqueues.set(ref, (inflightDurableEnqueues.get(ref) ?? 0) + 1);
}

export function decrementInflightDurableEnqueue(ref: string): void {
  const next = (inflightDurableEnqueues.get(ref) ?? 1) - 1;
  if (next <= 0) inflightDurableEnqueues.delete(ref);
  else inflightDurableEnqueues.set(ref, next);
}

export function subscribeMutationPersistenceListener(listener: MutationPersistenceListener): () => void {
  mutationPersistenceListeners.add(listener);
  return () => {
    mutationPersistenceListeners.delete(listener);
  };
}

export function mutationPersistenceListenerList(): MutationPersistenceListener[] {
  return [...mutationPersistenceListeners];
}

export function subscribeUnsentMessageListener(listener: UnsentMessageListener): () => void {
  unsentMessageListeners.add(listener);
  return () => {
    unsentMessageListeners.delete(listener);
  };
}

export function unsentMessageListenerList(): UnsentMessageListener[] {
  return [...unsentMessageListeners];
}

export function subscribeHumanNoteAcknowledgements(
  listener: (record: MutationRecord, note: string) => void,
): () => void {
  humanNoteAckListeners.add(listener);
  return () => {
    humanNoteAckListeners.delete(listener);
  };
}

export function notifyHumanNoteAcknowledged(record: MutationRecord, note: string): void {
  for (const listener of humanNoteAckListeners) {
    try {
      listener(record, note);
    } catch (error) {
      console.error("Human note acknowledgement listener failed", error);
    }
  }
}

export function resetOutboxStateForTests(): void {
  if (mutationRuntime) {
    mutationRuntime.active = false;
    void mutationRuntime.outbox.stop();
    mutationRuntime.storage.close();
    mutationRuntime = null;
  }
  mutationStorageForTests = null;
  createMutationBroadcastChannelForTests = () => {
    const channel = new EventTarget();
    return Object.assign(channel, {
      postMessage() {},
      close() {},
    });
  };
  dispatchReadyClient = null;
  dispatchReadyEpoch = -1;
  daemonlessResends.clear();
  dispatchableMutationRefs.clear();
  failedAcceptedCopyReplays.clear();
  acceptedCopyReplayKeys.clear();
  undeliveredMutationIds.clear();
  mutationStateGenerations.clear();
  discoveryReadGenerations.clear();
  pendingMutationReconciliations.clear();
  inflightDurableEnqueues.clear();
}

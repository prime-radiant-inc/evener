// Module-private control request generation state and host model-list cache
// for the threads store. All collections stay private; callers read and mutate
// them only through narrow typed operations.

import { type ModelListResponse, UnansweredForks } from "@evener/appwire-client";

interface HostModelListEntry {
  cached?: ModelListResponse;
  pending?: Promise<ModelListResponse>;
}

const goalUpdateGenerations = new Map<string, number>();
const notesLatestIntentSequences = new Map<string, number>();
const notesUpdateGenerations = new Map<string, number>();
const modelListsByHost = new Map<string, HostModelListEntry>();
const unansweredForks = new UnansweredForks();

export function nextGoalUpdateGeneration(ref: string): number {
  const next = (goalUpdateGenerations.get(ref) ?? 0) + 1;
  goalUpdateGenerations.set(ref, next);
  return next;
}

export function isCurrentGoalUpdateGeneration(ref: string, generation: number): boolean {
  return goalUpdateGenerations.get(ref) === generation;
}

export function invalidateGoalResponseFallback(ref: string): void {
  nextGoalUpdateGeneration(ref);
}

export function getNotesUpdateGeneration(ref: string): number | undefined {
  return notesUpdateGenerations.get(ref);
}

export function nextNotesUpdateGeneration(ref: string): number {
  const next = (notesUpdateGenerations.get(ref) ?? 0) + 1;
  notesUpdateGenerations.set(ref, next);
  return next;
}

export function isCurrentNotesUpdateGeneration(ref: string, generation: number | undefined): boolean {
  return notesUpdateGenerations.get(ref) === generation;
}

export function invalidateNotesResponseFallback(ref: string): void {
  nextNotesUpdateGeneration(ref);
}

export function recordNotesIntentSequence(ref: string, sequence: number): void {
  notesLatestIntentSequences.set(ref, Math.max(notesLatestIntentSequences.get(ref) ?? 0, sequence));
}

export function getLatestNotesIntentSequence(ref: string): number | undefined {
  return notesLatestIntentSequences.get(ref);
}

export function isLatestNotesIntentSequence(ref: string, sequence: number): boolean {
  return notesLatestIntentSequences.get(ref) === sequence;
}

export function getHostModelList(host: string): HostModelListEntry | undefined {
  return modelListsByHost.get(host);
}

export function setHostModelList(host: string, entry: HostModelListEntry): void {
  modelListsByHost.set(host, entry);
}

export function deleteHostModelList(host: string): void {
  modelListsByHost.delete(host);
}

export function getUnansweredForks(): UnansweredForks {
  return unansweredForks;
}

export function resetControlStateForTests(): void {
  goalUpdateGenerations.clear();
  notesLatestIntentSequences.clear();
  notesUpdateGenerations.clear();
  modelListsByHost.clear();
}

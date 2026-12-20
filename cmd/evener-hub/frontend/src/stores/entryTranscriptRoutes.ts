// Entry-transcript opening state: the per-ref local-opening hold the pane's
// paging and placement read, the older-demand scheduling identity, and the
// reset hook the store's own test reset calls. The v5 outline cache owns every
// durable row, so nothing here opens IndexedDB or keeps a repository. This
// module never imports threads.ts; the store installs itself once its state
// exists.

import type { ThreadModel } from "@evener/appwire-client";
import { olderFrontierOf, olderHistoryExhausted } from "@evener/appwire-client";
import { clearedOutlineGap } from "./outlineTranscriptSync";
import { backgroundHolds, heldCountsAtStore } from "./threadOwners";

/** The slice of the thread store this module reads and writes. */
export interface EntryRouteStoreState {
  threads: ReadonlyMap<string, ThreadModel>;
  localOpenings: Map<string, number>;
}

export interface EntryRouteStore {
  getState(): EntryRouteStoreState;
  setState(update: (state: EntryRouteStoreState) => Partial<Pick<EntryRouteStoreState, "localOpenings">>): void;
}

/** What the routes need from the thread store that stays in threads.ts. */
export interface EntryRouteHost {
  store: EntryRouteStore;
}

let installedHost: EntryRouteHost | undefined;

export function installEntryRouteHost(host: EntryRouteHost): void {
  installedHost = host;
}

function store(): EntryRouteStore {
  if (!installedHost) throw new Error("entry route host is not installed");
  return installedHost.store;
}

const olderPageGenerations = new Map<string, number>();

export function olderPageGeneration(ref: string): number {
  return olderPageGenerations.get(ref) ?? 0;
}

/** Supersedes every older-page request captured at generation `from`. */
export function advanceOlderPageGeneration(ref: string, from: number): void {
  olderPageGenerations.set(ref, from + 1);
}

/** True while the pane is still restoring `ref` from the local cache. */
export function isEntryTranscriptLocalOpening(ref: string): boolean {
  return store().getState().localOpenings.has(ref);
}

/** True while a ref is held only in the background, never by a visible pane. */
export function isEntryTranscriptBackgroundOnly(ref: string): boolean {
  return backgroundHolds(ref) > 0 && !heldCountsAtStore(ref);
}

// Opening tokens, monotonic across the tab. A cached open paints recorded rows
// before the body hydrator has them; react-virtual measures those empty rows at
// zero, so geometry cannot tell that first paint from a settled transcript that
// legitimately holds an empty turn. The store owns that opening fact: callers
// hold paging while a ref's opening is pending, then let ordinary geometry
// decide. Tokens make a newer opening supersede an older one, so an old
// opening settling cannot clear a newer hold.
let openingSequence = 0;

/** Marks the ref's cached-open window pending. Returns the token its settle presents. */
export function beginLocalOpening(ref: string): number {
  openingSequence += 1;
  const token = openingSequence;
  store().setState((state) => {
    const localOpenings = new Map(state.localOpenings);
    localOpenings.set(ref, token);
    return { localOpenings };
  });
  return token;
}

/** Settles only the opening this token owns: a stale opening is a no-op. */
export function settleLocalOpening(ref: string, token: number): void {
  store().setState((state) => {
    if (state.localOpenings.get(ref) !== token) return {};
    const localOpenings = new Map(state.localOpenings);
    localOpenings.delete(ref);
    return { localOpenings };
  });
}

/** Drops any hold for a ref whose cached open ended without a token settle. */
export function clearLocalOpening(ref: string): void {
  store().setState((state) => {
    if (!state.localOpenings.has(ref)) return {};
    const localOpenings = new Map(state.localOpenings);
    localOpenings.delete(ref);
    return { localOpenings };
  });
}

/**
 * The scheduling identity for older demand, not an opaque wire cursor. A
 * cursorless frontier with unknown provenance is not exhausted, so it still
 * yields a key: the demand must reach the authoritative read that names the
 * frontier instead of settling as "no more history". Only a source-named end
 * of history answers null.
 */
export function olderTranscriptPageKey(ref: string): string | null | undefined {
  const model = store().getState().threads.get(ref);
  if (!model) return undefined;
  const gap = clearedOutlineGap(ref, model);
  if (gap) return JSON.stringify(["before", model.history?.incarnation, gap.before, model.olderCursor]);
  if (model.olderCursor) return JSON.stringify(["server", model.olderCursor]);
  if (olderHistoryExhausted(model)) return null;
  return JSON.stringify(["frontier-unknown", model.threadId, model.history?.incarnation ?? "", olderFrontierOf(model)]);
}

/** Forgets every tab-local route fact; the durable cache owns its own reset. */
export function resetEntryTranscriptRoutesForTests(): void {
  olderPageGenerations.clear();
  openingSequence = 0;
}

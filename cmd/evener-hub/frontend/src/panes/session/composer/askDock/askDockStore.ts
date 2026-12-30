// The app's one ask-dock store: the package's framework-free factory over
// threadsStore's plain send() path, following threadsStore from module scope,
// and bound to zustand's useStore for the reactive read. Following at module
// load rather than in a component effect is what lets a session's FIRST hydrate
// (which can complete before any AskDock ever mounts) populate batches
// immediately, and it mirrors threads.ts's own connectionStore.subscribe wiring. A dock's
// in-progress answers and in-flight-send state live here, not in component
// state, so they survive a dockview pane remount. The store's rules - batch
// reconciliation, answer drafts, the visible tab, the greeting, the send - are
// the package's askDock module.
import { type AskDockState, type AskDockThreads, createAskDockStore, type ThreadModel } from "@evener/appwire-client";
import { useStore } from "zustand";
import type { BodyHydrator } from "../../../../stores/bodyHydrator";
import { outlineHydratorFor } from "../../../../stores/outlineTranscriptSync";
import { changedThreadRefs, subscribeUnsentMessages, threadsStore } from "../../../../stores/threads";
import { hydrateThreadModel } from "../../transcript/bodyHydration";

export type { AskAnswerState, AskDockRefState, AskDockState, SendBatchOutcome } from "@evener/appwire-client";
export { nextUnansweredKey } from "@evener/appwire-client";

export const askDockStore = createAskDockStore({
  send: async (ref, text) => {
    let messageId: string | undefined;
    const enqueued = (id: string) => {
      messageId = id;
    };
    await threadsStore.getState().send(ref, text, undefined, undefined, undefined, undefined, undefined, enqueued);
    return messageId;
  },
});

// Layer resident hydrated bodies onto pending ask_user calls so AskDock picks
// up full option details (including recommended flags and ordering) both when
// a thread arrives and when an asynchronous body fetch completes later.
function hydrateForAskDock(ref: string, model: ThreadModel): ThreadModel {
  return model.askPending === true ? hydrateThreadModel(model, outlineHydratorFor(ref)) : model;
}

const askHydratorSubscriptions = new Map<string, { hydrator: BodyHydrator; unsubscribe: () => void }>();
const hydratedThreadsSnapshot = new Map<string, ThreadModel>();

function clearAskHydratorSubscriptions(): void {
  for (const entry of askHydratorSubscriptions.values()) entry.unsubscribe();
  askHydratorSubscriptions.clear();
  hydratedThreadsSnapshot.clear();
}

// Non-notification writes (a hydration, a release) carry no changed-refs list,
// so this diff is their fallback: added or replaced models, plus removals.
function snapshotChangedRefs(
  next: ReadonlyMap<string, ThreadModel>,
  previous: ReadonlyMap<string, ThreadModel>,
): string[] {
  const refs: string[] = [];
  for (const [ref, model] of next) if (previous.get(ref) !== model) refs.push(ref);
  for (const ref of previous.keys()) if (!next.has(ref)) refs.push(ref);
  return refs;
}

const hydratedAskThreads: AskDockThreads = {
  subscribe(listener) {
    // Deliver only the refs this change rewrote: the followed store reconciles
    // exactly the pairs it is handed, so an unrelated session is never visited.
    const publish = (changed: Map<string, ThreadModel>, prior: Map<string, ThreadModel>): void => {
      if (changed.size === 0) return;
      listener({ threads: changed }, { threads: prior });
    };

    const publishHydrated = (ref: string, model: ThreadModel): void => {
      const hydrated = hydrateForAskDock(ref, model);
      const prior = hydratedThreadsSnapshot.get(ref);
      if (hydrated === prior) return;
      hydratedThreadsSnapshot.set(ref, hydrated);
      publish(new Map([[ref, hydrated]]), prior === undefined ? new Map() : new Map([[ref, prior]]));
    };

    const syncHydratorWatch = (ref: string, model: ThreadModel | undefined): void => {
      const want = model?.askPending === true ? outlineHydratorFor(ref) : undefined;
      const existing = askHydratorSubscriptions.get(ref);
      if (existing?.hydrator === want) return;
      existing?.unsubscribe();
      askHydratorSubscriptions.delete(ref);
      if (want === undefined) return;
      const unsubscribe = want.subscribe(() => {
        const current = threadsStore.getState().threads.get(ref);
        if (current === undefined) {
          syncHydratorWatch(ref, undefined);
          return;
        }
        publishHydrated(ref, current);
      });
      askHydratorSubscriptions.set(ref, { hydrator: want, unsubscribe });
    };

    // Live can warm a thread before the first pane loads this module.
    for (const [ref, model] of threadsStore.getState().threads) {
      if (!model.askPending) continue;
      syncHydratorWatch(ref, model);
      publishHydrated(ref, model);
    }
    return threadsStore.subscribe((state, previous) => {
      if (state.threads === previous.threads) return;
      const refs = changedThreadRefs(state, previous) ?? snapshotChangedRefs(state.threads, previous.threads);
      if (refs.length === 0) return;
      // Compare each changed ref with its last published, hydrated model.
      const changed = new Map<string, ThreadModel>();
      const prior = new Map<string, ThreadModel>();
      for (const ref of refs) {
        const model = state.threads.get(ref);
        if (model === undefined) {
          syncHydratorWatch(ref, undefined);
          hydratedThreadsSnapshot.delete(ref);
          continue;
        }
        syncHydratorWatch(ref, model);
        const prevHydrated = hydratedThreadsSnapshot.get(ref);
        const hydrated = hydrateForAskDock(ref, model);
        if (hydrated === prevHydrated) continue;
        hydratedThreadsSnapshot.set(ref, hydrated);
        changed.set(ref, hydrated);
        if (prevHydrated !== undefined) prior.set(ref, prevHydrated);
      }
      publish(changed, prior);
    });
  },
};

askDockStore.followThreads(hydratedAskThreads);

// A Retry puts a held answer in line again under a new id; the store knows it
// by the id it was first sent under.
const firstSentAs = new Map<string, string>();
subscribeUnsentMessages(({ clientMutationId, requeuedAs }) => {
  const first = firstSentAs.get(clientMutationId) ?? clientMutationId;
  firstSentAs.delete(clientMutationId);
  if (requeuedAs === undefined) askDockStore.takeBackAnswer(first);
  else firstSentAs.set(requeuedAs, first);
});

export function useAskDockStore(): AskDockState;
export function useAskDockStore<T>(selector: (state: AskDockState) => T): T;
export function useAskDockStore<T>(selector?: (state: AskDockState) => T): T | AskDockState {
  // Not a real conditional hook call - see stores/connection.ts's own
  // useConnectionStore for the full explanation (zustand's useStore has a
  // `selector = identity` JS default param, so both arms run identically).
  // biome-ignore lint/correctness/useHookAtTopLevel: same hook both arms, JS default param not a real conditional - see stores/connection.ts
  return selector ? useStore(askDockStore, selector) : useStore(askDockStore);
}

// useAskDockPending is the seam a composer-surface owner (Composer.tsx,
// Session.tsx) reads to decide whether to hide/inert the plain composer for
// `ref`. Defined here, next to the store it selects from, so the predicate
// exists exactly once: askDockPending.ts (the composer's lean chunk seam)
// and askDock/index.ts both re-export it rather than each carrying their
// own verbatim copy.
export function useAskDockPending(ref: string): boolean {
  return useAskDockStore((s) => (s.byRef.get(ref)?.batches.length ?? 0) > 0);
}

// claimPendingGreeting atomically claims the activation auto-focus for `ref`,
// returning true only for the ONE caller that actually claimed the current
// pending set. One conversation can be mounted in two seats at once - an
// ordinary pane and a cascade column embedding it - so two docks can share a
// ref and both visibility callbacks can capture pendingGreeted=false before
// either runs. A bare markPendingGreeted would let the second dock focus its
// own seat and steal keyboard focus; re-checking the shared flag and marking
// it in one synchronous turn (no await between the read and the write) makes
// the claim atomic, so exactly one seat takes the focus.
export function claimPendingGreeting(ref: string): boolean {
  if (askDockStore.getState().byRef.get(ref)?.pendingGreeted) return false;
  askDockStore.markPendingGreeted(ref);
  return askDockStore.getState().byRef.get(ref)?.pendingGreeted === true;
}

// resetAskDockStoreForTests resets this module's singleton state between
// tests - same rationale as threads.ts's resetThreadsStoreForTests (one
// Map shared by the whole app). No production code should call this.
export function resetAskDockStoreForTests(): void {
  clearAskHydratorSubscriptions();
  askDockStore.setState(askDockStore.getInitialState());
}

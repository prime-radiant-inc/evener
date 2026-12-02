// The transcript-wide body hydrator handle. The session pane owns one
// BodyHydrator per open transcript incarnation and provides it here; item
// renderers read it to request a body when a disclosure opens or a live row
// needs one. A renderer outside a provider simply sees no hydrator, which is
// the pre-hydration behavior.
import type { ThreadModel } from "@evener/appwire-client";
import { createContext, type ReactNode, useCallback, useContext, useMemo, useSyncExternalStore } from "react";
import { type BodyHydrator, layerHydratedTurns } from "../../../stores/bodyHydrator";

const BodyHydrationContext = createContext<BodyHydrator | undefined>(undefined);

export function BodyHydrationProvider({
  hydrator,
  children,
}: {
  hydrator: BodyHydrator | undefined;
  children: ReactNode;
}) {
  return <BodyHydrationContext.Provider value={hydrator}>{children}</BodyHydrationContext.Provider>;
}

export function useBodyHydration(): BodyHydrator | undefined {
  return useContext(BodyHydrationContext);
}

const NO_SUBSCRIBE = () => () => {};

/** Re-renders the caller when a resident body arrives or leaves. */
export function useBodyHydratorRevision(hydrator: BodyHydrator | undefined): number {
  const subscribe = useCallback(
    (listener: () => void) => (hydrator === undefined ? NO_SUBSCRIBE() : hydrator.subscribe(listener)),
    [hydrator],
  );
  const snapshot = useCallback(() => hydrator?.revision ?? 0, [hydrator]);
  return useSyncExternalStore(subscribe, snapshot, snapshot);
}

/**
 * Layers resident hydrated bodies onto a thread model without mutating either.
 * Returns the original reference when no item had a resident body to layer.
 */
export function hydrateThreadModel(model: ThreadModel, hydrator: BodyHydrator | undefined): ThreadModel {
  if (hydrator === undefined) return model;
  const turns = layerHydratedTurns(model.turns, hydrator);
  const historyTurns = model.history === undefined ? undefined : layerHydratedTurns(model.history.turns, hydrator);
  const turnsChanged = turns !== model.turns;
  const historyChanged = model.history !== undefined && historyTurns !== model.history.turns;
  if (!turnsChanged && !historyChanged) return model;
  return {
    ...model,
    turns,
    ...(model.history === undefined || historyTurns === undefined
      ? {}
      : { history: { ...model.history, turns: historyTurns } }),
  };
}

/**
 * Layers resident hydrated bodies onto a thread model and re-derives whenever
 * the session's hydrator revision advances, so transcript rendering, Find, and
 * the command palette read one shared hydrated view.
 */
export function useHydratedThreadModel(
  model: ThreadModel | undefined,
  hydrator: BodyHydrator | undefined,
): ThreadModel | undefined {
  const revision = useBodyHydratorRevision(hydrator);
  // biome-ignore lint/correctness/useExhaustiveDependencies: hydration revision invalidates layering while the hydrator reference stays stable
  return useMemo(
    () => (model === undefined ? undefined : hydrateThreadModel(model, hydrator)),
    [model, hydrator, revision],
  );
}

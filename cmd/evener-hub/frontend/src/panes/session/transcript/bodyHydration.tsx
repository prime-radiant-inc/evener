// The transcript-wide body hydrator handle. The session pane owns one
// BodyHydrator per open transcript incarnation and provides it here; item
// renderers read it to request a body when a disclosure opens or a live row
// needs one. A renderer outside a provider simply sees no hydrator, which is
// the pre-hydration behavior.
import type { ItemModel, ThreadModel } from "@evener/appwire-client";
import { createContext, type ReactNode, useCallback, useContext, useMemo, useSyncExternalStore } from "react";
import { type BodyHydrator, layerHydratedItem, layerHydratedTurns } from "../../../stores/bodyHydrator";
import { EmptyState } from "../../../widgets";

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

function useBodySubscription(hydrator: BodyHydrator | undefined) {
  return useCallback(
    (listener: () => void) => (hydrator === undefined ? NO_SUBSCRIBE() : hydrator.subscribe(listener)),
    [hydrator],
  );
}

/** Re-renders the caller when a resident body arrives or leaves. */
export function useBodyHydratorRevision(hydrator: BodyHydrator | undefined): number {
  const subscribe = useBodySubscription(hydrator);
  const snapshot = useCallback(() => hydrator?.revision ?? 0, [hydrator]);
  return useSyncExternalStore(subscribe, snapshot, snapshot);
}

/** Only a render counts as an LRU access. React checks the snapshot on every body's arrival or eviction. */
export function useHydratedItem(item: ItemModel, hydrator: BodyHydrator | undefined): ItemModel {
  const subscribe = useBodySubscription(hydrator);
  const snapshot = useCallback(() => hydrator?.layerItem(item, false) ?? item, [hydrator, item]);
  useSyncExternalStore(subscribe, snapshot, snapshot);
  return layerHydratedItem(item, hydrator);
}

/** Whether this row still lacks its body and the hub said there is none.
 * Takes the layered item, so a body that arrives anyway outranks the answer. */
export function useBodyMissing(hydratedItem: ItemModel, hydrator: BodyHydrator | undefined): boolean {
  const subscribe = useBodySubscription(hydrator);
  const snapshot = useCallback(
    () => hydratedItem.bodyOmitted === true && hydrator?.isMissing(hydratedItem) === true,
    [hydrator, hydratedItem],
  );
  return useSyncExternalStore(subscribe, snapshot, snapshot);
}

/** What an open row shows in place of a body the hub does not have. */
export function MissingBody() {
  return <EmptyState size="compact" title="This step is no longer in the transcript" reason="unavailable" />;
}

/**
 * Render and search the display turns. The recorded outline supplies paging
 * positions, so it needs no second body pass at different notice offsets.
 */
export function hydrateThreadModel(model: ThreadModel, hydrator: BodyHydrator | undefined): ThreadModel {
  if (hydrator === undefined) return model;
  const turns = layerHydratedTurns(model.turns, hydrator);
  return turns === model.turns ? model : { ...model, turns };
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

// The transcript-wide body hydrator handle. The session pane owns one
// BodyHydrator per open transcript incarnation and provides it here; item
// renderers read it to request a body when a disclosure opens or a live row
// needs one. A renderer outside a provider simply sees no hydrator, which is
// the pre-hydration behavior.
import { createContext, type ReactNode, useCallback, useContext, useSyncExternalStore } from "react";
import type { BodyHydrator } from "../../../stores/bodyHydrator";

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

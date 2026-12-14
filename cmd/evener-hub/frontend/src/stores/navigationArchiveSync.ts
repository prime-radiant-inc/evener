import type { NavigationSessionLocation, NavigationSessionSummary } from "@evener/appwire-client";
import {
  isNavigationUnavailable,
  keyID,
  type NavigationStore,
  type NavigationStoreState,
} from "@evener/appwire-client/state/navigation";
import { syncOutlineCacheArchivedValue } from "./outlineTranscriptSync";

function collectEffectiveArchiveFlags(state: NavigationStoreState): Map<string, boolean> {
  const effective = new Map<string, boolean>();
  const priority = new Map<string, number>();
  const setFlag = (ref: string, tier: number, archived: boolean): void => {
    const prev = priority.get(ref) ?? 0;
    if (tier > prev) {
      priority.set(ref, tier);
      effective.set(ref, archived);
    }
  };

  for (const { key, data, error, normalized } of state.resources.values()) {
    if (isNavigationUnavailable(error) || !data) continue;
    if (key.kind === "location") {
      const location = data as NavigationSessionLocation;
      if (location.session !== undefined) {
        setFlag(
          location.ref,
          4,
          location.top_level && location.tier === "archived" ? true : location.session.archived === true,
        );
      } else if (location.top_level && location.tier !== undefined) {
        setFlag(location.ref, 4, location.tier === "archived");
      }
      continue;
    }
    if (!normalized) continue;
    const tier =
      key.kind === "section"
        ? state.visibleResourceKeys.has(keyID(key))
          ? 3
          : 0
        : key.kind === "pin_section"
          ? state.visibleResourceKeys.has(keyID(key))
            ? 2
            : 0
          : 1;
    if (tier === 0) continue;
    for (const entity of normalized.graph.entities.values()) {
      if (entity.kind !== "session") continue;
      const session = entity.value as NavigationSessionSummary;
      setFlag(session.ref, tier, session.archived === true);
    }
  }
  return effective;
}

/** Reconciles cached transcript archive flags in the background when settled
 * navigation updates (for example, starting a new session reopens an archived
 * project and returns its earlier sessions to normal tiers). */
export function startNavigationArchiveSync(navigation: NavigationStore): () => void {
  const seenSessionArchived = new Map<string, boolean>();

  const reconcile = (state: NavigationStoreState): void => {
    for (const [ref, archived] of collectEffectiveArchiveFlags(state)) {
      if (seenSessionArchived.get(ref) === archived) continue;
      seenSessionArchived.set(ref, archived);
      void syncOutlineCacheArchivedValue(ref, archived);
    }
  };

  reconcile(navigation.getState());
  return navigation.subscribe((state, prevState) => {
    if (state.resources !== prevState.resources) reconcile(state);
  });
}

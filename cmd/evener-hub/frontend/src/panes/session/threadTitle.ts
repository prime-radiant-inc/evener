import { isStandInTitle, sessionTitle } from "@evener/appwire-client";
import { selectSessionSummary } from "../../stores/navigation/selectors";
import { type NavigationStoreState, navigationStore } from "../../stores/navigation/store";

/** Resolve a title without expanding a project. The live thread's own name wins. */
export function resolveThreadName(
  ref: string,
  liveName: string | undefined,
  navigation?: NavigationStoreState,
): string | undefined {
  const name = liveName?.trim();
  if (name && !isStandInTitle(name)) return name;
  return sessionTitle(name, navigationSummaryFor(ref, navigation)?.title);
}

/** Return a summary only from already-loaded bounded navigation resources. */
export function navigationSummaryFor(ref: string, state: NavigationStoreState = navigationStore.getState()) {
  return selectSessionSummary(ref, state) ?? undefined;
}

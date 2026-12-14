import { selectSessionSummary } from "../../stores/navigation/selectors";
import { type NavigationStoreState, navigationStore } from "../../stores/navigation/store";

/** Resolve a title without expanding a project. Live thread data always wins. */
export function resolveThreadName(
  ref: string,
  liveName: string | undefined,
  navigation?: NavigationStoreState,
): string | undefined {
  return liveName ?? navigationSummaryFor(ref, navigation)?.title;
}

/** Return a summary only from already-loaded bounded navigation resources. */
export function navigationSummaryFor(ref: string, state: NavigationStoreState = navigationStore.getState()) {
  return selectSessionSummary(ref, state) ?? undefined;
}

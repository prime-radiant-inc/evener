import { LOCAL_HOST, type NavigationSessionSummary } from "@evener/appwire-client";
import { selectDisplaySources, selectSessionSummary } from "../stores/navigation/selectors";
import { useNavigationStore } from "../stores/navigation/store";

export function useRemoteHost(ref?: string) {
  return useNavigationStore((state) => {
    if (!ref) return undefined;
    const id = selectSessionSummary(ref, state)?.host_id ?? ref.split(":")[0];
    if (!id || id === LOCAL_HOST) return undefined;
    const sources = selectDisplaySources(state);
    return (
      sources.find((source) => source.id === id)?.label ?? (selectSessionSummary(ref, state)?.host_id ? id : undefined)
    );
  });
}

export function matchesSessionIdentity(
  query: string,
  session: NavigationSessionSummary,
  label: (id: string) => string,
  ...extra: (string | undefined)[]
) {
  const values = [session.title, session.project, session.host_id, label(session.host_id), ...extra].map((value) =>
    value?.toLowerCase(),
  );
  return query
    .toLowerCase()
    .trim()
    .split(/\s+/)
    .every((term) => values.some((value) => value?.includes(term)));
}

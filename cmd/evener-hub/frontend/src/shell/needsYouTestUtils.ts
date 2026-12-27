// Test-only fixtures shared by shell navigation tests. Production code does
// not import this module.
import type { NavigationSessionSummary } from "@evener/appwire-client";
import { keyID, type ResourceKey, type ResourceState } from "@evener/appwire-client/state/navigation";
import { navigationStore } from "../stores/navigation/store";

export const NEEDS_YOU_PAGE_LIMIT = 50;

export function sessionSummary<T extends NavigationSessionSummary = NavigationSessionSummary>(
  overrides: Partial<T> = {},
): T {
  return {
    ref: "local:a",
    host_id: "local",
    session_id: "a",
    title: "Session A",
    project: "Proj",
    state: "idle",
    kind: "session",
    live: true,
    children: [],
    ...overrides,
  } as unknown as T;
}

export function settledResource<T = unknown>(
  key: ResourceKey,
  data: T,
  overrides: Partial<ResourceState<unknown>> = {},
): ResourceState<T> {
  return {
    key,
    data,
    loadedRevision: 1,
    targetRevision: null,
    forceToken: 0,
    etag: "e",
    loading: false,
    stale: false,
    error: null,
    generationID: "generation_test",
    ...overrides,
  } as ResourceState<T>;
}

export function needsYouRow(ref: string, title = ref): NavigationSessionSummary {
  return sessionSummary({ ref, session_id: ref, title, state: "awaiting" });
}

function needsYouPage(
  offset: number,
  rows: NavigationSessionSummary[],
  patch: Partial<ResourceState<unknown>>,
): ResourceState<unknown> {
  return settledResource(
    { kind: "section", section: "needs_you", offset, limit: NEEDS_YOU_PAGE_LIMIT },
    { generation_id: "g", revision: 1, sessions: rows, remaining: 0, truncated: false },
    { etag: `"test-${offset}"`, generationID: "g", ...patch },
  );
}

export function installNeedsYouPage(
  offset: number,
  rows: NavigationSessionSummary[],
  patch: Partial<ResourceState<unknown>> = {},
): void {
  const page = needsYouPage(offset, rows, patch);
  const resources = new Map(navigationStore.getState().resources);
  resources.set(keyID(page.key), page);
  const visibleResourceKeys = new Set(navigationStore.getState().visibleResourceKeys);
  visibleResourceKeys.add(keyID(page.key));
  navigationStore.setState({ mode: "v3", resources, visibleResourceKeys });
}

export function updateNeedsYouPage(offset: number, patch: Partial<ResourceState<unknown>>): void {
  const key = keyID({ kind: "section", section: "needs_you", offset, limit: NEEDS_YOU_PAGE_LIMIT });
  const page = navigationStore.getState().resources.get(key);
  if (!page) throw new Error("seeded needs-you page missing");
  const resources = new Map(navigationStore.getState().resources);
  resources.set(key, { ...page, ...patch });
  navigationStore.setState({ resources });
}
